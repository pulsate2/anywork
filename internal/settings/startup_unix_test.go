//go:build !windows

package settings

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func waitStartup(t *testing.T, startup *Startup) StartupStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status := startup.Status()
		if status.State != "pending" && status.State != "running" {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("startup command did not finish: %+v", startup.Status())
	return StartupStatus{}
}

func TestStartupRunsOncePerServiceStart(t *testing.T) {
	t.Setenv("ANYWORK_STARTUP_TEST", "service-environment")
	root := t.TempDir()
	command := "printf '%s\\n' \"$ANYWORK_STARTUP_TEST\" >> runs\r\nprintf 'stdout-marker\\n'\nprintf 'stderr-marker\\n' >&2"
	startup := NewStartup(command, root, false)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); startup.Start(context.Background()) }()
	}
	wg.Wait()
	status := waitStartup(t, startup)
	if status.State != "succeeded" || status.ExitCode == nil || *status.ExitCode != 0 ||
		!strings.Contains(status.Log, "stdout-marker") || !strings.Contains(status.Log, "stderr-marker") {
		t.Fatalf("unexpected startup result: %+v", status)
	}
	startup.Start(context.Background())
	runs, err := os.ReadFile(filepath.Join(root, "runs"))
	if err != nil || string(runs) != "service-environment\n" {
		t.Fatalf("command did not run exactly once in root: %q, %v", runs, err)
	}
	// A new service instance executes the saved command again.
	restarted := NewStartup(command, root, false)
	restarted.Start(context.Background())
	if status := waitStartup(t, restarted); status.State != "succeeded" {
		t.Fatalf("restart failed: %+v", status)
	}
	runs, err = os.ReadFile(filepath.Join(root, "runs"))
	if err != nil || string(runs) != "service-environment\nservice-environment\n" {
		t.Fatalf("command did not run again on restart: %q, %v", runs, err)
	}
}

func TestStartupSkipFailureAndCancellation(t *testing.T) {
	for _, test := range []struct {
		command  string
		readonly bool
		state    string
	}{{" \n", false, "disabled"}, {"touch should-not-run", true, "readonly"}, {"echo failure >&2; exit 7", false, "failed"}} {
		root := t.TempDir()
		startup := NewStartup(test.command, root, test.readonly)
		startup.Start(context.Background())
		status := waitStartup(t, startup)
		if status.State != test.state {
			t.Fatalf("unexpected state: %+v", status)
		}
		if test.state == "failed" && (status.ExitCode == nil || *status.ExitCode != 7 || !strings.Contains(status.Log, "failure")) {
			t.Fatalf("missing command failure details: %+v", status)
		}
		if _, err := os.Stat(filepath.Join(root, "should-not-run")); !os.IsNotExist(err) {
			t.Fatal("readonly command was executed")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startup := NewStartup("echo ready; sleep 30 & wait", t.TempDir(), false)
	startup.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(startup.Status().Log, "ready") {
		if time.Now().After(deadline) {
			t.Fatal("command did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if status := waitStartup(t, startup); status.State != "failed" || status.Error == "" {
		t.Fatalf("cancellation did not finish command: %+v", status)
	}
}
