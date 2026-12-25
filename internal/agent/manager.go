package agent

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lightremote/internal/util"
)

// Subscriber 一个 WS 推送订阅者(见 handler.go 的 client)。
type Subscriber interface {
	SendEvent(ev *Event)
}

// liveSession 一个存活会话:driver + 订阅者 + 事件泵。
// 进程退出后 liveSession 从 Manager 移除,DB 记录标 dead,但消息历史都在,
// 可凭 external_id 续聊。
type liveSession struct {
	id     string
	driver Driver

	// model 最近落库的模型(去重用:claude 每个事件都会查一遍)。
	model string

	// wmu 落库写锁:pump(driver 事件)与 Send/Approve(HTTP 请求)会在不同
	// goroutine 里并发 AppendMessage,而 seq 分配是 MAX(seq)+1 —— 不锁的话
	// 插话时两边拿到同一个 seq,前端按 seq 去重会互相吞消息。
	wmu sync.Mutex

	mu          sync.Mutex
	subscribers map[Subscriber]struct{}
	// partialText / partialThink 当前生成块的直播缓冲(流式增量不落库,攒在
	// 这里才能补给后来的订阅者,见 Subscribe 的直播快照);thinkStart 是当前
	// 思考段的起点,首个 reasoning_delta 到达时记下,收尾时换算成耗时落库。
	// 三者都由 ls.mu 保护,且只在 broadcastDelta/clearStream/Subscribe 里动。
	partialText  string
	partialThink string
	thinkStart   time.Time
	// state 当前回合状态(running/idle):pump 收到状态事件时更新,
	// Enqueue 的"空闲直发"与 releaseQueued 的"回合结束放行"都靠它判断,
	// 抢占式置 running 关闭两边的竞争窗口(见 releaseQueued)。
	state string
	// turnStartedAt 当前回合的起点,由首条 running 状态记下,idle 时清空。
	// 与 state 一起由 mu 保护,订阅时直接发给客户端,不依赖历史消息分页。
	turnStartedAt time.Time
	// stale 设置已改但进程还没换(claude 的模型/强度/权限都是 spawn 级参数,
	// 运行中改不了):下一条消息进来时弃旧进程按新设置重启(见 restart)。
	stale bool
	// superseded 已被 restart 替换:pump 收尾不再标死、不再广播 exit ——
	// 订阅者已转挂到新会话,标死会把刚复活的会话在列表/前端打回离线。
	superseded bool
}

// Manager 管理存活 agent 会话与 WS 订阅(仿 terminal.Manager 的职责划分,
// 但没有 attach 语义:订阅随时可加可删,历史走 REST)。
type Manager struct {
	mu       sync.Mutex
	sessions map[string]*liveSession
	// watchers 列表观察者:不订具体会话,收所有会话的状态变化
	// (会话列表实时刷新,见 handler.go 的 watch 帧)。
	watchers map[Subscriber]struct{}

	// queueMu 入队串行化:Enqueue 的 id 分配是 MAX(id)+1,不锁的话并发
	// 入队会撞主键(对齐 liveSession.wmu 之于 AppendMessage 的角色,但
	// 排队对死会话也要工作,锁只能放 Manager 上)。
	queueMu sync.Mutex

	store *Store
	// Root 工作目录边界(会话 cwd 必须在内)。
	Root string
	// ReadOnly 只读模式禁止建会话/发消息/审批。
	ReadOnly bool
	// NotifyPermission / NotifyTurnDone / NotifyTask 推送钩子(main 注入;nil = 不推送)。
	NotifyPermission func(sessionTitle, tool string)
	NotifyTurnDone   func(sessionTitle string)
	// NotifyTask 后台任务通知(Bash run_in_background 完成 / Monitor 事件):
	// 远程用户最容易错过的一类 —— 回合早已结束,不推就永远看不见。
	NotifyTask func(sessionTitle, summary string)
}

func NewManager(store *Store, root string, readonly bool) *Manager {
	// 服务重启后内存态全没了:历史会话全部标死,列表里仍可续聊。
	store.MarkDead()
	return &Manager{
		sessions: map[string]*liveSession{},
		watchers: map[Subscriber]struct{}{},
		store:    store,
		Root:     root,
		ReadOnly: readonly,
	}
}

// CreateOptions 建会话参数。
type CreateOptions struct {
	App       string
	Workspace string // cwd(绝对路径或相对 root)
	ResumeID  string // 续聊:anywork 的会话 id(取其 external_id + 工作目录)
	Title     string
	Model     string
	Effort    string
	// ResumeExternal 续聊:直接给 external id(claude session id / codex
	// thread id)—— 恢复终端里跑过的原生会话用,会话列表来自 Resumable。
	ResumeExternal string
	PermissionMode string
}

