<script setup lang="ts">
// Agent 会话远控:会话列表 + 聊天时间线(DESIGN-AGENT.md)。普通聊天风格:
// 消息气泡、工具调用折叠卡、审批卡;REST 操作 + WS 推送(断线 afterSeq 补差)。
import { computed, h, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  NButton, NEmpty, NIcon, NInputNumber, NModal, NPopconfirm, NSelect, NSpin, NSwitch, useMessage,
} from 'naive-ui'
import {
  ArchiveOutline, ArrowBackOutline, ArrowDownOutline, CheckboxOutline,
  CheckmarkOutline, CheckmarkCircleOutline, ChevronForwardOutline, ChatbubbleOutline,
  CopyOutline, EllipseOutline, FolderOpenOutline, HourglassOutline, NotificationsOutline,
  RadioOutline, RadioButtonOnOutline, SettingsOutline, StopOutline, TimeOutline,
  TrashOutline, WarningOutline,
} from '@vicons/ionicons5'
import { api, type AgentAskUser, type AgentAskUserResult, type AgentCompaction, type AgentEvent, type AgentPermissionReq, type AgentQueuedMsg, type AgentReasoning, type AgentResumableSession, type AgentSession, type AgentStatusPayload, type AgentStreamSnapshot, type AgentSystemInfo, type AgentToolCall, type AgentUsage } from '@/api/client'
import { AgentWS } from '@/api/agent'
import { renderAgentMarkdown } from '@/utils/markdown'
import { isViewImageTool } from '@/utils/agentResources'
import { useImmersive } from '@/utils/immersive'
import { useWorkspaceStore } from '@/stores/workspace'
import ToolCallCard from '@/components/agent/ToolCallCard.vue'
import ToolGroupCard from '@/components/agent/ToolGroupCard.vue'
import ToolDetailModal from '@/components/agent/ToolDetailModal.vue'
import ApprovalCard from '@/components/agent/ApprovalCard.vue'
import AskUserCard from '@/components/agent/AskUserCard.vue'
import Composer from '@/components/agent/Composer.vue'
import StatusBar from '@/components/agent/StatusBar.vue'
import UserMessage from '@/components/agent/UserMessage.vue'

const message = useMessage()
const wsStore = useWorkspaceStore()
const route = useRoute()
const router = useRouter()
// 聊天打开时进沉浸模式:底部导航滑走(BottomNav 消费),返回列表/离开页面即恢复。
const immersive = useImmersive()

// ---- 会话列表 ----
const sessions = ref<AgentSession[]>([])
const loading = ref(false)
const selectedId = ref<string | null>(null)
const selected = computed(() => sessions.value.find((s) => s.id === selectedId.value) ?? null)
// 聊天打开 → 沉浸模式(导航滑走);返回列表即退出。视图卸载时在 onBeforeUnmount 兜底复位。
watch(selectedId, (v) => { immersive.value = !!v })

// ---- URL ↔ 会话绑定 ----
// 会话 id 记进 URL(/agent?session=<id>):刷新浏览器回到同一会话,浏览器前进/
// 后退也在会话之间走。URL 是唯一事实来源 —— openSession/backToList 每次改动都
// 写回 URL,反向由下面的 route 监听驱动;靠 query 与 selectedId 相等时短路,
// 避免"改 URL 触发监听、监听又改 URL"的回环。
function syncUrl(id: string | null, replace = false) {
  const cur = (route.query.session as string) || null
  if (cur === id) return // 已一致:不产生多余的历史记录/导航
  const query: Record<string, string> = {}
  for (const [k, v] of Object.entries(route.query)) if (v != null) query[k] = String(v)
  if (id) query.session = id
  else delete query.session
  const to = { path: route.path, query }
  replace ? router.replace(to) : router.push(to)
}
watch(() => route.query.session, (v) => {
  const id = (v as string) || null
  if (id === selectedId.value) return // 是我们自己写进去的,别重复打开
  if (id) openSession(id)
  else backToList()
})

// 会话列表分页:每个工作区先只拉最近 SESSION_PAGE 条,分组底部"加载更多"再翻
// 这个目录的下一页(服务端按 workspace+offset 翻)。会话攒久了(清理阈值 30 天)
// 一次性全拉又慢又占内存;只回一页也就没有总数,还有没有更多按"上一页是不是满的"
// 判断(与消息历史的"加载更早"同一套)。
const SESSION_PAGE = 10
// 每页请求上限(与 handler 的 maxSessionPage 对齐):翻到这个深度就不再往上加。
const SESSION_MAX = 200
// 还有更多的工作区。
const moreGroups = ref(new Set<string>())
// 当前请求的每目录条数:用户翻过更深的页之后,刷新(切回前台/增删改后)按同样
// 的深度重拉,不至于一次刷新就把翻出来的页整个收回去。
const sessionDepth = ref(SESSION_PAGE)
// 正在翻页的工作区(按钮上显示"加载中…",同时挡住连点重复拉同一页)。
const loadingMore = ref(new Set<string>())

// quiet:后台静默刷新(切回前台时用),不翻 loading —— 列表本来就是有内容的,
// 闪一下转圈反而像重新加载。
async function loadSessions(quiet = false) {
  if (!quiet) loading.value = true
  try {
    sessions.value = await api.agentSessions({ limit: sessionDepth.value })
    moreGroups.value = groupsWithMore(sessions.value)
  } catch (e: any) {
    message.error(e?.message || '加载会话失败')
  } finally {
    loading.value = false
  }
}

// groupsWithMore 哪些工作区可能还有更早的会话:组内条数回到了本次请求的每目录
// 上限,就是还没到底。
function groupsWithMore(list: AgentSession[]): Set<string> {
  const counts = new Map<string, number>()
  for (const s of list) counts.set(s.workspace, (counts.get(s.workspace) || 0) + 1)
  const out = new Set<string>()
  for (const [ws, n] of counts) if (n >= sessionDepth.value) out.add(ws)
  return out
}

// loadMoreSessions 翻某个目录的下一页(按组内已加载条数当 offset)。
// 翻页期间有新会话冒出来会让 offset 偏移,所以按 id 去重兜住重复。
async function loadMoreSessions(workspace: string) {
  if (loadingMore.value.has(workspace)) return
  loadingMore.value = new Set(loadingMore.value).add(workspace)
  const offset = sessions.value.filter((s) => s.workspace === workspace).length
  try {
    const got = await api.agentSessions({ workspace, offset, limit: SESSION_PAGE })
    const known = new Set(sessions.value.map((s) => s.id))
    for (const s of got) if (!known.has(s.id)) sessions.value.push(s)
    const next = new Set(moreGroups.value)
    if (got.length < SESSION_PAGE) next.delete(workspace)
    else next.add(workspace)
    moreGroups.value = next
    const depth = Math.min(offset + got.length, SESSION_MAX)
    if (depth > sessionDepth.value) sessionDepth.value = depth
  } catch (e: any) {
    message.error(e?.message || '加载更多失败')
  } finally {
    const rest = new Set(loadingMore.value)
    rest.delete(workspace)
    loadingMore.value = rest
  }
}

// 按工作区分组:组内按最近活动(updated_at)倒序,组按组内最新活动排 ——
// 最近用过的目录自然在最上面。
const sessionGroups = computed(() => {
  const groups = new Map<string, AgentSession[]>()
  const sorted = [...sessions.value].sort((a, b) => b.updatedAt.localeCompare(a.updatedAt))
  for (const s of sorted) {
    const arr = groups.get(s.workspace)
    if (arr) arr.push(s)
    else groups.set(s.workspace, [s])
  }
  return [...groups.entries()].map(([workspace, list]) => ({ workspace, list }))
})

// 折叠状态:用户手动折叠/展开过的组记进 localStorage;没动过的组按默认规则
// 处理 —— 组里一个活着的会话都没有就收起,有在跑的就展开。
const savedCollapsed = ref(new Set<string>())
const savedOpen = ref(new Set<string>())
try {
  const saved = JSON.parse(localStorage.getItem('agent.collapsed') || '{}')
  if (saved && Array.isArray(saved.collapsed)) savedCollapsed.value = new Set(saved.collapsed)
  if (saved && Array.isArray(saved.open)) savedOpen.value = new Set(saved.open)
} catch { /* 坏数据当没存过 */ }

interface SessGroup { workspace: string; list: AgentSession[] }

function isCollapsed(g: SessGroup): boolean {
  if (savedCollapsed.value.has(g.workspace)) return true
  if (savedOpen.value.has(g.workspace)) return false
  return !g.list.some((s) => s.status !== 'dead')
}

function toggleGroup(g: SessGroup) {
  if (isCollapsed(g)) {
    savedCollapsed.value.delete(g.workspace)
    savedOpen.value.add(g.workspace)
  } else {
    savedCollapsed.value.add(g.workspace)
    savedOpen.value.delete(g.workspace)
  }
  // Set 内部增删不触发响应式,整体换新引用。
  savedCollapsed.value = new Set(savedCollapsed.value)
  savedOpen.value = new Set(savedOpen.value)
  try {
    localStorage.setItem('agent.collapsed', JSON.stringify({
      collapsed: [...savedCollapsed.value],
      open: [...savedOpen.value],
    }))
  } catch { /* 私密模式等 */ }
}

// ---- 消息与卡片 ----
// messages 只存当前选中会话的原始事件;卡片(气泡/工具卡/审批卡)由此派生,
// tool_use 与 tool_result 按 toolUseId 合并,permission_result 回填审批卡。
const messages = ref<AgentEvent[]>([])
const maxSeq = computed(() => messages.value.length ? messages.value[messages.value.length - 1].seq : 0)

interface Card {
  key: string
  kind: 'user' | 'assistant' | 'reasoning' | 'tool' | 'toolgroup' | 'approval' | 'askuser' | 'error' | 'system'
  text?: string
  // 思考块的生成耗时。优先用服务端落库时记下的实测值(payload.durationMs),
  // 老数据没有时回退到相邻事件的 createdAt 差 —— claude code 的思考过程摘要
  // 在收尾时同样报时长,这里对齐。
  thinkMs?: number
  call?: AgentToolCall
  // 系统提示线(上下文压缩/api_error/回合统计等):居中淡色一行,不占聊天气泡。
  compaction?: AgentCompaction
  sysinfo?: AgentSystemInfo
  // 提问卡(claude AskUserQuestion / codex request_user_input):
  // ask_user 落卡,ask_user_result 按 reqId 回填已选/取消。
  ask?: AgentAskUser
  askResult?: AgentAskUserResult
  // 聚合组:连续 ≥2 张可组工具(混排不限同类)合成的一张卡(hapi 模型)。
  groupCalls?: AgentToolCall[]
  req?: AgentPermissionReq
  resolved?: { allow: boolean; session?: boolean; cancelled?: boolean }
  // 审批聚合:同一 reqId 的多个请求(推送侧可能重复落)合到第一张卡上。
  extraReqs?: AgentPermissionReq[]
  // 工具卡内嵌审批:同工具的审批请求并进这张工具卡(Write 两卡合一)。
  pendingReq?: AgentPermissionReq
  // 子 agent(Task/Agent 工具)的过程:parentToolUseId 指向本卡的
  // toolUseId,按到达顺序合并(同 toolUseId 的 running/result 配对)。
  steps?: AgentToolCall[]
}

// 卡片由此派生之前先声明已决记录(上面的 computed 引用它)。
// key = reqId,value = 答复结果(allow + 是否本会话允许);用 ref 包 Map 让
// .set 触发卡片重算。WS 的 permission_result 到达后两条记录语义一致,不冲突。
const decided = ref(new Map<string, { allow: boolean; session?: boolean }>())

// CLI 的 / 指令清单(claude init 透传 / codex 内置):cards 里捞出来存这里,
// 传给 Composer 做输入提示。切会话时清空,等新会话的事件到。
const cliCommands = ref<string[]>([])
const codexSkills = ref<{ name: string; description: string }[]>([])

