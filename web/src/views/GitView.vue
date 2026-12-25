<script setup lang="ts">
// Git 视图:状态/暂存/分文件 diff/提交/分支切换/选远端推送/图形提交历史。
// 仓库路径 = 当前工作区。
import { ref, computed, onMounted, onUnmounted, watch, h } from 'vue'
import {
  NButton, NIcon, NInput, NEmpty, NSpin, NModal,
  NSelect, NCheckbox, NForm, NFormItem, NTag, NTabs, NTabPane,
  useMessage, useDialog,
} from 'naive-ui'
import {
  GitCompareOutline, GitCommitOutline, GitBranchOutline, CloudUploadOutline, CloudDownloadOutline,
  TrashOutline, CheckmarkOutline, ChevronDownOutline, ChevronForwardOutline,
  ArrowUndoOutline, SyncOutline, GitNetworkOutline, SaveOutline,
} from '@vicons/ionicons5'
import {
  api, ApiError, GIT_NO_IDENTITY, GIT_ALREADY_REPO, type GitStatus, type GitEntry, type GitCommit, type GitRepo,
  type GitBranch, type GitBranchList, type GitRemote, type RestoreMode, type GitIdentity,
} from '@/api/client'
import { GitAuthClient } from '@/api/gitAuth'
import { getGitCredential, saveGitCredential, removeGitCredential, type SavedGitCredential } from '@/utils/gitCredentials'
import { useWorkspaceStore } from '@/stores/workspace'
import { parseDiff, type DiffBlock } from '@/utils/diff'
import GitHistoryPanel from '@/components/GitHistoryPanel.vue'
import { GIT_LOG_PAGE, type GitHistoryState } from '@/utils/gitHistory'
import { useRoute, useRouter } from 'vue-router'

const message = useMessage()
const dialog = useDialog()
const router = useRouter()
const route = useRoute()
const store = useWorkspaceStore()
const repo = ref<GitRepo | null>(null)
const status = ref<GitStatus | null>(null)
const loading = ref(false)
const repoPath = ref('/')
const historyRevision = ref(0)
const historyInitialState = ref<GitHistoryState>()
let repoRequest = 0

// 一级列表:一次展示工作区/暂存区的全部文件;点行进二级页。
const showDiff = ref(false)
const diffScope = ref('worktree')
const diffFiles = ref<DiffBlock[]>([])
// 改动 / 提交历史。受控是为了从二级页返回时能连同弹窗一起切回原来那一栏。
const activeTab = ref('changes')

// 未跟踪文件没有 diff(git diff 不看它们),点开直接进二级页并默认切到"文件"视图。
function openUntracked(e: GitEntry) {
  goFile('untracked', e.path)
}

// git 输出是多行命令日志,naive dialog 的字符串内容会渲染成 <p> 折掉换行,
// 所以包一层 <pre> 走 render 函数。dialog 渲染在 body 上,样式放非 scoped 块。
function showOutDialog(title: string, out: string) {
  dialog.info({ title, content: () => h('pre', { class: 'git-out-dialog' }, out) })
}

const commitMsg = ref('')
const commitModal = ref(false)
// 提交时是否先 git add -A 暂存全部改动(含未跟踪)。默认开,省去先到改动页
// "全部暂存"再回来提交的一步;勾选与否直接决定提交用 addAll。
const commitStageAll = ref(true)

const showBranch = ref(false)
const branches = ref<GitBranchList | null>(null)
const branchName = ref('')
const branchStart = ref('')

const showPush = ref(false)
const remotes = ref<GitRemote[]>([])
const pushRemote = ref<string | null>(null)
const pushBranch = ref('')
const pushUpstream = ref(false)
const pushing = ref(false)
const pulling = ref(false)
const fetching = ref(false)

// 远端管理:行内编辑,每个远端一份可改的名字/地址副本,按原名字做 key。
// 存副本而不是直接改 remotes,是为了跟原值比出该跑 rename 还是 set-url(或两个都跑)。
const showRemote = ref(false)
const remoteBusy = ref(false)
const remoteEdits = ref<Record<string, { name: string; url: string }>>({})
const newRemoteName = ref('')
const newRemoteUrl = ref('')

// git 交互认证:远端要求账号密码时,WS 推 ask 事件 → 打开独立顶层弹窗 →
// 用户填用户名/密码 → POST answer 回填,放行被阻塞的 push/pull。
const askModal = ref(false)
const askToken = ref('')
const askPrompt = ref('')
const askUsername = ref('')
const askPassword = ref('')
const askScope = ref('')
const askMode = ref<'password' | 'token'>('password')
const askRemember = ref(false)
const askSaved = ref<SavedGitCredential | null>(null)
const askUseSaved = ref(false)
const askSubmitting = ref(false)
const askValid = computed(() => askUseSaved.value ? !!askSaved.value
  : !!askPassword.value && (askMode.value === 'token' || !!askUsername.value.trim()))

const askClient = new GitAuthClient((e) => {
  if (e.type !== 'ask') return
  const ask = e.ask
  askToken.value = ask.token
  askPrompt.value = ask.prompt
  askScope.value = ask.scope
  askUsername.value = ask.username
  askPassword.value = ''
  askSaved.value = getGitCredential(ask.scope)
  askUseSaved.value = !!askSaved.value
  askRemember.value = !!askSaved.value
  askMode.value = askSaved.value?.tokenOnly ? 'token' : 'password'
  askModal.value = true
})
async function submitAsk() {
  if (!askValid.value || askSubmitting.value) return
  const token = askToken.value
  const scope = askScope.value
  const remember = askRemember.value
  const usingSaved = askUseSaved.value
  askSubmitting.value = true
  try {
    const res = await api.gitAuthAnswer(token, {
      ...(usingSaved ? { credential: askSaved.value!.credential } : {
        username: askUsername.value, password: askPassword.value, tokenOnly: askMode.value === 'token',
      }),
      remember,
    })
    try {
      if (remember && res.credential && res.scope === scope) {
        saveGitCredential(scope, { credential: res.credential, tokenOnly: !!res.tokenOnly })
      } else if (!remember && scope) removeGitCredential(scope)
    } catch { message.warning('本次凭据已提交,但浏览器保存设置失败') }
    if (askToken.value === token) {
      askModal.value = false
      askPassword.value = ''
      askUsername.value = ''
    }
  } catch (e: any) {
    if (askToken.value === token && usingSaved && e instanceof ApiError && e.status === 400) {
      askUseSaved.value = false
    }
    message.error(e?.message || '提交认证失败')
  } finally {
    askSubmitting.value = false
  }
}
function forgetAskCredential() {
  try {
    removeGitCredential(askScope.value)
    askSaved.value = null
    askUseSaved.value = false
    askRemember.value = false
    message.success('已清除保存的凭据')
  } catch { message.error('清除保存的凭据失败') }
}
async function cancelAsk() {
  if (askSubmitting.value) return
  askModal.value = false
  askPassword.value = ''
  askUsername.value = ''
  try {
    await api.gitAuthAnswer(askToken.value)
  } catch { /* ignore */ }
}

// ---- 提交身份(user.name / user.email)----
// git 没身份就不肯提交,它给的解法是去敲 git config —— 这里没有终端可敲,所以后端在
// 提交/回滚之前先问一句,拼不出身份就回 428,前端弹这个框让人填,填完把刚才那步重放。
// 只写当前仓库的 .git/config:同一台机器上不同仓库用不同身份是常事,替用户改全局
// 等于动了他所有仓库的默认值。
const idModal = ref(false)
const idName = ref('')
const idEmail = ref('')
const idSaving = ref(false)
const idInherited = ref(false)
// 填完身份后要重放的那一步(提交 / 回滚某个提交)。
let idRetry: (() => Promise<void>) | null = null

// 提交弹窗里显示"这次会署谁的名",顺带给一个改的入口 —— 否则填错一次(比如邮箱打错)
// 之后就只能回终端敲 git config 了。null = 还没读到/读失败,那一行就不显示。
const commitIdent = ref<GitIdentity | null>(null)

