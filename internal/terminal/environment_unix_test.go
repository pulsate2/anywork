//go:build !windows

package terminal

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"lightremote/internal/db"
	"lightremote/internal/settings"
)

func TestNewSessionsReadSavedEnvironment(t *testing.T) {
	root := t.TempDir()
	database, err := db.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	store := settings.NewStore(database.DB)
	// ENV is sourced by interactive sh, so the marker also checks that the
	// configured environment is already present when shell initialization runs.
	rc := filepath.Join(root, "shellrc")
	if err := os.WriteFile(rc, []byte(`printf '%s' "$ANYWORK_TERMINAL_TEST" > "$ANYWORK_TERMINAL_TEST"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := settings.Config{StartupCommand: "touch wrongly-started", TerminalEnv: map[string]string{
		"ANYWORK_TERMINAL_TEST": "first", "ENV": rc,
	}}
	ctx := context.Background()
	if err := store.Save(ctx, config); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(root, false)
	manager.Environment = func() (map[string]string, error) {
		c, err := store.Load(ctx)
		return c.TerminalEnv, err
	}
	create := func() *Session {
		t.Helper()
		sum, err := manager.Create("", "/bin/sh", 80, 24, Limits{}, 0)
		if err != nil {
			t.Fatal(err)
		}
		session := manager.Get(sum.ID)
		t.Cleanup(func() {
			session.kill("")
			select {
			case <-session.ExitCh():
			case <-time.After(5 * time.Second):
				t.Error("terminal did not exit")
			}
		})
		return session
	}
	waitFile := func(name, want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			got, err := os.ReadFile(filepath.Join(root, name))
			if err == nil && string(got) == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("file %s did not contain %q", name, want)
	}
	first := create()
	waitFile("first", "first")
	config.TerminalEnv["ANYWORK_TERMINAL_TEST"] = "second"
	if err := store.Save(ctx, config); err != nil {
		t.Fatal(err)
	}
	create()
	waitFile("second", "second")
	if err := first.input([]byte("printf '%s' \"$ANYWORK_TERMINAL_TEST\" > after-update\n")); err != nil {
		t.Fatal(err)
	}
	waitFile("after-update", "first")
	if _, err := os.Stat(filepath.Join(root, "wrongly-started")); !os.IsNotExist(err) {
		t.Fatal("creating a terminal executed the service startup command")
	}
}
