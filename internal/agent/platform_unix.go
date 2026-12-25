//go:build !windows

package agent

import (
	"os/exec"
	"syscall"

	"lightremote/internal/proctree"
)

// setProcessGroup 独立进程组;跨进程组的后代由 killProcessGroup 补充清理。
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// 必须在 TERM 前记录后代:主进程退出后 PPID 会变化,再查就找不到
	// 自建进程组/会话的工具进程。Wait 仍由各 driver 的 waitExit 负责。
	tree := proctree.Capture(cmd.Process.Pid)
	tree.Signal(syscall.SIGTERM)
	tree.Signal(syscall.SIGKILL)
}