const idValid = computed(() => {
  const e = idEmail.value.trim()
  return !!idName.value.trim() && e.includes('@') && !e.includes(' ')
})

// 428 之外的错误照常往外抛,交给各自的 catch 报错。
function isNoIdentity(e: unknown) {
  return e instanceof ApiError && e.status === GIT_NO_IDENTITY
}

function openCommit() {
  commitModal.value = true
  // 不 await:提交信息立刻就能开始打,身份那行晚一点出来无妨。
  api.gitIdentity(repoPath.value)
    .then((id) => { commitIdent.value = id })
    .catch(() => { commitIdent.value = null })
}

// 弹身份框。retry 是补好身份后要重放的动作(从提交/回滚被 428 挡下来时传);
// 不传就是用户自己点"修改"来改身份的,保存完就结束。
// 输入框预填当前生效值:多半是继承来的那份(比如全局设了名字但没设邮箱),
// 用户只要补上缺的一格就行,不用两个都重打一遍。
async function askIdentity(retry?: () => Promise<void>) {
  idRetry = retry ?? null
  idName.value = ''
  idEmail.value = ''
  idInherited.value = false
  try {
    const id = await api.gitIdentity(repoPath.value)
    commitIdent.value = id
    idName.value = id.name
    idEmail.value = id.email
    idInherited.value = !id.localName && !id.localEmail && !!(id.name || id.email)
  } catch { /* 读不到就让用户从空白填起 */ }
  idModal.value = true
}

async function saveIdentity() {
  if (!idValid.value) return
  idSaving.value = true
  try {
    const id = await api.gitSetIdentity(repoPath.value, idName.value, idEmail.value)
    commitIdent.value = id
    idModal.value = false
    message.success('已保存到当前仓库')
    const retry = idRetry
    idRetry = null
    // 写进去了但 git 还是拼不出身份(极少见:服务进程里 GIT_COMMITTER_NAME 之类被设成了空串,
    // 环境变量优先于配置)。这时重放只会再弹一次这个框,不如直接说清楚。
    if (!id.ok) {
      message.warning('身份已写入,但 Git 仍无法用它提交,请检查服务进程的 GIT_* 环境变量')
      return
    }
    if (retry) await retry()
  } catch (e: any) {
    message.error(e?.message || '保存失败')
  } finally {
    idSaving.value = false
  }
}

function cancelIdentity() {
  idModal.value = false
  idRetry = null
}

async function load() {
  const request = ++repoRequest
  const path = repoPath.value
  loading.value = true
  try {
    // 非仓库时 status 会 400,但 repo 的正常结果不能被盖掉。历史由图形面板独立加载。
    const [r, st] = await Promise.allSettled([
      api.gitRepo(path),
      api.gitStatus(path),
    ])
    if (request !== repoRequest) return
    if (r.status === 'rejected') throw r.reason
    repo.value = r.value
    if (!r.value.repo) {
      status.value = null
      return
    }
    if (st.status === 'rejected') throw st.reason
    status.value = st.value
    historyRevision.value++
  } catch (e: any) {
    if (request !== repoRequest) return
    repo.value = null
    message.error(e?.message || 'Git 加载失败')
  } finally {
    if (request === repoRequest) loading.value = false
  }
}

// 刷新状态并通知历史面板更新,保留它的筛选、选中项和已加载页数。
async function reload() {
  const path = repoPath.value
  const next = await api.gitStatus(path)
  if (path !== repoPath.value) return
  status.value = next
  historyRevision.value++
}

// ---- 初始化仓库(git init)----
// 当前工作区还不是仓库时,空状态里给一个按钮:否则想开始用版本控制就得先去终端敲一遍
// git init,而这个页面存在的意义本来就是不用开终端。
//
// 固定使用当前选中的工作区根目录,不受文件页浏览到的子目录影响。
// 确认时锁定目标,避免弹窗打开后切换工作区导致初始化另一个未确认的目录。
const initing = ref(false)

function askInit() {
  const path = repoPath.value
  dialog.warning({
    title: '初始化 Git 仓库',
    content: `将在当前工作区根目录「${path}」执行 git init,`
      + '只创建 .git 元数据,不额外新建项目子目录(初始分支名跟随服务器的 init.defaultBranch)。',
    positiveText: '初始化',
    negativeText: '取消',
    onPositiveClick: () => doInit(path),
  })
}

async function doInit(path = repoPath.value) {
  if (initing.value || cloning.value) return
  if (path !== store.currentPath) {
    message.warning('工作区已切换,请重新确认初始化目录')
    return
  }
  initing.value = true
  try {
    const r = await api.gitInit(path)
    message.success(`已初始化,当前分支 ${r.branch || '未知'}`)
    // 重新走一遍 load:空仓库的 status/log 都能正常返回,拉完这个空状态就换成正常界面。
    if (path === repoPath.value) await load()
  } catch (e: any) {
    // 409:这个目录(或它的某个上级)已经是仓库了 —— 说明屏幕上这个空状态是过期的,
    // 报错没意义,重新加载一次就能看到仓库。
    if (e instanceof ApiError && e.status === GIT_ALREADY_REPO) {
      message.info('这个目录已经在一个 Git 仓库里了')
      if (path === repoPath.value) await load()
      return
    }
    if (e instanceof ApiError && e.status === 403) {
      message.error('服务以只读模式启动,不能初始化仓库')
      return
    }
    message.error(e?.message || '初始化失败')
  } finally {
    initing.value = false
  }
}

// ---- 克隆远程仓库(git clone)----
// 和"初始化"并列的另一个入口:不是所有人都从零开始,更多时候是想把一个已有的远端仓库拉下来。
// 克隆目标固定为当前选中的工作区根目录,不读取文件页的 lastDir,不拼仓库名子目录。
// 打开弹窗时锁定工作区和完整路径,提交前再确认选择没有变化。
// 目录必须为空(git clone 到 . 的硬性要求),否则拒绝而不是另选子目录或覆盖已有文件。
const cloneModal = ref(false)
const cloneUrl = ref('')
const cloneTarget = ref<{ id: string; path: string } | null>(null)
const cloning = ref(false)
const cloneValid = computed(() => !!cloneTarget.value && cloneUrl.value.trim().length > 0)

function askClone() {
  if (cloning.value || initing.value) return
  const ws = store.current
  if (!ws) {
    message.warning('请先在工作区页选择要克隆到的工作区')
    return
  }
  cloneTarget.value = { id: ws.id, path: ws.path }
  cloneUrl.value = ''
  cloneModal.value = true
}

function cancelClone() {
  if (cloning.value) return
  cloneModal.value = false
  cloneTarget.value = null
}

async function doClone() {
  if (cloning.value || initing.value || !cloneValid.value) return
  const target = cloneTarget.value!
  const path = target.path
  if (target.id !== store.currentId || path !== store.currentPath) {
    message.warning('工作区已切换,请重新打开克隆窗口确认目标目录')
    cancelClone()
    return
  }
  cloning.value = true
  try {
    const r = await api.gitClone(path, cloneUrl.value.trim())
    cloneModal.value = false
    message.success(`已克隆到「${path}」,当前分支 ${r.branch || '未知'}`)
    // 同 doInit:重新走一遍 load,克隆出来的仓库立刻按正常界面显示。
    if (path === repoPath.value) await load()
  } catch (e: any) {
    // 409:这个目录(或它的某个上级)已经是仓库了 —— 屏幕上这个空状态是过期的,
    // 报错没意义,重新加载一次就能看到仓库。
    if (e instanceof ApiError && e.status === GIT_ALREADY_REPO) {
      cloneModal.value = false
      message.info('这个目录已经在一个 Git 仓库里了')
      if (path === repoPath.value) await load()
      return
    }
    if (e instanceof ApiError && e.status === 400 && e.message.trim() === 'directory not empty') {
      message.error(`工作区根目录「${path}」必须为空;不会改为克隆到子目录或覆盖已有文件`)
      return
    }
    if (e instanceof ApiError && e.status === 403) {
      message.error('服务以只读模式启动,不能克隆仓库')
      return
    }
    message.error(e?.message || '克隆失败')
  } finally {
    cloning.value = false
    if (!cloneModal.value) cloneTarget.value = null
  }
}