// Create 校验参数、spawn driver、落库、启动事件泵。返回会话记录。
func (m *Manager) Create(opt CreateOptions) (*Session, error) {
	if m.ReadOnly {
		return nil, fmt.Errorf("只读模式")
	}
	if opt.PermissionMode == "" {
		opt.PermissionMode = PermAsk
	}
	if !validPermMode(opt.PermissionMode) {
		return nil, fmt.Errorf("未知权限模式: %s", opt.PermissionMode)
	}
	if _, err := resolveAgentBin(opt.App); err != nil {
		return nil, err
	}
	cwd, err := m.resolve(opt.Workspace)
	if err != nil {
		return nil, err
	}

	// 续聊:取原会话的 external_id 作为 claude --resume 参数,
	// 并沿用原会话的工作目录(用户在原目录里干的活,续聊不该换地方)。
	// ResumeExternal 直接就是 external id(恢复终端里的原生会话,列表见
	// Resumable),目录用本次指定的 —— 不换原会话的目录。
	resumeExternal := opt.ResumeExternal
	if opt.ResumeID != "" {
		orig, err := m.store.GetSession(opt.ResumeID)
		if err != nil {
			return nil, err
		}
		if orig == nil {
			return nil, fmt.Errorf("要续聊的会话不存在: %s", opt.ResumeID)
		}
		if orig.App != opt.App {
			return nil, fmt.Errorf("续聊的 agent 不一致(%s ≠ %s)", orig.App, opt.App)
		}
		resumeExternal = orig.ExternalID
		if resumeExternal == "" {
			return nil, fmt.Errorf("该会话没有可恢复的凭据(进程未成功启动过)")
		}
		cwd, err = m.resolve(orig.Workspace)
		if err != nil {
			return nil, err
		}
	}

	// 会话 id 先于 Start 生成:driver 要拿它拼附件目录(tool_result 的
	// image 块落 <FilesDir>/<会话id>/)。
	sessID := util.ID()
	driver, err := newDriver(opt.App)
	if err != nil {
		return nil, err
	}
	if err := driver.Start(StartOpts{
		App:            opt.App,
		Cwd:            cwd,
		ResumeID:       resumeExternal,
		PermissionMode: opt.PermissionMode,
		Model:          opt.Model,
		Effort:         opt.Effort,
		FilesDir:       m.sessionFilesDir(sessID),
	}); err != nil {
		return nil, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	sess := &Session{
		ID:             sessID,
		App:            opt.App,
		Workspace:      filepath.ToSlash(cwd),
		Title:          opt.Title,
		PermissionMode: opt.PermissionMode,
		Model:          driver.CurrentModel(), // codex 握手即知;claude 稍后由 pump 回填
		Effort:         opt.Effort,
		Status:         StatusIdle,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := m.store.CreateSession(sess); err != nil {
		driver.Close()
		return nil, err
	}

	ls := &liveSession{
		id:          sess.ID,
		driver:      driver,
		subscribers: map[Subscriber]struct{}{},
		state:       StatusIdle,
	}
	m.mu.Lock()
	m.sessions[sess.ID] = ls
	m.mu.Unlock()
	// 列表观察者立刻能看到新会话(别的设备/标签页)。
	m.notifyWatchers(sess.ID, StatusIdle)

	go m.pump(ls)
	return sess, nil
}

// append 会话内串行落库(见 liveSession.wmu)。返回带 seq 的完整事件。
func (m *Manager) append(ls *liveSession, ev *Event) (*Event, error) {
	ls.wmu.Lock()
	defer ls.wmu.Unlock()
	return m.store.AppendMessage(ls.id, ev)
}

// pump 事件泵:driver 事件 → 落库 → 广播。会话所有消息的落库都在这一个
// goroutine 里串行进行,Store 的 MAX(seq)+1 分配因此不需要额外锁。
// 流式增量(assistant_delta/reasoning_delta)是瞬态事件:完整消息随后到达
// 并持久化,增量只走广播,历史回放与落库体积都不受影响。
func (m *Manager) pump(ls *liveSession) {
	for ev := range ls.driver.Events() {
		if ev.Kind == KindAssistantDelta || ev.Kind == KindReasoningDelta {
			ev.SessionID = ls.id
			m.broadcastDelta(ls, &ev, ev.Kind == KindReasoningDelta)
			continue
		}
		// 思考段收尾:带上实测耗时再落库(必须赶在 append 之前 —— append 当场
		// 序列化 payload,之后再改就晚了)。
		if ev.Kind == KindReasoning {
			if text, ok := ev.Payload.(string); ok {
				// 起点在首个 reasoning_delta 到达时记下(见 broadcastDelta):
				// 没有增量可记(老协议/没开 partial messages)就照旧落裸字符串。
				if ms, started := ls.takeThink(); started {
					ev.Payload = &ReasoningPayload{Text: text, DurationMs: ms}
				}
			}
		}
		// 生成块边界:直播缓冲清空。用户打断一段思考时未必有收尾的 reasoning
		// 事件,不清的话旧起点/半截正文会带到下一个生成块(读出一个虚高的耗时)。
		if isStreamBoundary(&ev) {
			m.clearStream(ls)
		}
		// system/init 到达后就有 session_id 了:立即落 external_id,
		// 进程哪怕只活了一秒,续聊凭据也不能丢。
		if ls.driver.ExternalID() != "" {
			m.store.SetExternalID(ls.id, ls.driver.ExternalID())
		}
		// 模型同理:claude 在 init 消息里才告知实际模型,握手时还不知道。
		if cur := ls.driver.CurrentModel(); cur != "" && cur != ls.model {
			ls.model = cur
			m.store.SetModel(ls.id, cur)
		}
		if ev.Kind == KindStatus {
			if sp, ok := ev.Payload.(*StatusPayload); ok {
				ls.mu.Lock()
				ls.state = sp.State
				p := &StatusPayload{State: sp.State}
				if sp.State == StatusRunning {
					if ls.turnStartedAt.IsZero() {
						ls.turnStartedAt = time.Now()
					}
					p.TurnStartedAt = ls.turnStartedAt.UnixMilli()
				} else {
					ls.turnStartedAt = time.Time{}
				}
				ev.Payload = p
				ls.mu.Unlock()
			}
		}
		stored, err := m.append(ls, &ev)
		if err != nil {
			continue
		}
		m.applyTitle(ls.id, &ev)
		m.broadcast(ls, stored)

		switch ev.Kind {
		case KindPermissionReq, KindAskUser:
			if m.NotifyPermission != nil {
				tool := "提问"
				if pr, ok := ev.Payload.(*PermissionReqPayload); ok {
					tool = pr.Tool
				}
				go m.NotifyPermission(m.titleOf(ls.id), tool)
			}
		case KindSystemInfo:
			// 后台任务通知推给远端:回合可能早已结束,turn-done 推送不会
			// 再发生,不推的话 Monitor 告警就只有打开页面才看得见。
			if si, ok := ev.Payload.(*SystemInfoPayload); ok && si.Type == "task_notification" && m.NotifyTask != nil {
				go m.NotifyTask(m.titleOf(ls.id), si.Text)
			}
		case KindStatus:
			if sp, ok := ev.Payload.(*StatusPayload); ok {
				// 列表观察者同步状态(running ⇄ idle)。
				m.notifyWatchers(ls.id, sp.State)
				if sp.State == StatusIdle {
					if m.NotifyTurnDone != nil {
						go m.NotifyTurnDone(m.titleOf(ls.id))
					}
					// 回合结束:放行一条排队消息。页面前端不再负责放行,
					// 队列在服务端,关了页面也照发。
					// 异步:放行要写子进程 stdin(持 driver 锁),进程半死时
					// 写会阻塞 —— 同步做会把 pump 卡死,这个会话连同它的
					// 审批答复/打断按钮一起失去响应(见 releaseQueued)。
					go m.releaseQueued(ls)
				}
			}
		}
	}

	// 事件流关闭 = 进程退出。被 restart 替换的会话:订阅者已转挂新会话,
	// 这里标死/广播 exit 只会把刚复活的会话打回离线,直接静默退场。
	ls.mu.Lock()
	superseded := ls.superseded
	ls.mu.Unlock()
	if superseded {
		return
	}

	// 事件流关闭 = 进程退出。异常退出(resume 失败、CLI 崩溃)在时间线上
	// 只表现为「又离线了」,原因不给出来远端根本没法排查:把 stderr 尾部
	// 补成一张 error 卡再标死。正常退出/被杀/已报过错时 ExitDetail 为空。
	if detail := ls.driver.ExitDetail(); detail != "" {
		if stored, err := m.append(ls, &Event{Kind: KindError, Payload: &ErrorPayload{Message: detail}}); err == nil {
			m.broadcast(ls, stored)
		}
	}

	// 事件流关闭 = 进程退出:标死、广播 exit、移除。
	m.store.SetStatus(ls.id, StatusDead)
	m.notifyWatchers(ls.id, StatusDead)
	m.mu.Lock()
	delete(m.sessions, ls.id)
	subs := make([]Subscriber, 0, len(ls.subscribers))
	for s := range ls.subscribers {
		subs = append(subs, s)
	}
	m.mu.Unlock()
	exitMsg := &Event{Kind: "exit", SessionID: ls.id}
	for _, s := range subs {
		s.SendEvent(exitMsg)
	}
}

// Send 发用户消息:REST 路径先落库广播(界面即时),再写进 driver。
// 会话不在运行(退出/重启过)时自动复活:按 DB 里存的设置重新 spawn(续聊)
// 再发送 —— 前端不区分死活,像 hapi 一样发一句话就接上。
// 返回落库事件(带 seq),REST 响应直接回它,前端本地追加后靠 seq 与 WS 推送去重。
func (m *Manager) Send(sessionID, text string) (*Event, error) {
	if m.ReadOnly {
		return nil, fmt.Errorf("只读模式")
	}
	ls := m.get(sessionID)
	if ls == nil {
		var err error
		ls, err = m.revive(sessionID)
		if err != nil {
			return nil, err
		}
	} else {
		// 设置改过还没生效(claude):先按 DB 里的新设置重启进程再发。
		ls.mu.Lock()
		stale := ls.stale
		ls.mu.Unlock()
		if stale {
			var err error
			ls, err = m.restart(ls)
			if err != nil {
				return nil, err
			}
		}
	}
	// 先落库再写 stdin:写 stdin 失败时消息已经在历史里,错误也会以
	// error 事件出现在时间线上,信息不丢。
	ev := &Event{Kind: KindUser, Payload: text}
	stored, err := m.append(ls, ev)
	if err != nil {
		return nil, err
	}
	// 用户消息不走 pump(pump 只消费 driver 事件),标题要在这里补。
	m.applyTitle(sessionID, ev)
	m.broadcast(ls, stored)
	if err := ls.driver.Send(text); err != nil {
		return stored, err
	}
	return stored, nil
}

// ---- 排队消息(agent_queue) ----
// 队列在服务端持久化:回合进行中发的消息入队,回合结束(idle)由 pump
// 调 releaseQueued 逐条放行。此前队列只活在浏览器内存里,页面退出
// (关标签/换设备/断网)排队消息就没了。

// Enqueue 回合进行中发消息:入服务端队列,回合结束由 pump 放行。
// 会话恰好空闲(前端 running 状态滞后于真实回合)就不排队直接发 ——
// 队列只该在 running 时积压,空闲时入队没人触发放行,消息会卡住。
// 返回:queued=true 已入队(item 为入队记录);queued=false 恰好空闲
// 直接发出了(ev 为落库的用户消息事件,形状同 Send)。
func (m *Manager) Enqueue(sessionID, text string) (queued bool, item *QueueItem, ev *Event, err error) {
	if m.ReadOnly {
		return false, nil, nil, fmt.Errorf("只读模式")
	}
	if sess, e := m.store.GetSession(sessionID); e != nil || sess == nil {
		return false, nil, nil, fmt.Errorf("会话不存在: %s", sessionID)
	}
	if ls := m.get(sessionID); ls != nil {
		ls.mu.Lock()
		idle := ls.state == StatusIdle
		if idle {
			ls.state = StatusRunning // 抢占 idle:放行路径据此让路
		}
		ls.mu.Unlock()
		if idle {
			ev, err := m.Send(sessionID, text)
			return false, nil, ev, err
		}
	}
	m.queueMu.Lock()
	item, err = m.store.Enqueue(sessionID, text)
	m.queueMu.Unlock()
	if err != nil {
		return false, nil, nil, err
	}
	// 多端同步:入队推给会话订阅者(死会话没有订阅者,打开时 GET 补)。
	if ls := m.get(sessionID); ls != nil {
		m.broadcast(ls, &Event{Kind: KindQueuedAdd, SessionID: sessionID,
			Payload: &QueuedPayload{ID: item.ID, Text: item.Text, CreatedAt: item.CreatedAt}})
	}
	return true, item, nil, nil
}

// releaseQueued 回合结束放行排队消息(pump 在 idle 时异步调用):队列里攒了
// 几条就一次全发出去,不再一轮只放队首一条。与 Enqueue 的空闲直发路径竞争
// 同一个 idle 槽位:两边都先抢占式置 running 再发,后到者看到 running 即退出。
// 从 pump 里异步调(写 stdin 可能阻塞,不能挡住事件泵),所以抢到槽位后要再看
// 一眼会话还在不在:进程刚死的话这一条留在队列里,别去复活一个刚没的会话。
func (m *Manager) releaseQueued(ls *liveSession) {
	if m.ReadOnly {
		return
	}
	ls.mu.Lock()
	if ls.state != StatusIdle {
		ls.mu.Unlock()
		return
	}
	ls.state = StatusRunning // 抢占 idle
	ls.mu.Unlock()

	if m.get(ls.id) == nil {
		// 会话已退出(pump 正在收尾/已被删):什么都不发,归还槽位,
		// 消息还在队列里,下次复活(用户再发一条)时照常放行。
		ls.mu.Lock()
		if ls.state == StatusRunning {
			ls.state = StatusIdle
		}
		ls.mu.Unlock()
		return
	}
	// 一次把队列放完:回合结束时攒下的消息该全部交出去,不能一条一个回合一
	// 条一条地等(用户:多条排队消息不该等几次会话才发完)。逐条 Send 而不是
	// 拼成一条 —— 每条排队消息在时间线上仍是独立的 user 回合,拼起来会改掉
	// 用户写下的内容边界。第二条起是"回合进行中即插话",由 driver 自己排队
	// (claude 的 stream-json 输入就是这样);driver 拒绝(进程垂死)就停下,
	// 剩下的消息留在队列里,下次放行照常。
	// state 已在上面抢占成 running:这一轮里其余 idle 事件不会再进放行路径。
	sent := false
	for {
		item, err := m.store.PopQueued(ls.id)
		if err != nil || item == nil {
			// 队列空(或取出失败):一条都没发出去才归还槽位。发过就把
			// running 留着 —— 过程真的在跑,收尾交给下一轮状态事件。
			if !sent {
				ls.mu.Lock()
				if ls.state == StatusRunning {
					ls.state = StatusIdle
				}
				ls.mu.Unlock()
			}
			return
		}
		// 先广播出队再发送:user 事件随后由 Send 广播,前端两项各自处理。
		m.broadcast(ls, &Event{Kind: KindQueuedRemove, SessionID: ls.id,
			Payload: &QueuedPayload{ID: item.ID}})
		if _, err := m.Send(ls.id, item.Text); err != nil {
			// 消息已由 Send 落库、错误已在时间线上;剩下的留在队列里(进程垂死
			// 时接着发也只是接着报错),state 交给下一个状态事件纠正。
			return
		}
		sent = true
	}
}

// CancelQueued 撤回一条排队消息;id 已不在队列(已放行/已撤回)报错。
func (m *Manager) CancelQueued(sessionID string, id int64) error {
	if m.ReadOnly {
		return fmt.Errorf("只读模式")
	}
	ok, err := m.store.CancelQueued(sessionID, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("该消息已放行或已撤回")
	}
	if ls := m.get(sessionID); ls != nil {
		m.broadcast(ls, &Event{Kind: KindQueuedRemove, SessionID: sessionID,
			Payload: &QueuedPayload{ID: id}})
	}
	return nil
}

// revive 拿到(必要时新起)会话:external_id 为空(CLI 侧还没建过)时按新会话
// 起,有凭据的续聊;运行中保存的模型/强度/权限(claude 约定"续聊时生效")正是
// 在 spawn 里落地。快路径只用 Manager 锁做个查表,真正的进程启动在锁外做。
func (m *Manager) revive(id string) (*liveSession, error) {
	if ls := m.get(id); ls != nil {
		return ls, nil
	}
	ls, err := m.spawn(id)
	if err != nil {
		return nil, err
	}
	return m.register(ls)
}

// spawn 起一个新进程并装好 liveSession(不注册、不起 pump)。**慢**:除进程
// 启动外,codex 的握手(initialize + thread/start)各带 30s 超时,对端不答话
// 能拖满。所以调用方一律不得持有 Manager 锁 —— 早先这里是 reviveLocked,
// 持锁 spawn,一次 codex 握手失败就把整个服务冻最长 60s(会话列表都刷不出来)。
func (m *Manager) spawn(id string) (*liveSession, error) {
	sess, err := m.store.GetSession(id)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, fmt.Errorf("会话不存在: %s", id)
	}
	// external_id 为空 = CLI 侧还没有会话,没有可续的东西,直接新起一个。
	// claude 的 session_id 要等第一条消息(init)才吐出来,新建会话在发出
	// 首条消息前 external_id 一直是空 —— 此时改模型/权限会标 stale,下一条
	// 消息走 restart → 这里。早先这里无条件报"没有可恢复的凭据",正好把
	// 新建会话改设置的路径整个堵死(用户:进入后改放行,报该会话没有可恢复
	// 的凭据)。真出错(CLI 起不来)会在时间线上落 error 卡,不怕被吞。
	cwd, err := m.resolve(sess.Workspace)
	if err != nil {
		return nil, err
	}
	driver, err := newDriver(sess.App)
	if err != nil {
		return nil, err
	}
	if err := driver.Start(StartOpts{
		App:            sess.App,
		Cwd:            cwd,
		ResumeID:       sess.ExternalID,
		PermissionMode: sess.PermissionMode,
		Model:          sess.Model,
		Effort:         sess.Effort,
		FilesDir:       m.sessionFilesDir(id),
	}); err != nil {
		return nil, err
	}
	return &liveSession{
		id:          id,
		driver:      driver,
		subscribers: map[Subscriber]struct{}{},
		model:       driver.CurrentModel(),
		state:       StatusIdle,
	}, nil
}

// register 把 spawn 出来的会话装上并起泵。双检:并发的两条消息各 spawn 了一个
// 进程时只有一个生效,后到者把自己的进程关掉复用先到的 —— 抢锁窗口只有一次
// 查表,不在锁里等进程。
func (m *Manager) register(ls *liveSession) (*liveSession, error) {
	m.mu.Lock()
	if cur, ok := m.sessions[ls.id]; ok {
		m.mu.Unlock()
		ls.driver.Close()
		return cur, nil
	}
	m.sessions[ls.id] = ls
	m.mu.Unlock()
	m.store.SetStatus(ls.id, StatusIdle)
	m.reconcilePending(ls)
	go m.pump(ls)
	return ls, nil
}

// reconcilePending 新进程接管会话(冷启复活 / 重启换新)后,把旧进程里挂着、
// 却没来得及答复的审批/提问收尾。旧进程一死,这些请求的 reqID 在新 driver 里
// 根本不存在,Resolve/Answer 全失败;事件流里它们又只有 request 没有 result,
// 前端回放便永远停在"等待审批/等待回答",底部状态也一直亮着(用户实测:重启前
// 没审批的最后一张卡,重启后永远无法审批)。这里扫一遍最近的事件,给每条没有
// 收尾的 request 补一条取消型 result(审批 Allow=false+Cancelled、提问 Cancelled),
// 卡与状态当场收掉。只在新进程注册成功、pump 起来前跑一次(此时无并发 append)。
func (m *Manager) reconcilePending(ls *liveSession) {
	// 待审批/待回答都是会话转静默前的最后几件事,取尾部足够覆盖 request 与
	// (若已答复)它的 result。
	evs, err := m.store.MessagesTail(ls.id, 200)
	if err != nil {
		return
	}
	openApprove := map[string]bool{} // reqID → 只见 request、还没见到 result
	openAsk := map[string]bool{}
	for i := range evs {
		raw, ok := evs[i].Payload.(json.RawMessage)
		if !ok {
			continue
		}
		var p struct {
			ReqID string `json:"reqId"`
		}
		if err := json.Unmarshal(raw, &p); err != nil || p.ReqID == "" {
			continue
		}
		switch evs[i].Kind {
		case KindPermissionReq:
			openApprove[p.ReqID] = true
		case KindPermissionResult:
			delete(openApprove, p.ReqID)
		case KindAskUser:
			openAsk[p.ReqID] = true
		case KindAskUserResult:
			delete(openAsk, p.ReqID)
		}
	}
	for reqID := range openApprove {
		if stored, err := m.append(ls, &Event{
			Kind:    KindPermissionResult,
			Payload: &PermissionResultPayload{ReqID: reqID, Allow: false, Cancelled: true},
		}); err == nil {
			m.broadcast(ls, stored)
		}
	}
	for reqID := range openAsk {
		if stored, err := m.append(ls, &Event{
			Kind:    KindAskUserResult,
			Payload: &AskUserResultPayload{ReqID: reqID, Cancelled: true},
		}); err == nil {
			m.broadcast(ls, stored)
		}
	}
}

// restart 弃旧换新(stale 会话,见 liveSession.stale):杀掉旧进程,按 DB 里
// 的新设置重新 spawn。订阅者直接转挂到新会话 —— 前端自始至终不知道换过
// 进程,连订阅都不用重发。
// 只有"摘掉旧会话"这一段持 Manager 锁;新进程的启动(可能含 codex 的协议握手)
// 在锁外做,并发的重启靠 register 的双检收敛成一次。
func (m *Manager) restart(ls *liveSession) (*liveSession, error) {
	m.mu.Lock()
	cur := m.sessions[ls.id]
	if cur != ls {
		m.mu.Unlock()
		if cur != nil { // 别的请求已经重启过了,直接复用
			return cur, nil
		}
		return m.revive(ls.id)
	}
	ls.mu.Lock()
	ls.superseded = true
	subs := make([]Subscriber, 0, len(ls.subscribers))
	for s := range ls.subscribers {
		subs = append(subs, s)
	}
	ls.subscribers = map[Subscriber]struct{}{}
	ls.mu.Unlock()
	delete(m.sessions, ls.id)
	ls.driver.Close() // 异步:旧 pump 会自己收尾(superseded 分支)
	m.mu.Unlock()

	fresh, err := m.spawn(ls.id)
	if err != nil {
		return nil, err
	}
	if fresh, err = m.register(fresh); err != nil {
		return nil, err
	}
	fresh.mu.Lock()
	for _, s := range subs {
		fresh.subscribers[s] = struct{}{}
	}
	fresh.mu.Unlock()
	return fresh, nil
}

// applyTitle 首条用户消息即标题(只补一次)。
func (m *Manager) applyTitle(sessionID string, ev *Event) {
	if ev.Kind != KindUser {
		return
	}
	if sp, ok := ev.Payload.(string); ok {
		m.store.SetTitle(sessionID, titleFromText(sp))
	}
}

// titleFromText 从用户消息提炼标题:取第一行(多行消息第一行通常就是意图),
// 超过 30 字按 rune 截断加省略号 —— 按字符不按字节,不会切出半个汉字。
func titleFromText(text string) string {
	line := strings.TrimSpace(text)
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if r := []rune(line); len(r) > 30 {
		return string(r[:30]) + "…"
	}
	return line
}

// Interrupt 打断当前回合。
func (m *Manager) Interrupt(sessionID string) error {
	ls := m.get(sessionID)
	if ls == nil {
		return fmt.Errorf("会话不在运行: %s", sessionID)
	}
	return ls.driver.Interrupt()
}

// Settings 运行中调整设置。总是先落库(codex 下一回合生效;claude 续聊时生效),
// driver 不支持立即生效时返回提示文本,由前端 toast 出来 —— 不算失败。
func (m *Manager) Settings(sessionID string, u SettingsUpdate) (*Session, error, string) {
	if m.ReadOnly {
		return nil, fmt.Errorf("只读模式"), ""
	}
	if u.Model == "" && u.Effort == "" && u.PermissionMode == "" {
		return nil, fmt.Errorf("没有要改的设置"), ""
	}
	ls := m.get(sessionID)
	if ls == nil {
		return nil, fmt.Errorf("会话不在运行: %s", sessionID), ""
	}
	m.store.SetSettings(sessionID, u.Model, u.Effort, u.PermissionMode)
	note := ""
	if err := ls.driver.ApplySettings(u); err != nil {
		note = err.Error()
		// driver 说"运行中改不了"(claude:模型/强度/权限都是 spawn 级参数):
		// 标记 stale,下一条消息进来时弃旧进程按新设置重启 —— 用户在
		// codex 上养成的"下一回合生效"预期,claude 也要兑现。
		ls.mu.Lock()
		ls.stale = true
		ls.mu.Unlock()
	}
	// 切到全部放行:当前回合立即兑现,不等重启 —— 挂着的询问直接代答
	// (Approve 落 permission_result,屏上的审批卡正常收掉);后续询问由
	// driver 内存开关代答(claude,见 claudeDriver.ApplySettings)。重启
	// 后由 Start 按 accept 重新置位 autoAllow(走 stdio 由服务端代答,
	// 不再用 bypassPermissions/IS_SANDBOX,免得落进沙箱少一批工具)。
	if u.PermissionMode == PermAccept {
		for _, p := range ls.driver.PendingRequests() {
			_ = m.Approve(sessionID, p.ReqID, true, false) // 已答复/已失效:跳过
		}
	}
	// 只在 driver 真正接受了新模型时同步 ls.model;claude 没接受(note 非空)时
	// 保持原值 —— 不然 pump 会拿"仍在跑的旧模型"把用户刚存的选择覆盖回去。
	if u.Model != "" && note == "" {
		ls.model = u.Model
	}
	sess, err := m.store.GetSession(sessionID)
	return sess, err, note
}

// Approve 答复权限请求,并落一条 permission_result。
// session=true 表示"本会话允许":driver 记规则/答 acceptForSession,同类
// 请求后续自动放行不再询问。
func (m *Manager) Approve(sessionID, reqID string, allow, session bool) error {
	if m.ReadOnly {
		return fmt.Errorf("只读模式")
	}
	ls := m.get(sessionID)
	if ls == nil {
		return fmt.Errorf("会话不在运行: %s", sessionID)
	}
	if err := ls.driver.Resolve(reqID, allow, session); err != nil {
		return err
	}
	stored, err := m.append(ls, &Event{
		Kind:    KindPermissionResult,
		Payload: &PermissionResultPayload{ReqID: reqID, Allow: allow, Session: session},
	})
	if err == nil {
		m.broadcast(ls, stored)
	}
	return nil
}

// Answer 回答 agent 的提问,并落一条 ask_user_result(历史回放时选项卡
// 显示已选)。answers=nil 表示取消。
func (m *Manager) Answer(sessionID, reqID string, answers map[string][]string) error {
	if m.ReadOnly {
		return fmt.Errorf("只读模式")
	}
	ls := m.get(sessionID)
	if ls == nil {
		return fmt.Errorf("会话不在运行: %s", sessionID)
	}
	historyAnswers := answers
	if redactor, ok := ls.driver.(interface {
		answerForHistory(string, map[string][]string) map[string][]string
	}); ok {
		historyAnswers = redactor.answerForHistory(reqID, answers)
	}
	if err := ls.driver.Answer(reqID, answers); err != nil {
		return err
	}
	stored, err := m.append(ls, &Event{
		Kind:    KindAskUserResult,
		Payload: &AskUserResultPayload{ReqID: reqID, Answers: historyAnswers, Cancelled: answers == nil},
	})
	if err == nil {
		m.broadcast(ls, stored)
	}
	return nil
}

// Kill 终止会话(进程树)。
func (m *Manager) Kill(sessionID string) error {
	ls := m.get(sessionID)
	if ls == nil {
		return fmt.Errorf("会话不在运行: %s", sessionID)
	}
	return ls.driver.Close()
}

// Delete 删除会话:先结束进程(如果在跑),再连记录、消息、附件目录一起删。
// 与 Kill 的区别:Kill 留历史可续聊,Delete 是彻底不要了。
func (m *Manager) Delete(sessionID string) error {
	if m.ReadOnly {
		return fmt.Errorf("只读模式")
	}
	if ls := m.get(sessionID); ls != nil {
		if err := ls.driver.Close(); err != nil {
			return err
		}
	}
	return m.store.DeleteSession(sessionID)
}

// Subscribe / Unsubscribe 订阅某会话的推送。
func (m *Manager) Subscribe(sessionID string, sub Subscriber) error {
	ls := m.get(sessionID)
	if ls == nil {
		return fmt.Errorf("会话不在运行: %s", sessionID)
	}
	ls.mu.Lock()
	ls.subscribers[sub] = struct{}{}
	// 当前状态独立于消息历史:长回合的开始事件可能早已超出最新一页。
	// 快照不落库、无 seq,前端直接恢复状态与计时,不能按消息序号丢弃。
	// state 还用于排队槽位的临时抢占,实际回合是否运行以起点是否存在为准。
	status := &StatusPayload{State: StatusIdle}
	if !ls.turnStartedAt.IsZero() {
		status.State = StatusRunning
		status.TurnStartedAt = ls.turnStartedAt.UnixMilli()
	}
	sub.SendEvent(&Event{Kind: KindStatus, SessionID: sessionID, Payload: status})
	// 直播快照:这个会话正生成到一半的话,把已经流过的增量一并补给新订阅者。
	// 增量是瞬态的(不落库,历史里没有),少了这一步,退出立刻重进就只能看到
	// 半截正文/思考,而且秒表会假装思考刚起步。ThinkMs 让秒表接着走。
	if ls.partialText != "" || ls.partialThink != "" {
		p := &StreamSnapshotPayload{Text: ls.partialText, Think: ls.partialThink}
		if !ls.thinkStart.IsZero() {
			p.ThinkMs = time.Since(ls.thinkStart).Milliseconds()
		}
		sub.SendEvent(&Event{Kind: KindStreamSnapshot, SessionID: sessionID, Payload: p})
	}
	ls.mu.Unlock()
	return nil
}

func (m *Manager) Unsubscribe(sessionID string, sub Subscriber) {
	if ls := m.get(sessionID); ls != nil {
		ls.mu.Lock()
		delete(ls.subscribers, sub)
		ls.mu.Unlock()
	}
}

// Watch / Unwatch 列表观察:不订具体会话,收所有会话的状态变化
// (running/idle/dead + 标题)。会话列表据此实时刷新,不用等 REST 重拉。
func (m *Manager) Watch(sub Subscriber) {
	m.mu.Lock()
	m.watchers[sub] = struct{}{}
	m.mu.Unlock()
}

func (m *Manager) Unwatch(sub Subscriber) {
	m.mu.Lock()
	delete(m.watchers, sub)
	m.mu.Unlock()
}

// notifyWatchers 给列表观察者推一条会话状态。观察者没有就免了;
// title 用 DB 最新值(首条消息落标题时别的设备列表也能同步)。
func (m *Manager) notifyWatchers(sessionID, status string) {
	m.mu.Lock()
	subs := make([]Subscriber, 0, len(m.watchers))
	for s := range m.watchers {
		subs = append(subs, s)
	}
	m.mu.Unlock()
	if len(subs) == 0 {
		return
	}
	if s, _ := m.store.GetSession(sessionID); s != nil {
		ev := &Event{
			Kind:      KindSessionStatus,
			SessionID: sessionID,
			Payload:   &SessionStatusPayload{Status: status, Title: s.Title},
		}
		for _, sub := range subs {
			sub.SendEvent(ev)
		}
	}
}

func (m *Manager) get(id string) *liveSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

// RunningIDs 存活会话 id 集合(会话列表合并运行态用)。
func (m *Manager) RunningIDs() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]bool, len(m.sessions))
	for id := range m.sessions {
		out[id] = true
	}
	return out
}