// ---- 任务清单(hapi SessionStatusPanel 同款:会话级状态,不进时间线) ----
// Task 套件(新版 claude)与 TodoWrite(旧版)都汇进这里,面板永远显示
// 最新快照。TaskGet 只读单条,不改状态;TaskList 结果是全表,整表重建。
const sessionTasks = computed<{ id: string; subject: string; status: 'pending' | 'in_progress' | 'completed' }[]>(() => {
  interface TaskItem { id: string; subject: string; status: 'pending' | 'in_progress' | 'completed' }
  const taskItems = new Map<string, TaskItem>()
  const taskToolOf = new Map<string, string>() // toolUseId → Task 工具名(结果事件反查)
  const normStatus = (s: unknown) =>
    s === 'completed' || s === 'in_progress' || s === 'pending' ? s : undefined
  // TaskCreate 的结果里带真任务 id:从文本/JSON 里抠出来,换掉临时 key。
  const extractTaskId = (result?: string): string => {
    if (!result) return ''
    try {
      const v = JSON.parse(result)
      const id = v && typeof v === 'object' ? (v as any).id ?? (v as any).taskId : v
      if (typeof id === 'number' || typeof id === 'string') return String(id)
    } catch { /* 文本结果:regex 抠数字 */ }
    const m = result.match(/#?(\d+)/)
    return m ? m[1]! : ''
  }
  const taskSuite = (t: string) => t === 'TaskCreate' || t === 'TaskUpdate' || t === 'TaskList' || t === 'TaskGet'
  // TaskList 的文本结果:"#1 [completed] 标题 [blocked by #3]" 每行一条。
  const parseTaskListText = (result: string) => {
    const out: { id: string; subject: string; status: 'pending' | 'in_progress' | 'completed' }[] = []
    for (const line of result.split('\n')) {
      const m = line.match(/^#(\d+)\s+\[(completed|in_progress|pending)\]\s+(.*)$/)
      if (m) {
        out.push({
          id: m[1]!,
          // blocked by 后缀是依赖提示,不是标题
          subject: m[3]!.replace(/\s*\[blocked by [^\]]*\]\s*$/, ''),
          status: m[2] as 'pending' | 'in_progress' | 'completed',
        })
      }
    }
    return out
  }
  for (const ev of messages.value) {
    if (ev.kind !== 'tool_call') continue
    const p = ev.payload as AgentToolCall
    // 结果事件也要放行:旧数据的 tool 是空串(claude 的 tool_result 不带名,
    // 后端回填上线前的存量),归属靠 taskToolOf 反查 —— TaskCreate 结果里
    // 的真任务 id 是把临时 key 换成数字 id 的唯一来源,跳过它 TaskUpdate
    // 就永远配不上对。非 Task 工具的结果查不到归属,自然落空。
    const isResult = !p.tool && !!p.result && !!p.toolUseId
    if (!taskSuite(p.tool) && p.tool !== 'TodoWrite' && p.tool !== 'update_plan' && p.tool !== 'todo' && !isResult) continue
    try {
      const args = p.args ? JSON.parse(p.args) : {}
      // 只记有名有姓的 tool_use;空名结果事件进来会把映射覆盖成 ""
      if (p.toolUseId && p.tool) taskToolOf.set(p.toolUseId, p.tool)
      if (p.tool === 'TaskCreate' && typeof args.subject === 'string' && args.subject) {
        taskItems.set(p.toolUseId || `t${ev.seq}`, { id: p.toolUseId || `t${ev.seq}`, subject: args.subject, status: 'pending' })
      } else if (p.tool === 'TaskUpdate' && args.taskId !== undefined) {
        const key = String(args.taskId)
        if (args.status === 'deleted') {
          // 删除:列表里不再显示(claude 没有 TaskDelete 工具,走 status=deleted)
          taskItems.delete(key)
        } else {
          const cur = taskItems.get(key)
          const subject = typeof args.subject === 'string' && args.subject ? args.subject : cur?.subject ?? `任务 ${key}`
          const status = normStatus(args.status)
          if (status) taskItems.set(key, { id: key, subject, status })
          else if (cur) taskItems.set(key, { ...cur, subject })
        }
      } else if ((p.tool === 'TodoWrite' || p.tool === 'update_plan' || p.tool === 'todo') && Array.isArray(args.todos ?? args.plan)) {
        // TodoWrite 的 todos 是全量快照(不是增量),直接整表替换。
        // pi 的 todo 工具后端已把结果 details.tasks 翻成同款 {todos:[…]}。
        const next = new Map<string, TaskItem>()
        for (const t of (args.todos ?? args.plan) as any[]) {
          if (!t || typeof t !== 'object') continue
          const text = t.content ?? t.step ?? t.text
          if (typeof text !== 'string' || !text) continue
          next.set(String(t.id ?? text), { id: String(t.id ?? text), subject: text, status: normStatus(t.status) ?? 'pending' })
        }
        taskItems.clear()
        for (const [k, v] of next) taskItems.set(k, v)
      }
    } catch { /* args 截断:状态不完整也比丢了好 */ }
    // 结果事件(TaskCreate 拿真 id / TaskList 全表重建)。
    if (p.toolUseId && p.result) {
      const tool = taskToolOf.get(p.toolUseId)
      if (tool === 'TaskCreate') {
        const tmpKey = p.toolUseId
        const tmp = taskItems.get(tmpKey)
        if (tmp) {
          const key = extractTaskId(p.result) || tmpKey
          taskItems.delete(tmpKey)
          taskItems.set(key, { ...tmp, id: key })
        }
      } else if (tool === 'TaskList') {
        // 全表重建:结果是 claude 的权威快照。JSON 数组或文本行都认
        // (实测是文本:"#1 [completed] 标题"),重建顺带清掉已删除的任务。
        let list: { id?: string; taskId?: string; subject?: string; title?: string; status?: string }[] | null = null
        try {
          const v = JSON.parse(p.result)
          if (Array.isArray(v)) list = v
        } catch { /* 文本结果走下面的行解析 */ }
        if (!list) list = parseTaskListText(p.result)
        if (list.length) {
          const next = new Map<string, TaskItem>()
          for (const t of list) {
            if (!t || typeof t !== 'object') continue
            const id = String(t.id ?? t.taskId ?? '')
            const subject = t.subject ?? t.title
            if (id && typeof subject === 'string' && subject) {
              next.set(id, { id, subject, status: normStatus(t.status) ?? 'pending' })
            }
          }
          if (next.size) {
            taskItems.clear()
            for (const [k, v2] of next) taskItems.set(k, v2)
          }
        }
      }
    }
  }
  return [...taskItems.values()]
})

// 顶部任务面板的完成计数。
const taskDone = computed(() => sessionTasks.value.filter((t) => t.status === 'completed').length)

const cards = computed<Card[]>(() => {
  const out: Card[] = []
  const toolIndex = new Map<string, number>() // toolUseId → out 下标
  const apprIndex = new Map<string, number>() // reqId → out 下标
  const askIndex = new Map<string, number>() // ask reqId → out 下标
  // 隐藏的任务类工具的 toolUseId:它们的结果事件(tool 名可能为空)一并隐藏。
  const hiddenToolIds = new Set<string>()
  for (let i = 0; i < messages.value.length; i++) {
    const ev = messages.value[i]
    switch (ev.kind) {
      case 'user':
        if (typeof ev.payload === 'string' && ev.payload) out.push({ key: `m${ev.seq}`, kind: 'user', text: ev.payload })
        break
      case 'slash_commands': {
        // CLI 指令清单(元信息):记进响应式列表喂给 Composer,不渲染卡片。
        const p = ev.payload
        if (Array.isArray(p) && p.every((x) => typeof x === 'string') && p.length) {
          cliCommands.value = p as string[]
        }
        break
      }
      case 'skills': {
        const p = ev.payload
        if (Array.isArray(p)) {
          codexSkills.value = p.filter((x): x is { name: string; description: string } =>
            !!x && typeof x === 'object' && typeof x.name === 'string' && typeof x.description === 'string')
        }
        break
      }
      case 'assistant_text':
        if (typeof ev.payload === 'string' && ev.payload) out.push({ key: `m${ev.seq}`, kind: 'assistant', text: ev.payload })
        break
      case 'reasoning': {
        // 耗时优先用服务端记下的实测值:Manager 在思考段收尾时把「首个思考增量
        // → 完整思考块落库」的跨度写进 payload.durationMs(见 internal/agent
        // 的 pump)。它不受 created_at 秒精度、也不受中途穿插的子 agent 通知影响。
        // 老数据是裸字符串(那时没记起点),回退到推算:前一条事件(用户消息/
        // 权限答复/上一工具)到本条的时间差。不能量"本条→下一条"—— thinking
        // 完整消息与其后的正文/工具调用同一秒落库,那个差恒为 0(DB 实测)。
        // created_at 是秒精度(RFC3339),短思考常与上一条事件同秒:此时差为 0,
        // 但"有上一条可量"本身就该报时间(fmtThink 兜底报 1 秒),不能用真值
        // 判空 —— 否则卡片只剩"思考过程"四个字(实测 103 条里踩中 13 条)。
        const rp = ev.payload
        const text = typeof rp === 'string' ? rp : (rp as AgentReasoning | null)?.text
        if (typeof text === 'string' && text) {
          let thinkMs: number | undefined
          if (typeof rp === 'object' && rp !== null && typeof (rp as AgentReasoning).durationMs === 'number') {
            thinkMs = (rp as AgentReasoning).durationMs
          }
          if (thinkMs == null) {
            for (let j = i - 1; j >= 0; j--) {
              const prev = messages.value[j]
              if (prev.kind === 'reasoning_delta' || prev.kind === 'assistant_delta') continue
              const t0 = Date.parse(prev.createdAt)
              const t1 = Date.parse(ev.createdAt)
              if (Number.isFinite(t0) && Number.isFinite(t1)) thinkMs = Math.max(0, t1 - t0)
              break
            }
          }
          out.push({ key: `m${ev.seq}`, kind: 'reasoning', text, thinkMs })
        }
        break
      }

      case 'error': {
        const p = ev.payload as { message?: string } | null
        // message 为空时不能拿 payload 对象兜底 —— 模板插值对象会渲染成
        // "[object Object]"(中断回合曾落过空 message 的 error 事件)。
        out.push({ key: `m${ev.seq}`, kind: 'error', text: p?.message || (typeof ev.payload === 'string' ? ev.payload : '发生错误') })
        break
      }
      case 'compaction': {
        // 上下文压缩:完成/失败渲染成居中系统提示线(📦 已压缩 + token 变化);
        // phase=start 是进行中的瞬态,只喂 StatusBar 的 compacting,不进时间线。
        const p = ev.payload as AgentCompaction | null
        if (p && p.phase !== 'start') out.push({ key: `m${ev.seq}`, kind: 'system', compaction: p })
        break
      }
      case 'system_info': {
        // api_error 重试 / 回合统计 / 离开 recap:同样是居中系统提示线
        // (hapi SystemMessage 同款),不接的话过载重试期间像卡死。
        const p = ev.payload as AgentSystemInfo | null
        if (p && p.type) out.push({ key: `m${ev.seq}`, kind: 'system', sysinfo: p })
        break
      }
      case 'ask_user': {
        // agent 向用户提问:选项卡,回答走 api.agentAnswer。
        const p = ev.payload as AgentAskUser | null
        if (p && p.reqId && p.questions?.length) {
          out.push({ key: `m${ev.seq}`, kind: 'askuser', ask: p })
          askIndex.set(p.reqId, out.length - 1)
        }
        break
      }
      case 'ask_user_result': {
        // 回答回执:按 reqId 回填提问卡(历史回放显示已选/取消)。
        const p = ev.payload as AgentAskUserResult | null
        const i = p?.reqId ? askIndex.get(p.reqId) : undefined
        if (i !== undefined && p) out[i].askResult = p
        break
      }
      case 'tool_call': {
        const p = ev.payload as AgentToolCall
        // 子 agent 的过程事件:挂到父 Task/Agent 卡(按 parentToolUseId 找),
        // 不进主时间线。父卡可能还没到(事件顺序异常/历史截断),丢掉就好 ——
        // 过程是锦上添花,不值得为它单开卡。
        if (p.parentToolUseId) {
          const host = toolIndex.get(p.parentToolUseId)
          if (host !== undefined && out[host].steps) {
            const steps = out[host].steps!
            const i = p.toolUseId ? steps.findIndex((s) => s.toolUseId === p.toolUseId) : -1
            if (i >= 0) {
              steps[i] = { ...steps[i]!, tool: p.tool || steps[i]!.tool,
                args: p.args || steps[i]!.args, result: p.result ?? steps[i]!.result,
                state: p.state, images: p.images ?? steps[i]!.images, diff: p.diff ?? steps[i]!.diff }
            } else {
              steps.push(p)
            }
          }
          break
        }
        // Task 套件与 TodoWrite 不出卡:状态汇进顶部 sessionTasks 面板。
        // 结果事件的 tool 可能为空串(claude 老数据:tool_result 不带名),
        // 靠记录下来的 toolUseId 追溯隐藏,否则会兜底单开一张卡漏进时间线。
        if (p.toolUseId && hiddenToolIds.has(p.toolUseId)) break
        if (TASK_PANEL_TOOLS.has(p.tool)) {
          if (p.toolUseId) hiddenToolIds.add(p.toolUseId)
          break
        }
        // 结果事件:合进已有的工具卡;没找到(历史被截断/顺序异常)就单开一张。
        if (p.toolUseId && toolIndex.has(p.toolUseId)) {
          const card = out[toolIndex.get(p.toolUseId)!]
          if (card.call) {
            card.call = { ...card.call, tool: p.tool || card.call.tool,
              args: p.args || card.call.args, result: p.result ?? card.call.result,
              state: p.state, images: p.images ?? card.call.images, diff: p.diff ?? card.call.diff }
          }
          break
        }
        // 子 agent 宿主卡(Task/Agent)预置 steps,过程事件有地方挂。
        const isSubagentHost = p.tool === 'Task' || p.tool === 'Agent' || p.tool === 'CodexAgent'
        out.push({ key: `m${ev.seq}`, kind: 'tool', call: p, ...(isSubagentHost ? { steps: [] } : {}) })
        if (p.toolUseId) toolIndex.set(p.toolUseId, out.length - 1)
        break
      }
      case 'permission_request': {
        const p = ev.payload as AgentPermissionReq
        // 同一 reqId 重复到达(重连补差与推送重合等):并进已有卡,不再单开一张。
        if (p.reqId && apprIndex.has(p.reqId)) {
          const card = out[apprIndex.get(p.reqId)!]
          if (card.extraReqs) card.extraReqs.push(p)
          else if (card.req && card.req.reqId !== p.reqId) card.extraReqs = [p]
          break
        }
        // 子 agent 的审批:driver 按 sidechain 待批的 tool_use(工具名+input)
        // 认出了宿主(parentToolUseId = Task 调用的 id),直接嵌进宿主卡 ——
        // 审批在 Task 卡内问答,答复即隐,不再单开一张卡占主线。宿主挂着
        // 未答复的审批(同卡并发两问)时嵌不进,落回下面的老路单开一张;
        // 已答复的会被下一条替换着顶上(一个宿主一生会有多次审批)。
        if (p.parentToolUseId) {
          const i = toolIndex.get(p.parentToolUseId)
          const c = i !== undefined ? out[i] : undefined
          if (c && c.kind === 'tool' && c.call && !(c.pendingReq && !c.resolved)) {
            c.pendingReq = p
            const local = decided.value.get(p.reqId)
            c.resolved = local ? { ...local } : undefined
            if (p.reqId && i !== undefined) apprIndex.set(p.reqId, i)
            break
          }
        }
        // 宿主卡配对,先精确后启发:
        // 精确 —— codex 的审批 reqId 就是工具卡的 toolUseId(同一个 itemId),
        // 并行调用各归各;靠"跟前找"会张冠李戴(并行三条命令时审批全配到
        // 相邻卡上),甚至配不上单开出一张审批卡。
        // 启发 —— claude 的审批不带工具调用 id,沿用"跟前 3 张同工具
        // running 卡"(claude 的 tool_use 与审批紧邻,基本串行)。
        // 两条路都要校验:同工具、running、未挂过审批,否则继续往下找。
        let host: (typeof out)[number] | undefined
        const exact = p.reqId ? toolIndex.get(p.reqId) : undefined
        if (exact !== undefined) {
          const c = out[exact]
          if (c.kind === 'tool' && c.call && c.call.tool === p.tool && c.call.state === 'running' && !c.pendingReq) host = c
        }
        if (!host) {
          // 往前看 3 张并包含最后一张(刚推入的 tool_use 卡就是它)。
          const near = out.slice(-3)
          host = [...near].reverse().find((cd) =>
            cd.kind === 'tool' && cd.call && cd.call.tool === p.tool && cd.call.state === 'running' && !cd.pendingReq)
        }
        if (host) {
          host.pendingReq = p
          const local = decided.value.get(p.reqId)
          host.resolved = local ? { ...local } : undefined
          if (p.reqId) apprIndex.set(p.reqId, out.indexOf(host))
          break
        }
        // 本端已答复但 WS 回执未到(弱网/断线)时,先按本地记录收起按钮。
        const local = decided.value.get(p.reqId)
        out.push({ key: `m${ev.seq}`, kind: 'approval', req: p, resolved: local ? { ...local } : undefined })
        if (p.reqId) apprIndex.set(p.reqId, out.length - 1)
        break
      }
      case 'permission_result': {
        const p = ev.payload as { reqId?: string; allow?: boolean; session?: boolean; cancelled?: boolean }
        const i = p.reqId ? apprIndex.get(p.reqId) : undefined
        if (i !== undefined) out[i].resolved = { allow: !!p.allow, session: !!p.session, cancelled: !!p.cancelled }
        break
      }
      // status 不渲染:回合状态走下面的 turnState。
    }
  }
  // 子 agent 的审批单开卡(嵌入失败时的兜底):答复完就撤出主线。
  const kept = out.filter((c) => !(c.kind === 'approval' && c.resolved && c.req?.parentToolUseId))
  return groupToolCards(kept)
})

// ---- 工具详情弹窗(全局唯一,视图层) ----
// 单卡头部 / 组卡行 / 子过程条目点击都打开同一个弹窗。挂在视图层是因为
// 实时回合里卡片会重组(审批请求把卡拆出组、答复后并回,tool_use 追加
// 改变分组),卡片内部挂的弹窗会随卡片卸载而消失 —— 之前 bash 卡
// 「点开就关」就是这么来的。
const detailCall = ref<AgentToolCall | null>(null)
// 弹窗展示"活"的对象:按 toolUseId 从 cards 里取当前最新那份 —— 结构重组
// 换了对象引用、结果晚到回填,弹窗内容都跟着时间线走,而不是定格在
// 点开那一刻的快照。找不到(理论上不会)退回快照。
const liveDetail = computed<AgentToolCall | null>(() => {
  const c = detailCall.value
  if (!c) return null
  if (!c.toolUseId) return c
  for (const card of cards.value) {
    if (card.kind === 'tool') {
      if (card.call?.toolUseId === c.toolUseId) return card.call
      const step = card.steps?.find((s) => s.toolUseId === c.toolUseId)
      if (step) return step
    } else if (card.kind === 'toolgroup') {
      const m = card.groupCalls?.find((g) => g.toolUseId === c.toolUseId)
      if (m) return m
    }
  }
  return c
})

// ---- 工具卡聚合(hapi buildVisibleChatBlocks 的精简版) ----
// 连续 ≥2 张"可组"工具卡(混排不限同类)合一张 ToolGroupCard。
// 聚合规则(hapi buildVisibleChatBlocks 同款):连续的工具卡混排聚合成一张
// 组卡 —— 不限同类(Read+Grep+Bash+Edit 连着出就进同一组),只有少数例外
// 单独成卡:子 agent 启动类(里程碑)、计划类、待审批的(要等决定)。
// 注意:聚合只在渲染层,toolUseId 索引(结果合并、审批内嵌)都已完成,
// 组卡是最终展示形态,不需要再参与回填。
const UNGROUPABLE_TOOLS = new Set([
  // 里程碑:开 agent / 跨 agent 通信,时间线上值得单独一卡
  'Task', 'Agent', 'CodexAgent', 'TeamCreate', 'TeamDelete', 'SendMessage',
  'Skill', 'spawn_agent', 'send_input', 'send_message', 'resume_agent',
  'followup_task', 'wait_agent', 'close_agent', 'interrupt_agent', 'list_agents',
  // 计划类:进任务面板或单独成卡
  'TodoWrite', 'update_plan', 'todo', 'ExitPlanMode', 'exit_plan_mode', 'CodexReasoning',
  // codex 长期目标:里程碑级,单独成卡
  'CodexGoal',
])

// compactionText 压缩提示文案(hapi SystemMessage 同款语义):微压缩报省下
// 多少,整压报压缩前规模;没带数字就说一句"已压缩";失败带原因。
function compactionText(p: AgentCompaction): string {
  if (p.failed) return p.error ? `上下文压缩失败:${p.error}` : '上下文压缩失败'
  if (p.micro) {
    if (p.tokensSaved) return `上下文已压缩(省下 ${p.tokensSaved.toLocaleString()} tokens)`
    return '上下文已压缩'
  }
  if (p.preTokens) return `会话已压缩(原上下文 ${p.preTokens.toLocaleString()} tokens)`
  return '会话已压缩'
}

// 系统状态使用与操作栏一致的线性图标。
function sysinfoIcon(p: AgentSystemInfo) {
  switch (p.type) {
    case 'api_error': return p.retry || p.status === 'retrying' ? HourglassOutline : WarningOutline
    case 'turn_duration': return TimeOutline
    case 'task_notification': {
      if (p.status === 'failed') return WarningOutline
      if ((p.text || '').startsWith('Monitor event:')) return RadioOutline
      return NotificationsOutline
    }
    default: return ChatbubbleOutline
  }
}

// sysinfoText 系统信息行文案(hapi presentation 同款):api_error 重试进度、
// 回合结束统计、离开期间的 recap。
function sysinfoText(p: AgentSystemInfo): string {
  switch (p.type) {
    case 'api_error': {
      if (p.retry && p.maxRetry) return `API 错误,重试中(${p.retry}/${p.maxRetry})`
      if (p.status === 'retrying') return `${p.text || 'API 错误,重试中'}${p.error ? `:${p.error}` : ''}`
      if (p.maxRetry) return `API 错误:重试已达上限(${p.maxRetry} 次)${p.error ? `:${p.error}` : ''}`
      return `API 错误${p.error ? `:${p.error}` : ''}`
    }
    case 'turn_duration': {
      const sec = Math.round((p.durationMs ?? 0) / 1000)
      const dur = sec >= 60 ? `${Math.floor(sec / 60)} 分 ${sec % 60} 秒` : `${sec} 秒`
      const parts = [`回合完成 · ${dur}`]
      if (p.turns) parts.push(`${p.turns} 轮`)
      return parts.join(' · ')
    }
    case 'away_summary':
      return p.text ? `recap:${p.text}` : 'recap'
    default:
      return p.text || p.error || ''
  }
}

// notifyLabel / notifySummary 后台通知卡(sysinfoText 已不覆盖 task_notification,
// 单独拆出来):Monitor 的 summary 形如 'Monitor event: "名字"',剥前缀取名字;
// 正文走 markdown 渲染,不再塞一行纯文本。
function notifyLabel(p: AgentSystemInfo): string {
  if ((p.text || '').startsWith('Monitor event:')) return '监视器'
  if (p.status === 'failed') return '后台任务失败'
  if (p.status === 'completed') return '后台任务完成'
  return p.status ? `后台任务(${p.status})` : '后台任务'
}

function notifySummary(p: AgentSystemInfo): string {
  return (p.text || '').replace(/^Monitor event:\s*/, '')
}

// groupableToolCard 一张工具卡能否进组:非例外工具、且没有未决审批
// (已答复的审批照常进组,审批内嵌的展示由详情弹窗兜底)。
function groupableToolCard(c: Card): boolean {
  return c.kind === 'tool' && !!c.call && !UNGROUPABLE_TOOLS.has(c.call.tool)
    && !isViewImageTool(c.call.tool) && !c.call.images?.length
    && !(c.pendingReq && !c.resolved)
}

function groupToolCards(cards: Card[]): Card[] {
  const out: Card[] = []
  let i = 0
  while (i < cards.length) {
    if (!groupableToolCard(cards[i])) {
      out.push(cards[i])
      i++
      continue
    }
    // 收集连续可组工具,不限同类(hapi:混排进同一组,标题按主导意图起)。
    const group: AgentToolCall[] = [cards[i].call!]
    let j = i + 1
    while (j < cards.length && groupableToolCard(cards[j])) {
      group.push(cards[j].call!)
      j++
    }
    if (group.length < 2) {
      out.push(cards[i])
      i++
      continue
    }
    out.push({ key: `g${cards[i].key}`, kind: 'toolgroup', groupCalls: group })
    i = j
  }
  return out
}

// fmtThink 思考耗时文案(思考过程摘要用):秒/分秒,两三秒的短思考只报秒。
function fmtThink(ms: number): string {
  const sec = Math.max(1, Math.round(ms / 1000))
  return sec >= 60 ? `${Math.floor(sec / 60)} 分 ${sec % 60} 秒` : `${sec} 秒`
}

// 最近一次回合的执行时长(StatusBar 在 idle 时展示,像 claude code 底部那样
// 完成后仍报本次耗时):取最后一条 turn_duration 事件,而非本地秒表 ——
// 刷新/重进历史会话同样拿得到。
const lastTurnMs = computed<number | undefined>(() => {
  for (let i = messages.value.length - 1; i >= 0; i--) {
    const ev = messages.value[i]
    if (ev.kind === 'system_info') {
      const p = ev.payload as AgentSystemInfo | null
      if (p?.type === 'turn_duration') return p.durationMs
    }
  }
  return undefined
})

// 列表和详情共用会话当前状态。历史只有最新一页,长回合的 running 事件
// 可能早已不在这一页里,不能因为没有状态事件就误判为空闲。
const turnState = computed(() => selected.value?.status ?? 'dead')

// 回合起点来自服务端的状态推送/订阅快照,不从分页历史中查找。
const turnStartedAt = ref<number | undefined>()
watch(selectedId, () => { turnStartedAt.value = undefined }, { flush: 'sync' })

function applyTurnStatus(ev: AgentEvent) {
  const p = ev.payload as AgentStatusPayload | null
  if (p?.state !== 'running' && p?.state !== 'idle') return
  if (selected.value) selected.value.status = p.state
  if (p.state === 'idle') {
    turnStartedAt.value = undefined
    return
  }
  // 旧服务端的实时状态没有起点字段时用事件时间兜底;重复 running 不重新起表。
  const t = p.turnStartedAt ?? turnStartedAt.value ?? Date.parse(ev.createdAt)
  if (Number.isFinite(t) && t > 0) turnStartedAt.value = t
}

// 压缩进行中(claude code 底部 Compacting… 同款):从后往前找,先碰到
// 压缩事件就看它是不是 start;先碰到回合状态/正文/用量就说明压缩已经
// 结束(边界事件或新一轮输出都排在 start 后面)。
const compacting = computed(() => {
  for (let i = messages.value.length - 1; i >= 0; i--) {
    const ev = messages.value[i]
    if (ev.kind === 'compaction') return (ev.payload as AgentCompaction | null)?.phase === 'start'
    if (ev.kind === 'status' || ev.kind === 'assistant_text' || ev.kind === 'usage') return false
  }
  return false
})

// 任务类工具:时间线不出卡,状态只进顶部 sessionTasks 面板(hapi 同款)。
const TASK_PANEL_TOOLS = new Set([
  'TaskCreate', 'TaskUpdate', 'TaskList', 'TaskGet', 'TodoWrite', 'update_plan', 'todo',
])

// 最新 token 用量(StatusBar 上下文占用):取最后一条 usage 事件。
const latestUsage = computed<AgentUsage | null>(() => {
  for (let i = messages.value.length - 1; i >= 0; i--) {
    const ev = messages.value[i]
    if (ev.kind === 'usage') return ev.payload as AgentUsage
  }
  return null
})

// 有待决审批(工具卡内嵌或独立卡)或未答提问:StatusBar 状态优先显示。
const pendingApproval = computed(() =>
  cards.value.some((c) => (c.kind === 'approval' && !c.resolved) || (c.kind === 'tool' && c.pendingReq && !c.resolved)),
)
const pendingAsk = computed(() =>
  cards.value.some((c) => c.kind === 'askuser' && !c.askResult && c.ask?.blocking !== false),
)

// ---- 流式输出(瞬态增量,不进 messages) ----
// assistant_delta / reasoning_delta 是 --include-partial-messages 的逐段增量:
// 只在 WS 上广播、不落库,完整消息随后到达并落库。这里攒两块缓冲区直播,
// 生成块边界(完整消息、工具调用、错误、回合结束)到达即清空 —— 缓冲区只负责
// "正在生成"的那一段,历史回放完全靠落库消息,不依赖它。服务端在同一个边界上
// 清它的缓冲(manager 的 isStreamBoundary),并给中途订阅的客户端补一份
// stream_snapshot;两边的边界判断是一对,必须同步改。
const streamText = ref('')
const streamThink = ref('')
// 思考秒表(直播卡"思考中 · N 秒"用):首个思考增量到达起表、每秒跳一下,
// 生成块边界停表 —— 一次回合里多段思考各计各的。
// 起点就是增量到达的这一刻:上一条持久化消息可能是十几秒前的工具调用/审批,
// 拿它当起点会读出虚高的读数(实际想了 3 秒,表上却是 8 秒)。服务端在思考
// 起点处记时(落库的 durationMs),这里与之对齐。
const thinkStartAt = ref(0)
const thinkNow = ref(0)
let thinkTimer: ReturnType<typeof setInterval> | undefined
// 直播快照带回来的"这段思考已经走了多久":快照要先把正文塞进 streamThink,
// 而下面这个 watch 是延迟执行的 —— 先记在这里,由它消费一次。
let snapThinkMs = 0
const thinkElapsedMs = computed(() => Math.max(0, thinkNow.value - thinkStartAt.value))
watch(streamThink, (v, old) => {
  if (v && !old) {
    // 夹到 0 以上再走:快照给的时长来自另一台机器,万一比本地时钟还大,起点
    // 会落到未来、读数被 max(0,…) 夹死在 0(看着就是卡住)。
    const done = Math.max(0, snapThinkMs)
    snapThinkMs = 0
    thinkStartAt.value = Date.now() - done
    thinkNow.value = Date.now()
    thinkTimer = setInterval(() => { thinkNow.value = Date.now() }, 1000)
  } else if (!v) {
    // 缓冲清空 = 生成块结束:停表。
    snapThinkMs = 0
    if (thinkTimer) {
      clearInterval(thinkTimer)
      thinkTimer = undefined
    }
  } else {
    // 同一段思考的后续增量(值非空→非空):表接着跑。这里也不留快照时长,
    // 免得它被下一段思考当成自己的起点。
    snapThinkMs = 0
  }
})
onBeforeUnmount(() => { if (thinkTimer) clearInterval(thinkTimer) })
watch([streamText, streamThink], () => scrollBottom())

// ---- 重连标识 ----
// WS 断开(弱网、服务重启、手机切后台被系统断网)时顶部挂一条"正在重连",接回来
// 再留 2 秒"已重新连接"。退避最长 15 秒,不给标识的话画面就是彻底不动 —— 用户
// 分不清是网断了还是 agent 卡住了。首连不显示:进页面本来就没有内容,标识只会
// 闪一下;桌面 Alt-Tab 也不显示(连接还好着,只补差),只有真换了连接才挂。
type WSState = 'ok' | 'down' | 'back'
const wsState = ref<WSState>('ok')
let wsBackTimer: number | undefined
function wsDown() {
  // 收尾计时器一并清掉:"已重新连接"的 2 秒里又断了的话,它到点会把标识收走,
  // 而那会儿其实是断线状态,得一直亮着。
  window.clearTimeout(wsBackTimer)
  wsState.value = 'down'
}
function wsUp() {
  if (wsState.value !== 'down') return // 首连/重复 open:不闪标识
  wsState.value = 'back'
  wsBackTimer = window.setTimeout(() => { wsState.value = 'ok' }, 2000)
}

// ---- WS 推送 ----
const ws = new AgentWS((e) => {
  if (e.type === 'message') {
    const ev = e.event
    if (ev.sessionId !== selectedId.value) return
    // 订阅状态快照无 seq,直接恢复状态与计时,不进历史也不参与消息去重。
    if (ev.kind === 'status' && !ev.seq) {
      applyTurnStatus(ev)
      if ((ev.payload as AgentStatusPayload | null)?.state === 'idle') {
        streamText.value = ''
        streamThink.value = ''
      }
      return
    }
    // 流式增量:无 seq(不落库),不走去重,直接进缓冲区。
    if (ev.kind === 'assistant_delta' || ev.kind === 'reasoning_delta') {
      const t = typeof ev.payload === 'string' ? ev.payload : ''
      if (ev.kind === 'assistant_delta') streamText.value += t
      else streamThink.value += t
      return
    }
    // 直播快照:订阅(退出重进、切后台回来)时服务端把当前生成块已经流过的
    // 正文/思考一次补来 —— 增量是瞬态的,只靠增量会从半截开始显示。这里是
    // 覆盖不是追加(快照即当前全量),秒表也按它带的已进行时长续上。
    if (ev.kind === 'stream_snapshot') {
      const p = ev.payload as AgentStreamSnapshot | null
      const prevThink = streamThink.value
      streamText.value = p?.text || ''
      snapThinkMs = p?.think ? (p.thinkMs ?? 0) : 0
      streamThink.value = p?.think || ''
      // 值与缓冲里一样时 watch 不会跑(重连时本来就有内容):这次的时长自己
      // 消费掉,别留给下一段思考。
      if (streamThink.value === prevThink) snapThinkMs = 0
      return
    }
    // 收尾事件(完整消息、工具调用、错误…)清掉直播缓冲区,但有些事件不结束
    // 当前的生成块:子 agent 通知(task_notification)、API 重试进度(api_error)
    // 与 running 状态 —— 它们常在思考进行中穿插到达(子 agent 跑着时通知每
    // 1-2 秒一条)。清了不只是直播卡闪断:下一个增量会以"刚刚"为起点重新起表,
    // 秒表读数就永远停在 1 秒、再也不涨。服务端拿同一套判断清它的直播缓冲
    // (manager 的 isStreamBoundary),两处必须同步改。
    const midStream = ev.kind === 'queued_add' || ev.kind === 'queued_remove'
      || (ev.kind === 'status' && (ev.payload as { state?: string } | null)?.state === 'running')
      || (ev.kind === 'system_info'
        && ['task_notification', 'api_error'].includes((ev.payload as { type?: string } | null)?.type || ''))
    if (!midStream) {
      streamText.value = ''
      streamThink.value = ''
    }
    // 排队消息的入队/出队:不落库(无 seq),不走 seq 去重。出队有两种
    // 来源 —— 服务端回合结束放行(随后的 user 事件照常到达)与撤回。
    if (ev.kind === 'queued_add') {
      const p = ev.payload as AgentQueuedMsg | null
      if (p && !queued.value.some((q) => q.id === p.id)) queued.value.push(p)
      return
    }
    if (ev.kind === 'queued_remove') {
      const p = ev.payload as { id: number } | null
      if (p) queued.value = queued.value.filter((q) => q.id !== p.id)
      return
    }
    // seq 去重:REST 响应已本地追加过,推送与补差重合的也在这里丢掉。
    if (ev.seq <= maxSeq.value) return
    messages.value.push(ev)
    if (ev.kind === 'status') applyTurnStatus(ev)
  } else if (e.type === 'exit') {
    // exit 只发给会话订阅者:正在看这个会话才收得到。排队消息不动 ——
    // 队列在服务端,进程死了也还在,复活后的回合结束会接着放行。
    if (e.sessionId !== selectedId.value) return
    streamText.value = ''
    streamThink.value = ''
    markDead(e.sessionId)
  } else if (e.type === 'session') {
    // 会话状态变化(watch 观察者):列表实时刷新,不管当前看没看它。
    // 不认识的 id(别的设备新建的)先不管,等下次进页面拉列表。
    const s = sessions.value.find((x) => x.id === e.sessionId)
    if (s) {
      s.status = e.status
      if (e.title && !s.title) s.title = e.title
    }
    if (e.sessionId === selectedId.value && e.status !== 'running') turnStartedAt.value = undefined
  } else if (e.type === 'close') {
    // 断了:ws 自己按退避重连,这里只负责把标识挂上。
    wsDown()
  } else if (e.type === 'open') {
    // (重)连上:按 seq 补差,期间丢的推送都找得回来。
    wsUp()
    catchUp()
  }
})

function markDead(id: string) {
  const s = sessions.value.find((x) => x.id === id)
  if (s) s.status = 'dead'
  if (id === selectedId.value) turnStartedAt.value = undefined
  // 排队消息不清:队列在服务端持久化,会话复活后回合结束会接着放行。
}

// 补差一页的服务端上限(handler:limit>1000 不合法,回落到 200)。断线久了
// ——手机切后台几十分钟——丢的推送远超一页,只补一页会把时间线永远卡在切走
// 那一刻:补回来的最后一条与随后到达的实时推送之间隔着一整个空洞,画面上
// 就是"还在冒切出去那会儿的消息"。必须循环拉到追平(不满一页即到底)。
const CATCHUP_PAGE = 1000

async function catchUp() {
  const id = selectedId.value
  if (!id) return
  try {
    for (;;) {
      const after = maxSeq.value
      const got = await api.agentMessages(id, { afterSeq: after, limit: CATCHUP_PAGE })
      // 补差期间用户换了会话:这批事件不属于当前时间线,丢弃重来。
      if (selectedId.value !== id) return
      for (const ev of got) {
        if (ev.seq > maxSeq.value) messages.value.push(ev)
      }
      // 补到了落库消息 = 切走时那段流式已经收尾:清掉瞬态缓冲区。否则残留的
      // 半截文字会跟完整消息并排显示,而且 agent 早已跑完、不再有事件来清它。
      if (got.length) { streamText.value = ''; streamThink.value = '' }
      // 不满一页 = 追平;maxSeq 没前进 = 补回来的全是已有事件,保底断循环。
      if (got.length < CATCHUP_PAGE || maxSeq.value <= after) break
      // 一页上千条,让出一帧再拉下一页:手机上别把主线程堵死。
      await nextTick()
    }
    // 排队事件不落库,seq 补差找不回:断线期间的入队/放行/撤回重拉一遍。
    queued.value = await api.agentQueue(id)
    // 重连期间 watch 的状态推送可能丢失,从当前会话快照恢复状态。
    await loadSessions(true)
  } catch { /* 下次重连再补 */ }
}

// ---- 切后台回来 ----
// 手机切走一段时间再回来:后台期间 WS 多半已经断了,而且常常是半开的 ——
// readyState 还报 OPEN、onclose 不触发,于是既不重连也不补差,时间线就停在
// 切走那一刻(与 TerminalView 同款问题,那里靠 probe 探活)。
// 这里不看连接状态,直接换一条新连接:半开连接接收缓冲里压着的旧流式增量
// 也一并丢掉,老老实实按 seq 从库里重放 —— 否则那些增量会在回来后一次性
// "流"出来,把切走那段又演一遍,而 agent 其实早跑到后面去了。
// 有些 WebView / iOS 从后台回来只报 focus 不报 visibilitychange,两个都听;
// 1 秒内只当一次,桌面上来回切窗口不至于反复重连。
let resumeAt = 0
// 真被切到后台过(手机切走 / 桌面切标签页)才换连接:半开连接只有拆掉重连
// 才能救。只是窗口失焦又回来(桌面 Alt-Tab)时连接好着呢,补一次差就够。
let wasHidden = false
function onVisibility() {
  if (document.hidden) { wasHidden = true; return }
  onResume()
}
function onResume() {
  if (document.hidden) return
  const now = Date.now()
  if (now - resumeAt < 1000) return
  resumeAt = now
  if (wasHidden) {
    wasHidden = false
    // 半开连接的 readyState 还报 OPEN、onclose 根本不会触发,所以这里主动补一次
    // "重连中":这次换连接的断档是实打实的(后台里断了几十分钟),标识得亮出来。
    wsDown()
    ws.connect() // onopen → 重订阅 + catchUp(标识转"已重新连接")
  } else if (selectedId.value) {
    catchUp() // 连接还在,只把断档补上
  }
  loadSessions(true) // 后台期间的状态/标题变化补上
}

// ---- 会话打开/关闭 ----
const timelineEl = ref<HTMLElement | null>(null)
// 历史分页:一页 200 条(与 hapi 一致)。打开时只取最新一页,更早的往前翻(顶部按钮)。
const MSG_PAGE = 200
const hasOlder = ref(false)
const loadingOlder = ref(false)

// 手机上聊天视图盖住列表;桌面两栏并排(CSS 处理,这里只管状态)。
// messagesLoading:历史拉取期间时间线显示加载指示,而不是"会话已就绪"
// 的空态文案(新会话里那条误导 —— 打开老会话时它先闪一下再被内容顶掉)。
const messagesLoading = ref(false)
async function openSession(id: string) {
  if (selectedId.value && selectedId.value !== id) ws.unsubscribe(selectedId.value)
  selectedId.value = id
  syncUrl(id) // 打开即写进 URL:刷新/后退都能回到这个会话
  messages.value = []
  messagesLoading.value = true
  streamText.value = ''
  streamThink.value = ''
  decided.value.clear()
  cliCommands.value = []
  codexSkills.value = []
  pendingBubbles.value = []
  queued.value = []
  hasOlder.value = false
  // 清掉上一会话残留的浮标与"在翻历史"标记:否则打开新会话时首屏消息
  // 落库(maxSeq 0→N)会撞上旧的 scrolledUp,凭空记一条"有 1 条新消息"。
  // 两个 ref 声明在本函数下方,但只在此处被调用时读取(非 setup 期),无 TDZ。
  newMsgCount.value = 0
  scrolledUp.value = false
  try {
    const got = await api.agentMessages(id, { limit: MSG_PAGE })
    messages.value = got
    // 拉满一页且最旧一条不是 seq 1,说明前面还有更早的。
    hasOlder.value = got.length >= MSG_PAGE && got[0].seq > 1
    // 排队消息在服务端:打开会话补齐本地队列(页面退出/换设备不丢)。
    queued.value = await api.agentQueue(id)
  } catch (e: any) {
    message.error(e?.message || '加载历史失败')
  } finally {
    messagesLoading.value = false
  }
  ws.subscribe(id)
  scrollBottom(true)
  // 强制跟底后再确认一次:加载/重排期间挤出的计数一律作废。此刻人就在
  // 底部,计数值只可能来自开场的假事件,清成 0 是对的(有别的新事件会照常再计)。
  nextTick(() => { newMsgCount.value = 0 })
}

async function loadOlder() {
  const id = selectedId.value
  if (!id || !messages.value.length || loadingOlder.value) return
  loadingOlder.value = true
  try {
    const got = await api.agentMessages(id, { beforeSeq: messages.value[0].seq, limit: MSG_PAGE })
    if (got.length) {
      // 补出来的消息插在最前;把新增高度加回 scrollTop,视口停在原来的消息上。
      const el = timelineEl.value
      const prevHeight = el?.scrollHeight ?? 0
      const prevTop = el?.scrollTop ?? 0
      messages.value = [...got, ...messages.value]
      nextTick(() => { if (el) el.scrollTop = prevTop + (el.scrollHeight - prevHeight) })
      hasOlder.value = got.length >= MSG_PAGE && got[0].seq > 1
    } else {
      hasOlder.value = false
    }
  } catch (e: any) {
    message.error(e?.message || '加载失败')
  } finally {
    loadingOlder.value = false
  }
}

function backToList() {
  if (selectedId.value) ws.unsubscribe(selectedId.value)
  selectedId.value = null
  syncUrl(null, true) // replace:返回列表不该在历史里留一条"会话"记录,否则浏览器后退又弹回去
  messages.value = []
  queued.value = []
  newMsgCount.value = 0
  scrolledUp.value = false
  loadSessions()
}

// 只在本来就在底部时跟底:往上翻历史时不许把人拽下去。
function scrollBottom(force = false) {
  const el = timelineEl.value
  if (!el) return
  if (!force && el.scrollHeight - el.scrollTop - el.clientHeight > 120) return
  nextTick(() => { el.scrollTop = el.scrollHeight })
}
watch(() => cards.value.length, () => scrollBottom())

// ---- 不在底部时的"新消息"浮标 ----
// 视口距底 >120px 视为"在翻历史":此时新事件到达不跟底,改为计数并
// 在标题栏下浮一条"有 x 条新消息 ↓";点它(或自己滚回底部)清零。手机上信息流
// 从顶部看起,agent 跑着时不断有新事件,没有这条浮标就永远不知道底下
// 已经堆了多少。
const newMsgCount = ref(0)
const scrolledUp = ref(false)
function onTimelineScroll() {
  const el = timelineEl.value
  if (!el) return
  // 加载历史期间布局还在变,挤出的 scroll 事件别当成"用户在翻历史"。
  if (messagesLoading.value) return
  const up = el.scrollHeight - el.scrollTop - el.clientHeight > 120
  // 用户滚回底部:浮标即刻消失(顺滑,不必等事件)。
  if (!up && newMsgCount.value) newMsgCount.value = 0
  scrolledUp.value = up
}
// 新事件到达时若在翻历史:计数 +1;已滚到底则照旧跟底。maxSeq(新事件
// 落库)与 cards 长度(卡片形态变化,如 tool_result 配对成功)都算,
// 但同一事件可能两者都变 —— 用 maxSeq 计数即可覆盖,cards 只负责跟底。
watch(maxSeq, () => {
  if (scrolledUp.value) newMsgCount.value++
})
function jumpToBottom() {
  newMsgCount.value = 0
  scrollBottom(true)
}

// ---- 发送 / 排队 / 打断 / 审批 ----
const sending = ref(false)
// 回合进行中发出的消息进服务端队列(agent_queue 表):回合结束由服务端
// 放行,页面退出/换设备队列都还在 —— 此前队列只活在浏览器内存里,关了
// 页面排队消息就没了。前端只负责展示、入队、撤回,放行不归前端管
// (放行的 user 事件与 queued_remove 推送照常从 WS 到达)。
const queued = ref<AgentQueuedMsg[]>([])
// 排队气泡入列也要跟底(声明在 queued 之后,别再犯 TDZ)。
watch(() => queued.value.length, () => scrollBottom())

// 乐观气泡:发送先入列再等 REST 落库回执(否则断网时消息凭空消失几秒)。
// state: sending = 转圈等回执;failed = 发送失败(⚠ 可重发)。
interface PendingBubble { key: number; text: string; state: 'sending' | 'failed' }
const pendingBubbles = ref<PendingBubble[]>([])
let pendingSeq = 0
watch(() => pendingBubbles.value.length, () => scrollBottom())

function send(text: string) {
  if (!selectedId.value) return
  if (turnState.value === 'running') {
    enqueue(text)
    return
  }
  doSend(text)
}

// 入队:消息交给服务端排队。会话恰好已空闲(前端 running 状态滞后)时
// 服务端会直接发出 —— 响应里区分两种结果,直发的事件照 doSend 的样子进
// 时间线。
async function enqueue(text: string) {
  const id = selectedId.value
  if (!id) return
  try {
    const res = await api.agentEnqueue(id, text)
    if (res.queued && res.item) {
      // WS 推送可能先到(queued_add 按 id 去重),这里兜底补上。
      if (!queued.value.some((q) => q.id === res.item!.id)) queued.value.push(res.item)
    } else if (res.event && res.event.seq > maxSeq.value) {
      messages.value.push(res.event)
    }
  } catch (e: any) {
    message.error(e?.message || '排队失败')
  }
}

// 撤回一条排队消息(发出前);服务端删成功后本地跟着删(queued_remove
// 推送也可能先到,filter 幂等)。
async function cancelQueued(q: AgentQueuedMsg) {
  const id = selectedId.value
  if (!id) return
  try {
    await api.agentQueueCancel(id, q.id)
  } catch (e: any) {
    message.error(e?.message || '撤回失败')
    return
  }
  queued.value = queued.value.filter((x) => x.id !== q.id)
}

async function doSend(text: string) {
  if (!selectedId.value) return
  const s = sessions.value.find((x) => x.id === selectedId.value)
  const wasDead = s?.status === 'dead'
  // 乐观入列:气泡立刻出现在对话流里(转圈),REST 回执到了再换真事件。
  const bubble: PendingBubble = { key: ++pendingSeq, text, state: 'sending' }
  pendingBubbles.value.push(bubble)
  sending.value = true
  try {
    const ev = await api.agentSend(selectedId.value, text)
    if (ev.seq > maxSeq.value) messages.value.push(ev)
    const i = pendingBubbles.value.indexOf(bubble)
    if (i >= 0) pendingBubbles.value.splice(i, 1)
    if (s) {
      // 首条消息即标题:后端已落库,本地同步一下,聊天头立即从路径换成摘要。
      // 规则与后端 titleFromText 一致:第一行,超 30 字省略。
      if (!s.title) {
        const line = text.split(/\r?\n/)[0]!.trim()
        s.title = [...line].length > 30 ? [...line].slice(0, 30).join('') + '…' : line
      }
      // 死会话被后端复活了:本地同步状态,并补一次订阅
      // (打开时订阅在服务端落空,不补就收不到后续推送)。
      if (wasDead) {
        s.status = 'running'
        ws.subscribe(s.id)
      }
    }
  } catch (e: any) {
    // 失败不吞:气泡标 ⚠,点重发再试一次;REST 没回执前消息没落库,
    // 重发不会重复。
    bubble.state = 'failed'
    message.error(e?.message || '发送失败')
  } finally {
    sending.value = false
  }
}

// 重发失败的气泡:doSend 自己会重新 push 一个气泡(且在首个 await 前同步完成),
// 紧接着把旧的抽掉,时间线上不出现重复。
function retrySend(key: number) {
  const b = pendingBubbles.value.find((x) => x.key === key)
  if (!b || b.state !== 'failed' || sending.value) return
  doSend(b.text)
  const j = pendingBubbles.value.indexOf(b)
  if (j >= 0) pendingBubbles.value.splice(j, 1)
}

// 丢弃失败的气泡(放弃这条消息)。
function dropPending(key: number) {
  const i = pendingBubbles.value.findIndex((x) => x.key === key)
  if (i >= 0) pendingBubbles.value.splice(i, 1)
}

// ---- 复制自己发过的消息 ----
// 远端常见诉求:把发给 agent 的命令/长提示转走。平时不打扰,点一下气泡,
// 下方浮现复制键;再点气泡(或点别的气泡)收起。点复制变 ✓ 1.5 秒回弹。
const revealedKey = ref<string | null>(null)
const copiedKey = ref<string | null>(null)
let copyTimer: number | undefined
function toggleCopy(key: string) {
  revealedKey.value = revealedKey.value === key ? null : key
}
async function copySent(key: string, text: string) {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text)
    } else {
      // 非安全上下文(http 访问)没有 clipboard API:隐藏 textarea 兜底。
      const ta = document.createElement('textarea')
      ta.value = text
      ta.style.position = 'fixed'
      ta.style.opacity = '0'
      document.body.appendChild(ta)
      ta.select()
      document.execCommand('copy')
      ta.remove()
    }
    copiedKey.value = key
    window.clearTimeout(copyTimer)
    copyTimer = window.setTimeout(() => { copiedKey.value = null }, 1500)
  } catch {
    message.error('复制失败')
  }
}