async function stageFiles(entries: GitEntry[], reset = false) {
  try {
    await api.gitStage(repoPath.value, entries.map(e => e.path), reset)
    await reload()
  } catch (e: any) {
    message.error(e?.message || '操作失败')
  }
}

// ---- 撤回改动(restore)----
// 丢弃的内容 git 里没有副本,所以按两道确认走:第一道讲清影响范围,第二道再点一次。
const RESTORE_TEXT: Record<RestoreMode, { verb: string; scope: string; done: string }> = {
  worktree: { verb: '撤回', scope: '将丢弃工作区里的修改,回到已暂存的内容。', done: '已撤回' },
  all: { verb: '撤回', scope: '将同时丢弃暂存区与工作区的修改,回到 HEAD 的内容。', done: '已撤回' },
  untracked: { verb: '删除', scope: '从未提交过的内容,撤回等于直接删除,git 里没有副本可还原。', done: '已删除' },
}

// 重命名要连原路径一起还原,否则只会删掉新文件而不把旧文件找回来。
function restorePaths(e: GitEntry): string[] {
  return e.orig ? [e.orig, e.path] : [e.path]
}

function restoreEntry(e: GitEntry, mode: RestoreMode) {
  restoreFiles([e], mode, e.path)
}

// 整组撤回:和单文件走同一条两道确认,只是描述换成"这一组多少个文件"。
function restoreGroup(entries: GitEntry[], mode: RestoreMode, label: string) {
  if (!entries.length) return
  restoreFiles(entries, mode, `${label}的 ${entries.length} 个文件`)
}

function restoreFiles(entries: GitEntry[], mode: RestoreMode, label: string) {
  const t = RESTORE_TEXT[mode]
  dialog.warning({
    title: `${t.verb}改动`,
    content: `${label} — ${t.scope}`,
    positiveText: '继续',
    negativeText: '取消',
    onPositiveClick: () => { confirmRestore(entries, mode, label) },
  })
}

// 第二道确认:用 error 型弹窗把"不可恢复"再强调一次。
function confirmRestore(entries: GitEntry[], mode: RestoreMode, label: string) {
  const t = RESTORE_TEXT[mode]
  dialog.error({
    title: '再次确认',
    content: `确定${t.verb} ${label}?此操作不可撤销。`,
    positiveText: `确定${t.verb}`,
    negativeText: '返回',
    onPositiveClick: async () => {
      try {
        await api.gitRestore(repoPath.value, entries.flatMap(restorePaths), mode)
        message.success(t.done)
        await reload()
      } catch (err: any) {
        message.error(err?.message || `${t.verb}失败`)
      }
    },
  })
}

// ---- 回滚提交(revert)----
// revert 生成一个反向提交,不改写历史;冲突时留在 REVERT_HEAD 状态,由"放弃回滚"收尾。
function revertCommit(c: GitCommit) {
  dialog.warning({
    title: '回滚提交',
    content: `将生成一个反向提交来抵消 ${c.short}(${c.subject}),原提交仍留在历史里。`,
    positiveText: '回滚',
    negativeText: '取消',
    onPositiveClick: () => runRevert(c),
  })
}

// 单独抽出来是为了能在补完身份后原样重放一次(revert 也要提交,同样缺身份就做不了)。
async function runRevert(c: GitCommit) {
  try {
    const res = await api.gitRevert(repoPath.value, 'revert', c.hash)
    message.success('已回滚')
    if (res.out.trim()) showOutDialog('回滚结果', res.out)
    await reload()
  } catch (e: any) {
    if (isNoIdentity(e)) {
      await askIdentity(() => runRevert(c))
      return
    }
    message.error(e?.message || '回滚失败,可能有冲突需要先解决')
    await reload()
  }
}

function abortRevert() {
  dialog.warning({
    title: '放弃回滚',
    content: '回到 revert 之前的状态,已解决的冲突改动会一起丢弃。',
    positiveText: '放弃回滚',
    negativeText: '取消',
    onPositiveClick: async () => {
      try {
        await api.gitRevert(repoPath.value, 'abort')
        message.success('已放弃回滚')
        await reload()
      } catch (e: any) {
        message.error(e?.message || '操作失败')
      }
    },
  })
}
const diffTitle = computed(() => {
  return diffScope.value === 'staged' ? '已暂存改动' : '工作区改动'
})

// numstatOf 改动行右侧的 +N -N。后端给的口径:暂存行是 HEAD→索引的量,工作区行是
// 索引→工作区的量,正好对得上各自的"查看"弹窗。二进制(-1)和未跟踪(0)不算数,不显示;
// 纯改名/清空暂存的全 0 也不显示 —— 一个孤零零的 +0 没有信息量。
function numstatOf(e: GitEntry): string {
  const a = e.add ?? 0
  const d = e.del ?? 0
  if (a <= 0 && d <= 0) return ''
  return `${a > 0 ? `+${a} ` : ''}${d > 0 ? `-${d}` : ''}`
}

// 跳二级页看某个文件的差异/全文。scope: worktree|staged|commit|untracked。
// 路由没有 keep-alive,返回时本页会整体重建,弹窗状态会丢。所以离开前把"当前开着哪个列表"
// 写回 /git 这条历史记录的 query,返回时恢复文件列表或历史面板。
async function goFile(scope: string, file: string, ref?: string, history?: GitHistoryState) {
  const back: Record<string, string> = {}
  if (history) {
    back.history = history.selectedHash
    back.n = String(history.limit)
    back.scroll = String(history.scrollTop)
    if (history.search) back.search = history.search
    if (history.branch) back.branch = history.branch
    if (history.author) back.author = history.author
  } else if (showDiff.value) {
    back.diff = diffScope.value
  }
  showDiff.value = false
  if (Object.keys(back).length || route.query.diff || route.query.history) {
    await router.replace({ path: '/git', query: back })
  }
  router.push({
    path: '/git/file',
    query: {
      path: repoPath.value,
      scope: scope,
      file: file,
      root: repo.value?.root || '',
      ...(ref ? { ref } : {}),
    },
  })
}

function openHistoryFile(file: string, commit: GitCommit, state: GitHistoryState) {
  goFile('commit', file, commit.hash, state)
}

// 一级:打开某 scope 的文件列表(仅列表,点某行再进二级页)。
async function viewDiff(scope: string) {
  diffScope.value = scope
  activeTab.value = 'changes'
  try {
    diffFiles.value = parseDiff(await api.gitDiff(repoPath.value, scope))
    showDiff.value = true
  } catch (e: any) {
    message.error(e?.message || '读取 diff 失败')
  }
}

async function doCommit() {
  if (!commitMsg.value.trim()) return
  try {
    await api.gitCommit(repoPath.value, commitMsg.value, commitStageAll.value)
    commitMsg.value = ''
    commitModal.value = false
    message.success('已提交')
    await reload()
  } catch (e: any) {
    // 缺身份:留着提交信息和这个弹窗别关,填完身份直接重放提交,用户不用重打一遍。
    if (isNoIdentity(e)) {
      await askIdentity(doCommit)
      return
    }
    message.error(e?.message || '提交失败')
  }
}

async function openPush() {
  showPush.value = true
  pushBranch.value = status.value?.branch || repo.value?.branch || ''
  // 没有上游时默认带 -u,否则首次推送会被 git 拒绝。
  pushUpstream.value = !status.value?.upstream
  try {
    // 走 loadRemotes 而不是直接赋 remotes:远端弹窗的行内编辑副本按 remotes 的名字取,
    // 两边必须同时更新,否则它那边会读到不存在的键。
    await loadRemotes()
    if (!pushRemote.value) {
      pushRemote.value = remotes.value.find((r) => r.name === 'origin')?.name
        ?? remotes.value[0]?.name ?? null
    }
  } catch (e: any) {
    message.error(e?.message || '读取远端失败')
  }
}

