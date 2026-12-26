package settings

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"lightremote/internal/db"
)

func TestSettingsPersistenceAndValidation(t *testing.T) {
	database, err := db.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	store := NewStore(database.DB)
	c, err := store.Load(ctx)
	if err != nil || c.StartupCommand != "" || c.TerminalEnv == nil || len(c.TerminalEnv) != 0 {
		t.Fatalf("unexpected defaults: %+v, %v", c, err)
	}
	want := Config{StartupCommand: "echo start\necho done", TerminalEnv: map[string]string{
		"HTTP_PROXY": "http://localhost:7890", "EMPTY": "", "LITERAL": "a=b $PATH 'quoted'\nsecond line",
	}}
	if err := store.Save(ctx, want); err != nil {
		t.Fatal(err)
	}
	// A fresh store sees the saved config without relying on process-local state.
	c, err = NewStore(database.DB).Load(ctx)
	if err != nil || !reflect.DeepEqual(c, want) {
		t.Fatalf("settings did not persist: %+v, %v", c, err)
	}
	if err := store.Save(ctx, Config{TerminalEnv: map[string]string{"BAD-NAME": "value"}}); err == nil {
		t.Fatal("invalid environment was accepted")
	}
	c, err = store.Load(ctx)
	if err != nil || !reflect.DeepEqual(c, want) {
		t.Fatalf("invalid save changed settings: %+v, %v", c, err)
	}
	if err := store.Save(ctx, Config{}); err != nil {
		t.Fatal(err)
	}
	c, err = store.Load(ctx)
	if err != nil || c.StartupCommand != "" || len(c.TerminalEnv) != 0 || c.TerminalEnv == nil {
		t.Fatalf("settings were not cleared: %+v, %v", c, err)
	}
}

func TestInvalidSettings(t *testing.T) {
	for name, c := range map[string]Config{
		"invalid key":       {TerminalEnv: map[string]string{"1BAD": "value"}},
		"empty key":         {TerminalEnv: map[string]string{"": "value"}},
		"nul value":         {TerminalEnv: map[string]string{"KEY": "secret\x00value"}},
		"reserved term":     {TerminalEnv: map[string]string{"TERM": "other"}},
		"nul command":       {StartupCommand: "echo\x00bad"},
		"large command":     {StartupCommand: strings.Repeat("x", 64*1024+1)},
		"large environment": {TerminalEnv: map[string]string{"KEY": strings.Repeat("x", 128*1024)}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := c.Validate(); err == nil {
				t.Fatal("invalid settings were accepted")
			}
		})
	}
}
