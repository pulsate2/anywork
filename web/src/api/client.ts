// 轻量 HTTP 客户端:自动带 Cookie、JSON、统一错误处理。
// 会话 Cookie 由浏览器自动携带(SameSite=Strict)。

export class ApiError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

// 会话失效:回登录页。整页跳转,避免 client 反向依赖 router 形成循环。
function handleUnauthorized() {
  if (location.pathname !== '/login') location.replace('/login')
}

async function fail(res: Response, path: string): Promise<never> {
  // 登录接口自身的 401 表示密码错误,由 LoginView 展示,不跳转。
  if (res.status === 401 && path !== '/api/login') handleUnauthorized()
  let msg = res.statusText
  try {
    const text = await res.text()
    if (text) msg = text
  } catch { /* ignore */ }
  throw new ApiError(res.status, msg)
}

async function request<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const res = await fetch(path, {
    method,
    headers: body !== undefined ? { 'Content-Type': 'application/json' } : undefined,
    body: body !== undefined ? JSON.stringify(body) : undefined,
    credentials: 'same-origin',
    signal,
  })
  if (!res.ok) await fail(res, path)
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

// 纯文本接口:/api/fs/read 与 /api/git/diff 直接返回文件正文/diff,不是 JSON。
async function requestText(path: string): Promise<string> {
  const res = await fetch(path, { credentials: 'same-origin' })
  if (!res.ok) await fail(res, path)
  return await res.text()
}

