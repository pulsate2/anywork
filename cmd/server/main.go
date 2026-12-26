// LightRemote —— 超轻量远程工作台。设计见 DESIGN.md。
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/coder/websocket"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"lightremote/internal/agent"
	aiprofile "lightremote/internal/aiprofile"

	"lightremote/internal/auth"
	backupsvc "lightremote/internal/backup"
	"lightremote/internal/cloudflare"
	"lightremote/internal/config"
	"lightremote/internal/db"
	fsvc "lightremote/internal/fs"
	gitsvc "lightremote/internal/git"
	"lightremote/internal/platform"
	pushsvc "lightremote/internal/push"
	"lightremote/internal/settings"
	"lightremote/internal/sysmon"
	"lightremote/internal/terminal"
	"lightremote/internal/util"
)

//go:embed all:dist
var webFS embed.FS

func main() {
	platform.Init()
	// git 需要凭据时,会用 GIT_ASKPASS 拉起本二进制进入"凭据代理"模式:
	// 连回主进程拿用户经弹窗输入的答案,打印给 git。此时不做任何服务启动。
	if gitsvc.InAskPassMode() {
		gitsvc.RunAskPassProxy()
		return
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("配置错误: %v", err)
	}

	// 数据库(含迁移)。
	database, err := db.Open(cfg.DataDir, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("数据库: %v", err)
	}
	defer database.Close()

	// 鉴权:签名密钥持久化到数据目录,重启不丢会话。
	authStore, err := auth.New(filepath.Join(cfg.DataDir, "session.key"))
	if err != nil {
		log.Fatalf("鉴权初始化: %v", err)
	}
	passwordHash, err := auth.HashPassword(cfg.Password)
	if err != nil {
		log.Fatalf("密码哈希: %v", err)
	}

	fsService := fsvc.NewService(cfg.Root, cfg.ReadOnly)
	// AI 配置切换直接改真实配置文件(~/.claude、~/.codex),落点是用户主目录。
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("主目录: %v", err)
	}
	aiSvc := aiprofile.New(database.DB, home)
	aiHandlers := aiprofile.NewHandlers(aiSvc)
	// 配置文件缺失(容器里 HOME 是临时的、被别的工具清掉)时按 current 补写一份,
	// 文件在就不动 —— 开机不覆盖机器上手改的内容。要强制覆盖走页面上的"立即设定"。
	if restored := aiSvc.RestoreMissing(); len(restored) > 0 {
		log.Printf("AI 配置: 配置文件缺失,已按当前记录补写 %s", strings.Join(restored, ", "))
	}

	// Web Push:VAPID 密钥(配置/文件/生成)+ 订阅存储 + 投递器。
	vapidKey, err := pushsvc.LoadOrCreate(cfg.DataDir, cfg.VapidPrivate)
	if err != nil {
		log.Fatalf("Web Push VAPID: %v", err)
	}
	pushSubject := cfg.VapidSubject
	if pushSubject == "" {
		pushSubject = "mailto:admin@localhost"
	}
	pushSender := &pushsvc.Sender{HTTP: pushsvc.NewClient(), VAPID: vapidKey, Subject: pushSubject}
	pushHandlers := pushsvc.NewHandlers(pushsvc.NewStore(database.DB), pushSender)
	pushHandlers.IdleSeconds = cfg.PushIdle

	// Agent 会话远控(DESIGN-AGENT.md):spawn claude stream-json,REST + WS 推送。
	// 聊天附件存数据目录下的 agent-files,不进工作区。
	agentStore := agent.NewStore(database.DB)
	agentStore.FilesDir = filepath.Join(cfg.DataDir, "agent-files")
	agentStore.BackfillTitles() // 存量无标题会话用首条消息补上
	agentMgr := agent.NewManager(agentStore, cfg.Root, cfg.ReadOnly)
	// 权限请求/回合完成 → Web Push(与终端空闲推送同一套通道)。
	agentMgr.NotifyPermission = func(title, tool string) {
		pushHandlers.NotifyAgent("Agent 请求审批",
			fmt.Sprintf("「%s」想执行 %s,点开批准或拒绝", title, tool),
			"agent-perm", "/agent")
	}
	agentMgr.NotifyTurnDone = func(title string) {
		pushHandlers.NotifyAgent("回合完成",
			fmt.Sprintf("「%s」的回合已结束", title),
			"agent-done", "/agent")
	}
	// 后台任务完成 / Monitor 事件:回合结束后才发生,turn-done 推不到,
	// 远程用户不看页面就永远错过(hapi notificationHub 同款场景)。
	agentMgr.NotifyTask = func(title, summary string) {
		pushHandlers.NotifyAgent("后台任务通知",
			fmt.Sprintf("「%s」:%s", title, truncatePush(summary, 80)),
			"agent-task", "/agent")
	}

	app := &App{
		cfg:          cfg,
		db:           database.DB,
		auth:         authStore,
		passwordHash: passwordHash,
		terminal:     terminal.NewManager(cfg.Root, cfg.ReadOnly),
		fs:           fsvc.NewHandlers(fsService),
		fsSvc:        fsService,
		ai:           aiHandlers,
		backupMgr:    backupsvc.New(database.DB, cfg.Root),
		push:         pushHandlers,
		sysmon:       sysmon.New(cfg.Root, cfg.ReadOnly),
		agent:        agent.NewHandlers(agentMgr, agentStore),
	}
	app.settings = settings.NewStore(database.DB)
	bootSettings, err := app.settings.Load(context.Background())
	if err != nil {
		log.Printf("读取启动设置失败，跳过本次启动命令: %v", err)
		bootSettings = settings.Config{}
	}
	app.startup = settings.NewStartup(bootSettings.StartupCommand, cfg.Root, cfg.ReadOnly)
	app.terminal.Environment = func() (map[string]string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := app.settings.Load(ctx)
		return c.TerminalEnv, err
	}
	cfConfig := cloudflare.Config{Token: os.Getenv("CTOKEN"), AutoDownload: true}
	if saved, err := database.DB.QueryContext(context.Background(), `SELECT value FROM settings WHERE key='cloudflare.config'`); err == nil {
		if saved.Next() {
			var raw string
			if saved.Scan(&raw) == nil {
				var stored cloudflare.Config
				if json.Unmarshal([]byte(raw), &stored) == nil {
					cfConfig = stored
				}
			}
		}
		saved.Close()
	}
	if token := os.Getenv("CTOKEN"); token != "" {
		cfConfig.Token = token
	}
	app.cloudflare = cloudflare.New(cfConfig, cfg.Port, cfg.DataDir)
	app.backup = backupsvc.NewHandlers(app.backupMgr)
	// 交互式 git 认证:broker 把"需要凭据"推给浏览器弹窗,answer 回填后放行 push/pull。
	gitService := gitsvc.New(cfg.Root, cfg.ReadOnly, fsService.Resolve)
	credBroker := gitsvc.NewCredentialBroker()
	gitService.SetCredentialBroker(credBroker)
	app.git = gitsvc.NewHandlers(gitService)
	app.authWS = gitsvc.NewAuthWSHandler(gitService, filepath.Join(cfg.DataDir, "git-credentials.key"))
	// 终端空闲 → Web Push "命令完成"通知。
	if cfg.PushIdle > 0 {
		go app.terminal.IdleWatcher(1*time.Second, time.Duration(cfg.PushIdle)*time.Second,
			func(s *terminal.Session) { app.push.NotifyTerminal(s.ID(), s.Dir()) })
	}
	// 启动备份调度与自动恢复。
	app.backupMgr.Start()
	defer app.backupMgr.Stop()

	srv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Bind, cfg.Port),
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// 优雅停机:捕获信号,给在途请求留窗口。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer app.cloudflare.Stop()
	app.startup.Start(ctx)
	if strings.TrimSpace(cfConfig.Token) != "" {
		go func() {
			time.Sleep(time.Second)
			if err := app.cloudflare.Start(ctx); err != nil {
				log.Printf("Cloudflare 隧道启动失败: %v", err)
			}
		}()
	}
	// 会话自动清理(默认关,每日自查开关):停机信号与 HTTP 同一来源。
	app.agent.StartAutoCleanup(ctx.Done())
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("停机: %v", err)
		}
	}()

	root := cfg.Root
	if root == "" {
		root = "/"
	}
	log.Printf("LightRemote 已启动: http://%s:%d (根目录: %s, 只读: %v)", cfg.Bind, cfg.Port, root, cfg.ReadOnly)
	if cfg.DatabaseURL == "" {
		log.Printf("存储: SQLite (%s)", filepath.Join(cfg.DataDir, "lightremote.db"))
	} else {
		log.Printf("存储: PostgreSQL")
	}
	if cfg.Bind == "127.0.0.1" {
		log.Printf("⚠ 监听本地。公网访问请通过 HTTPS 反向代理,并设置强密码。")
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("服务器: %v", err)
	}
	log.Println("已退出")
}

