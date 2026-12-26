//go:build linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"lightremote/internal/sysmon"
)

// 子进程只监听一个临时端口,供完整验证“查端口 → 确认目标 → 结束进程”。
func TestPortOwnerProcess(t *testing.T) {
	if os.Getenv("LIGHTREMOTE_TEST_PORT_OWNER") != "1" {
		return
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fmt.Fprintln(os.Stdout, listener.Addr().(*net.TCPAddr).Port)
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		conn.Close()
	}
}

func TestEndProcessFromPortLookup(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPortOwnerProcess$")
			child.Env = append(os.Environ(), "LIGHTREMOTE_TEST_PORT_OWNER=1")
			stdout, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { child.Process.Kill(); child.Wait() }()
			line, err := bufio.NewReader(stdout).ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(strings.TrimSpace(line))
			if err != nil {
				t.Fatal(err)
			}
			app := &App{sysmon: sysmon.New("", false)}
			res := httptest.NewRecorder()
			app.handleSysInfo(res, httptest.NewRequest(http.MethodGet, "/api/sysinfo?procs=1&port="+strconv.Itoa(port), nil))
			var result sysmon.Snapshot
			if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
				t.Fatalf("lookup HTTP %d: %v", res.Code, err)
			}
			if !result.PortFiltered || result.Port == nil || len(result.Processes) == 0 {
				t.Fatalf("process table was not filtered by port: %+v", result)
			}
			for _, process := range result.Processes {
				if process.PID != child.Process.Pid {
					t.Fatalf("unrelated process in filtered table: %+v", process)
				}
			}
			var owner sysmon.PortBinding
			for _, binding := range result.Port.Bindings {
				if binding.PID == child.Process.Pid {
					owner = binding
					break
				}
			}
			if owner.Name == "" {
				t.Fatal("lookup did not identify the child application")
			}
			kill := func(target *App, name string) int {
				t.Helper()
				body, err := json.Marshal(map[string]any{"pid": owner.PID, "name": name, "force": force})
				if err != nil {
					t.Fatal(err)
				}
				res := httptest.NewRecorder()
				target.handleKillProc(res, httptest.NewRequest(http.MethodPost, "/api/sysinfo/kill", bytes.NewReader(body)))
				return res.Code
			}
			if code := kill(&App{sysmon: sysmon.New("", true)}, owner.Name); code != http.StatusForbidden {
				t.Fatalf("read-only service allowed ending a process: HTTP %d", code)
			}
			if code := kill(app, owner.Name+"-stale"); code != http.StatusBadRequest {
				t.Fatalf("stale process identity was accepted: HTTP %d", code)
			}
			if code := kill(app, owner.Name); code != http.StatusOK {
				t.Fatalf("could not end the identified child: HTTP %d", code)
			}
			if err := child.Wait(); err == nil || ctx.Err() != nil {
				t.Fatalf("child did not exit from the requested signal: wait=%v, context=%v", err, ctx.Err())
			}
			conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
			if err == nil {
				conn.Close()
				t.Fatal("port is still accepting connections after the process exited")
			}
		})
	}
}