export const api = {
  runtimeSettings: () => request<RuntimeSettings & { readonly: boolean }>('GET', '/api/settings/runtime'),
  saveRuntimeSettings: (body: RuntimeSettings) => request<{ ok: boolean }>('PUT', '/api/settings/runtime', body),
  startupStatus: () => request<StartupStatus>('GET', '/api/settings/startup'),
  cloudflareConfig: () => request<{ tokenSet: boolean; autoDownload: boolean; binaryPath: string; running: boolean; publicURL: string; externalService: boolean; source: string }>('GET', '/api/cloudflare'),
  cloudflareSave: (body: { token: string; autoDownload: boolean; binaryPath: string; clearToken?: boolean }) => request<{ ok: boolean }>('PUT', '/api/cloudflare', body),
  cloudflareStart: () => request<{ ok: boolean }>('POST', '/api/cloudflare/start'),
  cloudflareLogs: () => request<{ logs: string[]; busy: boolean; running: boolean }>('GET', '/api/cloudflare/logs'),
  cloudflareStop: () => request<{ ok: boolean }>('POST', '/api/cloudflare/stop'),
  login: (password: string) => request<{ ok: boolean }>('POST', '/api/login', { password }),
  logout: () => request<{ ok: boolean }>('POST', '/api/logout'),
  me: () => request<{ readonly: boolean; root: string; home: string; homeAvailable: boolean }>('GET', '/api/me'),
  health: () => request<{ status: string; now: string }>('GET', '/api/health'),
  workspaces: () => request<Workspace[]>('GET', '/api/workspaces'),
  // create=true 表示"目录不存在就一并建出来"。缺省不带,让后端先回 428,
  // 前端问过用户之后再带着它重放同一个请求。
  createWorkspace: (w: { name: string; path: string; favorite?: boolean; create?: boolean }) =>
    request<{ ok: boolean; id: string }>('POST', '/api/workspaces', w),
  renameWorkspace: (id: string, name: string) =>
    request<{ ok: boolean }>('PUT', `/api/workspaces/${id}`, { name }),
  deleteWorkspace: (id: string) => request<{ ok: boolean }>('DELETE', `/api/workspaces/${id}`),
  // procs 缺省 0 = 只要概览卡不要进程列表(首页概览用);sort=cpu|mem。
  sysinfo: (opt?: { procs?: number; sort?: 'cpu' | 'mem'; port?: number }, signal?: AbortSignal) => {
    const qs = new URLSearchParams()
    if (opt?.procs) qs.set('procs', String(opt.procs))
    if (opt?.sort) qs.set('sort', opt.sort)
    if (opt?.port !== undefined) qs.set('port', String(opt.port))
    const q = qs.toString()
    return request<SysInfo>('GET', `/api/sysinfo${q ? `?${q}` : ''}`, undefined, signal)
  },
  // 按服务器本地端口查找应用,独立于进程列表的排序与条数。
  lookupPort: (port: number, signal?: AbortSignal) =>
    request<PortLookup>('GET', `/api/sysinfo/port?port=${port}`, undefined, signal),
  // 结束一个进程。name 带上表里当前显示的名字,后端据此拒绝 pid 已被复用的情况;
  // force=true 走 SIGKILL(Windows 上无论如何都是强杀)。
  killProc: (pid: number, name: string, force: boolean) =>
    request<{ ok: boolean }>('POST', '/api/sysinfo/kill', { pid, name, force }),

  // 本机支持哪种会话资源限制,新建终端时决定显示哪些输入框。
  termLimits: () => request<TermLimitSupport>('GET', '/api/term/limits'),
  // ---- 文件操作 ----
  fsList: (path: string) => request<FsEntry[]>('GET', `/api/fs/list?path=${encodeURIComponent(path)}`),
  fsSize: (path: string, signal?: AbortSignal) =>
    request<FsSizeStats>('GET', `/api/fs/size?path=${encodeURIComponent(path)}`, undefined, signal),
  fsRead: (path: string) => requestText(`/api/fs/read?path=${encodeURIComponent(path)}`),
  fsWrite: (path: string, text: string) => request<{ ok: boolean }>('POST', '/api/fs/write', { path, text }),
  fsOp: (body: FsOp) => request<{ ok: boolean }>('POST', '/api/fs/op', body),
  fsSearch: (opt: FsSearchQuery) => {
    const qs = new URLSearchParams({ path: opt.path, q: opt.q })
    if (opt.mode === 'name') qs.set('mode', 'name')
    if (opt.regex) qs.set('regex', '1')
    if (opt.caseSensitive) qs.set('case', '1')
    if (opt.limit) qs.set('limit', String(opt.limit))
    return request<FsSearchOutcome>('GET', `/api/fs/search?${qs.toString()}`)
  },
  fsReplace: (body: { files: string[]; q: string; replace: string; regex?: boolean; case?: boolean }) =>
    request<{ files: number; count: number }>('POST', '/api/fs/replace', body),
  fsExtract: (dest: string, archive: string) => request<{ ok: boolean }>('POST', '/api/fs/extract', { dest, archive }),
  // 在服务器上压出一个包(fsArchiveUrl 那个是直接下载,不落盘)。
  // 压成什么格式看 dest 的后缀:zip / tar / tar.gz / tar.xz。
  fsCompress: (dest: string, paths: string[]) => request<{ ok: boolean }>('POST', '/api/fs/compress', { dest, paths }),
  fsArchiveList: (path: string, limit?: number) => {
    const qs = new URLSearchParams({ path })
    if (limit) qs.set('limit', String(limit))
    return request<FsArchiveList>('GET', `/api/fs/archive/list?${qs.toString()}`)
  },
  fsUpload: (dir: string, file: File) => {
    const fd = new FormData()
    fd.append('dir', dir)
    fd.append('file', file)
    return fetch('/api/fs/upload', { method: 'POST', body: fd, credentials: 'same-origin' })
  },
  fsArchiveUrl: (path: string) => `/api/fs/archive?path=${encodeURIComponent(path)}`,
  // sqlite 数据库预览:概览(表列表+行数)与某表一页行。只读,后端拒绝一切非 SELECT。
  fsSqliteInfo: (path: string) =>
    request<FsSqliteInfo>('GET', `/api/fs/sqlite?path=${encodeURIComponent(path)}`),
  fsSqliteRows: (path: string, table: string, offset = 0, limit?: number) => {
    const qs = new URLSearchParams({ path, table, offset: String(offset) })
    if (limit) qs.set('limit', String(limit))
    return request<FsSqliteRows>('GET', `/api/fs/sqlite/rows?${qs.toString()}`)
  },
  fsDownloadUrl: (path: string) => `/api/fs/download?path=${encodeURIComponent(path)}`,
  // 图片预览走同一个下载端点,inline=1 让后端改用 Content-Disposition: inline(仅图片白名单生效)。
  fsInlineUrl: (path: string) => `/api/fs/download?path=${encodeURIComponent(path)}&inline=1`,
  // ---- Git ----
  gitRepo: (path: string) => request<GitRepo>('GET', `/api/git/repo?path=${encodeURIComponent(path)}`),
  // 在这个目录上 git init。返回初始化之后的仓库信息(分支名由 git 定),可直接顶替 gitRepo 的结果。
  gitInit: (path: string) => request<GitRepo>('POST', '/api/git/init', { path }),
  // 把远端仓库原地克隆进这个目录(git clone <url> .),同上返回克隆后的仓库信息。
  gitClone: (path: string, url: string) => request<GitRepo>('POST', '/api/git/clone', { path, url }),
  gitStatus: (path: string) => request<GitStatus>('GET', `/api/git/status?path=${encodeURIComponent(path)}`),
  // full 只用于单文件对比:展开未修改的上下文,不改变两侧版本。
  gitDiff: (path: string, scope: string, file?: string, ref?: string, full = false) =>
    requestText(`/api/git/diff?path=${encodeURIComponent(path)}&scope=${scope}${file ? `&file=${encodeURIComponent(file)}` : ''}${ref ? `&ref=${encodeURIComponent(ref)}` : ''}${full ? '&full=1' : ''}`),
  // 某个提交里某个文件的全文。fsRead 读的是工作区版本,看历史提交时不能用它。
  gitShow: (path: string, ref: string, file: string) =>
    requestText(`/api/git/show?path=${encodeURIComponent(path)}&ref=${encodeURIComponent(ref)}&file=${encodeURIComponent(file)}`),
  gitLog: (path: string, n?: number, skip?: number, options: GitLogOptions = {}) => {
    const qs = new URLSearchParams({ path })
    if (n) qs.set('n', String(n))
    if (skip) qs.set('skip', String(skip))
    if (options.ref) qs.set('ref', options.ref)
    if (options.search) qs.set('search', options.search)
    if (options.author) qs.set('author', options.author)
    return request<GitCommit[]>('GET', `/api/git/log?${qs.toString()}`)
  },
  gitCommitDetail: (path: string, ref: string) =>
    request<GitCommitDetail>('GET', `/api/git/commit?${new URLSearchParams({ path, ref }).toString()}`),
  gitAuthors: (path: string) => request<GitCommitAuthor[]>('GET', `/api/git/authors?path=${encodeURIComponent(path)}`),
  gitBranches: (path: string) => request<GitBranchList>('GET', `/api/git/branches?path=${encodeURIComponent(path)}`),
  gitRemotes: (path: string) => request<GitRemote[]>('GET', `/api/git/remotes?path=${encodeURIComponent(path)}`),
  // 提交身份。GET 读(含"git 现在能不能提交"的 ok);POST 只写这一个仓库的 .git/config。
  gitIdentity: (path: string) => request<GitIdentity>('GET', `/api/git/identity?path=${encodeURIComponent(path)}`),
  gitSetIdentity: (path: string, name: string, email: string) =>
    request<GitIdentity>('POST', '/api/git/identity', { path, name, email }),
  gitStage: (path: string, files: string[], reset?: boolean) =>
    request<{ ok: boolean }>('POST', `/api/git/stage?op=${reset ? 'reset' : 'add'}`, { path, files }),
  gitCommit: (path: string, message: string, addAll: boolean) =>
    request<{ out: string }>('POST', '/api/git/commit', { path, message, addAll }),
  // remote 留空则走当前分支的上游配置(等价于裸 git push)。
  gitPush: (path: string, opt?: { remote?: string; branch?: string; setUpstream?: boolean }) =>
    request<{ out: string }>('POST', '/api/git/push', { path, ...opt }),
  gitPull: (path: string) => request<{ out: string }>('POST', '/api/git/pull', { path }),
  // 只更新远端跟踪引用(refs/remotes/*),不合并 —— 状态里的 ↓behind 靠它才有意义:
  // git status 不联网,而 pull 内部虽然也 fetch,但紧接着就合并掉了。remote 空 = 所有远端。
  gitFetch: (path: string, remote?: string) => request<{ out: string }>('POST', '/api/git/fetch', { path, remote }),
  // 远端管理。value:add/set-url 时是 URL,rename 时是新名字,remove 不用。
  gitRemote: (path: string, op: RemoteOp, name: string, value?: string) =>
    request<{ out: string }>('POST', '/api/git/remote', { path, op, name, value }),
  // 回填 git 交互认证的用户名/密码(连接已在 WS 中保持)。空值 = 取消。
  gitAuthAnswer: (token: string, opt?: { username?: string; password?: string; tokenOnly?: boolean; remember?: boolean; credential?: string }) =>
    request<{ ok: boolean; credential?: string; scope?: string; tokenOnly?: boolean }>('POST', '/api/git/auth/answer', { token, ...opt }),
  gitBranch: (path: string, op: string, name?: string, start?: string) =>
    request<{ out: string }>('POST', '/api/git/branch', { path, op, name, start }),
  gitStash: (path: string, op: string, message?: string) =>
    request<{ out: string }>('POST', '/api/git/stash', { path, op, message }),
  // 撤回改动。mode:worktree=丢弃工作区改动;all=暂存区与工作区一起回到 HEAD;
  // untracked=直接删除未跟踪文件(Git 里没有副本)。
  gitRestore: (path: string, files: string[], mode: RestoreMode) =>
    request<{ out: string }>('POST', '/api/git/restore', { path, files, mode }),
  // 回滚提交。op:revert=生成一个反向提交;abort=放弃卡在冲突里的 revert。
  gitRevert: (path: string, op: 'revert' | 'abort', hash?: string) =>
    request<{ out: string }>('POST', '/api/git/revert', { path, op, hash }),
  // ---- AI 配置切换 ----
  aiProviders: (app: AiApp) => request<AiProviderList>('GET', `/api/ai/providers?app=${app}`),
  aiProviderCreate: (p: AiProviderInput) => request<AiProvider>('POST', '/api/ai/provider', p),
  aiProviderUpdate: (p: AiProviderInput & { id: string }) => request<AiProvider>('PUT', '/api/ai/provider', p),
  aiProviderDelete: (app: AiApp, id: string) =>
    request<{ ok: boolean }>('DELETE', `/api/ai/provider?app=${app}&id=${encodeURIComponent(id)}`),
  aiSwitch: (app: AiApp, id: string) => request<{ ok: boolean }>('POST', '/api/ai/switch', { app, id }),
  aiModels: (b: { app: AiApp; baseUrl: string; apiKey: string }) =>
    request<{ models: string[] }>('POST', '/api/ai/models', b),
  aiExportUrl: () => '/api/ai/export',
  aiImport: (file: File) => {
    const fd = new FormData()
    fd.append('file', file)
    return fetch('/api/ai/import', { method: 'POST', body: fd, credentials: 'same-origin' })
  },
  // ---- 备份 ----
  backupJobs: () => request<BackupJob[]>('GET', '/api/backup/jobs'),
  backupSave: (j: Partial<BackupJob>) => request<BackupJob>('POST', '/api/backup/job', j),
  backupTestConnection: (j: Partial<BackupJob>, signal?: AbortSignal) =>
    request<{ ok: boolean; message: string }>('POST', '/api/backup/test', j, signal),
  backupDelete: (id: string) => request<{ ok: boolean }>('DELETE', `/api/backup/job?id=${encodeURIComponent(id)}`),
  // force=true:内容未变化也强制出一份快照(默认跳过相同内容)。
  backupRun: (id: string, force?: boolean) => request<{ started: boolean }>('POST',
    `/api/backup/run?id=${encodeURIComponent(id)}${force ? '&force=1' : ''}`),
  backupSnapshots: (id: string) => request<BackupSnapshot[]>('GET', `/api/backup/snapshots?id=${encodeURIComponent(id)}`),
  // 恢复是异步的:POST 只负责起头,进度看任务的 restoring / restoreErr。
  backupRestore: (id: string, snapshot?: string) =>
    request<{ started: boolean }>('POST', `/api/backup/restore?id=${encodeURIComponent(id)}`, { snapshot }),
  backupDownloadUrl: (id: string, snapshot: string) => `/api/backup/download?id=${encodeURIComponent(id)}&snapshot=${encodeURIComponent(snapshot)}`,

  pushStatus: () => request<PushStatus>('GET', '/api/push/status'),
  pushSubscribe: (sub: PushSubscriptionJSON) => request<{ ok: boolean }>('POST', '/api/push/subscribe', sub),
  pushUnsubscribe: (endpoint?: string) => request<{ ok: boolean; removed: number }>('POST', '/api/push/unsubscribe', { endpoint }),
  pushTest: () => request<{ ok: boolean; sent: number; failed: number }>('POST', '/api/push/test'),

  // ---- Agent 会话(DESIGN-AGENT.md;推送通道见 api/agent.ts) ----
  // 会话列表按工作区分页:不带参数 = 每个目录最近一页(后端默认 10 条);
  // 带 workspace+offset = 该目录更早的一页(分组里的"加载更多")。
  agentSessions: (p: { workspace?: string; offset?: number; limit?: number } = {}) => {
    const qs = new URLSearchParams()
    if (p.workspace) qs.set('workspace', p.workspace)
    if (p.offset) qs.set('offset', String(p.offset))
    if (p.limit) qs.set('limit', String(p.limit))
    const q = qs.toString()
    return request<AgentSession[]>('GET', `/api/agent/sessions${q ? `?${q}` : ''}`)
  },
  // CLI 不在服务器上时后端回 409,提示先装。resume = 要续聊的旧会话 id。
  agentSessionCreate: (b: { app: AgentApp; workspace: string; resume?: string; resumeExternal?: string; title?: string; permissionMode?: string; model?: string; effort?: string }) =>
    request<AgentSession>('POST', '/api/agent/sessions', b),
  // 某目录下指定 agent 的原生 CLI 会话(终端里跑过的也算),按修改时间倒序;
  // 挑一个经 agentSessionCreate 的 resumeExternal 恢复。
  agentResumable: (app: AgentApp, workspace: string) =>
    request<AgentResumableSession[]>('GET', `/api/agent/resumable?app=${app}&workspace=${encodeURIComponent(workspace)}`),
  // 历史拉取(返回一律升序):不带参数 = 最新一页;beforeSeq 往前翻"加载更早";
  // afterSeq 增量补差(WS 断线重连后找回丢的推送)。
  agentMessages: (id: string, opts: { afterSeq?: number; beforeSeq?: number; limit?: number } = {}) => {
    const qs = new URLSearchParams()
    if (opts.afterSeq) qs.set('afterSeq', String(opts.afterSeq))
    if (opts.beforeSeq) qs.set('beforeSeq', String(opts.beforeSeq))
    if (opts.limit) qs.set('limit', String(opts.limit))
    return request<AgentEvent[]>('GET', `/api/agent/sessions/${id}/messages?${qs.toString()}`)
  },
  // 返回落库事件(带 seq):本地即时追加,与 WS 推送按 seq 去重。
  agentSend: (id: string, text: string) =>
    request<AgentEvent>('POST', `/api/agent/sessions/${id}/messages`, { text }),
  // 排队消息(服务端持久化,页面退出不丢)。入队请求在会话恰好空闲时
  // 不排队直接发出:响应里区分两种结果(queued=true 已入队 / event=直发)。
  agentQueue: (id: string) => request<AgentQueuedMsg[]>('GET', `/api/agent/sessions/${id}/queue`),
  agentEnqueue: (id: string, text: string) =>
    request<{ queued: boolean; item: AgentQueuedMsg | null; event: AgentEvent | null }>(
      'POST', `/api/agent/sessions/${id}/queue`, { text }),
  // 撤回一条排队消息(发出前)。
  agentQueueCancel: (id: string, qid: number) =>
    request<{ ok: boolean }>('DELETE', `/api/agent/sessions/${id}/queue/${qid}`),
  agentInterrupt: (id: string) => request<{ ok: boolean }>('POST', `/api/agent/sessions/${id}/interrupt`),
  // session=true 即「本会话允许」:driver 记规则,同类请求后续自动放行。
  agentApprove: (id: string, reqId: string, allow: boolean, session = false) =>
    request<{ ok: boolean }>('POST', `/api/agent/sessions/${id}/approve`, { reqId, allow, session }),
  // 回答 agent 的提问;answers 缺省(null)= 取消。
  agentAnswer: (id: string, reqId: string, answers?: Record<string, string[]>) =>
    request<{ ok: boolean }>('POST', `/api/agent/sessions/${id}/answer`, { reqId, answers: answers ?? null }),
  // tool_result 图片块:落盘文件经这个端点取(Cookie 认同,<img src> 直连)。
  agentFileUrl: (id: string, name: string) => `/api/agent/sessions/${id}/files/${encodeURIComponent(name)}`,
  // Agent 生成文件/查看的本地图片:相对路径基于会话工作区,服务端检查目录边界。
  agentArtifactUrl: (id: string, path: string, inline = false, line?: number) =>
    `/api/agent/sessions/${encodeURIComponent(id)}/artifact?path=${encodeURIComponent(path)}${inline ? '&inline=1' : ''}${line ? `&line=${line}` : ''}`,
  agentArtifactRead: (id: string, path: string) =>
    requestText(`/api/agent/sessions/${encodeURIComponent(id)}/artifact?path=${encodeURIComponent(path)}&read=1`),
  agentArtifactDownloadUrl: (id: string, path: string) =>
    `/api/agent/sessions/${encodeURIComponent(id)}/artifact?path=${encodeURIComponent(path)}&download=1`,
  // 结束进程树;会话记录保留(历史可看、可续聊)。
  agentKill: (id: string) => request<{ ok: boolean }>('DELETE', `/api/agent/sessions/${id}`),
  // 彻底删除:进程(如在跑)、记录、消息、附件目录一起走。
  agentDelete: (id: string) => request<{ ok: boolean }>('POST', `/api/agent/sessions/${id}/delete`),
  agentSettings: (id: string, b: { model?: string; effort?: string; permissionMode?: string }) =>
    request<{ session: AgentSession; note: string }>('POST', `/api/agent/sessions/${id}/settings`, b),
  // 聊天附件:传到独立目录(不进工作区),返回落盘路径,由消息里 @路径 提及。
  agentUpload: async (id: string, file: File) => {
    const fd = new FormData()
    fd.append('file', file)
    const res = await fetch(`/api/agent/sessions/${id}/attachments`, {
      method: 'POST', body: fd, credentials: 'same-origin',
    })
    if (!res.ok) throw new Error(`上传失败(${res.status})`)
    return res.json() as Promise<{ path: string }>
  },
  agentCleanupStatus: () => request<AgentCleanupSettings>('GET', '/api/agent/cleanup'),
  agentCleanupRun: (days: number, dryRun: boolean) =>
    request<{ sessions: number; messages: number }>('POST', '/api/agent/cleanup', { days, dryRun }),
  agentCleanupSave: (days: number, auto: boolean) =>
    request<AgentCleanupSettings>('PUT', '/api/agent/cleanup', { days, auto }),
}

