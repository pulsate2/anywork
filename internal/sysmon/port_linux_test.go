//go:build linux

package sysmon

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func procTestAddress(ipText string, port int) string {
	ip := net.ParseIP(ipText)
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for i := 0; i < len(ip); i += 4 {
		word := binary.BigEndian.Uint32(ip[i : i+4])
		binary.NativeEndian.PutUint32(ip[i:i+4], word)
	}
	portText := strconv.FormatInt(int64(port), 16)
	return strings.ToUpper(hex.EncodeToString(ip)) + ":" + strings.Repeat("0", 4-len(portText)) + portText
}

func TestProcSocketAddress(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "0.0.0.0", "::1", "2001:db8::1234"} {
		for _, port := range []int{1, 8080, 65535} {
			got, gotPort, ok := procSocketAddress(procTestAddress(ip, port))
			want := net.JoinHostPort(ip, strconv.Itoa(port))
			if !ok || got != want || gotPort != port {
				t.Errorf("%s:%d: got %q, %d, %v; want %q", ip, port, got, gotPort, ok, want)
			}
		}
	}
	for _, invalid := range []string{"", "local_address", "GG000001:1F90", "0100007F:10000", "0100007F:xyz", "0100:1F90"} {
		if _, _, ok := procSocketAddress(invalid); ok {
			t.Errorf("accepted invalid address %q", invalid)
		}
	}
}

func TestReadProcSocketsMatchesLocalPort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tcp")
	data := "  sl local_address rem_address st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n" +
		"0: " + procTestAddress("127.0.0.1", 8080) + " " + procTestAddress("0.0.0.0", 0) + " 0A 0:0 00:0 0 1000 0 123\n" +
		"1: " + procTestAddress("127.0.0.1", 18080) + " " + procTestAddress("127.0.0.1", 8080) + " 01 0:0 00:0 0 1000 0 456\n" +
		"2: " + procTestAddress("127.0.0.1", 8080) + " " + procTestAddress("127.0.0.1", 50000) + " 06 0:0 00:0 0 1000 0 0\n" +
		"malformed line\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	rows, err := readProcSockets(path, "tcp", 8080)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].State != "LISTEN" || rows[0].inode != "123" || rows[1].State != "TIME_WAIT" {
		t.Fatalf("unexpected socket rows: %+v", rows)
	}
	rows, err = readProcSockets(path, "udp", 8080)
	if err != nil || len(rows) != 2 || rows[0].State != "BOUND" {
		t.Fatalf("unexpected UDP rows: %+v, %v", rows, err)
	}
}

func TestLookupProcPortUnavailableAndPartialTables(t *testing.T) {
	root := t.TempDir()
	if _, err := lookupProcPort(context.Background(), root, 8080); err == nil {
		t.Fatal("missing tables must not be reported as a free port")
	}
	if err := os.Mkdir(filepath.Join(root, "net"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "net", "tcp"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := lookupProcPort(context.Background(), root, 8080)
	if err != nil || result.Warning == "" {
		t.Fatalf("partial tables should return a warning: %+v, %v", result, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := lookupProcPort(ctx, root, 8080); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query: %v", err)
	}
}

func TestLookupPortFindsLiveTCPAndUDP(t *testing.T) {
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	port := tcp.Addr().(*net.TCPAddr).Port
	udp, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	wanted := map[string]bool{"TCP": false, "UDP": false}
	// 同时验证 IPv6;系统未启用 IPv6 时仍然验证 IPv4 两种协议。
	if tcp6, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port))); err == nil {
		defer tcp6.Close()
		wanted["TCP6"] = false
	}
	// 只读模式仍能查询,不受 CPU 排名前 N 条限制。
	result, err := New("", true).LookupPort(context.Background(), port)
	if err != nil {
		t.Fatal(err)
	}
	if result.Port != port {
		t.Fatalf("wrong result port: %d", result.Port)
	}
	for _, b := range result.Bindings {
		if _, ok := wanted[b.Protocol]; ok && b.PID == os.Getpid() && b.Name != "" && b.Cmd != "" {
			wanted[b.Protocol] = true
		}
	}
	for protocol, found := range wanted {
		if !found {
			t.Errorf("missing application for %s port %d, result: %+v", protocol, port, result)
		}
	}
}
