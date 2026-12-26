// Package terminal 实现多窗口终端:PTY 会话、服务端滚动缓冲(重连回放)、
// 多客户端广播。滚动缓冲在服务端 = "内存持久化" —— 断线/换设备重连先回放历史。
package terminal

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"github.com/aymanbagabas/go-pty"
)

// maxBufferBytes 服务端滚动缓冲上限(1MB)。超过则丢弃最旧字节。
const maxBufferBytes = 1 << 20

// killGrace 温和终止到强杀之间的宽限期。
const killGrace = 3 * time.Second

// RingBuffer 线程安全的字节环形缓冲,用于终端输出回放。
type RingBuffer struct {
	mu   sync.Mutex
	data []byte
	max  int
}

func newRingBuffer(max int) *RingBuffer {
	return &RingBuffer{max: max}
}

func (r *RingBuffer) Write(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data = append(r.data, p...)
	if len(r.data) > r.max {
		excess := len(r.data) - r.max
		r.data = r.data[excess:]
	}
}

// Bytes 返回缓冲副本。
func (r *RingBuffer) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]byte, len(r.data))
	copy(out, r.data)
	return out
}

var (
	errDead  = errors.New("session is dead")
	errNoPty = errors.New("session has no pty")
)

// Session 表示一个运行中的终端会话。
type Session struct {
	id    string
	dir   string
	env   []string
	shell string

	ptmx pty.Pty
	cmd  *pty.Cmd

	mu       sync.Mutex
	buf      *RingBuffer
	clients  map[*Client]uint32
	dead     bool
	killing  bool
	exitCode int

	// 空闲检测(Web Push 命令完成通知):记录最近一次输出/输入,
	// idleFuel 置位表示"自上次重置后出现过输出"(避免对短暂停顿重复通知)。
	lastOutputAt time.Time
	lastInputAt  time.Time
	idleFuel     bool

	// 定时关闭:到 autoCloseAt 就 kill(零值 = 没设)。timer 只是触发器,真正的
	// 状态是 autoCloseAt —— Summary 拿它算剩余时间,改档位/取消就是换掉它。
	autoCloseAt    time.Time
	autoCloseTimer *time.Timer
	// killReason 记下这次结束是谁发起的(空 = 用户,autoclose = 定时器),
	// watchExit 广播 exit 时带上,前端好把"定时关闭"和手动结束分开学舌。
	killReason string

	exitCh   chan struct{}
	exitOnce sync.Once

	createdAt  time.Time
	cols, rows int

	// 资源限制:limiter 是平台句柄(cgroup 目录 / Job 对象),limits/limitMode
	// 是"实际生效"的部分 —— 请求了 CPU 但内核没有 cpu 控制器时这里就只剩内存。
	limiter   limiter
	limits    Limits
	limitMode string
}

// NewSession 创建(尚未启动)的会话。调用方随后需调用 start()。
func NewSession(id, dir, shell string, env []string, cols, rows int) *Session {
	return &Session{
		id:        id,
		dir:       dir,
		shell:     shell,
		env:       env,
		buf:       newRingBuffer(maxBufferBytes),
		clients:   map[*Client]uint32{},
		exitCh:    make(chan struct{}),
		createdAt: time.Now(),
		cols:      cols,
		rows:      rows,
	}
}

// setLimiter 在 start() 之前挂上资源限制句柄。
func (s *Session) setLimiter(h limiter) {
	if h == nil {
		return
	}
	s.limiter = h
	s.limits, s.limitMode = h.applied()
}

// releaseLimits 进程退出后归还限额(删 cgroup 子组 / 关 Job 句柄)。
func (s *Session) releaseLimits() {
	if s.limiter != nil {
		s.limiter.release()
	}
}