// broadcast 给会话订阅者推送;给 stored 补上内存 seq 去重(前端 afterSeq 补差
// 与推送重合时按 seq 丢弃重复)。
func (m *Manager) broadcast(ls *liveSession, stored *Event) {
	ls.mu.Lock()
	subs := make([]Subscriber, 0, len(ls.subscribers))
	for s := range ls.subscribers {
		subs = append(subs, s)
	}
	ls.mu.Unlock()
	for _, s := range subs {
		s.SendEvent(stored)
	}
}

// broadcastDelta 直播增量(瞬态,不落库):先累进会话缓冲,再投给订阅者 ——
// 两件事在同一把锁里做完。这样 Subscribe 发的直播快照与增量不会交错:后到的
// 订阅者要么已经在快照里拿到这段文本,要么作为增量随后收到,不会漏也不会重。
// 锁内直接 SendEvent 是安全的:Subscriber 实现必须非阻塞投递(见 handler.go
// 的 wsClient),且不得回调 Manager。
func (m *Manager) broadcastDelta(ls *liveSession, ev *Event, think bool) {
	text, ok := ev.Payload.(string)
	if !ok || text == "" {
		return
	}
	ls.mu.Lock()
	if think {
		// 起点记在"首个增量到达"这一刻,不是上一条消息落库那一刻:一次回合里
		// 工具调用/审批可以耗掉十几秒,从上一条消息起算会读出虚高的耗时。
		if ls.thinkStart.IsZero() {
			ls.thinkStart = time.Now()
		}
		ls.partialThink += text
	} else {
		ls.partialText += text
	}
	for s := range ls.subscribers {
		s.SendEvent(ev)
	}
	ls.mu.Unlock()
}