export type AgentApp = 'claude' | 'codex' | 'pi'

// 一条可恢复的 CLI 原生会话:id 是 external id(claude session id /
// codex thread id),创建时经 resumeExternal 传入;title 从转录提炼。
export interface AgentResumableSession {
  id: string
  title?: string
  app: AgentApp
  updatedAt: string
}

// AgentEvent 的 payload 按 kind 取形状(unknown 收窄交给视图)。
export interface AgentSession {
  id: string
  app: AgentApp
  workspace: string
  title?: string
  externalId?: string
  permissionMode: string
  model?: string
  effort?: string
  status: 'running' | 'idle' | 'dead'
  createdAt: string
  updatedAt: string
}

export interface AgentEvent {
  sessionId: string
  seq: number
  kind: string
  payload: unknown
  createdAt: string
}

// 一条排队消息:回合进行中发出的消息进服务端队列(页面退出不丢),
// 回合结束由服务端逐条放行,id 升序即入队顺序。
export interface AgentQueuedMsg {
  id: number
  text: string
  createdAt: string
}

export interface AgentToolCall {
  tool: string
  toolUseId?: string
  // 非空 = 子 agent(Task 工具)的内部工具调用:挂在父 Task 卡下当"过程"。
  parentToolUseId?: string
  args?: string
  result?: string
  // tool_result 里 image 块落盘后的文件名,取 /api/agent/sessions/{id}/files/{name}。
  images?: string[]
  state: 'running' | 'ok' | 'error'
  // 非空 = 子 agent 的叙述文本步(非工具调用):tool/args 为空,过程列表里
  // 渲染成消息行,详情按 markdown 渲染正文。
  text?: string
  // 非空 = 编辑类工具的标准 unified diff(pi 的 edit/replace_match/insert/
  // copy/move 由后端从结果 details.patch 回填),详情弹窗据此渲染改动。
  diff?: string
}

