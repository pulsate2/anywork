//go:build !windows

package settings

import (
	"context"
	"os/exec"
	"runtime"
	"syscall"

	"lightremote/internal/proctree"
)

func startupCommand(ctx context.Context, command string) *exec.Cmd {
	shell, err := exec.LookPath("sh")
	if err != nil {
		shell = "/bin/sh"
		if runtime.GOOS == "android" {
			shell = "/system/bin/sh"
		}
	}
	cmd := exec.CommandContext(ctx, shell, "-c", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		proctree.Capture(cmd.Process.Pid).Signal(syscall.SIGKILL)
		return nil
	}
	return cmd
}