async function doPush() {
  pushing.value = true
  try {
    const res = await api.gitPush(repoPath.value, {
      remote: pushRemote.value || undefined,
      branch: pushBranch.value.trim() || undefined,
      setUpstream: pushUpstream.value,
    })
    showPush.value = false
    message.success('已推送')
    // git push 的进度走 stderr,out 常常是空的。
    if (res.out.trim()) showOutDialog('推送结果', res.out)
    await reload()
  } catch (e: any) {
    message.error(e?.message || '推送失败')
  } finally {
    pushing.value = false
  }
}
async function doPull() {
  pulling.value = true
  try {
    const res = await api.gitPull(repoPath.value)
    message.success('已拉取')
    if (res.out.trim()) showOutDialog('拉取结果', res.out)
    await load()
  } catch (e: any) {
    message.error(e?.message || '拉取失败')
  } finally {
    pulling.value = false
  }
}
async function doFetch() {
  fetching.value = true
  try {
    const res = await api.gitFetch(repoPath.value)
    await reload()
    // fetch 的进度全在 stderr,out 基本是空的;真正的结果是刷新后的 ↓behind。
    const b = status.value?.behind ?? 0
    message.success(b > 0 ? `已获取,落后 ${b} 个提交` : '已获取,没有新提交')
    if (res.out.trim()) showOutDialog('获取结果', res.out)
  } catch (e: any) {
    message.error(e?.message || '获取失败')
  } finally {
    fetching.value = false
  }
}

// ---- 远端管理 ----
async function loadRemotes() {
  remotes.value = await api.gitRemotes(repoPath.value)
  remoteEdits.value = Object.fromEntries(
    remotes.value.map((r) => [r.name, { name: r.name, url: r.url }]))
}

async function openRemote() {
  showRemote.value = true
  try {
    await loadRemotes()
  } catch (e: any) {
    message.error(e?.message || '读取远端失败')
  }
}

// 改过名字或地址才让保存钮亮起来。
function remoteDirty(r: GitRemote) {
  const ed = remoteEdits.value[r.name]
  if (!ed) return false
  const name = ed.name.trim()
  const url = ed.url.trim()
  return Boolean(name) && Boolean(url) && (name !== r.name || url !== r.url)
}

// 保存一行:改名和改地址是 git 里两条命令,按需各跑一次。
// 顺序不能反 —— 先 rename,set-url 就得用新名字了。
async function saveRemote(r: GitRemote) {
  const ed = remoteEdits.value[r.name]
  if (!ed || !remoteDirty(r)) return
  const name = ed.name.trim()
  const url = ed.url.trim()
  remoteBusy.value = true
  try {
    if (name !== r.name) await api.gitRemote(repoPath.value, 'rename', r.name, name)
    if (url !== r.url) await api.gitRemote(repoPath.value, 'set-url', name, url)
    message.success('已保存')
    await loadRemotes()
    await reload() // 改名会带着上游一起改,状态栏那行要跟着刷
  } catch (e: any) {
    message.error(e?.message || '保存失败')
    await loadRemotes() // 可能 rename 成了、set-url 没成,重读一遍免得界面说谎
  } finally {
    remoteBusy.value = false
  }
}

async function addRemote() {
  const name = newRemoteName.value.trim()
  const url = newRemoteUrl.value.trim()
  if (!name || !url) return
  remoteBusy.value = true
  try {
    await api.gitRemote(repoPath.value, 'add', name, url)
    newRemoteName.value = ''
    newRemoteUrl.value = ''
    message.success('已添加')
    await loadRemotes()
  } catch (e: any) {
    message.error(e?.message || '添加失败')
  } finally {
    remoteBusy.value = false
  }
}

// 删远端只动本地配置(不碰远端服务器上的东西),一道确认够了;
// 但要说清连带影响:跟踪它的分支会失去上游。
function deleteRemote(r: GitRemote) {
  dialog.warning({
    title: '删除远端',
    content: `确定删除远端 ${r.name}(${r.url})?本地跟踪它的分支会失去上游,远端仓库本身不受影响。`,
    positiveText: '删除',
    negativeText: '取消',
    onPositiveClick: async () => {
      try {
        await api.gitRemote(repoPath.value, 'remove', r.name)
        message.success('已删除')
        if (pushRemote.value === r.name) pushRemote.value = null
        await loadRemotes()
        await reload()
      } catch (e: any) {
        message.error(e?.message || '删除失败')
      }
    },
  })
}

async function openBranch() {
  showBranch.value = true
  try {
    branches.value = await api.gitBranches(repoPath.value)
  } catch (e: any) {
    message.error(e?.message || '读取分支失败')
  }
}

async function switchBranch(b: GitBranch) {
  if (b.current) return
  let op = 'switch'
  let target = b.name
  if (b.remote) {
    const local = b.name.slice(b.name.indexOf('/') + 1)
    if (branches.value?.local.some((l) => l.name === local)) {
      target = local
    } else {
      // 本地还没有对应分支:--track 建一个同名分支跟踪它。
      op = 'track'
    }
  }
  try {
    await api.gitBranch(repoPath.value, op, target)
    showBranch.value = false
    message.success('已切换分支')
    await load()
  } catch (e: any) {
    message.error(e?.message || '切换失败')
  }
}

async function createBranch() {
  const name = branchName.value.trim()
  if (!name) return
  try {
    await api.gitBranch(repoPath.value, 'create', name, branchStart.value.trim() || undefined)
    branchName.value = ''
    branchStart.value = ''
    // 还没有提交时,后端是把当前那个"还没出生"的分支改了名(分支在没有提交时无处可指),
    // 所以这里说的是改名而不是新建 —— 免得用户回头在列表里找那个"新分支"却什么都看不到。
    message.success(status.value?.initial ? `已改用分支 ${name}` : '已创建分支')
    branches.value = await api.gitBranches(repoPath.value)
    // 空仓库那条会换掉当前分支,顶部那个分支标签得跟着变。
    await reload()
  } catch (e: any) {
    message.error(e?.message || '创建失败')
  }
}

function deleteBranch(b: GitBranch) {
  dialog.warning({
    title: '删除分支',
    content: `确定删除本地分支 ${b.name}?未合并的提交会丢失。`,
    positiveText: '删除',
    negativeText: '取消',
    onPositiveClick: async () => {
      try {
        await api.gitBranch(repoPath.value, 'delete', b.name)
        message.success('已删除')
        branches.value = await api.gitBranches(repoPath.value)
        await reload()
      } catch (e: any) {
        message.error(e?.message || '删除失败')
      }
    },
  })
}

// 从文件页返回:历史面板恢复筛选/选中/分页/滚动,工作区仍恢复原来的文件弹窗。
async function restoreList() {
  const scope = route.query.diff
  const queryText = (key: string) => typeof route.query[key] === 'string' ? route.query[key] as string : ''
  // 同时兼容改版前写入的 diff=commit 返回记录。
  const hash = queryText('history') || (scope === 'commit' ? queryText('ref') : '')
  if (hash) {
    historyInitialState.value = {
      search: queryText('search'), branch: queryText('branch'), author: queryText('author'), selectedHash: hash,
      limit: Math.max(GIT_LOG_PAGE, Number(queryText('n')) || GIT_LOG_PAGE),
      scrollTop: Math.max(0, Number(queryText('scroll')) || 0),
    }
    activeTab.value = 'log'
    await router.replace({ path: '/git' })
    return
  }
  if (typeof scope !== 'string' || !scope) return
  await router.replace({ path: '/git' })
  if (scope !== 'commit') await viewDiff(scope)
}

onMounted(async () => {
  await store.ensure()
  repoPath.value = store.currentPath
  await load()
  await restoreList()
  // git 认证长连接:远端要求账号密码时在此收到 ask 事件并弹窗。
  askClient.connect()
})
onUnmounted(() => { repoRequest++; askClient.close() })
// 跟随工作区切换。
watch(() => store.currentPath, (p) => {
  repoPath.value = p
  // 身份是跟着仓库走的,换了仓库先清掉,别把上一个仓库的署名显示在这一个上。
  commitIdent.value = null
  historyInitialState.value = undefined
  showDiff.value = false
  load()
})
</script>