// parentToolUseId 非空 = 子 agent 的审批:driver 反查出的宿主 Task 调用 id,
// 前端据此把审批嵌进宿主卡,不再单开一张占主线。
export interface AgentPermissionReq { reqId: string; tool: string; args: string; parentToolUseId?: string }
export interface AgentPermissionResult { reqId: string; allow: boolean }
// 状态变化与订阅快照共用负载;快照没有 seq,turnStartedAt 是服务端保留的回合起点。
export interface AgentStatusPayload { state: 'running' | 'idle'; turnStartedAt?: number }
// KindReasoning 负载。durationMs 是服务端在思考段收尾时记下的实测跨度
// (首个 reasoning_delta → 完整思考块落库),前端直接用,不再按相邻事件的
// created_at 推算。老数据是裸字符串 payload,没有这个字段。
export interface AgentReasoning { text: string; durationMs?: number }
// KindStreamSnapshot 负载:订阅(重)连上时服务端补的直播快照 —— 当前生成块
// 已经流过的正文与思考(增量不落库,历史回放里没有)。thinkMs 是这段思考已经
// 进行的毫秒数,秒表起点据此续上,不必去猜"上一条持久化消息是什么时候"。
export interface AgentStreamSnapshot { text: string; think: string; thinkMs: number }
export interface AgentErrorPayload { message: string }
// KindUsage 负载:当前上下文占用 token(claude=input+cache;codex input 含缓存)。
// window 是真实上下文窗口(claude result 的 modelUsage 透传;0/缺省回落启发式)。
export interface AgentUsage {
  context: number
  output?: number
  cacheRead?: number
  model?: string
  window?: number
}