// start 打开 PTY 并启动 shell,随后进入读循环。
func (s *Session) start() error {
	ptmx, err := pty.New()
	if err != nil {
		return err
	}
	// 有限制时执行的是包装命令(见 limits.go):它先把自己塞进 cgroup 再 exec shell,
	// 这样 shell 的 rc 文件里拉起的东西也在限制内。
	name, args := s.shell, []string(nil)
	if s.limiter != nil {
		name, args = s.limiter.wrap(s.shell)
	}
	cmd := ptmx.Command(name, args...)
	cmd.Dir = s.dir
	cmd.Env = s.env
	if err := startPTYCommand(cmd); err != nil {
		ptmx.Close()
		return err
	}
	// Windows 只能启动后补挂(此时 shell 还没来得及执行任何命令);Linux 的
	// wrap 已经搞定,这里是空操作。
	if s.limiter != nil && cmd.Process != nil {
		if err := s.limiter.attach(cmd.Process.Pid); err != nil {
			cmd.Process.Kill()
			ptmx.Close()
			return fmt.Errorf("应用资源限制失败: %w", err)
		}
	}

	s.ptmx = ptmx
	s.cmd = cmd

	if s.cols > 0 && s.rows > 0 {
		_ = ptmx.Resize(s.cols, s.rows)
	}

	go s.readLoop(ptmx)
	go s.waitExit(ptmx)
	return nil
}

// readLoop 持续读取 PTY 输出:写入缓冲 + 广播给所有客户端。
// 只负责泵数据;会话收尾由 waitExit 驱动。读出错(EOF/PTY 已关)即退出。
func (s *Session) readLoop(ptmx pty.Pty) {
	buf := make([]byte, 32*1024)
	for {
		n, err := ptmx.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			s.publishOutput(chunk)
		}
		if err != nil {
			return
		}
	}
}

// waitExit 等 shell 进程退出,记录退出码后关闭 PTY 并通知 Manager.watchExit。
// 必须由 Wait 而不是"读到 EOF"来判定退出:Windows ConPTY 的输出管道写端握在
// conhost 手里,子进程死了 Read 也不会返回,只有 ClosePseudoConsole(即 ptmx.Close)
// 才会让它 EOF —— 否则 kill 之后前端永远收不到 exit。
func (s *Session) waitExit(ptmx pty.Pty) {
	waitErr := s.cmd.Wait()
	code := 0
	// 退出码优先从 ProcessState 取:Windows 下 go-pty 包的是 os.Process.Wait,
	// 进程以非 0 退出时它也返回 nil error,只看 err 会把退出码误报成 0。
	var ee *exec.ExitError
	switch {
	case s.cmd.ProcessState != nil:
		code = s.cmd.ProcessState.ExitCode()
	case errors.As(waitErr, &ee):
		code = ee.ExitCode()
	case waitErr != nil:
		code = -1
	}
	s.mu.Lock()
	s.dead = true
	s.exitCode = code
	s.ptmx = nil
	// 人已经走了,定时的那声钟再敲也没有意义;不停掉的话长档位会留一个
	// 几小时后才触发(然后 no-op)的 timer,白白引用着这个会话。
	if s.autoCloseTimer != nil {
		s.autoCloseTimer.Stop()
		s.autoCloseTimer = nil
	}
	s.mu.Unlock()
	// go-pty 的 Close 不可重入(Windows 会二次 ClosePseudoConsole),只在这里调用一次。
	// 此时 readLoop 仍在读,ClosePseudoConsole 需要输出被排空才能返回,不能提前停读。
	ptmx.Close()
	s.exitOnce.Do(func() { close(s.exitCh) })
}

// input 向 PTY 写入用户输入。
func (s *Session) input(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead || s.ptmx == nil {
		return errDead
	}
	_, err := s.ptmx.Write(b)
	if err == nil {
		s.lastInputAt = time.Now()
	}
	return err
}

// resize 调整 PTY 尺寸。
func (s *Session) resize(cols, rows int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ptmx == nil {
		return errNoPty
	}
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	s.cols, s.rows = cols, rows
	return s.ptmx.Resize(cols, rows)
}

