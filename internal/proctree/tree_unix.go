//go:build !linux && !windows

package proctree

import "syscall"

type Tree struct{ root int }

func Capture(pid int) *Tree { return &Tree{root: pid} }

func (t *Tree) Signal(sig syscall.Signal) {
	if t.root <= 0 {
		return
	}
	if err := syscall.Kill(-t.root, sig); err != nil {
		_ = syscall.Kill(t.root, sig)
	}
}