// KindSystemInfo 负载:api_error(过载/限流重试)、turn_duration(回合统计)、
// away_summary(离开期间的 recap)、task_notification(后台任务完成/Monitor
// 事件,status 是 completed/failed 等状态词,event 是 Monitor 事件的具体行)。
export interface AgentSystemInfo {
  type: 'api_error' | 'turn_duration' | 'away_summary' | 'task_notification'
  text?: string
  status?: string
  event?: string
  error?: string
  retry?: number
  maxRetry?: number
  durationMs?: number
  turns?: number
  costUsd?: number
}

// KindAskUser:agent 向用户的提问(claude AskUserQuestion / codex
// request_user_input 归一形状)。answers 键 = 问题 id,值 = 选项 label/文本。
// preview 是单选题选项的预览内容(markdown,官方客户端选中时旁边展示)。
export interface AgentAskUser {
  reqId: string
  blocking?: boolean
  questions: {
    id: string
    header?: string
    question: string
    multi?: boolean
    required?: boolean
    options?: { label: string; description?: string; preview?: string }[]
    placeholder?: string
    allowOther?: boolean
    secret?: boolean
    defaultAnswer?: string
  }[]
}

export interface AgentAskUserResult {
  reqId: string
  answers?: Record<string, string[]>
  cancelled?: boolean
}