// (排队消息的放行在服务端:pump 收到 idle 逐条发,前端不再参与 ——
// 关着页面队列也照常消化,打开时 GET /queue 补齐即可。)

// 打断的即时反馈:int断指令本身 CLI ~20ms 就收到,但回合要收尾(在途
// API 调用、子 agent 清理)才回 idle,这段窗口状态行/按钮没变化就像
// 「按了没反应、卡一会」。发出即标 stopping,回合回到 idle/dead 清掉。
const stopping = ref(false)
async function interrupt() {
  if (!selectedId.value) return
  stopping.value = true
  try {
    await api.agentInterrupt(selectedId.value)
  } catch (e: any) {
    stopping.value = false
    message.error(e?.message || '打断失败')
  }
}
// 回合结束(或进程死了)清打断标记;新回合(running)也清 —— 队列放行的
// 下一条消息开跑时,上一回合的打断标记不该留着。
watch(turnState, (st) => { if (st !== 'running') stopping.value = false })

const approveBusy = ref('')
async function decide(reqId: string, allow: boolean, session = false) {  if (!selectedId.value) return
  approveBusy.value = reqId
  try {
    await api.agentApprove(selectedId.value, reqId, allow, session)
    // 服务端广播 permission_result 会经 WS 回来落库;本地先记一份,
    // 弱网下按钮也立即收起,重连补差后两条记录被同一 reqId 覆盖、不重复渲染。
    decided.value.set(reqId, { allow, session })
    // 换新 Map 引用触发 cards 重算(同 reqId 聚合的那张卡收起按钮)。
    decided.value = new Map(decided.value)
  } catch (e: any) {
    message.error(e?.message || '操作失败')
  } finally {
    approveBusy.value = ''
  }
}