// App 汇集各服务的共享依赖。
type App struct {
	cfg          *config.Config
	db           *sql.DB
	auth         *auth.Store
	passwordHash string
	terminal     *terminal.Manager
	fs           *fsvc.Handlers
	fsSvc        *fsvc.Service
	git          *gitsvc.Handlers
	authWS       *gitsvc.AuthWSHandler
	ai           *aiprofile.Handlers
	backup       *backupsvc.Handlers
	backupMgr    *backupsvc.Manager
	push         *pushsvc.Handlers
	sysmon       *sysmon.Monitor
	agent        *agent.Handlers
	cloudflare   *cloudflare.Manager
	settings     *settings.Store
	startup      *settings.Startup
}

func (a *App) routes() http.Handler {
	r := chi.NewRouter()

	// ---- 公开端点 ----
	r.Get("/api/health", a.handleHealth)
	r.Post("/api/login", a.handleLogin)
	r.Post("/api/logout", a.handleLogout)

	// ---- 受保护 API ----
	r.Group(func(pr chi.Router) {
		pr.Use(a.auth.Middleware)

		pr.Get("/api/me", a.handleMe)
		pr.Get("/api/settings/runtime", a.handleRuntimeSettingsGet)
		pr.Put("/api/settings/runtime", a.handleRuntimeSettingsPut)
		pr.Get("/api/settings/startup", a.handleStartupStatus)
		pr.Get("/api/cloudflare", a.handleCloudflareGet)
		pr.Put("/api/cloudflare", a.handleCloudflarePut)
		pr.Post("/api/cloudflare/start", a.handleCloudflareStart)
		pr.Get("/api/cloudflare/logs", a.handleCloudflareLogs)
		pr.Get("/api/cloudflare/logs/ws", a.handleCloudflareLogsWS)
		pr.Post("/api/cloudflare/stop", a.handleCloudflareStop)

		// 终端长连接(PTY 多窗口 + 服务端滚动缓冲)。
		pr.Get("/api/term", a.terminal.ServeWS)
		// 本机能不能限内存/CPU、用什么机制限 —— 新建会话面板据此决定显示什么。
		pr.Get("/api/term/limits", a.handleTermLimits)

		// 工作区 CRUD(里程碑 1 落库,供后续使用)。
		pr.Get("/api/workspaces", a.handleListWorkspaces)
		pr.Post("/api/workspaces", a.handleCreateWorkspace)
		pr.Put("/api/workspaces/{id}", a.handleUpdateWorkspace)
		pr.Delete("/api/workspaces/{id}", a.handleDeleteWorkspace)

		// 文件操作(里程碑 3)。
		pr.Get("/api/fs/list", a.fs.List)
		pr.Get("/api/fs/read", a.fs.Read)
		pr.Post("/api/fs/write", a.fs.Write)
		pr.Post("/api/fs/upload", a.fs.Upload)
		pr.Get("/api/fs/download", a.fs.Download)
		pr.Get("/api/fs/search", a.fs.Search)
		pr.Post("/api/fs/replace", a.fs.Replace)
		pr.Post("/api/fs/op", a.fs.Op)
		pr.Get("/api/fs/archive", a.fs.CreateArchive)
		pr.Get("/api/fs/archive/list", a.fs.ListArchive)
		pr.Get("/api/fs/sqlite", a.fs.SqliteInfo)
		pr.Get("/api/fs/sqlite/rows", a.fs.SqliteRows)
		pr.Post("/api/fs/extract", a.fs.ExtractArchive)
		pr.Post("/api/fs/compress", a.fs.Compress)

		// Git(里程碑 4)。
		pr.Get("/api/git/repo", a.git.RepoInfo)
		pr.Post("/api/git/init", a.git.Init)
		pr.Post("/api/git/clone", a.git.Clone)
		pr.Get("/api/git/status", a.git.Status)
		pr.Get("/api/git/diff", a.git.Diff)
		pr.Get("/api/git/show", a.git.Show)
		pr.Get("/api/git/log", a.git.Log)
		pr.Get("/api/git/branches", a.git.Branches)
		pr.Get("/api/git/remotes", a.git.Remotes)
		pr.Get("/api/git/identity", a.git.Identity)
		pr.Post("/api/git/identity", a.git.SetIdentity)
		pr.Post("/api/git/stage", a.git.Stage)
		pr.Get("/api/git/commit", a.git.CommitDetail)
		pr.Post("/api/git/commit", a.git.Commit)
		pr.Get("/api/git/authors", a.git.Authors)
		pr.Post("/api/git/push", a.git.Push)
		pr.Post("/api/git/pull", a.git.Pull)
		pr.Post("/api/git/fetch", a.git.Fetch)
		pr.Post("/api/git/remote", a.git.Remote)
		pr.Post("/api/git/branch", a.git.Branch)
		pr.Post("/api/git/stash", a.git.Stash)
		pr.Post("/api/git/worktree", a.git.Worktree)
		pr.Post("/api/git/restore", a.git.Restore)
		pr.Post("/api/git/revert", a.git.Revert)

		// 交互式 git 认证(推送/拉取需要账号密码时弹窗输入)。
		pr.Get("/api/git/auth", a.authWS.Begin)
		pr.Post("/api/git/auth/answer", a.authWS.Answer)

		// AI 供应商配置切换:一份记录就是一份真实配置文件的内容。
		pr.Get("/api/ai/providers", a.ai.List)
		pr.Post("/api/ai/provider", a.ai.Create)
		pr.Put("/api/ai/provider", a.ai.Update)
		pr.Delete("/api/ai/provider", a.ai.Delete)
		pr.Post("/api/ai/switch", a.ai.Switch)
		pr.Post("/api/ai/models", a.ai.Models)
		pr.Get("/api/ai/export", a.ai.Export)
		pr.Post("/api/ai/import", a.ai.Import)

		// 备份(里程碑 6)。
		pr.Get("/api/backup/jobs", a.backup.List)
		pr.Post("/api/backup/job", a.backup.Save)
		pr.Post("/api/backup/test", a.backup.TestConnection)
		pr.Delete("/api/backup/job", a.backup.Delete)
		pr.Post("/api/backup/run", a.backup.Run)
		pr.Get("/api/backup/snapshots", a.backup.Snapshots)
		pr.Post("/api/backup/restore", a.backup.Restore)
		pr.Get("/api/backup/download", a.backup.Download)

		// Web Push(里程碑 7)。
		pr.Get("/api/push/status", a.push.Status)
		pr.Post("/api/push/subscribe", a.push.Subscribe)
		pr.Post("/api/push/unsubscribe", a.push.Unsubscribe)
		pr.Post("/api/push/test", a.push.Test)

		// 系统信息(采集只读,低成本);结束进程是写操作,只读模式下被 sysmon 拒掉。
		pr.Get("/api/sysinfo", a.handleSysInfo)
		pr.Get("/api/sysinfo/port", a.handlePortLookup)
		pr.Post("/api/sysinfo/kill", a.handleKillProc)

		// Agent 会话远控(DESIGN-AGENT.md):REST 操作 + WS 单向推送。
		pr.Get("/api/agent", a.agent.ServeWS)
		pr.Get("/api/agent/resumable", a.agent.Resumable)
		pr.Get("/api/agent/sessions", a.agent.List)
		pr.Post("/api/agent/sessions", a.agent.Create)
		pr.Get("/api/agent/sessions/{id}/messages", a.agent.Messages)
		pr.Post("/api/agent/sessions/{id}/messages", a.agent.SendMessage)
		pr.Get("/api/agent/sessions/{id}/queue", a.agent.Queue)
		pr.Post("/api/agent/sessions/{id}/queue", a.agent.EnqueueMsg)
		pr.Delete("/api/agent/sessions/{id}/queue/{qid}", a.agent.CancelQueued)
		pr.Post("/api/agent/sessions/{id}/interrupt", a.agent.Interrupt)
		pr.Post("/api/agent/sessions/{id}/approve", a.agent.Approve)
		pr.Post("/api/agent/sessions/{id}/answer", a.agent.Answer)
		pr.Post("/api/agent/sessions/{id}/settings", a.agent.Settings)
		pr.Post("/api/agent/sessions/{id}/attachments", a.agent.Upload)
		pr.Delete("/api/agent/sessions/{id}", a.agent.Kill)
		pr.Post("/api/agent/sessions/{id}/delete", a.agent.DeleteSession)
		pr.Get("/api/agent/sessions/{id}/files/{name}", a.agent.File)
		pr.Get("/api/agent/sessions/{id}/artifact", a.agent.Artifact)
		pr.Get("/api/agent/cleanup", a.agent.CleanupStatus)
		pr.Post("/api/agent/cleanup", a.agent.Cleanup)
		pr.Put("/api/agent/cleanup", a.agent.SaveCleanupSettings)
	})

	// ---- 静态资源(SPA 前端)----
	r.NotFound(a.handleSPA)
	r.MethodNotAllowed(a.handleSPA)
	return r
}

