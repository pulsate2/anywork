package terminal

import (
	"errors"
	"reflect"
	"testing"
)

func TestMergeSessionEnvironment(t *testing.T) {
	base := []string{"PATH=/original", "KEEP=yes", "TERM=dumb", "term=other", "EMPTY=old"}
	custom := map[string]string{"PATH": "/custom:$PATH", "EMPTY": "", "NEW": "literal=a b", "TERM": "xterm"}
	want := []string{"KEEP=yes", "EMPTY=", "NEW=literal=a b", "PATH=/custom:$PATH", "TERM=xterm"}
	if got := mergeSessionEnv(base, custom, false); !reflect.DeepEqual(got, want) {
		t.Fatalf("environment = %q, want %q", got, want)
	}
	if base[0] != "PATH=/original" || custom["EMPTY"] != "" {
		t.Fatal("merging mutated the parent environment")
	}
	if got := mergeSessionEnv([]string{"Path=old", "PATH=duplicate", "KEEP=yes"}, map[string]string{"path": "new"}, true); !reflect.DeepEqual(got, []string{"KEEP=yes", "path=new", "TERM=xterm"}) {
		t.Fatalf("Windows path was not replaced: %q", got)
	}
	if got := mergeSessionEnv([]string{"Path=keep"}, map[string]string{"PATH": "new"}, false); !reflect.DeepEqual(got, []string{"Path=keep", "PATH=new", "TERM=xterm"}) {
		t.Fatalf("Unix keys should be case sensitive: %q", got)
	}
}

func TestCreateReportsEnvironmentLoadError(t *testing.T) {
	m := NewManager(t.TempDir(), false)
	m.Environment = func() (map[string]string, error) { return nil, errors.New("settings unavailable") }
	if _, err := m.Create("", "", 80, 24, Limits{}, 0); err == nil {
		t.Fatal("session started without the configured environment")
	}
	if len(m.List()) != 0 {
		t.Fatal("failed session was registered")
	}
}