// KindCompaction 负载:上下文压缩边界。Micro=微压缩(只裁缓存不清历史);
// preTokens 压缩前占用;tokensSaved 微压缩省下的量。
// phase='start' 是压缩进行中的瞬态(claude system/status),只驱动 StatusBar;
// failed 带失败原因。
export interface AgentCompaction {
  micro?: boolean
  trigger?: 'auto' | 'manual'
  preTokens?: number
  tokensSaved?: number
  phase?: 'start'
  failed?: boolean
  error?: string
}

export interface AgentCleanupSettings {
  days: number
  auto: boolean
  lastRun?: { sessions: number; messages: number }
  lastAt?: string
}

export interface PushSubscriptionJSON {
  endpoint: string
  keys: { p256dh: string; auth: string }
}

export interface PushStatus {
  vapidPublicKey: string
  count: number
  configured: boolean
  idleSeconds: number
}

export interface FsEntry {
  name: string
  path: string
  dir: boolean
  size: number
  mtime: string
  mode: string
  symlink: boolean
  target?: string
}

export interface FsSizeStats {
  size: number
  files: number
  dirs: number
}

export interface FsOp {
  op: 'mkdir' | 'touch' | 'rename' | 'copy' | 'move' | 'delete'
  path?: string
  from?: string
  to?: string
}

