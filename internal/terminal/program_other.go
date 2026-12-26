//go:build !linux && !windows

package terminal

func foregroundProgram(pid int) string { return "" }
