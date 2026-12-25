//go:build !windows

package terminal

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"lightremote/internal/proctree"
)

// 在 shell 退出、子进程被重新托管前记录进程树。交互式 shell 的前后台
// 作业可以有各自的进程组,只向 -shellPID 发信号无法覆盖它们。
func prepareProcessTermination(p *os.Process) func(force bool) {
	tree := proctree.Capture(p.Pid)
	return func(force bool) {
		sig := syscall.SIGHUP
		if force {
			sig = syscall.SIGKILL
		}
		tree.Signal(sig)
	}
}

func defaultShell() string {
	if s := os.Getenv("SHELL"); s != "" {
		return s
	}
	if runtime.GOOS == "android" {
		// Termux 的 sh 在 $PREFIX/bin,不是 /bin/sh。
		if p, err := exec.LookPath("sh"); err == nil {
			return p
		}
		return "/system/bin/sh"
	}
	return "/bin/sh"
}