// 回答 agent 的提问:null = 取消。回执(ask_user_result)经 WS 回来落库,
// 这里只负责发 REST + 记 busy。
const askBusy = ref('')
async function answerAsk(reqId: string, answers: Record<string, string[]> | null) {
  if (!selectedId.value) return
  askBusy.value = reqId
  try {
    await api.agentAnswer(selectedId.value, reqId, answers ?? undefined)
  } catch (e: any) {
    message.error(e?.message || '回答失败')
  } finally {
    askBusy.value = ''
  }
}

async function killSession(s: AgentSession) {
  try {
    await api.agentKill(s.id)
    markDead(s.id)
    message.success('已结束')
  } catch (e: any) {
    message.error(e?.message || '结束失败')
  }
}

async function deleteSession(s: AgentSession) {
  try {
    await api.agentDelete(s.id)
    sessions.value = sessions.value.filter((x) => x.id !== s.id)
    if (selectedId.value === s.id) backToList()
    message.success('已删除')
  } catch (e: any) {
    message.error(e?.message || '删除失败')
  }
}

// ---- 多选删除 ----
const selectMode = ref(false)
const selectedIds = ref(new Set<string>())
const deletingSelected = ref(false)
const allSelected = computed(
  () => selectMode.value && sessions.value.length > 0 && selectedIds.value.size === sessions.value.length,
)

function enterSelectMode() {
  selectMode.value = true
  selectedIds.value = new Set()
}

function exitSelectMode() {
  selectMode.value = false
  selectedIds.value = new Set()
}

function toggleSelect(id: string) {
  const next = new Set(selectedIds.value)
  if (next.has(id)) next.delete(id)
  else next.add(id)
  selectedIds.value = next
}

function toggleSelectAll() {
  selectedIds.value = allSelected.value
    ? new Set()
    : new Set(sessions.value.map((s) => s.id))
}

async function deleteSelected() {
  if (!selectedIds.value.size) return
  deletingSelected.value = true
  const ids = [...selectedIds.value]
  let failed = 0
  // 逐个删而不是并发:每个删除都要杀进程树,一窝蜂打过去容易撞车。
  for (const id of ids) {
    try {
      await api.agentDelete(id)
    } catch {
      failed++
    }
  }
  deletingSelected.value = false
  if (failed) message.error(`${failed} 个会话删除失败,其余已删除`)
  else message.success(`已删除 ${ids.length} 个会话`)
  // 正在聊天的会话被删了就回列表;backToList 内部会刷新列表。
  if (selectedId.value && selectedIds.value.has(selectedId.value)) backToList()
  else await loadSessions()
  selectedIds.value = new Set()
}