// setAutoClose 设置/取消定时关闭:d<=0 取消,否则 now+d 到点自动结束。
// 返回 false 表示会话已死、什么都没改。重复调用是换档位:旧 timer 停掉换新的,
// 计时从"现在"重新起算 —— 用户改的是"再过多久关",不是"原定的那个时刻"。
func (s *Session) setAutoClose(d time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		return false
	}
	if s.autoCloseTimer != nil {
		s.autoCloseTimer.Stop()
		s.autoCloseTimer = nil
	}
	if d <= 0 {
		s.autoCloseAt = time.Time{}
		return true
	}
	s.autoCloseAt = time.Now().Add(d)
	// 到点走 kill 自己判活:期间会话已退出/正在退出都是 no-op,不会重复收尾。
	s.autoCloseTimer = time.AfterFunc(d, func() { s.kill("autoclose") })
	return true
}

// kill 请求终止会话进程;宽限期内没退出就强杀。
// 收尾(标记 dead、关 PTY、关 exitCh)一律走 waitExit,这里不碰状态。
// reason 见 killReason 字段注释。
func (s *Session) kill(reason string) {
	s.mu.Lock()
	if s.dead || s.killing || s.cmd == nil || s.cmd.Process == nil {
		s.mu.Unlock()
		return
	}
	s.killing = true
	s.killReason = reason
	terminate := prepareProcessTermination(s.cmd.Process)
	s.mu.Unlock()
	terminate(false)
	// shell 先退出时也必须清理已记录的子进程,不能因为 exitCh 关闭就取消
	// SIGKILL。否则忽略 HUP 或自行 setsid 的程序会在 Termux 中残留。
	go func() {
		timer := time.NewTimer(killGrace)
		defer timer.Stop()
		select {
		case <-s.exitCh:
		case <-timer.C:
		}
		terminate(true)
	}()
}

// attachClient 将回放入队后再注册客户端,与实时输出共用锁,避免回放重复或乱序。
func (s *Session) attachClient(c *Client, requestID uint32) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	buf := s.buf.Bytes()
	for replay := buf; len(replay) > 0; {
		n := min(len(replay), 32*1024)
		c.push(outFrame{data: replay[:n], requestID: requestID})
		replay = replay[n:]
	}
	s.clients[c] = requestID
	return buf
}

// detachClient 移除客户端。
func (s *Session) detachClient(c *Client) {
	s.mu.Lock()
	delete(s.clients, c)
	s.mu.Unlock()
}

// publishOutput 原子地保存并广播输出,每个订阅带上其附加请求号。
func (s *Session) publishOutput(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Write(data)
	s.lastOutputAt = time.Now()
	s.idleFuel = true
	for c, requestID := range s.clients {
		c.push(outFrame{data: data, requestID: requestID})
	}
}

// ExitCode 安全读取进程退出码(带锁)。
func (s *Session) ExitCode() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitCode
}

// ExitCh 在进程退出时关闭。
func (s *Session) ExitCh() <-chan struct{} { return s.exitCh }

// KillReason 返回这次结束的发起方(空 = 用户手动,autoclose = 定时关闭)。
func (s *Session) KillReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.killReason
}

// ID 返回会话标识。
func (s *Session) ID() string { return s.id }

// Dir 返回会话工作目录。
func (s *Session) Dir() string { return s.dir }

// Summary 供列表/创建响应的会话摘要。
func (s *Session) Summary() Summary {
	s.mu.Lock()
	sum := Summary{
		ID:         s.id,
		Dir:        s.dir,
		Cols:       s.cols,
		Rows:       s.rows,
		CreatedAt:  s.createdAt.UTC().Format(time.RFC3339),
		Dead:       s.dead,
		ExitCode:   s.exitCode,
		MemoryMB:   s.limits.MemoryMB,
		CPUPercent: s.limits.CPUPercent,
		LimitMode:  s.limitMode,
	}
	if !s.autoCloseAt.IsZero() {
		sum.AutoCloseAt = s.autoCloseAt.UTC().Format(time.RFC3339)
	}
	pid := 0
	if !s.dead && s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	s.mu.Unlock()
	// 进程查询不占会话锁,避免磁盘/系统调用拖住终端输入输出。
	if pid > 0 {
		sum.Program = foregroundProgram(pid)
	}
	return sum
}
