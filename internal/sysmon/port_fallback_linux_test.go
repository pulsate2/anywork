//go:build linux

package sysmon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPortToolParsers(t *testing.T) {
	for _, test := range []struct {
		name  string
		parse func(string, int) ([]PortBinding, bool)
		out   string
	}{
		{"ss", parseSSPort, "tcp LISTEN 0 128 127.0.0.1:8080 0.0.0.0:* users:((\"demo\",pid=42,fd=3),(\"demo\",pid=42,fd=4))\nudp UNCONN 0 0 [::1]:8080 [::]:* users:((\"demo\",pid=42,fd=5))\ntcp ESTAB 0 0 127.0.0.1:50000 127.0.0.1:8080 users:((\"other\",pid=43,fd=1))\n"},
		{"netstat", parseNetstatPort, "Active Internet connections (servers and established)\nProto Recv-Q Send-Q Local Address Foreign Address State PID/Program name\ntcp 0 0 127.0.0.1:8080 0.0.0.0:* LISTEN 42/demo\nudp6 0 0 ::1:8080 :::* 42/demo\ntcp 0 0 127.0.0.1:50000 127.0.0.1:8080 ESTABLISHED 43/other\n"},
		{"lsof", parseLsofPort, "p42\ncdemo\nu1000\nf3\nPTCP\nn127.0.0.1:8080\nTST=LISTEN\nf4\nPUDP\nn[::1]:8080\np43\ncother\nf5\nPTCP\nn127.0.0.1:50000->127.0.0.1:8080\nTST=ESTABLISHED\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bindings, recognized := test.parse(test.out, 8080)
			if !recognized || len(bindings) != 2 {
				t.Fatalf("unexpected parsed output: %+v, recognized=%v", bindings, recognized)
			}
			for _, b := range bindings {
				if b.PID != 42 {
					t.Fatalf("wrong port owner: %+v", b)
				}
			}
			if bindings[0].LocalAddress != "127.0.0.1:8080" || bindings[0].State != "LISTEN" || bindings[1].LocalAddress != "[::1]:8080" {
				t.Fatalf("unexpected addresses/states: %+v", bindings)
			}
		})
	}
}

func TestPortFallbackUsesLsofAfterSSDenied(t *testing.T) {
	var called []string
	reader := func(context.Context, int) (PortLookup, error) { return PortLookup{}, os.ErrPermission }
	runner := func(_ context.Context, name string, _ ...string) ([]byte, []byte, error) {
		called = append(called, name)
		if name == "ss" {
			return nil, []byte("Cannot open netlink socket: Permission denied"), nil
		}
		if name == "lsof" {
			return []byte(fmt.Sprintf("p%d\ncdemo\nf3\nPTCP\nn127.0.0.1:8080\nTST=LISTEN\n", os.Getpid())), nil, nil
		}
		t.Fatalf("unexpected tool %s", name)
		return nil, nil, os.ErrNotExist
	}
	probe := func(context.Context, int) (PortLookup, error) {
		t.Fatal("probe should not run when an owner was identified")
		return PortLookup{}, nil
	}
	result, err := lookupLinuxPort(context.Background(), 8080, reader, runner, probe)
	if err != nil || result.Source != "lsof" || len(result.Bindings) != 1 || result.Bindings[0].PID != os.Getpid() || result.Bindings[0].Name == "" {
		t.Fatalf("unexpected fallback: %+v, %v", result, err)
	}
	if !reflect.DeepEqual(called, []string{"ss", "lsof"}) {
		t.Fatalf("wrong fallback order: %v", called)
	}
}

func TestSSPortOwnerDoesNotComeFromProcessName(t *testing.T) {
	bindings, ok := parseSSPort("tcp LISTEN 0 128 127.0.0.1:8080 0.0.0.0:* users:((\"worker pid=999\",pid=42,fd=3))", 8080)
	if !ok || len(bindings) != 1 || bindings[0].PID != 42 {
		t.Fatalf("PID was parsed from the process name: %+v", bindings)
	}
}

func TestPortFallbackCannotMistakePermissionFailureForFreePort(t *testing.T) {
	for _, diagnostic := range []string{"Cannot open netlink socket: Permission denied", "netstat: /proc/net/tcp: Permission denied"} {
		t.Run(diagnostic, func(t *testing.T) {
			reader := func(context.Context, int) (PortLookup, error) { return PortLookup{}, os.ErrPermission }
			var called []string
			runner := func(_ context.Context, name string, _ ...string) ([]byte, []byte, error) {
				called = append(called, name)
				if name == "ss" {
					return nil, []byte(diagnostic), nil
				}
				if name == "netstat" {
					return []byte("Active Internet connections\n" + diagnostic), nil, errors.New("failed")
				}
				return nil, nil, os.ErrNotExist
			}
			probe := func(context.Context, int) (PortLookup, error) {
				return PortLookup{Source: "probe", Limited: true, Warning: "cannot determine owner"}, nil
			}
			result, err := lookupLinuxPort(context.Background(), 8080, reader, runner, probe)
			if err != nil || result.Source != "probe" || !result.Limited || result.Warning == "" {
				t.Fatalf("permission failure was hidden: %+v, %v", result, err)
			}
			if !reflect.DeepEqual(called, []string{"ss", "lsof", "netstat"}) {
				t.Fatalf("missing fallback attempts: %v", called)
			}
		})
	}
}