export interface FsSearchQuery {
  path: string
  q: string
  mode: 'name' | 'content'
  regex?: boolean
  caseSensitive?: boolean
  limit?: number
}

// col/len 是 JS 字符串下标(UTF-16 码元),可直接用于 text.slice。
export interface FsSearchMatch {
  col: number
  len: number
}

export interface FsSearchResult {
  path: string
  rel: string
  dir: boolean
  size: number
  line?: number
  text?: string
  matches?: FsSearchMatch[]
}

export interface FsSearchOutcome {
  results: FsSearchResult[]
  truncated: boolean
  scanned: number
}

// 压缩包预览:name 是包内相对路径(正斜杠)。
export interface FsArchiveEntry {
  name: string
  dir: boolean
  size: number
  mtime: string
}

export interface FsArchiveList {
  entries: FsArchiveEntry[]
  truncated: boolean
}

// ---- SQLite 预览 ----
// count = -1 表示行数未知(超大表 COUNT 超时,后端放弃)。
export interface FsSqliteTable {
  name: string
  count: number
}

export interface FsSqliteInfo {
  tables: FsSqliteTable[]
  userVersion: number
}

export interface FsSqliteColumn {
  name: string
  type?: string
}

// 单元格 JSON 值:number / boolean / string / null;"blob:" 前缀的 string 是二进制。
export type FsSqliteCell = number | boolean | string | null

export interface FsSqliteRows {
  columns: FsSqliteColumn[]
  rows: FsSqliteCell[][]
  total: number
}

export interface Workspace {
  id: string
  name: string
  path: string
  favorite: boolean
  sortOrder: number
  createdAt: string
}

// 新建工作区时"目录不存在、但可以建"的状态码。和 GIT_NO_IDENTITY 同一个 428 约定:
// 补齐前置条件(这里是建目录)之后把刚才那个请求原样重放。"存在但不是目录"是 400,
// 因为那个重试也没用。
export const WORKSPACE_DIR_MISSING = 428

// ProcInfo 一个进程的占用。cpu 是占整机的百分比(与 SysInfo.cpu.percent 同一把尺子)。
export interface ProcInfo {
  partial?: boolean
  pid: number
  ppid: number
  name: string
  cmd: string
  user: string
  state: string
  threads: number
  cpu: number
  memMB: number
  memPct: number
}

export interface PortBinding {
  protocol: string
  localAddress: string
  remoteAddress: string
  state: string
  pid: number
  name: string
  cmd: string
  user: string
}

export interface PortLookup {
  source: string
  limited?: boolean
  port: number
  bindings: PortBinding[]
  warning?: string
}

export interface ResourceLimit {
  state: 'unknown' | 'unlimited' | 'limited'
  value: number
  used?: number
  usedPct?: number
}

export interface SysInfo {
  limits?: {
    container: boolean
    cpu: ResourceLimit
    memory: ResourceLimit
    swap: ResourceLimit
    disk: ResourceLimit
    memorySwap?: ResourceLimit
  }
  port?: PortLookup
  portFiltered?: boolean
  cpu: { load: number; cores: number; percent: number }
  memory: { totalMB: number; usedMB: number; freeMB: number; usedPct: number }
  // swap 交换区(Windows 上是页面文件)。没配 swap 时整体为 0。
  swap: { totalMB: number; usedMB: number; freeMB: number; usedPct: number }
  disk: { totalGB: number; usedGB: number; freeGB: number; usedPct: number }
  // 这批百分比是用多长的窗口算出来的(毫秒)。
  sampleMs: number
  // 本平台能不能列进程(非 Linux/Windows 一律不能)。
  procSupported: boolean
  // 结束进程按钮可不可用:平台支持 + 服务不在只读模式。
  canKill: boolean
  // 结束进程只有强杀一条路(Windows),此时不提供"强制"选项,改在确认框里说明。
  killForceOnly: boolean
  // 裁剪前的进程总数。
  procTotal: number
  processes: ProcInfo[]
}

export interface RuntimeSettings {
  startupCommand: string
  terminalEnv: Record<string, string>
}