// clearStream 生成块结束:直播缓冲与思考起点一起清掉。
func (m *Manager) clearStream(ls *liveSession) {
	ls.mu.Lock()
	ls.partialText, ls.partialThink, ls.thinkStart = "", "", time.Time{}
	ls.mu.Unlock()
}

// takeThink 取走当前思考段的起点并换算成耗时;这段思考没见过增量(没起点)
// 时返回 started=false,调用方照旧落裸字符串。
func (ls *liveSession) takeThink() (int64, bool) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.thinkStart.IsZero() {
		return 0, false
	}
	ms := time.Since(ls.thinkStart).Milliseconds()
	ls.thinkStart = time.Time{}
	return ms, true
}

// isStreamBoundary 这个事件是否结束当前生成块(直播缓冲该清)。与前端
// AgentView 的 midStream 判断是一对,两边必须同步改:子 agent 通知
// (task_notification)、API 重试进度(api_error)与 running 状态都可能在
// 一段思考/正文进行中穿插到达(子 agent 跑着时每 1-2 秒一条),把它们当成
// 边界不只是直播卡闪断 —— 下一个增量会以"刚刚"为起点重新起表,秒表读数就
// 永远停在 1 秒、再也不涨。
func isStreamBoundary(ev *Event) bool {
	switch ev.Kind {
	// exit 是 Manager 自己合成的收尾帧(不经过 pump),列在这里只是确保
	// 语义完整:它不是生成块内部的插曲。
	case KindAssistantDelta, KindReasoningDelta, KindQueuedAdd, KindQueuedRemove, "exit":
		return false
	case KindStatus:
		sp, ok := ev.Payload.(*StatusPayload)
		return !ok || sp.State != StatusRunning
	case KindSystemInfo:
		si, ok := ev.Payload.(*SystemInfoPayload)
		return !ok || (si.Type != "task_notification" && si.Type != "api_error")
	}
	return true
}