func TestPortFallbackPreservesUnknownSocket(t *testing.T) {
	reader := func(context.Context, int) (PortLookup, error) {
		return PortLookup{Source: "proc", Bindings: []PortBinding{{Protocol: "TCP", LocalAddress: "127.0.0.1:8080", State: "LISTEN"}}}, nil
	}
	runner := func(context.Context, string, ...string) ([]byte, []byte, error) { return nil, nil, os.ErrNotExist }
	probe := func(context.Context, int) (PortLookup, error) {
		t.Fatal("known socket should not be lost")
		return PortLookup{}, nil
	}
	result, err := lookupLinuxPort(context.Background(), 8080, reader, runner, probe)
	if err != nil || len(result.Bindings) != 1 || result.Bindings[0].PID != 0 {
		t.Fatalf("invented or discarded socket ownership: %+v, %v", result, err)
	}
}

func TestPortFallbackEmptyToolOutputAndCancellation(t *testing.T) {
	reader := func(context.Context, int) (PortLookup, error) { return PortLookup{}, os.ErrPermission }
	runner := func(context.Context, string, ...string) ([]byte, []byte, error) { return nil, nil, nil }
	probe := func(context.Context, int) (PortLookup, error) {
		t.Fatal("successful ss must not require a probe")
		return PortLookup{}, nil
	}
	result, err := lookupLinuxPort(context.Background(), 8080, reader, runner, probe)
	if err != nil || result.Source != "ss" || len(result.Bindings) != 0 {
		t.Fatalf("unexpected empty ss result: %+v, %v", result, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := lookupLinuxPort(ctx, 8080, reader, runner, probe); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation ignored: %v", err)
	}
}

func TestPortProbeDoesNotInventApplicationOwnership(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	result, err := probeLocalPort(context.Background(), listener.Addr().(*net.TCPAddr).Port)
	if err != nil || result.Source != "probe" || !result.Limited || len(result.Bindings) == 0 || result.Warning == "" {
		t.Fatalf("invalid probe result: %+v, %v", result, err)
	}
	for _, b := range result.Bindings {
		if b.PID != 0 || b.Name != "" || b.State != "LISTEN" {
			t.Fatalf("probe invented ownership: %+v", b)
		}
	}
}

func TestLivePortFallbackWhenProcIsUnavailable(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	denied := func(context.Context, int) (PortLookup, error) { return PortLookup{}, os.ErrPermission }
	result, err := lookupLinuxPort(ctx, listener.Addr().(*net.TCPAddr).Port, denied, runPortCommand, probeLocalPort)
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range result.Bindings {
		if binding.LocalAddress == listener.Addr().String() {
			return
		}
	}
	t.Fatalf("fallback lost a live TCP listener: %+v", result)
}

func TestPortToolOutputIsBounded(t *testing.T) {
	out := &portOutput{limit: 4}
	if n, err := out.Write([]byte("12345678")); n != 8 || err != nil {
		t.Fatalf("write: %d, %v", n, err)
	}
	out.Write([]byte(strings.Repeat("a", 100)))
	if !out.overflow || out.String() != "1234" {
		t.Fatalf("unbounded output: %+v", out)
	}
}

func TestPortFallbackKeepsVisibleProcessesWhenOwnerUnknown(t *testing.T) {
	for _, source := range []string{"probe", "proc"} {
		t.Run(source, func(t *testing.T) {
			lookup := PortLookup{Port: 8080, Source: source, Bindings: []PortBinding{{Protocol: "TCP", LocalAddress: "127.0.0.1:8080"}}}
			snap := New("", true).snapshotWithPort(lookup, 20, "cpu")
			if snap.PortFiltered || len(snap.Processes) == 0 || snap.Port == nil {
				t.Fatalf("unknown ownership hid the visible process table: %+v", snap)
			}
		})
	}
}

func TestPortFilterRunsBeforeTopProcessLimit(t *testing.T) {
	prev := sample{cpu: cpuTimes{ok: true, total: 100}, procs: []rawProc{{pid: 10, ticks: 10, start: 1}, {pid: 20, ticks: 1, start: 1}}}
	cur := sample{cpu: cpuTimes{ok: true, total: 200}, procs: []rawProc{{pid: 10, ticks: 90, start: 1}, {pid: 20, ticks: 2, start: 1}}}
	processes := buildProcs(prev, cur, 1024, 1, "cpu", map[int]bool{20: true})
	if len(processes) != 1 || processes[0].PID != 20 {
		t.Fatalf("port owner was lost due to CPU ranking: %+v", processes)
	}
}
