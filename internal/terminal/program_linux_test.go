//go:build linux

package terminal

import (
	"strings"
	"testing"
	"time"
)

func TestProcessStatFields(t *testing.T) {
	fields := processStatFields("123 (a name (with) brackets) S 1 123 123 34816 456 0")
	if len(fields) != 7 || fields[2] != "123" || fields[5] != "456" {
		t.Fatalf("unexpected stat fields: %v", fields)
	}
	if fields := processStatFields("invalid"); fields != nil {
		t.Fatalf("invalid stat accepted: %v", fields)
	}
}

// 通过真正的交互 PTY 验证空闲、前台、后台、管道和 Ctrl-C 的切换。
func TestSummaryForegroundProgram(t *testing.T) {
	s := NewSession("program-test", t.TempDir(), "/bin/sh", sessionEnv(), 80, 24)
	if err := s.start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.kill("")
		select {
		case <-s.ExitCh():
		case <-time.After(5 * time.Second):
			t.Error("shell did not exit")
		}
	})
	waitProgram := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			group, _ := processForegroundGroup(s.cmd.Process.Pid)
			if got := s.Summary().Program; got == want && (want != "" || group == s.cmd.Process.Pid) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("program = %q, want %q; output: %s", s.Summary().Program, want, s.buf.Bytes())
	}
	send := func(command string) {
		t.Helper()
		if err := s.input([]byte(command)); err != nil {
			t.Fatal(err)
		}
	}
	waitProgram("")
	send("sleep 30\n")
	waitProgram("sleep")
	send("\x03")
	waitProgram("")
	// 后台 sleep 仍在运行时,空闲会话也不显示程序。
	send("sleep 30 &\nprintf 'background-ready\\n'\n")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(string(s.buf.Bytes()), "background-ready\r\n") {
		if time.Now().After(deadline) {
			t.Fatalf("background job did not start: %s", s.buf.Bytes())
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitProgram("")
	send("kill $!; wait $! 2>/dev/null\n")
	send("true | sleep 30\n")
	waitProgram("sleep")
	send("\x03")
	waitProgram("")
	send("exit\n")
	select {
	case <-s.ExitCh():
	case <-time.After(5 * time.Second):
		t.Fatal("shell did not exit")
	}
	if got := s.Summary().Program; got != "" {
		t.Fatalf("dead session program = %q", got)
	}
}