// ---- handlers ----

type healthResp struct {
	Status string `json:"status"`
	Now    string `json:"now"`
}

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, healthResp{Status: "ok", Now: time.Now().UTC().Format(time.RFC3339)})
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	ip := clientIP(r)
	token, err := a.auth.CheckLogin(ip, body.Password, a.passwordHash)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, a.auth.NewCookie(token))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, auth.ClearCookie())
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request) {
	home, available := a.homeDirectory()
	writeJSON(w, http.StatusOK, map[string]any{
		"readonly":      a.cfg.ReadOnly,
		"root":          filepath.ToSlash(a.cfg.Root),
		"home":          home,
		"homeAvailable": available,
	})
}

func (a *App) handleCloudflareGet(w http.ResponseWriter, r *http.Request) {
	c := a.cloudflare.Config()
	writeJSON(w, http.StatusOK, map[string]any{"tokenSet": c.Token != "", "autoDownload": c.AutoDownload, "binaryPath": c.BinaryPath, "running": a.cloudflare.Running(), "publicURL": a.cloudflare.PublicURL(), "externalService": a.cloudflare.ExternalService(), "source": func() string {
		if os.Getenv("CTOKEN") != "" {
			return "environment"
		}
		return "settings"
	}()})
}

func (a *App) handleCloudflarePut(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token        string `json:"token"`
		ClearToken   bool   `json:"clearToken"`
		AutoDownload bool   `json:"autoDownload"`
		BinaryPath   string `json:"binaryPath"`
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if os.Getenv("CTOKEN") != "" {
		body.Token = os.Getenv("CTOKEN")
	} else if body.ClearToken {
		body.Token = ""
	} else if body.Token == "***" {
		body.Token = a.cloudflare.Config().Token
	}
	c := cloudflare.Config{Token: body.Token, AutoDownload: body.AutoDownload, BinaryPath: strings.TrimSpace(body.BinaryPath)}
	raw, err := json.Marshal(c)
	if err == nil {
		_, err = a.db.ExecContext(r.Context(), `INSERT INTO settings(key,value) VALUES('cloudflare.config',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(raw))
	}
	if err != nil {
		http.Error(w, "保存设置失败", http.StatusInternalServerError)
		return
	}
	a.cloudflare.Stop()
	a.cloudflare.SetConfig(c)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleCloudflareStart(w http.ResponseWriter, r *http.Request) {
	if !a.cloudflare.StartAsync() {
		http.Error(w, "Cloudflare 启动任务正在进行", http.StatusConflict)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleCloudflareLogs(w http.ResponseWriter, r *http.Request) {
	logs, busy := a.cloudflare.Logs()
	running := false
	if !busy {
		running = a.cloudflare.Running()
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs, "busy": busy, "running": running})
}

func (a *App) handleCloudflareLogsWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "bye")
	initial, updates, unsubscribe := a.cloudflare.SubscribeLogs()
	defer unsubscribe()
	for _, line := range initial {
		if err := conn.Write(r.Context(), websocket.MessageText, []byte(line)); err != nil {
			return
		}
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case line, ok := <-updates:
			if !ok {
				return
			}
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(line)); err != nil {
				return
			}
		}
	}
}

func (a *App) handleCloudflareStop(w http.ResponseWriter, r *http.Request) {
	a.cloudflare.Stop()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Report the real server home without reinterpreting an out-of-root absolute
// path as root-relative. Home shortcuts must not bypass --root restrictions.
func (a *App) homeDirectory() (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(a.cfg.Root), home)
	allowed := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	info, statErr := os.Stat(home)
	return filepath.ToSlash(home), allowed && statErr == nil && info.IsDir()
}

// ---- workspaces ----

type workspace struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	Favorite  bool   `json:"favorite"`
	SortOrder int    `json:"sortOrder"`
	CreatedAt string `json:"createdAt"`
}

func (a *App) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Query(`SELECT id, name, path, favorite, sort_order, created_at FROM workspaces ORDER BY sort_order, name`)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	list := []workspace{}
	for rows.Next() {
		var ws workspace
		var fav int
		if err := rows.Scan(&ws.ID, &ws.Name, &ws.Path, &fav, &ws.SortOrder, &ws.CreatedAt); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		ws.Favorite = fav == 1
		ws.Path = filepath.ToSlash(ws.Path)
		list = append(list, ws)
	}
	writeJSON(w, http.StatusOK, list)
}

func (a *App) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string `json:"name"`
		Path      string `json:"path"`
		Favorite  bool   `json:"favorite"`
		SortOrder int    `json:"sortOrder"`
		// Create=true 表示"目录不存在就顺手建出来"。默认 false:第一次请求先让后端
		// 回 428,前端问过用户之后才带着这个标志原样重放,不替人凭空造目录。
		Create bool `json:"create"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Name) == "" || strings.TrimSpace(body.Path) == "" {
		http.Error(w, "name and path required", http.StatusBadRequest)
		return
	}
	// 与 fs/git 用同一套解析:入参可以是相对 root 或 root 内的绝对路径,统一落成绝对路径。
	abs, err := a.fsSvc.Resolve(body.Path)
	if err != nil {
		http.Error(w, "path outside root", http.StatusBadRequest)
		return
	}
	// "目录不存在"和"存在但不是目录"必须分开说:前者问用户一句就能补救,后者怎么重试
	// 都没用。合成一个 400 的话前端只能一律弹"创建失败",用户还得自己去猜是哪一种。
	fi, statErr := os.Stat(abs)
	switch {
	case statErr == nil && !fi.IsDir():
		http.Error(w, "path is not a directory", http.StatusBadRequest)
		return
	case errors.Is(statErr, os.ErrNotExist):
		if a.cfg.ReadOnly {
			// 只读模式下这个目录建不出来,归到 400:直接给结论,别让前端再问一遍"要建吗"。
			http.Error(w, "readonly mode: directory does not exist", http.StatusBadRequest)
			return
		}
		if !body.Create {
			// 428:和提交身份那处同一套约定 —— 补齐前置条件后把这个请求原样重放。
			// 不在这里默默建目录:路径敲错一个字母就会凭空多出一个空目录。
			http.Error(w, "directory does not exist", http.StatusPreconditionRequired)
			return
		}
		// 走 fs 服务而不是直接 MkdirAll:root 边界检查和只读闸门都在它那儿。
		if err := a.fsSvc.MkDir(abs); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		log.Printf("新建工作区: 创建目录 %s (来自 %s)", filepath.ToSlash(abs), clientIP(r))
	case statErr != nil:
		// ENOTDIR(路径中间某段是文件)之类:目录建不出来,也不该提议去建。
		http.Error(w, statErr.Error(), http.StatusBadRequest)
		return
	}
	// 统一存正斜杠形式的绝对路径(前端/fs/git/terminal 都能直接吃)。
	stored := filepath.ToSlash(abs)
	now := time.Now().UTC().Format(time.RFC3339)
	id := util.ID()
	_, err = a.db.Exec(`INSERT INTO workspaces(id, name, path, favorite, sort_order, created_at) VALUES(?,?,?,?,?,?)`,
		id, body.Name, stored, boolToInt(body.Favorite), body.SortOrder, now)
	if err != nil {
		if db.IsUniqueViolation(err) {
			http.Error(w, "workspace already exists", http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "id": id})
}

// handleUpdateWorkspace 只改名字。path 是唯一键,也是文件/终端/Git 的落脚点,
// 换路径等于换一个工作区,重新建一个更清楚。
func (a *App) handleUpdateWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}
	res, err := a.db.Exec(`UPDATE workspaces SET name = ? WHERE id = ?`, name, chi.URLParam(r, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	res, err := a.db.Exec(`DELETE FROM workspaces WHERE id = ?`, id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- sysinfo ----

// handleTermLimits 会话资源限制的可用性(Linux cgroup v2 / Windows Job 对象)。
func (a *App) handleTermLimits(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, terminal.LimitSupport())
}

// handleSysInfo 概览卡(CPU/内存/Swap/磁盘)+ 可选进程列表。procs 缺省为 0 = 不要进程
// 列表(首页只看概览时不必为看不见的列表付序列化开销);sort=mem|cpu 决定按谁排序取前 N 条。
func (a *App) handleSysInfo(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("procs"))
	if q.Has("port") {
		port, err := strconv.Atoi(q.Get("port"))
		if err != nil || port < 1 || port > 65535 {
			http.Error(w, sysmon.ErrBadPort.Error(), http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		result, err := a.sysmon.SnapshotForPort(ctx, port, limit, q.Get("sort"))
		if err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, sysmon.ErrPortUnsupported) {
				code = http.StatusNotImplemented
			}
			if errors.Is(err, context.DeadlineExceeded) {
				code = http.StatusGatewayTimeout
			}
			http.Error(w, err.Error(), code)
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeJSON(w, http.StatusOK, a.sysmon.Snapshot(limit, q.Get("sort")))
}

func (a *App) handlePortLookup(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	if err != nil || port < 1 || port > 65535 {
		http.Error(w, sysmon.ErrBadPort.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	result, err := a.sysmon.LookupPort(ctx, port)
	if err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, sysmon.ErrPortUnsupported):
			code = http.StatusNotImplemented
		case errors.Is(err, context.DeadlineExceeded):
			code = http.StatusGatewayTimeout
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleKillProc 结束进程表里的一条。name 是前端把当前显示的名字带回来做的护栏
// (pid 复用时拒绝),force 决定 SIGTERM 还是 SIGKILL。
func (a *App) handleKillProc(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PID   int    `json:"pid"`
		Name  string `json:"name"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := a.sysmon.Kill(body.PID, body.Name, body.Force); err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, sysmon.ErrReadOnly), errors.Is(err, sysmon.ErrKillDenied):
			code = http.StatusForbidden
		case errors.Is(err, sysmon.ErrNoSuchProc):
			code = http.StatusNotFound
		case errors.Is(err, sysmon.ErrBadPID):
			code = http.StatusBadRequest
		case errors.Is(err, sysmon.ErrKillUnsupported):
			code = http.StatusNotImplemented
		}
		http.Error(w, err.Error(), code)
		return
	}
	log.Printf("结束进程: pid=%d name=%q force=%v (来自 %s)", body.PID, body.Name, body.Force, clientIP(r))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- SPA ----

// handleSPA 服务 embed 的静态资源,未知路径回退到 index.html(Vue history 路由)。
func (a *App) handleSPA(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	serveEmbed(w, r, path)
}

func serveEmbed(w http.ResponseWriter, r *http.Request, name string) {
	// 仅允许常规静态文件名,禁止目录穿越。
	if strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	asset, err := loadAsset(name)
	if err != nil {
		// 未命中真实文件 → 回退 SPA index.html。
		name = "index.html"
		asset, err = loadAsset(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}

	h := w.Header()
	if asset.ctype != "" {
		h.Set("Content-Type", asset.ctype)
	}
	// assets/ 下的文件名带内容哈希,内容不可能变,给一年强缓存 —— 否则手机端每次
	// 切页都要重新下载整个路由分块(xterm 那个 300KB+),就是肉眼可见的卡顿。
	// 外壳(index.html/sw.js/manifest)必须每次校验,不然改版后客户端一直吃旧壳。
	if strings.HasPrefix(name, "assets/") {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
	h.Set("ETag", asset.etag)
	if strings.Contains(r.Header.Get("If-None-Match"), asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	body := asset.body
	if asset.gz != nil && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		h.Set("Vary", "Accept-Encoding")
		body = asset.gz
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.Write(body)
}

// asset 一份 embed 静态文件的就绪形态。embed 内容在进程生命周期内不变,
// 所以哈希与压缩只算一次,之后每个请求都是纯内存拷贝。
type asset struct {
	body  []byte
	gz    []byte // nil = 不值得压缩或压不动
	etag  string
	ctype string
}

var assetCache sync.Map // name -> *asset

func loadAsset(name string) (*asset, error) {
	if v, ok := assetCache.Load(name); ok {
		return v.(*asset), nil
	}
	content, err := fs.ReadFile(webFS, "dist/"+name)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(content)
	a := &asset{
		body:  content,
		etag:  `"` + hex.EncodeToString(sum[:8]) + `"`,
		ctype: mimeTypeByExt(name),
	}
	if gz, ok := gzipAsset(a.ctype, content); ok {
		a.gz = gz
	}
	assetCache.Store(name, a)
	return a, nil
}

// gzipAsset 压缩文本类资源。只压一次并常驻内存,所以直接用最高压缩比;
// 压完没变小(已压缩格式、极小文件)就放弃。
func gzipAsset(ctype string, content []byte) ([]byte, bool) {
	if len(content) < 1024 {
		return nil, false
	}
	switch {
	case strings.HasPrefix(ctype, "text/"),
		strings.HasPrefix(ctype, "application/json"),
		ctype == "image/svg+xml":
	default:
		return nil, false
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, false
	}
	if _, err := zw.Write(content); err != nil {
		return nil, false
	}
	if err := zw.Close(); err != nil {
		return nil, false
	}
	if buf.Len() >= len(content) {
		return nil, false
	}
	return buf.Bytes(), true
}

func mimeTypeByExt(name string) string {
	switch ext := strings.ToLower(filepath.Ext(name)); ext {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".ico":
		return "image/x-icon"
	case ".woff2":
		return "font/woff2"
	case ".map":
		return "application/json; charset=utf-8"
	default:
		return ""
	}
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func clientIP(r *http.Request) string {
	if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
		if i := strings.IndexByte(xf, ','); i > 0 {
			return strings.TrimSpace(xf[:i])
		}
		return strings.TrimSpace(xf)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// truncatePush 推送正文截断(按 rune,不会切出半个汉字)。
func truncatePush(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