<template>
  <div class="page-content">
    <div class="git-header">
      <div class="git-title">
        <h2>Git</h2>
        <div class="git-ws">{{ store.current?.name || '根目录' }}</div>
      </div>
      <div class="git-toolbar">
        <n-button quaternary size="small" :disabled="!repo?.repo" title="查看改动" aria-label="查看改动"
          @click="viewDiff('worktree')">
          <template #icon><n-icon :component="GitCompareOutline" /></template>
        </n-button>
        <n-button quaternary size="small" :disabled="!repo?.repo" title="提交" aria-label="提交"
          @click="openCommit">
          <template #icon><n-icon :component="GitCommitOutline" /></template>
        </n-button>
        <n-button quaternary size="small" :disabled="!repo?.repo" title="推送" aria-label="推送" @click="openPush">
          <template #icon><n-icon :component="CloudUploadOutline" /></template>
        </n-button>
        <n-button quaternary size="small" :disabled="!repo?.repo || pulling" :loading="pulling" title="拉取"
          aria-label="拉取" @click="doPull">
          <template #icon><n-icon :component="CloudDownloadOutline" /></template>
        </n-button>
        <!-- 只更新远端跟踪引用,不合并 —— 上面那行的 ↓behind 靠它才会动。 -->
        <n-button quaternary size="small" :disabled="!repo?.repo || fetching" :loading="fetching" title="获取远端"
          aria-label="获取远端" @click="doFetch">
          <template #icon><n-icon :component="SyncOutline" /></template>
        </n-button>
        <n-button quaternary size="small" :disabled="!repo?.repo" title="分支" aria-label="分支" @click="openBranch">
          <template #icon><n-icon :component="GitBranchOutline" /></template>
        </n-button>
        <n-button quaternary size="small" :disabled="!repo?.repo" title="远端" aria-label="远端" @click="openRemote">
          <template #icon><n-icon :component="GitNetworkOutline" /></template>
        </n-button>
      </div>
    </div>

    <n-spin :show="loading">
      <!-- 不是仓库:把"初始化"和"克隆"放在这句提示下面,省掉"先去终端敲 git init/clone"这一步。
           两个按钮都只在确实拿到了 repo=false 时给:repo 为 null 说明连仓库信息都没问出来
           (路径不存在、越界),那种情况这两个动作同样做不成,给了只是让人白点一次。 -->
      <n-empty v-if="!repo?.repo" description="当前工作区不是 Git 仓库" class="git-empty">
        <template #extra>
          <div class="git-empty-actions">
            <n-button v-if="repo && !loading" size="small" type="primary" :loading="initing"
              :disabled="initing || cloning" @click="askInit">
              <template #icon><n-icon :component="GitBranchOutline" /></template>
              初始化 Git 仓库
            </n-button>
            <n-button v-if="repo && !loading" size="small" :loading="cloning"
              :disabled="initing || cloning" @click="askClone">
              <template #icon><n-icon :component="CloudDownloadOutline" /></template>
              克隆远程仓库
            </n-button>
          </div>
        </template>
      </n-empty>
      <template v-else>
        <div class="git-meta">
          <n-tag size="small" :bordered="false" :type="status?.detached ? 'warning' : 'info'">
            {{ status?.branch || repo?.branch }}
          </n-tag>
          <span class="git-sub">
            {{ status?.upstream ? `↑${status.ahead} ↓${status.behind} · ${status.upstream}` : '无上游' }}
          </span>
          <div class="spacer"></div>
          <!-- revert 冲突后 REVERT_HEAD 还在,给个出口收尾,否则只能回终端处理。 -->
          <n-button v-if="status?.reverting" size="tiny" quaternary type="error" @click="abortRevert">
            放弃回滚
          </n-button>
          <span v-if="status?.clean" class="git-sub">干净</span>
        </div>
        <n-tabs v-model:value="activeTab" type="line" size="small" animated>
          <n-tab-pane name="changes" tab="改动">
            <n-empty v-if="status?.clean" description="没有改动" style="padding: 24px" />
            <template v-else>
              <div v-if="status && status.conflicted.length" class="git-group">
                <div class="git-group-head">
                  <span>冲突 ({{ status.conflicted.length }})</span>
                  <div class="spacer"></div>
                  <n-button size="tiny" quaternary type="error"
                    @click="restoreGroup(status.conflicted, 'all', '冲突')">全部撤回</n-button>
                </div>
                <div v-for="e in status.conflicted" :key="e.path" class="git-file">
                  <span class="git-xy danger">{{ e.x }}{{ e.y }}</span>
                  <span class="git-path" :title="e.path">{{ e.path }}</span>
                  <span v-if="numstatOf(e)" class="git-nums" :title="numstatOf(e)"><span v-if="e.add" class="na">+{{ e.add }}</span> <span v-if="e.del" class="nd">-{{ e.del }}</span></span>
                  <n-button class="git-btn" size="tiny" quaternary title="撤回改动(回到 HEAD)"
                    aria-label="撤回改动" @click="restoreEntry(e, 'all')">
                    <n-icon :component="ArrowUndoOutline" />
                  </n-button>
                </div>
              </div>
              <div v-if="status && status.staged.length" class="git-group">
                <div class="git-group-head">
                  <span>已暂存 ({{ status.staged.length }})</span>
                  <div class="spacer"></div>
                  <n-button size="tiny" quaternary @click="viewDiff('staged')">查看</n-button>
                  <n-button size="tiny" quaternary @click="stageFiles(status.staged, true)">全部取消</n-button>
                  <n-button size="tiny" quaternary type="error"
                    @click="restoreGroup(status.staged, 'all', '已暂存')">全部撤回</n-button>
                </div>
                <div v-for="e in status.staged" :key="e.path" class="git-file">
                  <span class="git-xy add">{{ e.x }}{{ e.y }}</span>
                  <span class="git-path" :title="e.path" @click="goFile('staged', e.path)">{{ e.path }}</span>
                  <span v-if="numstatOf(e)" class="git-nums" :title="numstatOf(e)"><span v-if="e.add" class="na">+{{ e.add }}</span> <span v-if="e.del" class="nd">-{{ e.del }}</span></span>
                  <n-button class="git-btn" size="tiny" quaternary title="撤回改动(回到 HEAD)"
                    aria-label="撤回改动" @click="restoreEntry(e, 'all')">
                    <n-icon :component="ArrowUndoOutline" />
                  </n-button>
                  <n-button class="git-btn" size="tiny" quaternary title="取消暂存" aria-label="取消暂存"
                    @click="stageFiles([e], true)">
                    <n-icon :component="TrashOutline" />
                  </n-button>
                </div>
              </div>
              <div v-if="status && status.unstaged.length" class="git-group">
                <div class="git-group-head">
                  <span>未暂存 ({{ status.unstaged.length }})</span>
                  <div class="spacer"></div>
                  <n-button size="tiny" quaternary @click="viewDiff('worktree')">查看</n-button>
                  <n-button size="tiny" quaternary @click="stageFiles(status.unstaged)">全部暂存</n-button>
                  <n-button size="tiny" quaternary type="error"
                    @click="restoreGroup(status.unstaged, 'worktree', '未暂存')">全部撤回</n-button>
                </div>
                <div v-for="e in status.unstaged" :key="e.path" class="git-file">
                  <span class="git-xy">{{ e.x }}{{ e.y }}</span>
                  <span class="git-path" :title="e.path" @click="goFile('worktree', e.path)">{{ e.path }}</span>
                  <span v-if="numstatOf(e)" class="git-nums" :title="numstatOf(e)"><span v-if="e.add" class="na">+{{ e.add }}</span> <span v-if="e.del" class="nd">-{{ e.del }}</span></span>
                  <n-button class="git-btn" size="tiny" quaternary title="撤回改动" aria-label="撤回改动"
                    @click="restoreEntry(e, 'worktree')">
                    <n-icon :component="ArrowUndoOutline" />
                  </n-button>
                  <n-button class="git-btn" size="tiny" quaternary title="暂存" aria-label="暂存"
                    @click="stageFiles([e])">
                    <n-icon :component="CheckmarkOutline" />
                  </n-button>
                </div>
              </div>
              <div v-if="status && status.untracked.length" class="git-group">
                <div class="git-group-head">
                  <span>未跟踪 ({{ status.untracked.length }})</span>
                  <div class="spacer"></div>
                  <n-button size="tiny" quaternary @click="stageFiles(status.untracked)">全部暂存</n-button>
                  <n-button size="tiny" quaternary type="error"
                    @click="restoreGroup(status.untracked, 'untracked', '未跟踪')">全部删除</n-button>
                </div>
                <div v-for="e in status.untracked" :key="e.path" class="git-file">
                  <span class="git-xy">??</span>
                  <span class="git-path" :title="e.path" @click="openUntracked(e)">{{ e.path }}</span>
                  <n-button class="git-btn" size="tiny" quaternary title="删除文件" aria-label="删除文件"
                    @click="restoreEntry(e, 'untracked')">
                    <n-icon :component="ArrowUndoOutline" />
                  </n-button>
                  <n-button class="git-btn" size="tiny" quaternary title="暂存" aria-label="暂存"
                    @click="stageFiles([e])">
                    <n-icon :component="CheckmarkOutline" />
                  </n-button>
                </div>
              </div>

            </template>
          </n-tab-pane>
          <n-tab-pane name="log" tab="提交历史" display-directive="show:lazy">
            <GitHistoryPanel :repo-path="repoPath" :current-branch="status?.branch" :revision="historyRevision"
              :initial-state="historyInitialState" @open-file="openHistoryFile" @revert="revertCommit" />
          </n-tab-pane>
        </n-tabs>

      </template>
    </n-spin>

    <!-- 一级:文件列表,点某行进二级页看差异/全文 -->
    <n-modal v-model:show="showDiff" preset="card" :title="diffTitle" style="width: 92%; max-width: 900px">
      <n-empty v-if="!diffFiles.length" description="没有差异" style="padding: 24px" />
      <div v-else class="diff-list">
        <div v-for="f in diffFiles" :key="f.path" class="diff-file list-row" role="button" tabindex="0"
          @click="goFile(diffScope, f.path)" @keydown.enter="goFile(diffScope, f.path)">
          <span class="diff-path" :title="f.path">{{ f.path }}</span>
          <span v-if="f.adds" class="diff-add">+{{ f.adds }}</span>
          <span v-if="f.dels" class="diff-del">-{{ f.dels }}</span>
          <n-icon class="diff-go" :component="ChevronForwardOutline" />
        </div>
      </div>
      <template #footer>
        <div class="modal-footer">
          <n-button @click="showDiff = false">关闭</n-button>
        </div>
      </template>
    </n-modal>

    <!-- 提交 -->
    <n-modal v-model:show="commitModal" preset="card" title="提交" style="width: 92%; max-width: 560px">
      <n-input v-model:value="commitMsg" type="textarea" placeholder="提交信息"
        :autosize="{ minRows: 3, maxRows: 8 }" />
      <div class="commit-stage">
        <n-checkbox v-model:checked="commitStageAll">提交前暂存所有修改(含未跟踪文件)</n-checkbox>
      </div>
      <div class="git-hint">
        当前共有 {{ status ? status.unstaged.length + status.untracked.length : 0 }} 个未暂存/未跟踪文件
        会一并提交{{ commitStageAll ? '。取消勾选则只提交已暂存的改动。' : '。' }}
      </div>
      <!-- 署名先摆出来:提交进历史之后就改不动了,填错一次总比事后重写历史好。
           身份不全时这里就是提前预警,不用等点了提交才被 428 挡回来。 -->
      <div v-if="commitIdent" class="commit-ident">
        <span class="git-hint" :class="{ 'ident-missing': !commitIdent.ok }">
          <template v-if="commitIdent.ok">
            署名 {{ commitIdent.name }} &lt;{{ commitIdent.email }}&gt;
            <template v-if="!commitIdent.localName && !commitIdent.localEmail">(继承全局)</template>
          </template>
          <template v-else>还没设置提交身份,提交前需要先填姓名和邮箱</template>
        </span>
        <n-button size="tiny" :quaternary="commitIdent.ok" :type="commitIdent.ok ? undefined : 'warning'"
          @click="askIdentity()">
          {{ commitIdent.ok ? '修改' : '设置' }}
        </n-button>
      </div>
      <template #footer>
        <div class="modal-footer">
          <n-button @click="commitModal = false">取消</n-button>
          <n-button type="primary" :disabled="!commitMsg.trim()" @click="doCommit">提交</n-button>
        </div>
      </template>
    </n-modal>
    <!-- 推送:可选远端,而不是固定 origin -->
    <n-modal v-model:show="showPush" preset="card" title="推送" style="width: 92%; max-width: 480px">
      <n-form label-placement="top" :show-feedback="false">
        <n-form-item label="远端">
          <n-select v-model:value="pushRemote" clearable placeholder="默认(当前分支上游)"
            :options="remotes.map((r) => ({ label: `${r.name} — ${r.url}`, value: r.name }))" />
        </n-form-item>
        <n-form-item label="分支">
          <n-input v-model:value="pushBranch" :disabled="!pushRemote" placeholder="当前分支" />
        </n-form-item>
        <n-form-item v-if="pushRemote" :show-label="false">
          <n-checkbox v-model:checked="pushUpstream">设为上游(-u)</n-checkbox>
        </n-form-item>
      </n-form>
      <div class="git-hint">{{ status?.upstream ? `当前上游:${status.upstream}` : '当前分支还没有上游' }}</div>
      <template #footer>
        <div class="modal-footer">
          <n-button @click="showPush = false">取消</n-button>
          <n-button type="primary" :loading="pushing" @click="doPush">推送</n-button>
        </div>
      </template>
    </n-modal>
    <!-- 交互式认证:远端要求账号密码(推送/拉取被 git 阻塞时弹出)。独立顶层弹窗。 -->
    <n-modal v-model:show="askModal" preset="card" title="Git 远端认证" :mask-closable="false"
      :closable="false" style="width: 92%; max-width: 460px">
      <div class="git-hint git-auth-target">{{ askScope ? `用户/组织：${askScope}` : askPrompt }}</div>
      <n-form label-placement="top" :show-feedback="false">
        <n-form-item label="认证方式">
          <n-select v-model:value="askMode" :disabled="askUseSaved || askSubmitting"
            :options="[{ label: '用户名和密码', value: 'password' }, { label: '仅 Token', value: 'token' }]" />
        </n-form-item>
        <div v-if="askUseSaved" class="git-saved-credential">
          <span>使用此用户/组织已保存的凭据</span>
          <n-button size="small" quaternary :disabled="askSubmitting" @click="askUseSaved = false">重新输入</n-button>
        </div>
        <n-form-item v-if="!askUseSaved && askMode === 'password'" label="用户名">
          <n-input v-model:value="askUsername" placeholder="用户名" autocomplete="username"
            :disabled="askSubmitting" @keydown.enter="submitAsk" />
        </n-form-item>
        <n-form-item v-if="!askUseSaved" :label="askMode === 'token' ? 'Token' : '密码'">
          <n-input v-model:value="askPassword" type="password" show-password-on="click"
            :placeholder="askMode === 'token' ? '输入 Personal Access Token' : '密码或 Token'"
            :autocomplete="askMode === 'token' ? 'off' : 'current-password'" :disabled="askSubmitting" @keydown.enter="submitAsk" />
        </n-form-item>
        <n-checkbox v-model:checked="askRemember" :disabled="!askScope || askSubmitting">保存凭据（仅此浏览器）</n-checkbox>
      </n-form>
      <div v-if="askMode === 'token' && !askUseSaved" class="git-hint">只需填写 Token,自动补齐认证用户名。</div>
      <div v-if="!askScope" class="git-hint">无法识别仓库所属用户或组织,本次不保存凭据。</div>
      <div class="git-hint">{{ askRemember ? '凭据将加密保存在此浏览器,同一用户或组织下的仓库可复用。' : '凭据仅用于本次操作,不会保存。' }}</div>
      <n-button v-if="askSaved" size="small" quaternary type="error" :disabled="askSubmitting" @click="forgetAskCredential">清除已保存凭据</n-button>
      <template #footer>
        <div class="modal-footer">
          <n-button :disabled="askSubmitting" @click="cancelAsk">取消</n-button>
          <n-button type="primary" :loading="askSubmitting" :disabled="!askValid" @click="submitAsk">确认</n-button>
        </div>
      </template>
    </n-modal>

    <!-- 克隆远程仓库:克隆进当前工作区(原地),所以文案要把"落到哪个目录、什么条件"
         说清楚。私有仓库要账号密码时走既有 askClient,克隆途中会自动弹认证框。 -->
    <n-modal v-model:show="cloneModal" preset="card" title="克隆远程仓库" :mask-closable="false"
      :closable="!cloning" :close-on-esc="!cloning"
      style="width: 92%; max-width: 460px">
      <div class="git-hint">
        将直接克隆到当前选中的工作区根目录「{{ cloneTarget?.path }}」。
        不会新建仓库名子目录;该目录必须为空,不会覆盖已有文件。
      </div>
      <n-form label-placement="top" :show-feedback="false">
        <n-form-item label="仓库地址">
          <n-input v-model:value="cloneUrl" placeholder="https://github.com/user/repo.git"
            :disabled="cloning"
            :input-props="{ inputmode: 'url', autocapitalize: 'off', spellcheck: false }"
            @keydown.enter="doClone" />
        </n-form-item>
      </n-form>
      <template #footer>
        <div class="modal-footer">
          <n-button :disabled="cloning" @click="cancelClone">取消</n-button>
          <n-button type="primary" :loading="cloning" :disabled="!cloneValid" @click="doClone">
            {{ cloning ? '克隆中…' : '克隆' }}
          </n-button>
        </div>
      </template>
    </n-modal>

    <!-- 提交身份:git 拼不出 user.name/user.email 时挡在提交/回滚前面。
         只写当前仓库,所以文案要把"作用范围"说清楚,别让人以为动了全局。 -->
    <n-modal v-model:show="idModal" preset="card" title="设置提交身份" :mask-closable="false"
      :closable="false" style="width: 92%; max-width: 460px">
      <div class="git-hint">
        Git 还不知道这次提交该署谁的名。填好后只写入
        <b>当前仓库</b>({{ repo?.short || repoPath }})的 .git/config,不影响其他仓库。
      </div>
      <n-form label-placement="top" :show-feedback="false">
        <n-form-item label="姓名">
          <n-input v-model:value="idName" placeholder="提交里显示的名字" @keydown.enter="saveIdentity" />
        </n-form-item>
        <n-form-item label="邮箱">
          <!-- inputmode 要走 input-props 才落到真正的 <input> 上(直接写在 n-input 上
               只会挂到外层 div),手机上靠它把键盘换成带 @ 的那套。 -->
          <n-input v-model:value="idEmail" placeholder="you@example.com"
            :input-props="{ inputmode: 'email', autocapitalize: 'off', spellcheck: false }"
            @keydown.enter="saveIdentity" />
        </n-form-item>
      </n-form>
      <div v-if="idInherited" class="git-hint">
        上面填的是从全局配置继承来的值,保存后会成为本仓库自己的设置。
      </div>
      <div class="git-hint">姓名和邮箱会写进提交历史,之后改不动了。</div>
      <template #footer>
        <div class="modal-footer">
          <n-button @click="cancelIdentity">取消</n-button>
          <n-button type="primary" :disabled="!idValid" :loading="idSaving" @click="saveIdentity">
            保存并继续
          </n-button>
        </div>
      </template>
    </n-modal>

    <!-- 分支:新建/切换/删除 -->
    <n-modal v-model:show="showBranch" preset="card" title="分支" style="width: 92%; max-width: 560px">
      <div class="branch-new">
        <n-input v-model:value="branchName" size="small" placeholder="新分支名" />
        <n-input v-model:value="branchStart" size="small" placeholder="起点(可选)" />
        <n-button size="small" type="primary" :disabled="!branchName.trim()" @click="createBranch">
          {{ status?.initial ? '改名' : '新建' }}
        </n-button>
      </div>
      <!-- 还没有提交时分支无处可指:此时"新建"只能是把当前这个空分支改个名,说明一句,
           否则用户会以为多了一个分支而下面的列表却始终是空的。 -->
      <div v-if="status?.initial" class="git-hint">
        还没有提交,分支列表要等第一次提交之后才有内容;现在填名字是把当前分支
        「{{ status?.branch || repo?.branch }}」改名。
      </div>
      <div v-if="branches" class="branch-sect">
        <div class="branch-title">本地</div>
        <div v-for="b in branches.local" :key="b.name" class="branch-item">
          <div class="branch-main" role="button" tabindex="0" @click="switchBranch(b)"
            @keydown.enter="switchBranch(b)">
            <n-icon v-if="b.current" class="branch-cur" :component="CheckmarkOutline" />
            <span class="branch-name">{{ b.name }}</span>
            <span v-if="b.upstream" class="branch-up">→ {{ b.upstream }}</span>
          </div>
          <n-button class="git-btn" size="tiny" quaternary type="error" :disabled="b.current" title="删除分支"
            aria-label="删除分支" @click="deleteBranch(b)">
            <n-icon :component="TrashOutline" />
          </n-button>
          <div class="branch-sub">{{ b.date }} · {{ b.subject }}</div>
        </div>
        <div class="branch-title">远端</div>
        <n-empty v-if="!branches.remote.length" description="没有远端分支" size="small" style="padding: 8px 0" />
        <div v-for="b in branches.remote" :key="b.name" class="branch-item">
          <div class="branch-main" role="button" tabindex="0" @click="switchBranch(b)"
            @keydown.enter="switchBranch(b)">
            <span class="branch-name">{{ b.name }}</span>
          </div>
          <div class="branch-sub">{{ b.date }} · {{ b.subject }}</div>
        </div>
      </div>
      <div v-else class="branch-loading">加载中…</div>
    </n-modal>

    <!-- 远端:行内改名字/地址,保存时按需跑 rename / set-url -->
    <n-modal v-model:show="showRemote" preset="card" title="远端" style="width: 92%; max-width: 560px">
      <div class="branch-new">
        <n-input v-model:value="newRemoteName" size="small" placeholder="名字(如 origin)" />
        <n-input v-model:value="newRemoteUrl" size="small" placeholder="地址(https:// 或 git@)" />
        <n-button size="small" type="primary" :disabled="!newRemoteName.trim() || !newRemoteUrl.trim() || remoteBusy"
          @click="addRemote">添加</n-button>
      </div>
      <n-empty v-if="!remotes.length" description="还没有远端" size="small" style="padding: 16px 0" />
      <div v-else class="branch-sect">
        <div v-for="r in remotes" :key="r.name" class="remote-item">
          <n-input v-model:value="remoteEdits[r.name].name" size="small" class="remote-name" placeholder="名字" />
          <n-button class="git-btn" size="tiny" quaternary type="primary" :disabled="!remoteDirty(r) || remoteBusy"
            title="保存" aria-label="保存" @click="saveRemote(r)">
            <n-icon :component="SaveOutline" />
          </n-button>
          <n-button class="git-btn" size="tiny" quaternary type="error" :disabled="remoteBusy" title="删除远端"
            aria-label="删除远端" @click="deleteRemote(r)">
            <n-icon :component="TrashOutline" />
          </n-button>
          <n-input v-model:value="remoteEdits[r.name].url" size="small" class="remote-url" placeholder="地址" />
        </div>
      </div>
      <div class="git-hint">删除只改本地配置,远端仓库本身不受影响。</div>
    </n-modal>


  </div>