// ---- 会话设置(模型/思考强度/权限模式) ----
// 思考强度按 agent 各自原生档位给,不强行统一:codex 认 OpenAI 四档
// (minimal/low/medium/high),pi 有全套 7 档(off/minimal/low/medium/high/
// xhigh/max),claude 折算成思考 token 预算走 low/medium/high。none = 用默认。
const EFFORT_LABELS: Record<string, string> = {
  none: 'Default', minimal: 'Minimal', low: 'Low', medium: 'Medium',
  high: 'High', xhigh: 'XHigh', max: 'Max',
}
const EFFORT_LEVELS: Record<string, string[]> = {
  claude: ['none', 'low', 'medium', 'high'],
  codex: ['none', 'minimal', 'low', 'medium', 'high'],
  pi: ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'],
}
function effortOptionsFor(app: string | undefined) {
  return (EFFORT_LEVELS[app || 'claude'] || EFFORT_LEVELS.claude).map((v) => ({
    value: v,
    label: EFFORT_LABELS[v] || v,
  }))
}
// 新建弹窗照所选 app、设置弹窗照当前会话的 app。
const createEffortOptions = computed(() => effortOptionsFor(createApp.value))
const settingsEffortOptions = computed(() => effortOptionsFor(selected.value?.app))

// 权限 4 档,两家的原生模式由后端各自映射(claude: plan/default/acceptEdits/bypass;
// codex: untrusted+只读 / on-request / on-failure / never+全放行)。
const permOptions = [
  { value: 'plan', label: '只读' },
  { value: 'ask', label: '询问' },
  { value: 'edits', label: '编辑' },
  { value: 'accept', label: '放行' },
]
const permHints: Record<string, string> = {
  plan: '只看不改:执行与写入都要你批准,适合让它先出方案。',
  ask: '工具调用推审批卡片,批准后才执行 —— 离开屏幕也能靠推送接着批。',
  edits: '文件编辑直接放行,命令等仍会询问。',
  accept: '全自动,不再询问。只在你盯着的时候用。',
}

const settingsModal = ref(false)
const setModel = ref('')
const setEffort = ref('none')
const setPerm = ref('ask')
const setBusy = ref(false)

function openSettings() {
  setModel.value = selected.value?.model || ''
  setEffort.value = selected.value?.effort || 'none'
  setPerm.value = selected.value?.permissionMode || 'ask'
  settingsModal.value = true
}

// 应用设置并同步本地会话记录;note 非空 = 保存了但不立即生效(claude 续聊才生效)。
async function applySettings(patch: { model?: string; effort?: string; permissionMode?: string }) {
  const id = selectedId.value
  if (!id) return
  setBusy.value = true
  try {
    // 切换权限模式不弹提示:后端那条 note("已保存:当前回合由服务端代答 / 下一条
    // 消息起重启会话")是噪音 —— 设置弹窗里已经写明 claude 改设置续聊生效。放行
    // 模式下后端每次应用都回这条,所以只要落到"放行"也一并静默。
    const prev = sessions.value.find((x) => x.id === id)
    const quiet = patch.permissionMode === 'accept'
      || (patch.permissionMode !== undefined && patch.permissionMode !== prev?.permissionMode)
    const res = await api.agentSettings(id, patch)
    const i = sessions.value.findIndex((x) => x.id === id)
    if (i >= 0) sessions.value[i] = { ...sessions.value[i], ...res.session }
    if (!quiet) {
      if (res.note) message.warning(res.note)
      else message.success('已生效(下一回合起)')
    }
    settingsModal.value = false
  } catch (e: any) {
    message.error(e?.message || '设置失败')
  } finally {
    setBusy.value = false
  }
}

// Composer 的 "/" 指令:与设置弹层同一通道。
async function onCommand(name: string, arg: string) {
  if (!selectedId.value) return
  if (name === 'interrupt') {
    await interrupt()
    return
  }
  if (!arg) {
    message.error('缺少参数')
    return
  }
  if (name === 'think' && !settingsEffortOptions.value.some((o) => o.value === arg)) {
    message.error(`思考强度可选:${settingsEffortOptions.value.map((o) => o.value).join(' / ')}`)
    return
  }
  if (name === 'perm' && !permOptions.some((o) => o.value === arg)) {
    message.error('权限模式可选:plan / ask / edits / accept')
    return
  }
  if (name === 'model') applySettings({ model: arg })
  else if (name === 'think') applySettings({ effort: arg })
  else if (name === 'perm') applySettings({ permissionMode: arg })
}

// ---- 新建 / 续聊 ----
const createModal = ref(false)
const createApp = ref<'claude' | 'codex' | 'pi'>('claude')
// agent 展示名(前导空格:拼进"该目录下没有X的会话"的句子里)。
const appLabels: Record<'claude' | 'codex' | 'pi', string> = {
  claude: ' Claude Code',
  codex: ' Codex',
  pi: ' Pi',
}
const createWorkspace = ref<string | null>(null)
const createPerm = ref('ask')
const createModel = ref('')
const createEffort = ref('none')
const creating = ref(false)
const CREATE_PREFS_KEY = 'agent.createPreferences'
let createPreferences = { app: 'claude' as 'claude' | 'codex' | 'pi', permissionMode: 'ask', effort: 'none' }
try {
  const saved = JSON.parse(localStorage.getItem(CREATE_PREFS_KEY) || '{}')
  if (saved?.app === 'claude' || saved?.app === 'codex' || saved?.app === 'pi') createPreferences.app = saved.app
  if (permOptions.some((o) => o.value === saved?.permissionMode)) createPreferences.permissionMode = saved.permissionMode
  if (effortOptionsFor(createPreferences.app).some((o) => o.value === saved?.effort)) createPreferences.effort = saved.effort
} catch { /* 无可用记录时沿用默认值 */ }
// 恢复已有会话:下拉框选中项的 external id(空 = 新会话)。列表是该目录下
// CLI 的原生会话(终端里跑过的也算),按修改时间倒序。
const createResume = ref<string | null>(null)
const resumable = ref<AgentResumableSession[]>([])
const resumableLoading = ref(false)

const resumeOptions = computed(() =>
  resumable.value.map((r) => ({
    label: r.title || '(无标题会话)',
    value: r.id,
    time: timeAgo(r.updatedAt),
  })),
)

// 选项里标题与时间左右排(列表时代的样子,收进下拉框里)。
function renderResumeLabel(option: { label?: string; time?: string }) {
  return h('div', { class: 'resume-opt' }, [
    h('span', { class: 'resume-title' }, option.label || ''),
    h('span', { class: 'resume-time' }, option.time || ''),
  ])
}

const workspaceOptions = computed(() =>
  wsStore.directoryOptions.map((w) => ({ label: w.label, value: w.path || w.value, disabled: w.disabled }))
    .filter((w, i, list) => list.findIndex(other => other.value === w.value) === i),
)

// agent 或目录变了重拉列表;弹窗开着才拉。
watch([createApp, createWorkspace, createModal], async ([app, ws, open]) => {
  createResume.value = null
  // 换 app 后原选的档位可能不在新 app 的档里(如 pi 的 max 切到 codex),回落默认。
  if (!createEffortOptions.value.some((o) => o.value === createEffort.value)) {
    createEffort.value = 'none'
  }
  if (!open || !ws) return
  resumableLoading.value = true
  try {
    resumable.value = await api.agentResumable(app, ws)
  } catch {
    resumable.value = [] // 列表拉不到不影响建新会话
  } finally {
    resumableLoading.value = false
  }
})

function openCreate() {
  createApp.value = createPreferences.app
  createWorkspace.value = wsStore.currentPath || wsStore.root
  createPerm.value = createPreferences.permissionMode
  createModel.value = ''
  createEffort.value = createPreferences.effort
  createResume.value = null
  createModal.value = true
}

async function createSession() {
  if (creating.value) return
  creating.value = true
  const preferences = {
    app: createApp.value,
    permissionMode: createPerm.value,
    effort: createEffort.value,
  }
  try {
    const resume = resumable.value.find((r) => r.id === createResume.value)
    const sess = await api.agentSessionCreate({
      app: preferences.app,
      workspace: createWorkspace.value || wsStore.root,
      permissionMode: preferences.permissionMode,
      model: createModel.value.trim() || undefined,
      effort: preferences.effort === 'none' ? undefined : preferences.effort,
      // 恢复原生会话:external id 直传,标题用列表里提炼的(否则要等
      // 第一条消息才有标题,而续聊的第一条消息往往不是会话主题)。
      resumeExternal: resume?.id,
      title: resume?.title,
    })
    // 只记成功创建时使用的选项,取消弹窗或创建失败不改变下次的默认选择。
    createPreferences = preferences
    try {
      localStorage.setItem(CREATE_PREFS_KEY, JSON.stringify(preferences))
    } catch { /* 存储不可用时,本次页面中仍保留偏好 */ }
    createModal.value = false
    await loadSessions()
    await openSession(sess.id)
  } catch (e: any) {
    message.error(e?.message || '创建失败')
  } finally {
    creating.value = false
  }
}

// ---- 清理(DESIGN-AGENT.md 5.7) ----
const cleanupModal = ref(false)
const cleanupDays = ref(30)
const cleanupAuto = ref(false)
const cleanupPreview = ref<{ sessions: number; messages: number } | null>(null)
const cleanupLast = ref<{ sessions: number; messages: number } | null>(null)
const cleanupLastAt = ref('')
const cleanupBusy = ref('')

async function openCleanup() {
  cleanupPreview.value = null
  try {
    const st = await api.agentCleanupStatus()
    cleanupDays.value = st.days
    cleanupAuto.value = st.auto
    cleanupLast.value = st.lastRun ?? null
    cleanupLastAt.value = st.lastAt ?? ''
  } catch { /* 用默认值 */ }
  cleanupModal.value = true
}

async function previewCleanup() {
  cleanupBusy.value = 'preview'
  try {
    cleanupPreview.value = await api.agentCleanupRun(cleanupDays.value, true)
  } catch (e: any) {
    message.error(e?.message || '预览失败')
  } finally {
    cleanupBusy.value = ''
  }
}

async function runCleanup() {
  cleanupBusy.value = 'run'
  try {
    const res = await api.agentCleanupRun(cleanupDays.value, false)
    message.success(`已清理 ${res.sessions} 个会话、${res.messages} 条消息`)
    cleanupModal.value = false
    await loadSessions()
  } catch (e: any) {
    message.error(e?.message || '清理失败')
  } finally {
    cleanupBusy.value = ''
  }
}

async function saveCleanupSettings() {
  cleanupBusy.value = 'save'
  try {
    const st = await api.agentCleanupSave(cleanupDays.value, cleanupAuto.value)
    cleanupAuto.value = st.auto
    message.success('清理设置已保存')
  } catch (e: any) {
    message.error(e?.message || '保存失败')
  } finally {
    cleanupBusy.value = ''
  }
}

// ---- 杂项 ----
// 状态圆点的悬浮说明(卡片上不再摆文字标签,颜色语义靠这里兜底)。
function statusLabel(s: AgentSession): string {
  if (s.status === 'running') return '回合进行中'
  if (s.status === 'dead') return '已结束,发消息继续'
  return '空闲'
}

function timeAgo(iso: string): string {
  const ms = Date.now() - new Date(iso).getTime()
  if (!Number.isFinite(ms)) return ''
  const min = Math.floor(ms / 60000)
  if (min < 1) return '刚刚'
  if (min < 60) return `${min} 分钟前`
  const h = Math.floor(min / 60)
  if (h < 24) return `${h} 小时前`
  return `${Math.floor(h / 24)} 天前`
}

onMounted(async () => {
  // watch:观察全部会话状态,列表的运行/空闲/结束点实时刷新(不只当前会话)。
  ws.connect()
  ws.watch()
  // 手机切后台被断网(且多半是半开连接),回来时靠这几个事件把连接和时间线拉回来。
  // visibilitychange 两向都要收:切走时记下"真的离开过",回来才能判断要不要重连。
  document.addEventListener('visibilitychange', onVisibility)
  window.addEventListener('focus', onResume)
  window.addEventListener('online', onResume)
  await Promise.all([loadSessions(), wsStore.ensure()])
  // 刷新页面:URL 里记着会话就直接进去(放在列表加载之后,侧栏/标题能立刻对上)。
  const sid = (route.query.session as string) || null
  if (sid) openSession(sid)
})
onBeforeUnmount(() => {
  document.removeEventListener('visibilitychange', onVisibility)
  window.removeEventListener('focus', onResume)
  window.removeEventListener('online', onResume)
  window.clearTimeout(wsBackTimer)
  ws.close()
  immersive.value = false
  window.clearTimeout(copyTimer)
})
</script>

