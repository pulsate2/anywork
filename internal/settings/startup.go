package settings

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"lightremote/internal/executil"
)

const maxStartupLog = 64 * 1024

type StartupStatus struct {
	State      string `json:"state"`
	Directory  string `json:"directory"`
	Log        string `json:"log"`
	Error      string `json:"error,omitempty"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	StartedAt  string `json:"startedAt,omitempty"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

// Startup holds a snapshot of the command at boot. Saving settings never runs it.
type Startup struct {
	once    sync.Once
	mu      sync.Mutex
	command string
	status  StartupStatus
}

func NewStartup(command, directory string, readonly bool) *Startup {
	state := "pending"
	if strings.TrimSpace(command) == "" {
		state = "disabled"
	} else if readonly {
		state = "readonly"
	}
	return &Startup{command: command, status: StartupStatus{State: state, Directory: directory}}
}

func (s *Startup) Status() StartupStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// Start is asynchronous so slow commands do not delay the HTTP listener.
func (s *Startup) Start(ctx context.Context) {
	s.once.Do(func() {
		if s.Status().State == "pending" {
			go s.run(ctx)
		}
	})
}

func (s *Startup) run(ctx context.Context) {
	s.mu.Lock()
	s.status.State = "running"
	s.status.StartedAt = time.Now().UTC().Format(time.RFC3339)
	s.mu.Unlock()

	cmd := startupCommand(ctx, strings.ReplaceAll(s.command, "\r\n", "\n"))
	cmd.Dir = s.status.Directory
	cmd.Stdout, cmd.Stderr = s, s
	// A background child retaining the output pipe must not hold Wait forever.
	cmd.WaitDelay = 3 * time.Second
	err := executil.Prepare(cmd)
	if err == nil {
		err = cmd.Run()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.State = "succeeded"
	if err != nil {
		s.status.State = "failed"
		s.status.Error = fmt.Sprintf("启动命令执行失败：%v", err)
	}
	if cmd.ProcessState != nil {
		code := cmd.ProcessState.ExitCode()
		s.status.ExitCode = &code
	}
	s.status.FinishedAt = time.Now().UTC().Format(time.RFC3339)
}

func (s *Startup) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) >= maxStartupLog {
		s.status.Log = string(p[len(p)-maxStartupLog:])
	} else {
		s.status.Log += string(p)
		if len(s.status.Log) > maxStartupLog {
			s.status.Log = s.status.Log[len(s.status.Log)-maxStartupLog:]
		}
	}
	return len(p), nil
}