export interface StartupStatus {
  state: 'disabled' | 'readonly' | 'pending' | 'running' | 'succeeded' | 'failed'
  directory: string
  log: string
  error?: string
  exitCode?: number
  startedAt?: string
  finishedAt?: string
}

// TermLimitSupport 对应后端 terminal.Support。mode: cgroup2|rlimit|job|none。
export interface TermLimitSupport {
  memory: boolean
  cpu: boolean
  mode: string
  detail: string
  // cores 是"占整机 %"换算成核数的分母。
  cores: number
}


export interface GitRepo {
  dir: string
  root: string
  branch: string
  repo: boolean
  short: string
}

export interface GitEntry {
  raw: string
  x: string
  y: string
  path: string
  orig?: string
  kind: string
  // 该文件在所属分组那一侧的增/删行数(numstat);-1 = 二进制,0 = 统计不到(未跟踪),都不显示
  add?: number
  del?: number
}

export interface GitStatus {
  branch: string
  upstream?: string
  ahead: number
  behind: number
  staged: GitEntry[]
  unstaged: GitEntry[]
  untracked: GitEntry[]
  conflicted: GitEntry[]
  clean: boolean
  initial: boolean
  detached: boolean
  // 有一次 revert 卡在冲突里(REVERT_HEAD 还在)。
  reverting: boolean
}

// 撤回改动的范围,与后端 Service.Restore 的 mode 一一对应。
export type RestoreMode = 'worktree' | 'all' | 'untracked'

export interface GitCommit {
  hash: string
  short: string
  parents: string[]
  refs: string[]
  subject: string
  date: string
  author: string
  email: string
}

export interface GitLogOptions {
  ref?: string
  search?: string
  author?: string
}

export interface GitCommitAuthor {
  name: string
  email: string
}

export interface GitCommitFile {
  path: string
  orig?: string
  add: number
  del: number
  binary: boolean
}

export interface GitCommitDetail extends GitCommit {
  body: string
  files: GitCommitFile[]
}

export interface GitBranch {
  name: string
  current: boolean
  remote: boolean
  upstream?: string
  date?: string
  subject?: string
}

export interface GitBranchList {
  current: string
  local: GitBranch[]
  remote: GitBranch[]
}

export interface GitRemote {
  name: string
  url: string
}

// GitIdentity 提交身份。name/email 是生效值(仓库级没写就是继承来的),
// localName/localEmail 只看本仓库的 .git/config —— 据此告诉用户这份身份是不是自己设的。
// ok = git 现在拼得出提交身份,拼不出就提交不了。
export interface GitIdentity {
  name: string
  email: string
  ok: boolean
  localName: string
  localEmail: string
}

// 提交/回滚遇上"没配身份"时后端回的状态码,前端据此弹身份框而不是报错。
export const GIT_NO_IDENTITY = 428

// git init 时"这个目录已经在一个仓库里了"的状态码。和 400 分开是为了让前端能说
// "刷新就能看到仓库"而不是"操作失败" —— 屏幕上那个"不是仓库"的空状态过期了而已。
export const GIT_ALREADY_REPO = 409

// 远端管理的操作,与后端 Service.RemoteOp 的 op 一一对应。
export type RemoteOp = 'add' | 'remove' | 'rename' | 'set-url'

export type AiApp = 'claude' | 'codex' | 'pi'

// AiProvider.config 就是要落到真实配置文件里的内容:claude 存 settings.json 本身,
// codex 存 { auth, config }(config 是 config.toml 全文),pi 存 { auth, models }
// (分别写回 ~/.pi/agent/auth.json 与 models.json)。
export interface AiProvider {
  id: string
  app: AiApp
  name: string
  category: string
  websiteUrl: string
  config: unknown
  isCurrent: boolean
  createdAt: string
  updatedAt: string
}

export interface AiProviderInput {
  app: AiApp
  name: string
  category?: string
  websiteUrl?: string
  config: unknown
}

export interface AiProviderList {
  app: AiApp
  current: string
  providers: AiProvider[]
}

export interface BackupS3Config {
  endpoint: string
  region: string
  bucket: string
  prefix: string
  accessKeyId: string
  secretAccessKey: string
  sessionToken: string
}

export interface BackupJob {
  id: string
  name: string
  sourceDir: string
  storageType: 'webdav' | 's3'
  s3: BackupS3Config
  webdavUrl: string
  webdavUser: string
  webdavPass: string
  schedule: string
  excludes: string[]
  retention: number
  autoRestore: boolean
  enabled: boolean
  createdAt: string
  nextRun?: string
  lastRun?: string
  lastOk?: boolean
  lastSkipped?: boolean
  lastErr?: string
  running?: boolean
  progress?: string
  restoring?: boolean
  restoreErr?: string
}

export interface BackupSnapshot {
  name: string
  size: number
}