<template>
  <div class="page-content agent-page" :class="{ 'chat-open': !!selectedId }">
    <!-- 重连标识:贴在视口顶部的一条窄条(断线即刻出现,接回来 2 秒后收)。
         不插进文档流里 —— 桌面端整页高度钉死在视口上,插一条会把时间线与输入区
         整体推一下;盖在顶上只在状态变化时出现,布局纹丝不动。列表态与聊天态
         (移动端是全屏覆盖层)都能看到,不用两边各放一份。 -->
    <div v-if="wsState !== 'ok'" class="ws-banner" :class="wsState"
      role="status" aria-live="polite">
      <span class="ws-dot" aria-hidden="true"></span>
      <span>{{ wsState === 'down' ? '连接已断开,正在重连…' : '已重新连接' }}</span>
    </div>

    <!-- ---- 会话列表 ---- -->
    <div class="list-col">
      <div class="agent-head" :class="{ selecting: selectMode }">
        <div class="agent-heading">
          <h2>Agent 会话</h2>
          <p class="agent-subtitle">按工作区查看和继续对话</p>
        </div>
        <div class="agent-head-ops">
          <template v-if="selectMode">
            <n-button size="small" secondary @click="toggleSelectAll">{{ allSelected ? '取消全选' : (moreGroups.size ? '全选已加载' : '全选') }}</n-button>
            <n-popconfirm @positive-click="deleteSelected">
              <template #trigger>
                <n-button size="small" type="error" :disabled="!selectedIds.size" :loading="deletingSelected">
                  删除({{ selectedIds.size }})
                </n-button>
              </template>
              删除选中的 {{ selectedIds.size }} 个会话?聊天记录与附件一并删除,不可恢复。
            </n-popconfirm>
            <n-button size="small" secondary @click="exitSelectMode">完成</n-button>
          </template>
          <template v-else>
            <n-button size="small" title="选择" aria-label="选择" @click="enterSelectMode">
              <template #icon>
                <svg class="agent-head-icon" viewBox="0 0 24 24" aria-hidden="true">
                  <path d="m3 6 2 2 3-4M12 6h9M3 17l2 2 3-4M12 17h9" />
                </svg>
              </template>
            </n-button>
            <n-button size="small" title="清理" aria-label="清理" @click="openCleanup">
              <template #icon>
                <svg class="agent-head-icon" viewBox="0 0 24 24" aria-hidden="true">
                  <path d="m14 4 6 6a2 2 0 0 1 0 3l-7 7H7l-4-4a2 2 0 0 1 0-3l8-9a2 2 0 0 1 3 0ZM8 8l8 8M13 20h8" />
                </svg>
              </template>
            </n-button>
            <n-button size="small" type="primary" title="新建会话" aria-label="新建会话" @click="openCreate">
              <template #icon>
                <svg class="agent-head-icon" viewBox="0 0 24 24" aria-hidden="true">
                  <path d="M12 5v14M5 12h14" />
                </svg>
              </template>
            </n-button>
          </template>
        </div>
      </div>
      <n-spin :show="loading">
        <n-empty v-if="!sessions.length" description="暂无会话，创建一个开始对话" class="agent-empty">
          <template #extra>
            <n-button size="small" @click="openCreate">新建会话</n-button>
          </template>
        </n-empty>
        <div v-else class="sess-list">
          <div v-for="g in sessionGroups" :key="g.workspace" class="sess-group">
            <button type="button" class="sess-group-head" :aria-expanded="!isCollapsed(g)" @click="toggleGroup(g)">
              <n-icon class="sess-chevron" :class="{ open: !isCollapsed(g) }" :component="ChevronForwardOutline" :size="16" aria-hidden="true" />
              <n-icon :component="FolderOpenOutline" :size="16" aria-hidden="true" />
              <span class="sess-group-path" :title="g.workspace">{{ g.workspace }}</span>
              <!-- 折叠时露个数量,展开就不占地方。"+" = 这个目录还有更早的没拉 -->
              <span v-if="isCollapsed(g)" class="sess-count">{{ g.list.length }}{{ moreGroups.has(g.workspace) ? '+' : '' }}</span>
            </button>
            <template v-if="!isCollapsed(g)">
              <div
                v-for="s in g.list" :key="s.id" class="sess-card"
                :class="{ on: s.id === selectedId, checked: selectMode && selectedIds.has(s.id) }"
              >
                <button
                  v-if="selectMode" type="button" class="sess-check"
                  :title="selectedIds.has(s.id) ? '取消选择' : '选择'" :aria-pressed="selectedIds.has(s.id)" @click="toggleSelect(s.id)"
                >
                  <span class="sess-check-box"><n-icon v-if="selectedIds.has(s.id)" :component="CheckmarkOutline" :size="16" /></span>
                </button>
                <button
                  type="button" class="sess-main"
                  :aria-current="s.id === selectedId ? 'true' : undefined"
                  :aria-pressed="selectMode ? selectedIds.has(s.id) : undefined"
                  @click="selectMode ? toggleSelect(s.id) : openSession(s.id)"
                >
                  <div class="sess-title-row">
                    <span class="sess-dot" :class="s.status" :title="statusLabel(s)" />
                    <span class="sess-title">{{ s.title || '未命名会话' }}</span>
                  </div>
                  <div class="sess-meta">
                    <span class="sess-app">{{ appLabels[s.app].trim() }}</span>
                    <span class="sess-time">{{ timeAgo(s.updatedAt) }}</span>
                  </div>
                </button>
                <div v-if="!selectMode" class="sess-ops">
                  <n-button
                    v-if="s.status !== 'dead'" size="tiny" quaternary type="error"
                    title="结束进程" :aria-label="`结束 ${s.title || '未命名会话'}`" @click="killSession(s)"
                  >
                    <template #icon><n-icon :component="StopOutline" /></template>
                  </n-button>
                  <n-popconfirm @positive-click="deleteSession(s)">
                    <template #trigger>
                      <n-button size="tiny" quaternary type="error" title="删除会话" :aria-label="`删除 ${s.title || '未命名会话'}`">
                        <template #icon><n-icon :component="TrashOutline" /></template>
                      </n-button>
                    </template>
                    删除该会话?聊天记录与附件一并删除,不可恢复。
                  </n-popconfirm>
                </div>
              </div>
            </template>
            <!-- 分组分页:每个目录先只拉一页,更早的按需翻 -->
            <button
              v-if="!isCollapsed(g) && moreGroups.has(g.workspace)"
              type="button" class="sess-more"
              :disabled="loadingMore.has(g.workspace)"
              @click="loadMoreSessions(g.workspace)"
            >{{ loadingMore.has(g.workspace) ? '加载中…' : '加载更多' }}</button>
          </div>
        </div>
      </n-spin>
    </div>

    <!-- ---- 聊天视图 ---- -->
    <div v-if="selected" class="chat-col">
      <div class="chat-head">
        <button type="button" class="chat-back" title="返回列表" aria-label="返回列表" @click="backToList">
          <n-icon :component="ArrowBackOutline" :size="18" />
        </button>
        <div class="chat-title">
          <div class="chat-name">{{ selected.title || selected.workspace }}</div>
          <!-- 回合状态/模型挪到输入框上方的 StatusBar,聊天头只留标题 -->
          <div class="chat-sub"><span>{{ selected.workspace }}</span></div>
        </div>
        <button type="button" class="chat-settings" title="会话设置" aria-label="会话设置" @click="openSettings">
          <n-icon :component="SettingsOutline" :size="18" />
        </button>
        <!-- 浮标脱离时间线文档流,始终悬在标题栏下方,不随历史消息滚动。 -->
        <button v-if="newMsgCount" type="button" class="new-msg-pill" @click="jumpToBottom">
          有 {{ newMsgCount }} 条新消息 <n-icon :component="ArrowDownOutline" :size="16" />
        </button>
      </div>

      <!-- 任务清单(hapi SessionStatusPanel 同款):会话级状态,钉在 header 下,
      永远最新;Task 套件/TodoWrite 的事件都汇进这里,时间线不出卡。
      全部完成后整块隐藏:codex 的模型多半不会真调 update_plan([]) 关计划
      (口头说"已关闭"),claude 的清单全完成也一直挂着 —— 完成即收,
      有新计划(或空快照清空后重建)再出现 -->
      <details v-if="sessionTasks.length && taskDone < sessionTasks.length" class="task-panel">
        <summary>
          <span class="task-panel-title">任务清单</span>
          <span class="task-panel-count">{{ taskDone }}/{{ sessionTasks.length }}</span>
          <n-icon class="task-panel-chev" :component="ChevronForwardOutline" :size="16" aria-hidden="true" />
        </summary>
        <div class="task-panel-body">
          <div v-for="t in sessionTasks" :key="t.id" class="task-item" :class="t.status">
            <n-icon class="task-mark" :component="t.status === 'completed' ? CheckmarkCircleOutline : t.status === 'in_progress' ? RadioButtonOnOutline : EllipseOutline" :size="16" aria-hidden="true" />
            <span class="task-text">{{ t.subject }}</span>
          </div>
        </div>
      </details>

      <div ref="timelineEl" class="chat-timeline" @scroll.passive="onTimelineScroll">
        <div v-if="hasOlder" class="load-older">
          <n-button size="tiny" quaternary :loading="loadingOlder" @click="loadOlder">加载更早的消息</n-button>
        </div>
        <n-empty v-if="messagesLoading" class="chat-empty" description="加载会话记录…">
          <template #icon><n-spin size="medium" /></template>
        </n-empty>
        <n-empty v-else-if="!cards.length" description="会话已就绪,发第一条消息开始" class="chat-empty" />
        <div v-for="c in cards" :key="c.key" class="chat-row" :class="c.kind">
          <!-- 用户气泡:点击在下方浮现复制键(再点收起);✓ 一闪即回 -->
          <div v-if="c.kind === 'user'" class="user-bubble-wrap">
            <div class="bubble user" @click="toggleCopy(c.key)"><UserMessage :text="c.text || ''" :session-id="selected.id" /></div>
            <button
              v-if="revealedKey === c.key"
              type="button" class="copy-btn" :class="{ copied: copiedKey === c.key }"
              :title="copiedKey === c.key ? '已复制' : '复制'"
              @click="copySent(c.key, c.text || '')"
            >
              <n-icon :component="copiedKey === c.key ? CheckboxOutline : CopyOutline" />
              <span>{{ copiedKey === c.key ? '已复制' : '复制' }}</span>
            </button>
          </div>
          <div v-else-if="c.kind === 'assistant'" class="agent-plain agent-md-body" v-html="renderAgentMarkdown(c.text || '', selectedId || undefined)" />
          <details v-else-if="c.kind === 'reasoning'" class="reasoning">
            <summary><n-icon :component="ChevronForwardOutline" :size="16" aria-hidden="true" /><span>思考过程{{ c.thinkMs != null ? ` · ${fmtThink(c.thinkMs)}` : '' }}</span></summary>
            <div class="reasoning-body agent-md-body" v-html="renderAgentMarkdown(c.text || '', selectedId || undefined)" />
          </details>
          <ToolGroupCard v-else-if="c.kind === 'toolgroup' && c.groupCalls" :calls="c.groupCalls" @detail="detailCall = $event" />
          <ToolCallCard
            v-else-if="c.kind === 'tool' && c.call" :call="c.call" :session-id="selectedId || undefined"
            :steps="c.steps" :pending-req="c.pendingReq" :pending-resolved="c.resolved ?? null"
            :approve-busy="c.pendingReq ? approveBusy === c.pendingReq.reqId : false"
            @detail="detailCall = $event"
            @decide="(allow, session) => c.pendingReq && decide(c.pendingReq.reqId, allow, session)"
          />
          <!-- 子 agent 过程已并入上面的父卡(steps),不再另起一张卡 -->
          <ApprovalCard
            v-else-if="c.kind === 'approval' && c.req"
            :req="c.req" :resolved="c.resolved ?? null" :busy="approveBusy === c.req.reqId"
            @decide="(allow, session) => decide(c.req!.reqId, allow, session)"
          />
          <AskUserCard
            v-else-if="c.kind === 'askuser' && c.ask"
            :ask="c.ask" :result="c.askResult ?? null" :busy="askBusy === c.ask.reqId"
            @answer="(answers) => answerAsk(c.ask!.reqId, answers)"
          />
          <div v-else-if="c.kind === 'error'" class="bubble error">{{ c.text }}</div>
          <div v-else-if="c.kind === 'system' && c.compaction" class="sysline" :class="{ 'sysline-failed': c.compaction.failed }">
            <n-icon :component="ArchiveOutline" :size="16" aria-hidden="true" />
            <span>{{ compactionText(c.compaction) }}</span>
          </div>
          <!-- 后台通知卡:头部图标+标签,正文 markdown 渲染,Monitor 的 event 是原始日志行走等宽 pre -->
          <div v-else-if="c.kind === 'system' && c.sysinfo?.type === 'task_notification'" class="notify-card" :class="{ 'notify-failed': c.sysinfo.status === 'failed' }">
            <div class="notify-head"><n-icon :component="sysinfoIcon(c.sysinfo)" :size="16" aria-hidden="true" />{{ notifyLabel(c.sysinfo) }}</div>
            <div v-if="notifySummary(c.sysinfo)" class="notify-body agent-md-body" v-html="renderAgentMarkdown(notifySummary(c.sysinfo), selectedId || undefined)" />
            <pre v-if="c.sysinfo.event" class="notify-event">{{ c.sysinfo.event }}</pre>
          </div>
          <div v-else-if="c.kind === 'system' && c.sysinfo" class="sysline" :class="{ 'sysline-failed': c.sysinfo.type === 'api_error' && c.sysinfo.maxRetry && !c.sysinfo.retry && c.sysinfo.status !== 'retrying' }">
            <n-icon :component="sysinfoIcon(c.sysinfo)" :size="16" aria-hidden="true" />
            <span>{{ sysinfoText(c.sysinfo) }}</span>
          </div>
        </div>
        <!-- 流式直播区:正在生成的思考与正文(瞬态,完整消息落库后清空换正式卡)。
             思考计时是本地秒表:首个增量起每秒跳,收尾即停(thinkMs 落在正式卡上) -->
        <div v-if="streamThink" class="chat-row reasoning">
          <details class="reasoning" open>
            <summary><n-icon :component="ChevronForwardOutline" :size="16" aria-hidden="true" /><span>思考中 · {{ fmtThink(thinkElapsedMs) }}</span></summary>
            <div class="reasoning-body agent-md-body" v-html="renderAgentMarkdown(streamThink, selectedId || undefined)" />
          </details>
        </div>
        <div v-if="streamText" class="chat-row assistant">
          <div class="agent-plain agent-md-body" v-html="renderAgentMarkdown(streamText, selectedId || undefined)" />
        </div>
        <!-- 乐观气泡:发送中转圈,失败标 ⚠ 可重发/丢弃 -->
        <div v-for="pb in pendingBubbles" :key="pb.key" class="chat-row user">
          <div class="bubble user pending-bubble" :class="pb.state">
            <div class="pending-text"><UserMessage :text="pb.text" :session-id="selected.id" /></div>
            <div class="pending-ops">
              <span v-if="pb.state === 'sending'" class="pending-tag"><span class="pending-spinner" />发送中</span>
              <template v-else>
                <span class="pending-tag failed"><n-icon :component="WarningOutline" :size="16" />发送失败</span>
                <button type="button" class="pending-retry" @click="retrySend(pb.key)">重发</button>
                <button type="button" class="pending-drop" @click="dropPending(pb.key)">丢弃</button>
              </template>
            </div>
          </div>
        </div>
        <!-- 排队中的消息:服务端队列,回合结束自动逐条放行,发出前可撤回 -->
        <div v-for="q in queued" :key="`q${q.id}`" class="chat-row user">
          <div class="bubble user queued-bubble">
            <div class="queued-text"><UserMessage :text="q.text" :session-id="selected.id" /></div>
            <div class="queued-ops">
              <span class="queued-tag">排队中</span>
              <button type="button" class="queued-cancel" @click="cancelQueued(q)">撤回</button>
            </div>
          </div>
        </div>
      </div>

      <!-- 待决审批就是时间线上那张卡(推送也会点进来),不再叠横幅。 -->

      <!-- 状态行(hapi StatusBar 同款位置):回合状态 + 上下文用量都从聊天头挪到这里 -->
      <StatusBar
        :state="turnState"
        :stopping="stopping"
        :turn-started-at="turnStartedAt"
        :last-turn-ms="lastTurnMs"
        :pending-approval="pendingApproval"
        :pending-ask="pendingAsk"
        :compacting="compacting"
        :usage="latestUsage"
        :app="selected.app"
        :model="selected.model"
        :effort="selected.effort"
        :permission-mode="selected.permissionMode"
      />
      <Composer
        :running="turnState === 'running'"
        :stopping="stopping"
        :ask-pending="pendingAsk"
        :sending="sending"
        :session-id="selected.id"
        :cli-commands="cliCommands"
        :codex-skills="selected.app === 'codex' ? codexSkills : []"
        :effort-levels="settingsEffortOptions.map((o) => o.value)"
        @send="send" @interrupt="interrupt" @command="onCommand"
      />
    </div>

    <!-- ---- 新建会话 ---- -->
    <n-modal v-model:show="createModal" preset="card" title="新建会话" class="agent-modal">
      <div class="form">
        <label>Agent</label>
        <div class="seg">
          <button type="button" class="seg-btn" :class="{ on: createApp === 'claude' }" @click="createApp = 'claude'">
            Claude Code
          </button>
          <button type="button" class="seg-btn" :class="{ on: createApp === 'codex' }" @click="createApp = 'codex'">
            Codex
          </button>
          <button type="button" class="seg-btn" :class="{ on: createApp === 'pi' }" @click="createApp = 'pi'">
            Pi
          </button>
        </div>
        <label>工作目录</label>
        <n-select v-model:value="createWorkspace" :options="workspaceOptions" placeholder="选择工作区" />
        <label>恢复已有会话(可选)</label>
        <n-select
          v-model:value="createResume"
          :options="resumeOptions"
          :render-label="renderResumeLabel"
          :loading="resumableLoading"
          :disabled="!resumableLoading && !resumable.length"
          :placeholder="resumableLoading ? '正在读取该目录的会话…' : resumable.length ? '选择要恢复的会话' : `该目录下没有${appLabels[createApp]}的会话`"
          clearable
        />
        <div class="form-hint">
          {{ createResume
            ? '将恢复选中的会话继续对话(此前的时间线不回放,上下文在)'
            : '不选则新建空白会话;列表含终端里跑过的,按修改时间倒序' }}
        </div>
        <label>权限</label>
        <div class="seg">
          <button v-for="o in permOptions" :key="o.value" type="button"
                  class="seg-btn" :class="{ on: createPerm === o.value }" @click="createPerm = o.value">
            {{ o.label }}
          </button>
        </div>
        <div class="form-hint">{{ permHints[createPerm] }}</div>
        <label>模型(可选)</label>
        <input
          v-model="createModel" class="model-input"
          :placeholder="createApp === 'claude' ? '如 sonnet / opus(留空用默认)' : createApp === 'codex' ? '如 gpt-5.6-luna(留空用默认)' : '如 claude-sonnet-4-5 / gpt-5.6(留空用默认)'"
        >
        <label>思考强度</label>
        <div class="seg">
          <button v-for="o in createEffortOptions" :key="o.value" type="button"
                  class="seg-btn" :class="{ on: createEffort === o.value }" @click="createEffort = o.value">
            {{ o.label }}
          </button>
        </div>
      </div>
      <template #footer>
        <div class="modal-foot">
          <n-button @click="createModal = false">取消</n-button>
          <n-button type="primary" :loading="creating" @click="createSession()">{{ createResume ? '恢复会话' : '创建' }}</n-button>
        </div>
      </template>
    </n-modal>

    <!-- ---- 会话设置 ---- -->
    <!-- auto-focus 关掉:手机上弹设置面板不该顺手顶出软键盘 -->
    <n-modal v-model:show="settingsModal" preset="card" title="会话设置" class="agent-modal" :auto-focus="false">
      <div class="form">
        <label>模型</label>
        <input v-model="setModel" class="model-input" placeholder="留空用默认">
        <label>思考强度</label>
        <div class="seg">
          <button v-for="o in settingsEffortOptions" :key="o.value" type="button"
                  class="seg-btn" :class="{ on: setEffort === o.value }" @click="setEffort = o.value">
            {{ o.label }}
          </button>
        </div>
        <label>权限模式</label>
        <div class="seg">
          <button v-for="o in permOptions" :key="o.value" type="button"
                  class="seg-btn" :class="{ on: setPerm === o.value }" @click="setPerm = o.value">
            {{ o.label }}
          </button>
        </div>
        <div class="form-hint">{{ permHints[setPerm] }}</div>
        <div class="form-hint">
          {{ selected?.app === 'claude'
            ? 'claude 的模型/思考强度在进程启动时固化,运行中改设置会保存、续聊时生效。'
            : selected?.app === 'pi'
              ? 'pi 原生支持运行中改模型/思考强度,当场下发立即生效(权限模式仅本地记录,pi 一律自动放行)。'
              : 'codex 设置在下一回合生效;切到放行时,当前回合的审批先由服务端自动同意。' }}
        </div>
      </div>
      <template #footer>
        <div class="modal-foot">
          <n-button @click="settingsModal = false">取消</n-button>
          <n-button type="primary" :loading="setBusy" @click="applySettings({
            model: setModel.trim(),
            effort: setEffort,
            permissionMode: setPerm,
          })">应用</n-button>
        </div>
      </template>
    </n-modal>

    <!-- ---- 清理 ---- -->
    <n-modal v-model:show="cleanupModal" preset="card" title="会话清理" class="agent-modal">
      <div class="form">
        <label>清理 N 天前的已结束会话</label>
        <n-input-number v-model:value="cleanupDays" :min="1" :max="3650" style="width: 100%">
          <template #suffix>天</template>
        </n-input-number>
        <div class="form-hint">只清已结束的;运行中的会话无论多旧都不会动。清理后这些会话无法再续聊(原生转录仍在 ~/.claude/projects)。</div>
        <div class="cleanup-auto">
          <div>
            <div class="cleanup-auto-label">每日自动清理</div>
            <div class="form-hint">默认关闭;开启后每天自动删一次,删了多少可在本页看到。</div>
          </div>
          <n-switch v-model:value="cleanupAuto" />
        </div>
        <div v-if="cleanupLast" class="form-hint">
          上次自动清理:{{ cleanupLastAt ? timeAgo(cleanupLastAt) : '' }},删了 {{ cleanupLast.sessions }} 个会话、{{ cleanupLast.messages }} 条消息。
        </div>
        <div v-if="cleanupPreview" class="cleanup-preview">
          将清理 {{ cleanupPreview.sessions }} 个会话、{{ cleanupPreview.messages }} 条消息
        </div>
      </div>
      <template #footer>
        <div class="modal-foot">
          <n-button :loading="cleanupBusy === 'save'" @click="saveCleanupSettings">保存设置</n-button>
          <n-button secondary :loading="cleanupBusy === 'preview'" @click="previewCleanup">预览</n-button>
          <n-popconfirm @positive-click="runCleanup">
            <template #trigger>
              <n-button type="error" :loading="cleanupBusy === 'run'">立即清理</n-button>
            </template>
            删除 {{ cleanupDays }} 天前的已结束会话?消息历史一并删除,无法恢复。
          </n-popconfirm>
        </div>
      </template>
    </n-modal>
    <!-- 工具详情弹窗:视图层全局唯一(卡片只 emit),不随卡片重组卸载 -->
    <ToolDetailModal :call="liveDetail" :session-id="selectedId || undefined" @close="detailCall = null" />
  </div>