</template>

<style scoped>
.git-header { display: flex; align-items: flex-start; justify-content: space-between; margin-bottom: 8px; }
.git-header h2 { margin: 0; font-size: 20px; }
.git-ws { color: var(--lr-fg-muted); font-size: 12px; margin-top: 2px; }
/* 7 个图标钮在窄屏(360px)上放不下一行,让它换行并靠右收边。 */
.git-toolbar { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 2px; }
.git-empty { padding: 40px 0; }
/* 初始化 / 克隆两个按钮:窄屏放不下就换行居中,别挤成一行。 */
.git-empty-actions { display: flex; flex-wrap: wrap; justify-content: center; gap: 8px; }
.git-meta { display: flex; align-items: center; gap: 8px; margin: 4px 0 8px; }
.git-sub {
  color: var(--lr-fg-muted); font-size: 12px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.spacer { flex: 1; }
.git-group { margin-bottom: 12px; }
.git-group-head { display: flex; align-items: center; gap: 4px; font-size: 13px; font-weight: 600; }
/* 行结构:XY 码 + 可换行路径 + +N -N + 按钮,全部一行流式排布。
   路径不再单行省略(rtl 那套也去掉):overflow-wrap 允许在任意字符处断,
   断点优先落在 / 上;数字和按钮跟在文字后面,不换到别的行。 */
.git-file {
  display: flex; align-items: center; gap: 4px 2px;
  padding: 5px 0; border-bottom: 1px solid rgba(127, 127, 127, 0.14);
}
/* 两个图标钮再收紧:8px 的行距在这种 28px 小钮之间显得空,4px 刚好;XY 码/路径那侧保持 8px。 */
.git-file .git-btn + .git-btn { margin-left: -4px; }
.git-xy {
  flex: none; width: 20px; white-space: pre;
  font-family: ui-monospace, monospace; font-size: 11px; color: var(--lr-fg-muted);
}
.git-xy.add { color: var(--lr-diff-add); }
.git-xy.danger { color: var(--lr-danger); }
.git-path {
  flex: 1; min-width: 0; cursor: pointer;
  font-family: ui-monospace, monospace; font-size: 12px;
  overflow-wrap: anywhere; text-align: left;
}
/* +N -N 摘要:绿红各一段,色令牌和差异行同一套(diff 列表同款);粗体给色觉障碍第二道线索 */
.git-nums { flex: none; font-family: ui-monospace, monospace; font-size: 11px; white-space: pre; }
.git-nums .na { color: var(--lr-diff-add); font-weight: 600; }
.git-nums .nd { color: var(--lr-diff-del); font-weight: 600; }
/* 覆盖全局 .n-button 的 44px 触控下限,否则行会被撑高 */
.git-btn { min-height: 28px; height: 28px; width: 28px; }
/* 提交弹窗的"暂存所有"开关行:给 checkbox 一点呼吸,不与提示文案挤在一起 */
.commit-stage { margin-top: 10px; }
.git-hint { color: var(--lr-fg-muted); font-size: 12px; margin-top: 8px; }
.git-auth-target { margin-bottom: 12px; overflow-wrap: anywhere; }
.git-saved-credential { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 8px; margin-bottom: 12px; }
/* 署名那行:文字长了要能折行,"修改"按钮不跟着挤。min-width: 0 是让 flex 项真的允许换行。
   对齐用 center 而不是 baseline:全局给 .n-button 压了 44px 触控下限,按 baseline 排会让
   这行 12px 的小字跟着 44px 的钮跑偏(同一个坑在 .git-meta 那行也是用 center 解决的)。
   间距提到外层,免得内层 .git-hint 的 margin-top 只把文字往下推一截。 */
.commit-ident { display: flex; align-items: center; gap: 8px; margin-top: 8px; }
.commit-ident .git-hint { flex: 1; min-width: 0; margin-top: 0; word-break: break-all; }
/* 身份缺失是个待办而不是错误,用强调色把这行从灰色的提示里提出来就够了。 */
.commit-ident .ident-missing { color: var(--lr-danger); }
.diff-list { display: flex; flex-direction: column; gap: 8px; max-height: 70vh; overflow-y: auto; }
/* flex 列容器里每个文件块必须保持自然高度,不能 flex-shrink:
   不然展开的文件一多,各块会被容器(70vh)按比例压缩挤扁,内容被 overflow:hidden
   裁成一条细线——这就是"文件一多只剩线条"的来源。flex: none 让每块按自身内容
   高排布,超出部分交给 .diff-list 自己滚动。 */
.diff-file { flex: none; border: 1px solid rgba(127, 127, 127, 0.2); border-radius: var(--lr-radius); overflow: hidden; }
.diff-head {
  display: flex; align-items: center; gap: 6px; cursor: pointer;
  padding: 8px 10px; background: rgba(127, 127, 127, 0.08);
}
/* 这个列表是唯一能看全路径的地方(二级页标题也是一行省略号),所以长路径换行
   铺开,不再用 rtl + 省略号截掉开头。overflow-wrap: anywhere 只在单个路径段自身
   就撑满一行时才在段内断开,平时断点落在 / 上。 */
.diff-path {
  flex: 1; min-width: 0;
  font-family: ui-monospace, monospace; font-size: 12px;
  overflow-wrap: anywhere;
}
/* +N/-N 用和差异行同一套令牌,列表和二级页对得上;粗体是给色觉障碍的第二道线索 */
.diff-add { flex: none; color: var(--lr-diff-add); font-size: 12px; font-weight: 600; }
.diff-del { flex: none; color: var(--lr-diff-del); font-size: 12px; font-weight: 600; }
/* 一级文件列表行:点整行进二级页。 */
.diff-file.list-row {
  border: 1px solid rgba(127, 127, 127, 0.2);
  border-radius: var(--lr-radius);
  cursor: pointer;
  display: flex; align-items: center; gap: 8px;
  padding: 9px 10px;
}
.diff-file.list-row:hover, .diff-file.list-row:focus-visible {
  background: rgba(127, 127, 127, 0.08);
  outline: none;
}
.diff-go { flex: none; color: var(--lr-fg-muted); font-size: 14px; }
.branch-new { display: flex; flex-wrap: wrap; gap: 6px; }
.branch-new .n-input { flex: 1 1 130px; }
.branch-sect { max-height: 60vh; overflow-y: auto; }
.branch-title { margin: 12px 0 2px; font-size: 12px; font-weight: 600; color: var(--lr-fg-muted); }
.branch-item {
  display: grid; grid-template-columns: 1fr auto; align-items: center; gap: 2px 8px;
  padding: 6px 0; border-bottom: 1px solid rgba(127, 127, 127, 0.14);
}
.branch-main { display: flex; align-items: center; gap: 6px; min-width: 0; cursor: pointer; }
.branch-cur { flex: none; color: var(--lr-diff-add); }
.branch-name {
  font-family: ui-monospace, monospace; font-size: 13px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.branch-up { flex: none; color: var(--lr-fg-muted); font-size: 11px; }
.branch-sub {
  grid-column: 1 / -1; color: var(--lr-fg-muted); font-size: 11px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.branch-loading { padding: 16px 0; text-align: center; color: var(--lr-fg-muted); font-size: 12px; }
/* 远端一行:第一行是名字 + 保存 + 删除,地址单独占第二行(URL 太长,挤一行没法看)。 */
.remote-item {
  display: grid; grid-template-columns: 1fr auto auto; align-items: center; gap: 4px 6px;
  padding: 8px 0; border-bottom: 1px solid rgba(127, 127, 127, 0.14);
}
.remote-name { min-width: 0; }
.remote-url { grid-column: 1 / -1; }
.modal-footer { display: flex; justify-content: flex-end; gap: 8px; }

</style>

<!-- dialog 渲染在 body 上,scoped 样式作用不到;git 输出日志的 <pre> 放这里 -->
<style>
.git-out-dialog {
  margin: 0; padding: 8px 10px;
  border: 1px solid rgba(127, 127, 127, 0.14); border-radius: var(--lr-radius);
  background: rgba(127, 127, 127, 0.06);
  font-family: ui-monospace, monospace; font-size: 12px; line-height: 1.5;
  white-space: pre-wrap; overflow-wrap: anywhere;
  max-height: 60vh; overflow: auto;
  color: var(--lr-fg);
}
</style>
