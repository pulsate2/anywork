//go:build windows

package settings

import (
	"context"
	"os"
	"os/exec"
	"strconv"
)

func startupCommand(ctx context.Context, command string) *exec.Cmd {
	var cmd *exec.Cmd
	if shell, err := exec.LookPath("powershell.exe"); err == nil {
		cmd = exec.CommandContext(ctx, shell, "-NoProfile", "-NonInteractive", "-Command", command)
	} else {
		shell := os.Getenv("COMSPEC")
		if shell == "" {
			shell = "cmd.exe"
		}
		cmd = exec.CommandContext(ctx, shell, "/D", "/S", "/C", command)
	}
	cmd.Cancel = func() error {
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		return cmd.Process.Kill()
	}
	return cmd
}
