package sysmon

import (
	"context"
	"errors"
	"testing"
)

func TestLookupPortRejectsInvalidPort(t *testing.T) {
	monitor := New("", true)
	for _, port := range []int{-1, 0, 65536} {
		if _, err := monitor.LookupPort(context.Background(), port); !errors.Is(err, ErrBadPort) {
			t.Errorf("port %d: got %v, want ErrBadPort", port, err)
		}
	}
}