</template>

<!-- 气泡里的 markdown(hljs 令牌、md-pre)经 v-html 注入,不带 scope 属性,
     样式必须放非 scoped 块 —— 老坑,第三次遇到它了。 -->
<style>
.agent-md-body { font-size: 14px; line-height: 1.65; overflow-wrap: anywhere; }
.agent-md-body > :first-child { margin-top: 0; }
.agent-md-body > :last-child { margin-bottom: 0; }
.agent-md-body p, .agent-md-body ul, .agent-md-body ol,
.agent-md-body blockquote, .agent-md-body table { margin: 0.6em 0; }
.agent-md-body ul, .agent-md-body ol { padding-left: 1.4em; }
.agent-md-body h1, .agent-md-body h2, .agent-md-body h3 { margin: 1em 0 0.4em; line-height: 1.3; font-size: 1.05em; }
.agent-md-body a { color: var(--lr-accent); }
.agent-md-body code {
  font-family: ui-monospace, monospace; font-size: 0.88em;
  padding: 0.12em 0.3em; border-radius: 3px; background: rgba(127, 127, 127, .16);
}
.agent-md-body pre.md-pre {
  margin: 0.6em 0; padding: 8px 10px; border-radius: 6px;
  background: rgba(127, 127, 127, .12); overflow: auto; line-height: 1.5;
}
.agent-md-body pre.md-pre code {
  padding: 0; background: none; font-size: 12px; white-space: pre; overflow-wrap: normal;
  /* 显式等宽栈:框线字符(─│├…)在缺省回退字体里宽度不稳;
     连字必须关 —— 有的等宽字体把 ├── 合成一个字形,ASCII 图直接错位。 */
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, "DejaVu Sans Mono", monospace;
  font-variant-ligatures: none; font-feature-settings: "liga" 0, "calt" 0;
}
.agent-md-body table { border-collapse: collapse; }
.agent-md-body th, .agent-md-body td { padding: 4px 8px; border: 1px solid rgba(127, 127, 127, .28); }
.agent-md-body blockquote {
  margin: 0.6em 0; padding-left: 10px; border-left: 3px solid rgba(127, 127, 127, .35);
  color: var(--lr-fg-muted);
}
/* hljs 令牌色,同 FilesFileView 的 .ce-body 一套 */
.agent-md-body :where(.hljs) { color: var(--lr-fg); }
.agent-md-body .hljs-attr, .agent-md-body .hljs-name { color: #c26; }
.agent-md-body .hljs-comment, .agent-md-body .hljs-quote { color: var(--lr-fg-muted); font-style: italic; }
.agent-md-body .hljs-keyword, .agent-md-body .hljs-meta { color: #a626a4; }
.agent-md-body .hljs-string, .agent-md-body .hljs-regexp, .agent-md-body .hljs-addition { color: #3d8c3e; }
.agent-md-body .hljs-number, .agent-md-body .hljs-literal, .agent-md-body .hljs-deletion { color: #b76b01; }
.agent-md-body .hljs-title, .agent-md-body .hljs-built_in { color: #286983; }
.agent-md-body .hljs-type, .agent-md-body .hljs-class { color: #4078f2; }
/* 新建会话"恢复已有会话"下拉框的自定义选项(render-label 是脚本 h() 出来的,
   不带 scoped 属性,样式必须放非 scoped 块,同 v-html 的道理) */
.resume-opt { display: flex; align-items: baseline; gap: 8px; min-width: 0; }
.resume-opt .resume-title { flex: 1; min-width: 0; font-size: 14px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.resume-opt .resume-time { font-size: 12px; color: var(--lr-fg-muted); flex-shrink: 0; }
</style>

<style scoped>
.agent-page { display: flex; gap: 20px; line-height: 1.6; line-break: strict; }

/* ---- 重连标识 ----
   顶部一条窄条,左右与页面留白对齐(桌面端左边要空出侧栏,--lr-page-pad-left
   已经把侧栏宽度算进去了)。底色用 elevated + 主题边框:深浅两套主题都不用另
   写一份颜色,文字直接用主题的 warn/ok —— 填色块反而要自己凑对比度。
   z-index 取 95:盖得住移动端聊天那层全屏覆盖层(90),但仍在底部导航(100)之下。
   下沿带圆角、贴屏幕的那条边直角:看着像从屏幕边沿垂下来的一条状态条。 */
.ws-banner {
  position: fixed; z-index: 95; top: 0;
  left: var(--lr-page-pad-left); right: var(--lr-page-pad);
  display: flex; align-items: center; justify-content: center; gap: 8px;
  padding: 6px 12px;
  background: var(--lr-bg-elevated);
  border: 1px solid var(--lr-border); border-top: none;
  border-radius: 0 0 var(--lr-radius) var(--lr-radius);
  box-shadow: 0 2px 8px rgba(0, 0, 0, .12);
  font-size: 13px;
}
.ws-banner.down { color: var(--lr-warn); }
.ws-banner.back { color: var(--lr-ok); }
/* 圆点用 currentColor 跟着文字走;重连中让它呼吸 —— 静止的小色块在窄条上太
   容易被当成装饰忽略过去。 */
.ws-dot { width: 8px; height: 8px; border-radius: 50%; background: currentColor; }
.ws-banner.down .ws-dot { animation: ws-pulse 1s ease-in-out infinite; }
@keyframes ws-pulse { 50% { opacity: .2; } }
@media (prefers-reduced-motion: reduce) {
  .ws-banner.down .ws-dot { animation: none; }
}

/* ---- 列表列 ---- */
.list-col { flex: 1 1 300px; min-width: 0; }
.agent-head { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 20px; }
.agent-heading { flex: 1 0 160px; min-width: 0; }
.agent-head h2 { margin: 0; font-size: 20px; font-weight: 600; }
.agent-subtitle { margin: 4px 0 0; color: var(--lr-fg-muted); font-size: 12px; }
.agent-head-ops { display: flex; flex: none; gap: 8px; margin-left: auto; }
/* 顶部操作在窄列中自然换行，保留完整的点击区域。 */
.agent-head-ops :deep(.n-button) {
  --agent-head-bg: var(--lr-bg-elevated);
  --agent-head-ink: var(--lr-fg-muted);
  --agent-head-hover: color-mix(in srgb, var(--lr-fg) 6%, var(--lr-bg-elevated));
  --agent-head-pressed: color-mix(in srgb, var(--lr-fg) 10%, var(--lr-bg-elevated));
  --agent-head-line: var(--lr-border);
  --n-color: var(--agent-head-bg) !important;
  --n-color-hover: var(--agent-head-hover) !important;
  --n-color-focus: var(--agent-head-bg) !important;
  --n-color-pressed: var(--agent-head-pressed) !important;
  --n-text-color: var(--agent-head-ink) !important;
  --n-text-color-hover: var(--agent-head-ink) !important;
  --n-text-color-focus: var(--agent-head-ink) !important;
  --n-text-color-pressed: var(--agent-head-ink) !important;
  --n-border: 1px solid var(--agent-head-line) !important;
  --n-border-hover: 1px solid var(--agent-head-line) !important;
  --n-border-focus: 1px solid var(--agent-head-line) !important;
  --n-border-pressed: 1px solid var(--agent-head-line) !important;
  --n-color-disabled: var(--lr-bg-elevated) !important;
  --n-text-color-disabled: var(--lr-fg-muted) !important;
  --n-border-disabled: 1px solid var(--lr-border) !important;
  --n-border-radius: 8px !important;
  --n-padding: 0 12px !important;
  --n-icon-size: 18px !important;
  height: 36px; min-height: 36px; font-size: 13px; font-weight: 500;
  transition: color .15s ease-out, background-color .15s ease-out, opacity .15s ease-out;
}
.agent-head-ops :deep(.n-button--primary-type) {
  --agent-head-bg: #2563eb;
  --agent-head-ink: #fff;
  --agent-head-hover: #1d4ed8;
  --agent-head-pressed: #1e40af;
  --agent-head-line: transparent;
}
.agent-head-ops :deep(.n-button--error-type) {
  --agent-head-bg: color-mix(in srgb, var(--lr-danger) 7%, var(--lr-bg-elevated));
  --agent-head-ink: var(--lr-danger);
  --agent-head-hover: color-mix(in srgb, var(--lr-danger) 12%, var(--lr-bg-elevated));
  --agent-head-pressed: color-mix(in srgb, var(--lr-danger) 18%, var(--lr-bg-elevated));
  --agent-head-line: color-mix(in srgb, var(--lr-danger) 24%, var(--lr-border));
}
.agent-head-ops :deep(.n-button:focus-visible) { outline: 2px solid var(--lr-accent); outline-offset: 2px; }
.agent-head:not(.selecting) .agent-head-ops :deep(.n-button) { width: 36px; padding: 0; }
.agent-head-icon { width: 18px; height: 18px; fill: none; stroke: currentColor; stroke-width: 1.6; stroke-linecap: round; stroke-linejoin: round; }
@media (prefers-reduced-motion: reduce) {
  .agent-head-ops :deep(.n-button) { transition: none; }
}
.agent-head.selecting { flex-direction: column; align-items: stretch; }
.agent-head.selecting .agent-heading { flex: auto; }
.agent-head.selecting .agent-head-ops { flex-wrap: wrap; margin-left: 0; }
.agent-empty { padding: 48px 0; }
.sess-list { display: flex; flex-direction: column; gap: 16px; }
/* 工作区分组:整组包在一个容器里,会话是容器内的行(不再各自成卡,免得框套框) */
.sess-group {
  display: flex; flex-direction: column;
  background: var(--lr-bg-elevated);
  border: 1px solid var(--lr-border);
  border-radius: 12px;
  overflow: hidden;
}
.sess-group-head {
  display: flex; align-items: center; gap: 8px;
  width: 100%; min-height: 44px; padding: 4px 12px;
  appearance: none; border: 0; background: transparent;
  font: inherit; text-align: left; cursor: pointer;
  color: var(--lr-fg-muted);
  -webkit-tap-highlight-color: transparent;
}
/* 展开时组头下面垫一条发丝线;整组只剩组头(收起)时不垫 */
.sess-group-head:not(:last-child) { border-bottom: 1px solid var(--lr-border); }
.sess-group-head > .n-icon { flex: none; }
.sess-chevron { flex: none; transition: transform .15s cubic-bezier(.22, 1, .36, 1); }
.sess-chevron.open { transform: rotate(90deg); }
.sess-group-path {
  flex: 1; min-width: 0;
  font-size: 12px; font-family: ui-monospace, SFMono-Regular, Consolas, monospace;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.sess-count {
  flex: none; padding: 0 4px;
  font: 12px/1.6 ui-monospace, SFMono-Regular, Consolas, monospace;
  font-variant-numeric: tabular-nums;
}
/* 分组底部的"加载更多":整行可点,34px 够手指;加载中半透明防连点 */
.sess-more {
  width: 100%; min-height: 44px;
  appearance: none; border: 0; border-top: 1px solid rgba(127, 127, 127, .1);
  background: transparent; font: inherit; font-size: 12px; cursor: pointer;
  color: var(--lr-accent);
  -webkit-tap-highlight-color: transparent;
}
.sess-more:disabled { opacity: .5; cursor: default; }
/* 状态圆点:与聊天头同一套颜色/脉动语义 */
.sess-dot { flex: none; width: 8px; height: 8px; border-radius: 50%; background: var(--lr-ok); }
.sess-dot.running { background: var(--lr-accent); }
.sess-dot.dead { background: var(--lr-fg-muted); }
.sess-card { display: flex; align-items: stretch; gap: 4px; }
.sess-card + .sess-card { border-top: 1px solid var(--lr-border); }
.sess-card.on { background: color-mix(in srgb, var(--lr-accent) 4%, var(--lr-bg-elevated)); box-shadow: inset 2px 0 0 var(--lr-accent); }
.sess-card.checked { background: rgba(127, 127, 127, .08); }
/* 多选模式的复选框;行本身也可点(sess-main 共用 toggleSelect) */
.sess-check {
  flex: none; display: flex; align-items: center;
  padding: 0 0 0 10px;
  appearance: none; border: 0; background: transparent; cursor: pointer;
  -webkit-tap-highlight-color: transparent;
}
.sess-check-box {
  width: 20px; height: 20px; border-radius: 6px;
  border: 1.5px solid rgba(127, 127, 127, .45);
  display: flex; align-items: center; justify-content: center;
  font-size: 13px; color: #fff;
}
.sess-card.checked .sess-check-box {
  background: var(--lr-accent); border-color: var(--lr-accent);
}
.sess-main {
  flex: 1; min-width: 0; padding: 16px 12px;
  appearance: none; border: 0; background: transparent;
  font: inherit; color: var(--lr-fg); text-align: left; cursor: pointer;
  -webkit-tap-highlight-color: transparent;
}
.sess-title-row { display: flex; align-items: center; gap: 8px; }
.sess-title {
  flex: 1; min-width: 0; font-weight: 600; font-size: 14px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.sess-meta {
  display: flex; align-items: baseline; gap: 8px; margin-top: 4px;
  font-size: 12px; color: var(--lr-fg-muted);
}
.sess-app { flex: none; }
.sess-time { flex: none; margin-left: auto; font-variant-numeric: tabular-nums; }
.sess-ops { display: flex; align-items: center; padding-right: 8px; }
.sess-ops :deep(.n-button) { width: 32px; min-height: 36px; padding: 0; color: var(--lr-fg-muted); }
.sess-ops :deep(.n-button:hover) { color: var(--lr-danger); }
.sess-main:focus-visible, .sess-group-head:focus-visible, .chat-back:focus-visible, .chat-settings:focus-visible {
  outline: 2px solid var(--lr-accent); outline-offset: -2px; border-radius: 4px;
}

/* ---- 聊天列 ---- */
.chat-col {
  flex: 2 1 480px; min-width: 0;
  display: flex; flex-direction: column;
  /* 高度由父容器给:桌面端 .agent-page 已钉在视口高上(见文末媒体查询),这里占满
     即可,不必再自己拿 dvh 减内边距算一遍 —— 那份算法只在页面不滚时才成立。 */
  height: 100%;
  padding: 16px;
  border: 1px solid var(--lr-border);
  border-radius: 16px;
  background: var(--lr-bg-elevated);
}
.chat-head {
  position: relative;
  display: flex; align-items: center; gap: 12px;
  padding-bottom: 16px; border-bottom: 1px solid var(--lr-border);
}
.chat-back {
  appearance: none; border: 0; background: transparent; cursor: pointer;
  align-items: center; justify-content: center;
  font-size: 18px; line-height: 1; color: var(--lr-fg-muted);
  min-width: 36px; min-height: var(--lr-touch);
  -webkit-tap-highlight-color: transparent;
}
.chat-title { min-width: 0; flex: 1; }
.chat-name {
  font-weight: 600; font-size: 15px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.chat-sub {
  display: flex; align-items: center; gap: 8px;
  font: 12px/1.6 ui-monospace, SFMono-Regular, Consolas, monospace; color: var(--lr-fg-muted); margin-top: 4px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
/* 回合状态/模型的展示挪到输入框上方 StatusBar,这两个样式不再需要 */
.chat-settings {
  flex: none; min-width: 40px; min-height: var(--lr-touch);
  display: flex; align-items: center; justify-content: center;
  appearance: none; border: 0; background: transparent; cursor: pointer;
  font-size: 17px; color: var(--lr-fg-muted);
  -webkit-tap-highlight-color: transparent;
}

.chat-timeline {
  flex: 1; min-height: 0; overflow-y: auto;
  padding: 20px 0;
  display: flex; flex-direction: column; gap: 16px;
  overscroll-behavior: contain;
}
/* 新消息浮标:以标题栏为锚点绝对定位,不占消息高度,滚动时始终可见。 */
.new-msg-pill {
  display: flex; align-items: center; justify-content: center; gap: 8px;
  position: absolute; top: calc(100% + 8px); left: 50%; z-index: 5;
  transform: translateX(-50%); max-width: calc(100% - 16px);
  margin: 0;
  appearance: none; border: 0; border-radius: 16px;
  padding: 8px 12px; min-height: 32px;
  background: var(--lr-accent); color: #fff;
  font: inherit; font-size: 12px; font-weight: 500;
  cursor: pointer; box-shadow: 0 2px 8px rgba(0, 0, 0, .25);
  -webkit-tap-highlight-color: transparent;
}
.chat-empty { padding: 60px 0; }
.load-older { display: flex; justify-content: center; }

/* 排队气泡:右对齐同用户消息,但降透明度 + 可撤回 */
.queued-bubble { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.queued-text { white-space: pre-wrap; overflow-wrap: anywhere; }
.queued-ops { display: flex; align-items: center; justify-content: flex-end; gap: 10px; }
.queued-tag { font-size: 12px; color: var(--lr-fg-muted); }
.queued-cancel {
  appearance: none; border: 0; background: transparent; cursor: pointer;
  font: inherit; font-size: 12px; color: var(--lr-accent);
  min-height: 28px; padding: 0 4px;
  text-decoration: underline;
  -webkit-tap-highlight-color: transparent;
}

/* 乐观气泡:套用户气泡底色,sending 底部一行小字转圈;failed 白底红字标 ⚠ */
.pending-bubble { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.pending-text { white-space: pre-wrap; overflow-wrap: anywhere; }
.pending-ops { display: flex; align-items: center; justify-content: flex-end; gap: 10px; }
.pending-tag {
  display: inline-flex; align-items: center; gap: 5px;
  font-size: 12px; color: var(--lr-fg-muted);
}
.pending-bubble.failed { background: #fee2e2; } /* 浅红底,脱掉主色一眼可辨 */
/* .bubble.user 的白字在浅红底上不可读,更高优先级把正文压回深色 */
.bubble.user.pending-bubble.failed { color: #991b1b; }
.pending-tag.failed { color: var(--lr-danger); font-weight: 600; }
.pending-spinner {
  flex: none; width: 12px; height: 12px; border-radius: 50%;
  border: 2px solid var(--lr-border); border-top-color: var(--lr-accent);
  animation: pending-spin .8s linear infinite;
}
@keyframes pending-spin { to { transform: rotate(360deg); } }
.pending-retry, .pending-drop {
  appearance: none; border: 0; background: transparent; cursor: pointer;
  font: inherit; font-size: 12px; color: var(--lr-danger);
  min-height: 28px; padding: 0 4px;
  text-decoration: underline;
  -webkit-tap-highlight-color: transparent;
}
.pending-drop { color: #6b7280; } /* 浅红底上取固定灰,不依赖主题变量对比度 */
.chat-row { display: flex; min-width: 0; }
/* flex 子项默认 min-width:auto 会被 nowrap 内容顶宽:长 bash 命令把卡片
   撑出屏、内部 overflow-x: auto 失效的根源。归零后卡片宽度由容器决定,
   卡内的横向滚动/换行才生效。 */
.chat-row > * { min-width: 0; }
.chat-row.user { justify-content: flex-end; }
.chat-row.tool, .chat-row.toolgroup, .chat-row.approval, .chat-row.reasoning, .chat-row.error { justify-content: stretch; }
/* 卡类元素宽度统一拉满整行:不设的话 flex 子项按内容收缩,短命令的卡窄、
   长命令的卡宽,时间线上长短不齐 */
.chat-row.tool > *, .chat-row.toolgroup > *, .chat-row.approval > *, .chat-row.reasoning > * { width: 100%; }

/* 顶部任务面板(hapi SessionStatusPanel 同款):钉在 header 下的折叠面板,
   永远显示最新任务快照;Task 套件/TodoWrite 的事件都汇进这里 */
.task-panel {
  flex: none; margin: 12px 0 0;
  border: 1px solid var(--lr-border);
  border-radius: var(--lr-radius);
  background: var(--lr-bg-elevated);
}
.task-panel summary {
  display: flex; align-items: center; gap: 8px;
  min-height: 36px; padding: 4px 10px;
  cursor: pointer; list-style: none; user-select: none;
  font-size: 12px; font-weight: 600; color: var(--lr-fg);
  -webkit-tap-highlight-color: transparent;
}
.task-panel summary::-webkit-details-marker { display: none; }
.task-panel-title { flex: none; }
.task-panel-count { flex: none; font-size: 11px; font-weight: 400; color: var(--lr-fg-muted); }
.task-panel-chev { margin-left: auto; color: var(--lr-fg-muted); transition: transform .15s ease; }
.task-panel[open] .task-panel-chev { transform: rotate(90deg); }
.task-panel-body {
  display: flex; flex-direction: column; gap: 4px;
  padding: 6px 10px 10px;
  border-top: 1px solid rgba(127, 127, 127, .14);
  max-height: 40vh; overflow-y: auto;
}
.task-item { display: flex; align-items: center; gap: 8px; font-size: 13px; line-height: 1.6; }
.task-mark { flex: none; font-size: 12px; }
.task-item.completed .task-mark,
.task-item.completed .task-text { color: var(--lr-ok); text-decoration: line-through; }
.task-item.in_progress .task-mark,
.task-item.in_progress .task-text { color: var(--lr-accent); }
.task-item.pending .task-mark,
.task-item.pending .task-text { color: var(--lr-fg-muted); }
.task-text { min-width: 0; overflow-wrap: anywhere; }

.bubble {
  max-width: 86%;
  padding: 12px 16px; border-radius: 12px;
  font-size: 14px; line-height: 1.6;
  overflow-wrap: anywhere;
}
.bubble.user {
  background: color-mix(in srgb, var(--lr-accent) 7%, var(--lr-bg-elevated)); color: var(--lr-fg);
  border: 1px solid color-mix(in srgb, var(--lr-accent) 16%, var(--lr-border));
  border-bottom-right-radius: 4px;
  white-space: pre-wrap;
}
/* 用户气泡:点击在正下方浮现复制键(气泡竖排右对齐,复制键跟在气泡底下);
   复制键平时不存在,浮现时带个小弹出动画 */
/* 86% 上限从气泡挪到这层(相对整行时间线解析);里面气泡放宽到 100%。
   直接在气泡上留 86% 会相对这个按内容收缩的容器解析,气泡被压成几个字宽 */
.user-bubble-wrap { display: flex; flex-direction: column; align-items: flex-end; max-width: 86%; min-width: 0; }
.user-bubble-wrap .bubble.user { max-width: 100%; cursor: pointer; }
.copy-btn {
  margin-top: 4px;
  display: flex; align-items: center; justify-content: center; gap: 4px;
  height: 32px; padding: 0 12px;
  border: 1px solid var(--lr-border); border-radius: 8px;
  background: var(--lr-bg-elevated);
  color: var(--lr-fg-muted); font-size: 12px;
  cursor: pointer;
  animation: copy-pop .16s ease-out;
  -webkit-tap-highlight-color: transparent;
}
.copy-btn:hover { color: var(--lr-fg); border-color: rgba(127, 127, 127, .45); }
.copy-btn:active { color: var(--lr-fg); }
.copy-btn.copied { color: var(--lr-ok); border-color: var(--lr-ok); }
@keyframes copy-pop {
  from { opacity: 0; transform: translateY(-4px); }
  to { opacity: 1; transform: none; }
}
/* 普通聊天直接显示,不包卡片(hapi 风格):只有正文排版,没有气泡底色 */
.agent-plain { min-width: 0; color: var(--lr-fg); }
.bubble.error {
  background: rgba(220, 38, 38, .1);
  border: 1px solid rgba(220, 38, 38, .4);
  color: var(--lr-danger);
  font-size: 13px;
  white-space: pre-wrap;
}

/* 系统提示线:居中淡色一行(上下文压缩等),不占聊天气泡 */
.sysline {
  display: flex; align-items: center; justify-content: center; gap: 8px;
  margin: 4px auto;
  width: fit-content;
  max-width: 92%;
  padding: 2px 8px;
  border-radius: var(--lr-radius);
  background: transparent;
  color: var(--lr-fg-muted);
  font-size: 12px;
  text-align: center;
}
.sysline-failed {
  background: rgba(220, 38, 38, .08);
  color: var(--lr-danger);
}
.sysline > .n-icon { flex: none; }
/* 后台通知卡(task_notification):工具卡同款底,头部标签行 + markdown 正文 +
   Monitor 的等宽事件行;失败态描红。 */
.notify-card {
  align-self: stretch;
  border: 1px solid rgba(127, 127, 127, .18);
  border-radius: var(--lr-radius);
  background: var(--lr-bg-elevated);
  overflow: hidden;
}
.notify-failed { border-color: rgba(220, 38, 38, .45); }
.notify-head {
  display: flex; align-items: center; gap: 8px;
  min-height: 38px; padding: 6px 10px;
  font-size: 12px; font-weight: 600; color: var(--lr-fg);
}
.notify-failed .notify-head { color: var(--lr-danger); }
.notify-body { padding: 0 10px 8px; font-size: 13px; }
.notify-event {
  margin: 0; padding: 6px 10px 8px;
  border-top: 1px solid rgba(127, 127, 127, .14);
  font-family: ui-monospace, monospace; font-size: 12px;
  color: var(--lr-fg-muted);
  white-space: pre-wrap; overflow-wrap: anywhere;
  max-height: 30vh; overflow-y: auto;
}
details.reasoning {
  align-self: stretch;
  font-size: 12px; color: var(--lr-fg-muted);
  border-left: 2px solid rgba(127, 127, 127, .22);
  padding-left: 10px;
}
.reasoning summary {
  cursor: pointer; min-height: 28px; display: flex; align-items: center; gap: 6px;
  list-style: none; user-select: none; -webkit-tap-highlight-color: transparent;
}
.reasoning summary::-webkit-details-marker { display: none; }
.reasoning summary > .n-icon { flex: none; transition: transform .15s cubic-bezier(.22, 1, .36, 1); }
.reasoning[open] summary > .n-icon { transform: rotate(90deg); }
.reasoning-body {
  /* 正文走 markdown(agent-md-body,非 scoped):容器不能留 pre-wrap ——
     markdown-it 输出的块标签之间带换行,pre-wrap 会把它们渲染成空行。
     字号/线高在这里压回 12px:scoped 的 .reasoning-body[data-v-x] 特异性
     高于 .agent-md-body,否则会被它拽到 14px,思考比正文还大。
     不设 max-height:思考框自己不滚,由时间线统一跟底 —— 内层一旦有
     独立滚动条,新增内容都落在框的下沿外,外层高度不再变化,
     scrollBottom 的跟底逻辑就失灵了。 */
  white-space: normal; font-size: 13px; line-height: 1.6;
  padding: 4px 0 8px;
}

/* ---- 表单 ---- */
.form { display: flex; flex-direction: column; gap: 8px; }
.form label { margin-top: 12px; font-size: 13px; color: var(--lr-fg-muted); }
.form label:first-child { margin-top: 0; }
.form-static { font-size: 14px; }
.model-input {
  height: var(--lr-touch); padding: 0 12px;
  border: 1px solid rgba(127, 127, 127, .3);
  border-radius: var(--lr-radius);
  background: var(--lr-bg-elevated); color: var(--lr-fg);
  font: inherit; font-size: 14px; outline: none;
}
.model-input:focus { border-color: var(--lr-accent); }
.form-hint { font-size: 12px; color: var(--lr-fg-muted); line-height: 1.5; }
/* 档位多时(pi 的思考强度有 7 档)整条会超出弹窗宽度,钉死 max-width 后让它自己
   横滑,别把右边几档顶出屏幕。chip 不收缩、不换行,保持原尺寸横向排开。 */
.seg {
  display: inline-flex; gap: 4px; padding: 4px; border-radius: 12px;
  background: var(--lr-bg); border: 1px solid var(--lr-border);
  max-width: 100%; overflow-x: auto; -webkit-overflow-scrolling: touch;
}
.seg-btn {
  appearance: none; border: 0; background: transparent; cursor: pointer;
  font: inherit; font-size: 13px; font-weight: 500; color: var(--lr-fg-muted);
  height: 36px; padding: 0 12px; border-radius: 8px;
  flex: none; white-space: nowrap;
}
.seg-btn.on { background: var(--lr-bg-elevated); color: var(--lr-accent); }
.seg-btn:focus-visible { outline: 2px solid var(--lr-accent); outline-offset: -2px; }
.cleanup-auto { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
.cleanup-auto-label { font-size: 14px; }
.cleanup-preview {
  padding: 8px 12px; border-radius: var(--lr-radius);
  background: rgba(217, 119, 6, .12); color: var(--lr-warn);
  font-size: 13px;
}
.modal-foot { display: flex; justify-content: flex-end; gap: 8px; flex-wrap: wrap; }
:global(.n-card.n-modal.agent-modal) { width: min(560px, calc(100vw - 32px)); max-height: calc(100dvh - 48px); overflow: hidden; border-radius: 16px; background: var(--lr-bg-elevated); color: var(--lr-fg); }
:global(.n-card.n-modal.agent-modal > .n-card-header) { flex: none; padding: 20px; }
:global(.n-card.n-modal.agent-modal > .n-card-content) { padding: 0 20px 20px; min-height: 0; overflow-y: auto; overscroll-behavior: contain; }
:global(.n-card.n-modal.agent-modal > .n-card__footer) { flex: none; padding: 16px 20px; border-top: 1px solid var(--lr-border); }
:global(.agent-modal .n-button--primary-type:not(.n-button--secondary):not(.n-button--disabled)) { color: #fff; }
@media (pointer: coarse) {
  .agent-head-ops :deep(.n-button) { height: 44px; min-height: 44px; }
  .agent-head:not(.selecting) .agent-head-ops :deep(.n-button) { width: 44px; }
  .sess-ops :deep(.n-button) { min-height: 44px; }
  .seg-btn { min-height: 44px; }
}

/* ---- 移动端:列表与聊天互斥,打开聊天即全屏 ---- */
@media (max-width: 767px) {
  .agent-page.chat-open .list-col { display: none; }
  .agent-page:not(.chat-open) .chat-col { display: none; }
  .list-col { flex: none; width: 100%; }
  /* 聊天打开 = 全屏覆盖层。不用 100dvh 算高度:手机上 dvh 和真实可见高度
     常差一截(地址栏/WebView),之前按 dvh 算就把输入框顶到屏幕外了。
     fixed + inset:0 的高度就是真实视口,输入框必在屏幕下缘内。 */
  .agent-page.chat-open {
    position: fixed; inset: 0; z-index: 90;
    padding: var(--lr-page-pad) var(--lr-page-pad) 0;
    background: var(--lr-bg);
    align-items: stretch;
  }
  .agent-page.chat-open .chat-col {
    flex: 1; min-width: 0;
    height: auto; /* 覆盖基础规则的 dvh 计算,跟随覆盖层拉伸 */
    padding-bottom: env(safe-area-inset-bottom);
    padding-top: 0; padding-left: 0; padding-right: 0;
    border: 0; border-radius: 0;
    background: transparent;
  }
  .chat-back { display: flex; }
}
/* 桌面端两栏常驻,返回按钮没存在必要 */
@media (min-width: 768px) {
  .chat-back { display: none; }
  /* 两列各自固定:整页高度钉死在视口上(box-sizing: border-box,上下内边距已经算在里面),
     文档就不再滚 —— 滚动下沉到左右两列内部,翻左侧会话列表/滚右边时间线互不干扰,
     也不再出现"页面滚到一半,右边输入框跟着跑出屏幕"。
     只写桌面端:移动端是"列表↔聊天"全屏互斥的另一套布局,不适用。 */
  .agent-page {
    height: 100dvh;
    overflow: hidden;
  }
  .list-col { overflow-y: auto; }
  .agent-page.chat-open .list-col { flex: 0 0 clamp(240px, 26vw, 320px); }
}
</style>