func (m *Manager) titleOf(id string) string {
	sess, err := m.store.GetSession(id)
	if err != nil || sess == nil {
		return id
	}
	if sess.Title != "" {
		return sess.Title
	}
	return sess.Workspace
}

// sessionFilesDir 会话专属附件目录(聊天上传与 tool_result 图片都落这里);
// FilesDir 未启用(测试)返回空串。
func (m *Manager) sessionFilesDir(id string) string {
	if m.store.FilesDir == "" {
		return ""
	}
	return filepath.Join(m.store.FilesDir, id)
}

// resolve 把 workspace 归一化到 root 内的绝对路径(与 terminal.Manager 同语义)。
func (m *Manager) resolve(dir string) (string, error) {
	root := filepath.Clean(m.Root)
	if dir == "" || dir == "/" || dir == "." {
		return root, nil
	}
	clean := filepath.Clean(dir)
	if filepath.IsAbs(clean) && withinRoot(clean, root) {
		return clean, nil
	}
	abs := filepath.Join(root, clean)
	if withinRoot(abs, root) {
		return abs, nil
	}
	return "", fmt.Errorf("目录超出根边界: %s", dir)
}

// withinRoot:root 可能自带尾分隔符(如 "/" 或 "D:\")。
func withinRoot(abs, root string) bool {
	if abs == root {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(root, sep) {
		root += sep
	}
	return strings.HasPrefix(abs, root)
}
