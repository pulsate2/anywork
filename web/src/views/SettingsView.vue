<script setup lang="ts">
// 设置:系统信息(含任务管理器式进程列表)+ 备份(WebDAV / S3)任务管理。
import { ref, onMounted, onUnmounted, computed, watch, h } from 'vue'
import { NButton, NInput, NInputNumber, NList, NListItem, NEmpty, NSpin, NModal,
  NTag, NPopconfirm, useMessage, useDialog, NTabs, NTabPane, NSwitch, NSlider, NSelect,
  NTooltip } from 'naive-ui'
import { api, type SysInfo, type ResourceLimit, type ProcInfo, type BackupJob, type BackupS3Config, type BackupSnapshot, type PushStatus } from '@/api/client'
import { useWorkspaceStore } from '@/stores/workspace'
import { snapTime, snapRel } from '@/utils/snapshot'
import DirTreePicker from '@/components/DirTreePicker.vue'
import RuntimeSettings from '@/components/RuntimeSettings.vue'
import ResourceUsageBar from '@/components/ResourceUsageBar.vue'

const message = useMessage()
const dialog = useDialog()
const store = useWorkspaceStore()
const tab = ref('backup')
const cf = ref({ tokenSet: false, autoDownload: true, binaryPath: '', running: false, publicURL: '', externalService: false, source: 'settings' })
const cfToken = ref('')
const cfBusy = ref(false)
const cfLogs = ref<string[]>([])
const cfStarting = ref(false)
let cfLogSocket: WebSocket | undefined
async function loadCloudflare() { try { cf.value = await api.cloudflareConfig() } catch (e: any) { message.error(e?.message || '读取隧道设置失败') } }
async function loadCloudflareLogs() {
  try {
    const state = await api.cloudflareLogs()
    const finished = cfStarting.value && !state.busy
    cfLogs.value = state.logs
    cfStarting.value = state.busy
    cf.value.running = state.running
    if (finished) await loadCloudflare()
  } catch { /* 轮询失败时保留已显示日志 */ }
}
function closeCloudflareLogs() { cfLogSocket?.close(); cfLogSocket = undefined }
async function copyCloudflareURL() {
  try { await window.navigator.clipboard.writeText(cf.value.publicURL); message.success('地址已复制') }
  catch { message.error('复制失败，请手动复制地址') }
}
function openCloudflareLogs() {
  if (cfLogSocket || tab.value !== 'cloudflare') return
  closeCloudflareLogs()
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:'
  cfLogSocket = new WebSocket(`${proto}//${location.host}/api/cloudflare/logs/ws`)
  cfLogSocket.onmessage = (event) => {
    const line = String(event.data)
    cfLogs.value.push(line)
    if (cfLogs.value.length > 500) cfLogs.value.splice(0, cfLogs.value.length - 500)
    if (line.startsWith('启动失败：') || line === '隧道进程已启动' || line === '启动结束，但未检测到运行中的隧道' || line.startsWith('检测到系统服务，运行状态：')) {
      cfStarting.value = false
      loadCloudflare()
    }
  }
  cfLogSocket.onclose = () => { cfLogSocket = undefined }
}
async function saveCloudflare() {
  cfBusy.value = true
  try { await api.cloudflareSave({ token: cfToken.value || '***', autoDownload: cf.value.autoDownload, binaryPath: cf.value.binaryPath }); cfToken.value = ''; await loadCloudflare(); message.success('Cloudflare 设置已保存') }
  catch (e: any) { message.error(e?.message || '保存失败') } finally { cfBusy.value = false }
}
async function clearCloudflareToken() {
  cfBusy.value = true
  try { await api.cloudflareSave({ token: '', clearToken: true, autoDownload: cf.value.autoDownload, binaryPath: cf.value.binaryPath }); cfToken.value = ''; await loadCloudflare(); message.success('Token 已清除') }
  catch (e: any) { message.error(e?.message || '清除失败') } finally { cfBusy.value = false }
}
async function toggleCloudflare() {
  const starting = !cf.value.running
  cfBusy.value = true
  try {
    if (!starting) { await api.cloudflareStop(); await loadCloudflare(); message.success('隧道已停止') }
    else { await api.cloudflareStart(); cfStarting.value = true; await loadCloudflareLogs() }
  }
  catch (e: any) { message.error(e?.message || '操作失败'); await loadCloudflare() } finally { cfBusy.value = false }
}
const sys = ref<SysInfo | null>(null)
// percent 为 -1 表示平台不支持采集,进度条按 0 画。
const cpuPct = computed(() => Math.max(0, Math.min(100, sys.value?.cpu.percent ?? 0)))
// swap 可能整体缺失(机器没配 / 老版本后端没这个字段),进度条按 0 画。
const swapPct = computed(() => Math.max(0, Math.min(100, sys.value?.swap?.usedPct ?? 0)))
const limitLabel = computed(() => sys.value?.limits?.container ? '容器限制' : '资源限制')
const swapLimit = computed(() => sys.value?.limits?.memorySwap ?? sys.value?.limits?.swap)
const hasLimitUsage = computed(() => {
  const limits = sys.value?.limits
  return limits && [limits.cpu, limits.memory, swapLimit.value, limits.disk]
    .some(limit => limit?.state === 'limited' && limit.usedPct !== undefined)
})

function formatLimit(limit: ResourceLimit, unit: 'cores' | 'MB' | 'GB'): string {
  if (limit.state === 'unknown') return '无法读取'
  if (limit.state === 'unlimited') return '未发现可见上限'
  if (unit === 'MB') return fmtMB(limit.value)
  return `${limit.value.toLocaleString('zh-CN', { maximumFractionDigits: 3 })} ${unit === 'cores' ? '核' : 'GB'}`
}

function formatLimitUsage(limit: ResourceLimit, unit: 'cores' | 'MB' | 'GB'): string {
  const used = limit.used === undefined ? '—' : formatLimit({ state: 'limited', value: limit.used }, unit)
  return `${used} / ${formatLimit(limit, unit)}${limit.usedPct !== undefined ? ` (${limit.usedPct}%)` : ''}`
}

// ---- 系统面板实时刷新 ----
// 只在"系统"标签页可见时轮询:切走或页面进后台就停,不给服务器和手机电池添活。
const SYS_KEY = 'lr.sys.'
const procSort = ref<'cpu' | 'mem'>(localStorage.getItem(SYS_KEY + 'sort') === 'mem' ? 'mem' : 'cpu')
const procLimit = ref(Number(localStorage.getItem(SYS_KEY + 'limit')) || 20)
const sysInterval = ref(Number(localStorage.getItem(SYS_KEY + 'interval')) || 2000)
const sysAuto = ref(localStorage.getItem(SYS_KEY + 'auto') !== '0')
const sysErr = ref('')
const sysLoading = ref(false)
const portSearchOpen = ref(false)
const portInput = ref('')
const activePort = ref<number | null>(null)
const portInputError = ref('')
const portInfo = computed(() => activePort.value !== null && sys.value?.port?.port === activePort.value ? sys.value.port : undefined)
const portResultsCurrent = computed(() => activePort.value === null ? !sys.value?.port : !!portInfo.value)
const unknownPortBindings = computed(() => portInfo.value?.bindings.filter(b => b.pid <= 0) ?? [])
const portBindingsByPID = computed(() => {
  const grouped = new Map<number, string[]>()
  for (const b of portInfo.value?.bindings ?? []) {
    if (b.pid <= 0) continue
    const list = grouped.get(b.pid) ?? []
    const text = `${b.protocol} ${b.localAddress} ${b.state}`
    if (!list.includes(text)) list.push(text)
    grouped.set(b.pid, list)
  }
  return grouped
})
// 后端没进程可报时 processes 是 null,兜底成数组免得模板里 .length 崩掉。
const procs = computed(() => portResultsCurrent.value ? sys.value?.processes ?? [] : [])
// killOpen 是"结束进程"确认气泡开在哪一行(pid),null = 没开。它同时是轮询的闸门,
// 所以声明在这里而不是下面的结束进程小节:表格每两秒按占用重排一次,气泡开着时
// 手指底下的行会换成别的进程 —— 对不可撤销的操作来说那是会杀错人的。
const killOpen = ref<number | null>(null)
// busy 是并发闸门:上一次还没回来就不再发,慢网络下不会堆成一串请求。
let sysBusy = false
let sysController: AbortController | undefined
let sysDisposed = false
let sysTimer: number | null = null
// killTimer 是结束进程后那次补刷。存起来是为了在离开页面时能取消掉:定时器里的
// restartSys 会重新排下一次轮询,组件都卸载了还在打接口。
let killTimer: number | null = null

const intervalOptions = [
  { label: '1 秒', value: 1000 },
  { label: '2 秒', value: 2000 },
  { label: '3 秒', value: 3000 },
  { label: '5 秒', value: 5000 },
  { label: '10 秒', value: 10000 },
]
const limitOptions = [10, 20, 50, 100].map(n => ({ label: `前 ${n} 条`, value: n }))

function fmtMB(n: number): string {
  if (n >= 1024) return (n / 1024).toFixed(2) + ' GB'
  return n >= 10 ? n.toFixed(0) + ' MB' : n.toFixed(1) + ' MB'
}

async function pullSys(withProcs = true) {
  if (sysBusy) return
  const request = new AbortController()
  sysController = request
  sysBusy = true
  sysLoading.value = true
  try {
    const next = await api.sysinfo({ procs: withProcs ? procLimit.value : 0, sort: procSort.value,
      port: withProcs ? activePort.value ?? undefined : undefined }, request.signal)
    if (sysController === request) { sys.value = next; sysErr.value = '' }
  } catch (e: any) {
    if (sysController === request && !request.signal.aborted) sysErr.value = e?.message || '采集失败'
  } finally {
    if (sysController === request) {
      sysBusy = false
      sysLoading.value = false
      sysController = undefined
    }
  }
}

function cancelSysRequest() {
  sysController?.abort()
  sysController = undefined
  sysBusy = false
  sysLoading.value = false
}

function applyPortFilter() {
  const text = portInput.value.trim()
  if (!/^\d{1,5}$/.test(text) || Number(text) < 1 || Number(text) > 65535) {
    portInputError.value = '请输入 1–65535 的整数端口号'
    return
  }
  portInputError.value = ''
  activePort.value = Number(text)
  killOpen.value = null
  restartSys()
}

function clearPortFilter() {
  activePort.value = null
  portInput.value = ''
  portInputError.value = ''
  killOpen.value = null
  restartSys()
}

watch(portInput, value => {
  portInputError.value = ''
  if (!value.trim() && activePort.value !== null) clearPortFilter()
}, { flush: 'sync' })

function stopSys() {
  if (sysTimer !== null) { clearTimeout(sysTimer); sysTimer = null }
  if (killTimer !== null) { clearTimeout(killTimer); killTimer = null }
}

// 用 setTimeout 串起来而不是 setInterval:一次采集慢了,下一次从它结束时才开始算。
function scheduleSys() {
  stopSys()
  if (tab.value !== 'sys' || !sysAuto.value || document.hidden) return
  // 结束进程的确认气泡开着时不排下一次:这个判断放在这里而不是只在打开时 stopSys(),
  // 因为打开的瞬间可能正有一次采集在途,它回来后会自己再排一次,把刚停下的轮询接上。
  if (killOpen.value !== null || killing.value !== null) return
  sysTimer = window.setTimeout(async () => {
    await pullSys()
    scheduleSys()
  }, sysInterval.value)
}

function restartSys() {
  stopSys()
  cancelSysRequest()
  if (tab.value !== 'sys' || document.hidden || sysDisposed) return
  if (killOpen.value !== null || killing.value !== null) return
  pullSys()
  scheduleSys()
}

function onVisibility() {
  if (document.hidden) { stopSys(); cancelSysRequest() }
  else restartSys()
}

watch(tab, (next) => { restartSys(); if (next === 'cloudflare') openCloudflareLogs(); else closeCloudflareLogs() })
watch(sysAuto, v => { localStorage.setItem(SYS_KEY + 'auto', v ? '1' : '0'); scheduleSys() })
watch(sysInterval, v => { localStorage.setItem(SYS_KEY + 'interval', String(v)); scheduleSys() })
// 排序和条数由服务端算,改了就立刻重取一次,不用等下一个周期。
watch(procSort, v => { localStorage.setItem(SYS_KEY + 'sort', v); restartSys() })
watch(procLimit, v => { localStorage.setItem(SYS_KEY + 'limit', String(v)); restartSys() })

// ---- 结束进程 ----
// killing 是正在发请求的那个 pid,只用来在按钮上转圈。
const killing = ref<number | null>(null)
// Windows 上没有"礼貌地请你退出",TerminateProcess 是唯一的路,所以不给强杀选项,
// 改在确认框里说清后果。
const forceOnly = computed(() => !!sys.value?.killForceOnly)

function killTip(p: ProcInfo): string {
  const who = `${p.name} (pid ${p.pid})`
  if (forceOnly.value) return `强制结束 ${who}？该进程的所有端口和连接都会受影响，进程没有保存或清理的机会。`
  return `结束 ${who}？该进程的所有端口和连接都会受影响。"结束"先发 SIGTERM 让它自己退出，"强制"不会等待保存或清理。`
}

// onKillShow 只认自己那一行的关闭事件。点开 A 时,B 的"点到外面了"也会触发一次关闭,
// 而两个回调的先后顺序不定 —— 不加这道判断,B 的关闭可能落在 A 的打开之后,把刚开的气泡关掉。
function onKillShow(pid: number, show: boolean) {
  if (show) {
    killOpen.value = pid
    stopSys()
    cancelSysRequest()
  } else if (killOpen.value === pid) {
    killOpen.value = null
    scheduleSys()
  }
}

// 气泡开着的那一行有可能被一次"在途"的采集刷掉(进程退出了,或掉出了前 N 条)。
// 行一卸载,组件就再也不会发关闭事件,killOpen 会卡住不放 —— 而它是轮询的闸门,
// 卡住就等于面板永久停止刷新。所以这里兜一道:目标行没了就自己松闸。
watch(procs, list => {
  if (killOpen.value !== null && !list.some(p => p.pid === killOpen.value)) {
    killOpen.value = null
    scheduleSys()
  }
})

async function doKill(p: ProcInfo, force: boolean) {
  if (killing.value !== null || !sys.value?.canKill || p.pid <= 1 || !p.name) return
  killing.value = p.pid
  onKillShow(p.pid, false)
  try {
    // 把表里显示的名字一起传回去:从渲染到点击之间目标可能已经退出、pid 被复用,
    // 后端对不上名字就拒绝,免得杀错进程。
    await api.killProc(p.pid, p.name, force)
    message.success(force ? `已强制结束 ${p.name}` : `已请求结束 ${p.name}`)
  } catch (e: any) {
    // 后端把原因写在响应正文里(权限不足 / 进程不存在 / pid 被复用 / 只读模式),照搬即可。
    message.error(e?.message || '结束进程失败')
  } finally {
    killing.value = null
  }
  if (sysDisposed) return
  // SIGTERM 到进程真的消失之间有个清理窗口,立刻重取往往还能看到它;失败时也要刷,
  // 因为"进程不存在"这类报错本身就说明表是旧的。
  killTimer = window.setTimeout(() => { killTimer = null; restartSys() }, 400)
}

// ---- Web Push ----
const pushStatus = ref<PushStatus | null>(null)
const pushEnabled = ref(false)
const pushBusy = ref(false)
const permission = ref<NotificationPermission>('default')

// ---- 备份 ----
const jobs = ref<BackupJob[]>([])
const snapshots = ref<Record<string, BackupSnapshot[]>>({})
const snapErr = ref<Record<string, string>>({})
const loadingJobs = ref(false)
const loadingSnaps = ref('')
const editModal = ref(false)
const editing = ref(false)
const editId = ref('')
const editName = ref('')
const editSource = ref('')
const editStorageType = ref<'webdav' | 's3'>('webdav')
const storageOptions = [
  { label: 'WebDAV', value: 'webdav' },
  { label: 'S3 / Cloudflare R2', value: 's3' },
]
function emptyS3(): BackupS3Config {
  return { endpoint: '', region: '', bucket: '', prefix: '', accessKeyId: '', secretAccessKey: '', sessionToken: '' }
}
const editS3 = ref<BackupS3Config>(emptyS3())

function backupDestination(j: BackupJob): string {
  if (j.storageType !== 's3') return j.webdavUrl
  const prefix = j.s3.prefix.replace(/^\/+|\/+$/g, '')
  return `s3://${j.s3.bucket}${prefix ? '/' + prefix : ''}`
}
const editUrl = ref('')
const editUser = ref('')
const editPass = ref('')
const editSchedule = ref('')
const editExcludes = ref('')
const editRetention = ref(3)
const editAutoRestore = ref(false)
const editEnabled = ref(true)
const testingConnection = ref(false)
const connectionResult = ref<{ ok: boolean; text: string } | null>(null)
let connectionController: AbortController | undefined
const storageConfig = computed(() => ({
  storageType: editStorageType.value,
  s3: { ...editS3.value },
  webdavUrl: editUrl.value,
  webdavUser: editUser.value,
  webdavPass: editPass.value,
}))

watch([storageConfig, editModal], () => {
  connectionController?.abort()
  connectionController = undefined
  testingConnection.value = false
  connectionResult.value = null
})
onUnmounted(() => connectionController?.abort())

async function testConnection() {
  if (testingConnection.value) return
  const controller = new AbortController()
  connectionController = controller
  testingConnection.value = true
  connectionResult.value = null
  try {
    const result = await api.backupTestConnection(storageConfig.value, controller.signal)
    if (!controller.signal.aborted) connectionResult.value = { ok: result.ok, text: result.message }
  } catch (e: any) {
    if (!controller.signal.aborted) connectionResult.value = { ok: false, text: e?.message || '测试连接失败' }
  } finally {
    if (connectionController === controller) {
      testingConnection.value = false
      connectionController = undefined
    }
  }
}

// 来源目录必须落在服务端根目录内(后端 dirAllowed 会直接拒),所以提示和树都以 root 为界。
// root 就是 "/" 时那句边界说明是废话,省掉。
const rootDir = computed(() => (store.root || '/').replace(/\/+$/, '') || '/')
const srcNote = computed(() => (rootDir.value === '/' ? '' : `,须在 ${rootDir.value} 之内`))
const srcPlaceholder = computed(() => (rootDir.value === '/' ? '/data/www' : rootDir.value + '/www'))

function fmtBytes(n?: number): string {
  if (n == null) return '-'
  if (n < 1024) return n + ' B'
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB'
  return (n / 1024 / 1024).toFixed(1) + ' MB'
}

async function loadJobs() {
  loadingJobs.value = true
  try {
    jobs.value = await api.backupJobs()
  } catch (e: any) {
    message.error(e?.message || '加载备份任务失败')
  } finally {
    loadingJobs.value = false
  }
}

async function loadSnaps(id: string) {
  try {
    snapshots.value[id] = await api.backupSnapshots(id)
    snapErr.value[id] = ''
  } catch (e: any) {
    // 拉不到不能当成"没有":这两件事对用户的意义完全相反。
    snapshots.value[id] = []
    snapErr.value[id] = e?.message || '读取快照失败'
  }
}

async function load() {
  loadJobs()
  // 概览卡先出来;进程列表等用户真的切到"系统"页再拉。
  pullSys(false)
  try {
    const ps = await api.pushStatus()
    pushStatus.value = ps
    if (ps.configured) {
      permission.value = Notification.permission
      const reg = await navigator.serviceWorker.getRegistration('/sw.js')
      if (reg) {
        const sub = await reg.pushManager.getSubscription()
        pushEnabled.value = !!sub
      }
    }
  } catch { /* Web Push 未启用 */ }
}

// base64url → Uint8Array(pushManager 需要的 applicationServerKey 格式)。
function urlBase64ToUint8Array(base64: string): Uint8Array<ArrayBuffer> {
  const padding = '='.repeat((4 - (base64.length % 4)) % 4)
  const b64 = (base64 + padding).replace(/-/g, '+').replace(/_/g, '/')
  const raw = atob(b64)
  const bytes = new Uint8Array(raw.length)
  for (let i = 0; i < raw.length; i++) bytes[i] = raw.charCodeAt(i)
  return bytes
}

async function enablePush() {
  if (!pushStatus.value?.vapidPublicKey) return
  pushBusy.value = true
  try {
    const perm = await Notification.requestPermission()
    permission.value = perm
    if (perm !== 'granted') { message.warning('通知权限未授予'); return }
    const reg = await navigator.serviceWorker.register('/sw.js')
    const sub = await reg.pushManager.subscribe({
      userVisibleOnly: true,
      applicationServerKey: urlBase64ToUint8Array(pushStatus.value.vapidPublicKey),
    })
    await api.pushSubscribe(sub.toJSON() as any)
    pushEnabled.value = true
    message.success('已启用浏览器通知')
  } catch (e: any) {
    message.error(e?.message || '启用推送失败(需 HTTPS 或 localhost)')
  } finally {
    pushBusy.value = false
  }
}

async function disablePush() {
  pushBusy.value = true
  try {
    const reg = await navigator.serviceWorker.getRegistration('/sw.js')
    const sub = reg ? await reg.pushManager.getSubscription() : null
    const endpoint = sub?.endpoint
    if (sub) await sub.unsubscribe()
    await api.pushUnsubscribe(endpoint)
    pushEnabled.value = false
    message.success('已关闭浏览器通知')
  } catch (e: any) {
    message.error(e?.message || '关闭推送失败')
  } finally {
    pushBusy.value = false
  }
}

async function onPushToggle(v: boolean) {
  if (v) await enablePush()
  else await disablePush()
}

async function sendTest() {
  try {
    const r = await api.pushTest()
    if (r.sent > 0) message.success(`已发送 ${r.sent} 条测试通知`)
    else if (r.failed > 0) message.error(`发送失败 ${r.failed} 条`)
    else message.warning('无订阅设备')
  } catch (e: any) {
    message.error(e?.message || '发送测试失败')
  }
}

function openCreate() {
  editing.value = false
  editId.value = ''
  editName.value = ''
  editSource.value = ''
  editStorageType.value = 'webdav'
  editS3.value = emptyS3()
  editUrl.value = ''
  editUser.value = ''
  editPass.value = ''
  editSchedule.value = '0 2 * * *' // 预填每天 2 点,不想定时就清空
  editExcludes.value = ''
  editRetention.value = 3
  editAutoRestore.value = false
  editEnabled.value = true
  editModal.value = true
}

function openEdit(j: BackupJob) {
  editing.value = true
  editId.value = j.id
  editName.value = j.name
  editSource.value = j.sourceDir
  editStorageType.value = j.storageType || 'webdav'
  editS3.value = { ...emptyS3(), ...j.s3 }
  editUrl.value = j.webdavUrl
  editUser.value = j.webdavUser || ''
  editPass.value = j.webdavPass || ''
  editSchedule.value = j.schedule || ''
  editExcludes.value = (j.excludes || []).join('\n')
  editRetention.value = j.retention || 3
  editAutoRestore.value = !!j.autoRestore
  editEnabled.value = !!j.enabled
  editModal.value = true
}

function parseExcludes(text: string): string[] {
  return text.split('\n').map(s => s.trim()).filter(Boolean)
}

// 5 段 cron 的校验照搬 internal/backup/cron.go:这里只为把错当场告诉用户,
// 真正的裁决还在后端(Save 会再解析一次,不合法直接 400)。
const CRON_MAX = [59, 23, 31, 12, 6]
const CRON_NAMES = ['分', '时', '日', '月', '周']

function cronFieldError(f: string, max: number): string {
  if (f === '*') return ''
  if (f.startsWith('*/')) {
    const n = Number(f.slice(2))
    if (!Number.isInteger(n) || n <= 0) return `步长得是正整数: ${f}`
    return ''
  }
  for (const part of f.split(',')) {
    if (!part) return `有空的取值: ${f}`
    if (part.includes('-')) {
      const m = /^(\d+)-(\d+)$/.exec(part)
      if (!m) return `范围得写成 数-数: ${part}`
      const lo = Number(m[1]), hi = Number(m[2])
      // 倒序范围在后端曾静默变成"每分钟都跑",这里也不能放过。
      if (lo > hi) return `范围左端大于右端: ${part}`
      if (hi > max) return `超出 0-${max}: ${part}`
      continue
    }
    if (!/^\d+$/.test(part)) return `无法解析: ${part}`
    if (Number(part) > max) return `超出 0-${max}: ${part}`
  }
  return ''
}

function cronError(expr: string): string {
  const f = expr.trim()
  if (!f) return ''
  const parts = f.split(/\s+/)
  if (parts.length !== 5) return `需要 5 段(分 时 日 月 周),当前 ${parts.length} 段`
  for (let i = 0; i < 5; i++) {
    const e = cronFieldError(parts[i], CRON_MAX[i])
    if (e) return `${CRON_NAMES[i]} ${e}`
  }
  return ''
}

// 挑最常见的三种写法翻成人话,其余只报"合法"——不做完整 cron 语义解释。
function describeCron(expr: string): string {
  const [mi, h, dom, mon, dow] = expr.trim().split(/\s+/)
  const hm = (a: string, b: string) => `${b.padStart(2, '0')}:${a.padStart(2, '0')}`
  if (/^\d+$/.test(mi) && /^\d+$/.test(h) && dom === '*' && mon === '*' && dow === '*')
    return `每天 ${hm(mi, h)} 触发`
  if (mi.startsWith('*/') && h === '*' && dom === '*' && mon === '*' && dow === '*')
    return `每 ${mi.slice(2)} 分钟触发一次`
  if (/^\d+$/.test(mi) && /^\d+$/.test(h) && dom === '*' && mon === '*' && dow === '1-5')
    return `工作日 ${hm(mi, h)} 触发`
  return '表达式合法'
}

const cronTip = computed(() => {
  const f = editSchedule.value.trim()
  const e = cronError(f)
  if (e) return { text: `表达式无效:${e}`, bad: true }
  if (!f) return { text: '留空 = 只手动触发,不自动跑。', bad: false }
  return { text: `合法,${describeCron(f)}`, bad: false }
})

async function save() {
  if (!editName.value.trim() || !editSource.value.trim()) {
    message.warning('名称和源目录必填'); return
  }
  if (editStorageType.value === 'webdav' && !editUrl.value.trim()) {
    message.warning('WebDAV 地址必填'); return
  }
  if (editStorageType.value === 's3' && (!editS3.value.bucket.trim() || !editS3.value.accessKeyId.trim() || !editS3.value.secretAccessKey.trim())) {
    message.warning('S3 Bucket、Access Key ID 和 Secret Access Key 必填'); return
  }
  if (cronError(editSchedule.value)) {
    message.warning('定时表达式无效,请按提示修改'); return
  }
  try {
    await api.backupSave({
      id: editId.value || undefined,
      name: editName.value,
      sourceDir: editSource.value,
      ...storageConfig.value,
      schedule: editSchedule.value,
      excludes: parseExcludes(editExcludes.value),
      retention: editRetention.value,
      autoRestore: editAutoRestore.value,
      enabled: editEnabled.value,
    })
    message.success(editing.value ? '已保存' : '已创建')
    editModal.value = false
    await loadJobs()
  } catch (e: any) {
    message.error(e?.message || '保存失败')
  }
}

async function runJob(id: string, force = false) {
  try {
    await api.backupRun(id, force)
    message.success(force ? '已触发强制备份' : '已触发备份')
    setTimeout(() => { loadJobs(); loadSnaps(id) }, 500)
  } catch (e: any) {
    message.error(e?.message || '触发失败')
  }
}

// 备份前的二次确认:顺便把「跳过」语义说清,强制备份收进同一个弹窗。
// 自定义 action 区放三颗按钮,点完自己关弹窗(onPositiveClick 只对默认按钮生效)。
function confirmRun(j: BackupJob) {
  const d = dialog.create({
    title: '立即备份',
    content: `备份 ${j.sourceDir} 到 ${backupDestination(j)}。内容与上次相同会跳过上传;需要无论如何生成新快照,请用强制备份。`,
    action: () => [
      h(NButton, { size: 'small', quaternary: true, onClick: () => d.destroy() }, { default: () => '取消' }),
      h(NButton, { size: 'small', type: 'primary', onClick: () => { d.destroy(); runJob(j.id) } }, { default: () => '备份' }),
      h(NButton, { size: 'small', type: 'warning', onClick: () => { d.destroy(); runJob(j.id, true) } }, { default: () => '强制备份' }),
    ],
  })
}

async function removeJob(id: string) {
  try {
    await api.backupDelete(id)
    delete snapshots.value[id]
    message.success('已删除')
    await loadJobs()
  } catch (e: any) {
    message.error(e?.message || '删除失败')
  }
}

// 恢复改异步后,POST 回来只代表"开跑了"。进度只能轮询任务状态:
// 跑到 restoring 落下为止,再报结果(失败的详情在 restoreErr 里)。
const restoreTimers: number[] = []

function pollRestore(id: string) {
  const tick = async () => {
    await loadJobs()
    const j = jobs.value.find(x => x.id === id)
    if (!j) return
    if (j.restoring) {
      restoreTimers.push(window.setTimeout(tick, 2000))
      return
    }
    // 快照列表开着就顺手刷一次,关着就别替用户展开(undefined 才是"没展开")。
    if (snapshots.value[id]) loadSnaps(id)
    if (j.restoreErr) message.error('恢复失败:' + j.restoreErr)
    else message.success('恢复完成')
  }
  restoreTimers.push(window.setTimeout(tick, 1500))
}

async function restoreSnap(j: BackupJob, snap?: string) {
  dialog.warning({
    title: '确认恢复',
    content: snap
      ? `将从快照 ${snap} 恢复目录 ${j.sourceDir}。仅覆盖已存在文件,不删除额外文件。确定?`
      : `将恢复到 ${j.sourceDir} 最近一次成功备份。仅覆盖已存在文件,不删除额外文件。确定?`,
    positiveText: '恢复',
    negativeText: '取消',
    onPositiveClick: async () => {
      try {
        await api.backupRestore(j.id, snap)
        message.info('已开始恢复,完成后会提示')
        pollRestore(j.id)
      } catch (e: any) {
        message.error(e?.message || '恢复失败')
      }
    },
  })
}

function toggleSnaps(j: BackupJob) {
  if (snapshots.value[j.id]) { delete snapshots.value[j.id]; return }
  loadSnaps(j.id)
}

function fmtTime(t?: string): string {
  if (!t) return '-'
  const d = new Date(t)
  return isNaN(d.getTime()) ? t : d.toLocaleString()
}

// 快照名是 backup-YYYYMMDD-HHMMSS.tar.gz,整串文件名对用户没意义,
// 拆时刻/相对时间的规则在 utils/snapshot.ts(带单测,时区那条坑钉在那里)。

onMounted(() => {
  load()
  loadCloudflare()
  if (tab.value === 'cloudflare') {
    loadCloudflareLogs()
    openCloudflareLogs()
  }
  // 目录树和来源提示都以 root 为界。直接刷新在设置页时 store 还是空的(root 由首页
  // 那次 load 填),这里补一次,免得树根显示成 "/"。已加载过就不再要一遍。
  if (!store.loaded) store.load().catch(() => {})
  document.addEventListener('visibilitychange', onVisibility)
})

onUnmounted(() => {
  sysDisposed = true
  cancelSysRequest()
  stopSys()
  closeCloudflareLogs()
  restoreTimers.forEach(t => clearTimeout(t))
  document.removeEventListener('visibilitychange', onVisibility)
})
</script>

<template>
  <div class="page-content">
    <h2>设置</h2>

    <n-tabs v-model:value="tab" type="line" size="small">
      <!-- 备份 -->
      <n-tab-pane name="backup" tab="备份">
        <div class="set-row">
          <n-button size="small" type="primary" @click="openCreate">新建备份任务</n-button>
          <span class="hint">备份到 WebDAV、S3 或 Cloudflare R2,支持定时与版本保留。</span>
        </div>

        <n-spin :show="loadingJobs">
          <n-empty v-if="!jobs.length" description="暂无备份任务" style="padding:30px" />
          <n-list v-else>
            <n-list-item v-for="j in jobs" :key="j.id">
              <div class="job-card">
                <div class="job-top">
                  <span class="job-name">{{ j.name }}</span>
                  <n-tag size="tiny" :type="j.enabled ? 'success' : 'default'" :bordered="false">
                    {{ j.enabled ? '启用' : '停用' }}
                  </n-tag>
                  <n-tag v-if="j.restoring" size="tiny" type="warning" :bordered="false">恢复中</n-tag>
                  <n-tag v-else-if="j.running" size="tiny" type="warning" :bordered="false">备份中</n-tag>
                  <n-tag v-else-if="j.lastRun && j.lastOk && j.lastSkipped" size="tiny" type="info" :bordered="false">已跳过</n-tag>
                  <n-tag v-else-if="j.lastRun" size="tiny" :type="j.lastOk ? 'success' : 'error'" :bordered="false">
                    {{ j.lastOk ? '成功' : '失败' }}
                  </n-tag>
                </div>
                <div class="job-info">
                  <div>{{ j.sourceDir }} → {{ backupDestination(j) }}</div>
                  <div v-if="j.schedule" class="job-meta">定时: {{ j.schedule }} · 保留: {{ j.retention }} 份</div>
                  <div v-else class="job-meta">手动 · 保留 {{ j.retention }} 份</div>
                  <div v-if="j.lastRun" class="job-meta">上次: {{ fmtTime(j.lastRun) }}<template v-if="j.progress"> · {{ j.progress }}</template></div>
                  <div v-if="j.restoreErr" class="job-err">恢复失败:{{ j.restoreErr }}</div>
                  <div v-if="j.lastErr" class="job-err">{{ j.lastErr }}</div>
                </div>
                <div v-if="j.excludes?.length" class="job-ex">
                  <n-tag v-for="e in j.excludes" :key="e" size="tiny" :bordered="false">{{ e }}</n-tag>
                </div>
                <div class="job-ops">
                  <n-button size="tiny" @click="confirmRun(j)" :disabled="j.running || j.restoring">立即备份</n-button>
                  <n-button size="tiny" quaternary @click="toggleSnaps(j)">快照</n-button>
                  <n-button size="tiny" quaternary @click="restoreSnap(j)" :disabled="j.running || j.restoring">恢复最近</n-button>
                  <n-button size="tiny" quaternary @click="openEdit(j)">编辑</n-button>
                  <n-popconfirm @positive-click="removeJob(j.id)">
                    <template #trigger><n-button size="tiny" quaternary type="error">删除</n-button></template>
                    删除任务 {{ j.name }}? (远端快照不受影响)
                  </n-popconfirm>
                </div>

                <!-- 快照列表 -->
                <div v-if="snapshots[j.id]" class="snap-list">
                  <div v-if="snapErr[j.id]" class="job-err">{{ snapErr[j.id] }}</div>
                  <n-empty v-else-if="!snapshots[j.id].length" description="暂无快照" />
                  <template v-else>
                    <div class="snap-head">
                      快照 {{ snapshots[j.id].length }} 份
                      <span class="snap-head-hint">最新在前</span>
                    </div>
                    <div v-for="(s, i) in snapshots[j.id]" :key="s.name" class="snap-row" :title="s.name">
                      <span class="snap-time">{{ snapTime(s.name) }}</span>
                      <n-tag v-if="i === 0" size="tiny" type="success" :bordered="false">最新</n-tag>
                      <span class="snap-meta">{{ fmtBytes(s.size) }}</span>
                      <span class="snap-rel">{{ snapRel(s.name) }}</span>
                      <span class="snap-acts">
                        <n-button size="tiny" secondary @click="restoreSnap(j, s.name)"
                          :disabled="j.running || j.restoring">恢复</n-button>
                        <a :href="api.backupDownloadUrl(j.id, s.name)" download class="snap-dl">下载</a>
                      </span>
                    </div>
                  </template>
                </div>
              </div>
            </n-list-item>
          </n-list>
        </n-spin>
      </n-tab-pane>

      <!-- 系统信息 -->
      <n-tab-pane name="sys" tab="系统">
        <div class="sys-bar">
          <label class="switch-row">
            <n-switch v-model:value="sysAuto" size="small" /> 自动刷新
          </label>
          <n-select v-model:value="sysInterval" :options="intervalOptions" size="tiny"
            :disabled="!sysAuto" style="width:88px" />
          <n-button size="tiny" quaternary @click="restartSys">刷新</n-button>
          <span class="sys-spacer" />
          <n-tag v-if="sys?.limits?.container" size="small" :bordered="false">容器环境</n-tag>
          <span v-if="sysErr" class="sys-err">{{ sysErr }}</span>
          <span v-else-if="sys" class="hint">采样窗口 {{ sys.sampleMs }}ms</span>
        </div>

        <div v-if="hasLimitUsage" class="sys-legend">
          <span><i class="sys-legend-system" />系统使用率</span>
          <span><i class="sys-legend-limit" />限制已使用</span>
        </div>
        <div v-if="sys" class="sys-grid">
          <div class="sys-card">
            <h4>CPU</h4>
            <ResourceUsageBar :percent="cpuPct" :limit="sys.limits?.cpu" />
            <div class="sys-line">
              {{ sys.cpu.percent < 0 ? '使用率不可用' : `使用率: ${sys.cpu.percent.toFixed(0)}%` }}
              · 核数: {{ sys.cpu.cores }}
              <template v-if="sys.cpu.load > 0"> · 负载: {{ sys.cpu.load.toFixed(2) }}</template>
            </div>
            <div v-if="sys.limits?.cpu.state === 'limited'" class="sys-line sys-limit">
              {{ limitLabel }}：{{ formatLimitUsage(sys.limits.cpu, 'cores') }}
            </div>
          </div>
          <div class="sys-card">
            <h4>内存</h4>
            <ResourceUsageBar :percent="sys.memory.usedPct" :limit="sys.limits?.memory" />
            <div class="sys-line">{{ sys.memory.usedMB }} MB / {{ sys.memory.totalMB }} MB ({{ sys.memory.usedPct }}%)</div>
            <div v-if="sys.limits?.memory.state === 'limited'" class="sys-line sys-limit">
              {{ limitLabel }}：{{ formatLimitUsage(sys.limits.memory, 'MB') }}
            </div>
          </div>
          <div class="sys-card">
            <h4>Swap</h4>
            <ResourceUsageBar :percent="swapPct" :limit="swapLimit" />
            <!-- 没配 swap 时说明"未启用":有没有交换区本身就是要看的信息,
                 显示成 0 MB / 0 MB 会让人以为是采集失败。 -->
            <div v-if="sys.swap?.totalMB" class="sys-line">
              {{ sys.swap.usedMB }} MB / {{ sys.swap.totalMB }} MB ({{ sys.swap.usedPct }}%)
            </div>
            <div v-else class="sys-line">未启用</div>
            <div v-if="swapLimit?.state === 'limited'" class="sys-line sys-limit">
              {{ limitLabel }}<template v-if="sys.limits?.memorySwap">（内存 + Swap 合计）</template>：{{ formatLimitUsage(swapLimit, 'MB') }}
            </div>
          </div>
          <div class="sys-card">
            <h4>磁盘</h4>
            <ResourceUsageBar :percent="sys.disk.usedPct" :limit="sys.limits?.disk" />
            <div class="sys-line">{{ sys.disk.usedGB }} GB / {{ sys.disk.totalGB }} GB ({{ sys.disk.usedPct }}%)</div>
            <div v-if="sys.limits?.disk.state === 'limited'" class="sys-line sys-limit">
              {{ limitLabel }}：{{ formatLimitUsage(sys.limits.disk, 'GB') }}
            </div>
          </div>
        </div>
        <n-empty v-else description="系统信息不可用" style="padding:30px" />

        <!-- 任务管理器:占用最高的进程 -->
        <div v-if="sys && !sys.procSupported" class="hint proc-note">当前平台不支持进程列表(仅 Linux / Windows 可用)。</div>
        <div v-else-if="sys" class="proc-pane">
          <div class="proc-bar">
            <div class="sys-bar proc-controls">
              <span class="proc-title">进程</span>
              <n-button size="tiny" :type="procSort === 'cpu' ? 'primary' : 'default'"
                :quaternary="procSort !== 'cpu'" @click="procSort = 'cpu'">按 CPU</n-button>
              <n-button size="tiny" :type="procSort === 'mem' ? 'primary' : 'default'"
                :quaternary="procSort !== 'mem'" @click="procSort = 'mem'">按内存</n-button>
              <n-select v-model:value="procLimit" :options="limitOptions" :disabled="!!portInfo && !!sys.portFiltered" size="tiny" style="width:96px" />
              <span class="sys-spacer" />
              <span class="hint">{{ portInfo && sys.portFiltered ? `端口 ${activePort} · ${procs.length} 个进程` : `共 ${sys.procTotal} 个` }}</span>
            </div>
            <n-button class="proc-search-toggle" size="tiny" quaternary :type="activePort !== null ? 'primary' : 'default'"
              :aria-expanded="portSearchOpen" aria-controls="proc-port-search"
              @click="portSearchOpen = !portSearchOpen">
              筛选
              <svg class="proc-filter-chevron" :class="{ 'is-open': portSearchOpen }" width="12" height="12"
                viewBox="0 0 16 16" aria-hidden="true">
                <path d="M4 6l4 4 4-4" fill="none" stroke="currentColor" stroke-width="1.6"
                  stroke-linecap="round" stroke-linejoin="round" />
              </svg>
            </n-button>
          </div>
          <div v-show="portSearchOpen" id="proc-port-search">
            <form class="proc-port-filter" @submit.prevent="applyPortFilter">
              <n-input v-model:value="portInput" size="small" placeholder="按端口筛选进程，如 8080" clearable
                :input-props="{ inputmode: 'numeric', 'aria-label': '按端口筛选进程' }" />
              <n-button attr-type="submit" size="small" :loading="sysLoading && activePort !== null"
                :disabled="killing !== null">查找</n-button>
              <n-button v-if="activePort !== null" size="small" quaternary :disabled="killing !== null"
                @click="clearPortFilter">显示全部</n-button>
            </form>
            <div v-if="portInputError" class="sys-err proc-port-note" role="alert">{{ portInputError }}</div>
          </div>
          <div v-if="portInfo?.warning" class="proc-port-note" role="status">{{ portInfo.warning }}</div>
          <div v-if="portInfo && !sys.portFiltered" class="proc-port-note" role="status">
            无法确定端口 {{ activePort }} 所属应用，下表保留当前可见进程供手动管理，并未按端口筛选。
          </div>
          <n-spin :show="sysLoading && !portResultsCurrent">
          <div class="proc-table" :class="{ 'has-act': sys.canKill }">
            <div class="proc-row proc-head">
              <span class="c-name">名称</span>
              <span class="c-pid opt">PID</span>
              <span class="c-user opt">用户</span>
              <span class="c-thr opt">线程</span>
              <span class="c-num">CPU</span>
              <span class="c-num">内存</span>
              <span v-if="sys.canKill" class="c-act">操作</span>
            </div>
            <div v-for="p in procs" :key="p.pid" class="proc-row">
              <!-- 命令行一行放不下,缩略显示;点一下弹出完整路径(手机没有 hover,
                   所以用 click 而不是原生 title)。 -->
              <n-tooltip trigger="click">
                <template #trigger>
                  <span class="c-name">
                    <b>{{ p.name || '应用信息不可用' }}</b>
                    <em v-if="portInfo && portBindingsByPID.has(p.pid)" class="proc-port-summary">
                      PID {{ p.pid }} · {{ portBindingsByPID.get(p.pid)?.join(' · ') }}
                    </em>
                    <em>{{ p.cmd }}</em>
                  </span>
                </template>
                <div class="proc-cmd">{{ p.cmd }}
                  <div v-for="binding in portBindingsByPID.get(p.pid)" :key="binding">{{ binding }}</div>
                </div>
              </n-tooltip>
              <span class="c-pid opt">{{ p.pid }}</span>
              <span class="c-user opt">{{ p.user || '-' }}</span>
              <span class="c-thr opt">{{ p.threads || '-' }}</span>
              <span class="c-num" :class="{ hot: p.cpu >= 50 }">{{ p.partial ? '—' : `${p.cpu.toFixed(1)}%` }}</span>
              <span class="c-num">{{ p.partial ? '—' : fmtMB(p.memMB) }}<i v-if="!p.partial">{{ p.memPct.toFixed(1) }}%</i></span>
              <!-- 结束进程不可撤销,所以必须先确认。强杀藏在确认框里当第二个按钮:
                   常规结束(SIGTERM)才是默认,免得手一抖就把别人的活儿掐断。
                   气泡开着期间轮询暂停,否则表格会在手指底下重排。 -->
              <span v-if="sys.canKill" class="c-act">
                <n-popconfirm :show="killOpen === p.pid" placement="left-end"
                  @update:show="(v: boolean) => onKillShow(p.pid, v)">
                  <template #trigger>
                    <n-button class="kill-btn" size="tiny" quaternary type="error"
                      :loading="killing === p.pid" :disabled="killing !== null || p.pid <= 1 || !p.name">结束</n-button>
                  </template>
                  <template #action>
                    <n-button size="tiny" quaternary @click="onKillShow(p.pid, false)">取消</n-button>
                    <n-button size="tiny" :type="forceOnly ? 'error' : 'primary'" @click="doKill(p, forceOnly)">
                      {{ forceOnly ? '强制结束' : '结束' }}
                    </n-button>
                    <n-button v-if="!forceOnly" size="tiny" type="error" @click="doKill(p, true)">强制</n-button>
                  </template>
                  <div class="kill-tip">{{ killTip(p) }}</div>
                </n-popconfirm>
              </span>
            </div>
            <div v-for="(binding, index) in unknownPortBindings" :key="`unknown-${index}`" class="proc-row">
              <span class="c-name"><b>应用信息不可用</b><em>{{ binding.protocol }} {{ binding.localAddress }} · {{ binding.state }}</em></span>
              <span class="c-pid opt">未知</span><span class="c-user opt">—</span><span class="c-thr opt">—</span>
              <span class="c-num">—</span><span class="c-num">—</span><span v-if="sys.canKill" class="c-act">—</span>
            </div>
            <n-empty v-if="!procs.length && !unknownPortBindings.length"
              :description="sysLoading ? '正在查询…' : portInfo && sys.portFiltered ? `未发现端口 ${activePort} 对应的进程` : '暂无可见进程数据'" style="padding:20px" />
          </div>
          </n-spin>
        </div>
      </n-tab-pane>

      <!-- Web Push 通知 -->
      <n-tab-pane name="push" tab="推送">
        <div v-if="!pushStatus || !pushStatus.configured" class="hint">
          Web Push 未配置服务端(缺少 VAPID 密钥)。
        </div>
        <div v-else class="push-pane">
          <label class="switch-row">
            <n-switch v-model:value="pushEnabled" :disabled="pushBusy" @update:value="onPushToggle" />
            启用浏览器通知
          </label>
          <div class="hint">当前权限: {{ permission }}。启用后,长命令静默完成时发送通知(终端安静 {{ pushStatus.idleSeconds }} 秒)。</div>
          <div class="push-actions">
            <n-button size="small" :disabled="!pushEnabled || pushBusy" @click="sendTest">发送测试通知</n-button>
          </div>
          <div class="hint">已订阅设备: {{ pushStatus.count }}</div>
        </div>
      </n-tab-pane>

      <n-tab-pane name="cloudflare" tab="Cloudflare">
        <div class="cf-page">
          <section class="cf-panel cf-overview">
            <div class="cf-overview-main">
              <div class="cf-status-line">
                <span class="cf-status-dot" :class="{ running: cf.running }" aria-hidden="true"></span>
                <div>
                  <div class="cf-panel-title">{{ cf.running ? '隧道运行中' : cfStarting ? '正在启动隧道' : '隧道未运行' }}</div>
                  <div class="hint">{{ cf.externalService ? '由系统服务管理' : `配置来源：${cf.source === 'environment' ? 'CTOKEN 环境变量' : '页面设置'}` }}</div>
                </div>
              </div>
              <n-button v-if="!cf.externalService" size="small" :type="cf.running ? 'default' : 'primary'" :loading="cfBusy || cfStarting" :disabled="cfStarting" @click="toggleCloudflare">{{ cfStarting ? '正在启动' : cf.running ? '停止隧道' : '启动隧道' }}</n-button>
            </div>
            <div v-if="cf.publicURL" class="cf-public-url">
              <div class="cf-url-label">临时隧道地址</div>
              <a :href="cf.publicURL" target="_blank" rel="noopener noreferrer">{{ cf.publicURL }}</a>
              <n-button size="small" @click="copyCloudflareURL">复制地址</n-button>
            </div>
          </section>

          <section class="cf-panel cf-config-panel">
            <div class="cf-section-head">
              <h3>连接配置</h3>
              <span class="hint">使用 HTTP/2</span>
            </div>
            <div class="cf-settings">
              <label for="cf-token">Token / 模式</label>
              <n-input id="cf-token" v-model:value="cfToken" type="password" show-password-on="click" :placeholder="cf.tokenSet ? '已配置，留空保留当前值' : '输入 Tunnel Token，或填 temp 创建临时隧道'" />
              <label for="cf-binary">二进制路径</label>
              <n-input id="cf-binary" v-model:value="cf.binaryPath" placeholder="留空时查找 ccc、cloudflared 或 PATH" />
              <div class="cf-download-row">
                <div>
                  <label for="cf-autodownload">自动下载 cloudflared</label>
                  <div class="hint">自动下载的文件保存为 ccc（Windows 为 ccc.exe）</div>
                </div>
                <n-switch id="cf-autodownload" v-model:value="cf.autoDownload" aria-label="自动下载 cloudflared" />
              </div>
            </div>
            <div class="cf-actions">
              <n-button size="small" type="primary" :loading="cfBusy" @click="saveCloudflare">保存设置</n-button>
              <n-button v-if="cf.tokenSet && cf.source !== 'environment'" size="small" :loading="cfBusy" @click="clearCloudflareToken">清除 Token</n-button>
            </div>
          </section>

          <section class="cf-panel cf-log-wrap">
            <div class="cf-log-head">
              <div>
                <h3>启动日志</h3>
                <div class="hint">日志保留在服务端，刷新页面后仍可查看</div>
              </div>
              <span v-if="cfStarting" class="cf-log-state">启动中</span>
            </div>
            <pre class="cf-log" aria-live="polite">{{ cfLogs.length ? [...cfLogs].reverse().join('\n') : '暂无启动日志' }}</pre>
          </section>
        </div>
      </n-tab-pane>
      <n-tab-pane name="runtime" tab="启动与终端" display-directive="if">
        <runtime-settings />
      </n-tab-pane>
    </n-tabs>

    <!-- 任务编辑弹窗 -->
    <n-modal v-model:show="editModal" preset="card" :title="editing ? '编辑备份任务' : '新建备份任务'" style="width:540px">
      <div class="form">
        <label>名称</label>
        <n-input v-model:value="editName" placeholder="如 网站数据" />
        <label>源目录(服务器绝对路径{{ srcNote }})</label>
        <dir-tree-picker v-model="editSource" :placeholder="srcPlaceholder" />
        <label>存储方式</label>
        <n-select v-model:value="editStorageType" :options="storageOptions" />
        <template v-if="editStorageType === 'webdav'">
          <label>WebDAV 地址</label>
          <n-input v-model:value="editUrl" placeholder="https://dav.example.com/remote.php/dav/files/user/backup" />
          <label>WebDAV 用户名 / 密码</label>
          <div class="row2">
            <n-input v-model:value="editUser" placeholder="用户名" />
            <n-input v-model:value="editPass" type="password" placeholder="密码" />
          </div>
        </template>
        <template v-else>
          <label>S3 Endpoint</label>
          <n-input v-model:value="editS3.endpoint" placeholder="https://&lt;account-id&gt;.r2.cloudflarestorage.com" />
          <div class="hint">R2 填写账户的 S3 API 地址,不含 Bucket;AWS S3 可留空。</div>
          <label>Bucket / Region</label>
          <div class="row2">
            <n-input v-model:value="editS3.bucket" placeholder="Bucket 名称" />
            <n-input v-model:value="editS3.region" placeholder="Region,如 auto / us-east-1" />
          </div>
          <div class="hint">留空时,自定义 Endpoint 使用 auto,AWS S3 使用 us-east-1。</div>
          <label>对象前缀(可选)</label>
          <n-input v-model:value="editS3.prefix" placeholder="如 backups/website;留空存入桶根目录" />
          <div class="hint">每个任务建议使用独立前缀,避免快照及保留份数相互影响。</div>
          <label>Access Key ID</label>
          <n-input v-model:value="editS3.accessKeyId" placeholder="Access Key ID" />
          <label>Secret Access Key</label>
          <n-input v-model:value="editS3.secretAccessKey" type="password" placeholder="Secret Access Key" />
          <label>Session Token(可选)</label>
          <n-input v-model:value="editS3.sessionToken" type="password" placeholder="使用临时凭证时填写" />
        </template>
        <label>Cron 定时(5 段:分 时 日 月 周;留空=仅手动,默认 0 2 * * * 每天 2 点)</label>
        <n-input v-model:value="editSchedule" placeholder="分 时 日 月 周" />
        <div class="hint" :class="{ 'hint-bad': cronTip.bad }">{{ cronTip.text }}</div>
        <label>保留份数</label>
        <n-input-number v-model:value="editRetention" :min="1" :max="100" style="width:100%" />
        <label>排除(每行一个,如 node_modules、.next、*.log;裸目录名匹配任意层级)</label>
        <n-input v-model:value="editExcludes" type="textarea" :autosize="{minRows:2,maxRows:5}" />
        <div class="row2">
          <label class="switch-row"><n-switch v-model:value="editEnabled" /> 启用</label>
          <label class="switch-row"><n-switch v-model:value="editAutoRestore" /> 启动自动恢复</label>
        </div>
      </div>
      <template #footer>
        <div v-if="connectionResult" class="connection-result" :class="{ 'connection-error': !connectionResult.ok }" role="status">
          {{ connectionResult.text }}
        </div>
        <div class="backup-edit-actions">
          <n-button :loading="testingConnection" title="验证连接和列表权限" @click="testConnection">测试连接</n-button>
          <div class="backup-save-actions">
            <n-button @click="editModal = false">取消</n-button>
            <n-button type="primary" @click="save">保存</n-button>
          </div>
        </div>
      </template>
    </n-modal>
  </div>
</template>

<style scoped>
h2 { font-size: 20px; margin: 0 0 8px; }
.set-row { display: flex; align-items: center; gap: 12px; margin-bottom: 12px; }
.hint { color: var(--lr-fg-muted); font-size: 12px; }
.cf-page { display: grid; gap: 16px; width: min(100%, 880px); }
.cf-panel { min-width: 0; padding: 20px; border: 1px solid var(--lr-border); border-radius: 10px; background: var(--lr-bg-elevated); }
.cf-overview-main { display: flex; align-items: center; justify-content: space-between; gap: 16px; }
.cf-status-line { display: flex; align-items: center; gap: 12px; }
.cf-status-dot { width: 10px; height: 10px; flex: none; border-radius: 50%; background: var(--lr-fg-muted); }
.cf-status-dot.running { background: var(--lr-success, #25815b); }
.cf-panel-title { font-size: 16px; line-height: 22px; font-weight: 500; }
.cf-public-url { display: grid; grid-template-columns: minmax(0, 1fr) auto; align-items: center; gap: 8px 16px; margin-top: 16px; padding-top: 16px; border-top: 1px solid var(--lr-border); }
.cf-url-label { grid-column: 1 / -1; color: var(--lr-fg-muted); font-size: 12px; }
.cf-public-url a { min-width: 0; color: var(--lr-primary); font: 13px/20px ui-monospace, SFMono-Regular, Consolas, monospace; overflow-wrap: anywhere; }
.cf-section-head, .cf-log-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 16px; }
.cf-section-head h3, .cf-log-head h3 { margin: 0; font-size: 15px; line-height: 20px; font-weight: 500; }
.cf-settings { display: grid; grid-template-columns: 160px minmax(0, 1fr); align-items: center; gap: 16px; }
.cf-settings > label, .cf-download-row label { color: var(--lr-fg-muted); font-size: 13px; }
.cf-download-row { grid-column: 1 / -1; display: flex; align-items: center; justify-content: space-between; gap: 16px; padding-top: 16px; border-top: 1px solid var(--lr-border); }
.cf-download-row .hint { margin-top: 4px; }
.cf-actions { display: flex; gap: 8px; margin-top: 20px; }
.cf-log-head { margin-bottom: 12px; }
.cf-log-state { padding: 4px 8px; border-radius: 6px; color: var(--lr-primary); background: color-mix(in srgb, var(--lr-primary) 10%, transparent); font-size: 12px; }
.cf-log { box-sizing: border-box; max-height: 280px; overflow: auto; margin: 0; padding: 12px; border: 1px solid var(--lr-border); border-radius: 8px; background: var(--lr-bg); color: var(--lr-fg); font: 12px/1.6 ui-monospace, SFMono-Regular, Consolas, monospace; white-space: pre-wrap; overflow-wrap: anywhere; }
@media (max-width: 520px) {
  .cf-panel { padding: 16px; }
  .cf-overview-main { align-items: flex-start; }
  .cf-public-url { grid-template-columns: minmax(0, 1fr); }
  .cf-public-url .n-button { justify-self: start; }
  .cf-settings { grid-template-columns: minmax(0, 1fr); gap: 8px; }
  .cf-settings > label:not(:first-child) { margin-top: 8px; }
  .cf-download-row { grid-column: 1; }
}
/* cron 校验失败:同一行位置上换成错误色,不再另起一行,免得弹窗高度跳 */
.hint-bad { color: var(--lr-danger); }
/* 每个任务一张卡。此前 n-list-item 自带的是 padding: 12px 0(naive 只在
   bordered/hoverable 时才给左右内边距),内容直接贴到页面留白上,和"系统"页
   的 sys-card 不是一个观感。左右各留 12px,和 sys-card 对齐。 */
:deep(.n-list-item) { padding: 0; }
.job-card {
  display: flex; flex-direction: column; gap: 6px;
  border: 1px solid var(--lr-border, #eee);
  border-radius: 8px;
  padding: 12px;
  margin-bottom: 12px;
}
.job-top { display: flex; align-items: center; gap: 8px; }
.job-name { font-weight: 600; font-size: 15px; }
.job-info { font-size: 13px; display: flex; flex-direction: column; gap: 2px; }
.job-meta { color: var(--lr-fg-muted); font-size: 12px; }
.job-err { color: #d03050; font-size: 12px; }
.job-ex { display: flex; gap: 6px; flex-wrap: wrap; }
.job-ops { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
.snap-list { margin-top: 6px; border-top: 1px solid var(--lr-border, #eee); padding-top: 8px; display: flex; flex-direction: column; gap: 6px; }
.snap-head { color: var(--lr-fg-muted); font-size: 12px; display: flex; align-items: baseline; gap: 6px; }
.snap-head-hint { opacity: .7; }
/* 一行一份快照:时刻 + 大小/相对时间 + 操作。行本身给底色和圆角,几行摞起来才成"列表";
   此前只是一条条挨着的文字,看不出边界。 */
.snap-row {
  display: flex; align-items: center; gap: 8px;
  font-size: 13px;
  padding: 6px 8px;
  border-radius: 6px;
  background: rgba(127,127,127,.08);
}
/* 时刻是这一行的主信息,吃掉剩余宽度;窄屏上也不许把右边的操作挤走。 */
.snap-time {
  flex: 1 1 auto; min-width: 0;
  font-variant-numeric: tabular-nums;
  white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
}
.snap-meta { color: var(--lr-fg-muted); font-size: 12px; white-space: nowrap; flex: none; }
.snap-rel { color: var(--lr-fg-muted); font-size: 12px; white-space: nowrap; flex: none; opacity: .8; }
.snap-acts { display: flex; align-items: center; gap: 6px; flex: none; }
/* 下载是个 <a>(要带 download 属性走原生下载),但外观不该露馅成两种控件:
   高度跟着全局 44px 触控下限走,和旁边那颗"恢复"按钮一样高。 */
.snap-dl {
  font-size: 12px; color: var(--lr-accent); text-decoration: none;
  padding: 0 10px; min-height: var(--lr-touch);
  display: inline-flex; align-items: center; justify-content: center;
  border-radius: 3px;
}
.snap-dl:hover { background: rgba(127,127,127,.15); }
@media (max-width: 767px) {
  /* 窄屏:相对时间先让位(上面的时刻已经说清了),保住时刻、大小和操作。 */
  .snap-rel { display: none; }
}
/* 加上 Swap 是四张卡了。min 从 200 收到 150:手机上排成 2×2,不然四张竖着堆
   要划半屏才看到进程表。 */
.sys-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(150px, 1fr)); gap: 12px; }
.sys-card { border: 1px solid var(--lr-border, #eee); border-radius: 8px; padding: 12px; }
.sys-card h4 { margin: 0 0 8px; font-size: 14px; }
.sys-legend { display: flex; flex-wrap: wrap; gap: 12px; margin-bottom: 8px; font-size: 12px; color: var(--lr-fg-muted); }
.sys-legend span { display: inline-flex; align-items: center; gap: 5px; }
.sys-legend i { width: 12px; height: 4px; border-radius: 2px; }
.sys-legend-system { background: var(--lr-primary, #2563eb); }
.sys-legend-limit { background: #d97706; }
.sys-line { font-size: 12px; color: var(--lr-fg-muted); }
.sys-limit { margin-top: 6px; }
.sys-bar { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; margin-bottom: 10px; }
.sys-spacer { flex: 1; }
.sys-err { color: #d03050; font-size: 12px; }
.proc-note { display: block; margin-top: 14px; }
.proc-pane { margin-top: 16px; }
.proc-bar { display: flex; align-items: flex-start; gap: 8px; margin-bottom: 10px; }
.sys-bar.proc-controls { flex: 1; min-width: 0; margin-bottom: 0; }
.proc-search-toggle { flex-shrink: 0; }
.proc-filter-chevron { margin-left: 4px; flex-shrink: 0; transition: transform 0.15s ease; }
.proc-filter-chevron.is-open { transform: rotate(180deg); }
.proc-port-filter { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; margin-bottom: 10px; }
.proc-port-filter .n-input { flex: 1; min-width: 140px; max-width: 320px; }
.proc-port-note { margin: 8px 0; font-size: 12px; color: var(--lr-fg-muted); overflow-wrap: anywhere; }
.proc-port-note.sys-err { color: #d03050; }
.c-name em.proc-port-summary { color: var(--lr-fg); }
.proc-title { font-size: 13px; font-weight: 600; }
.proc-table { border: 1px solid var(--lr-border, #eee); border-radius: 8px; overflow: hidden; }
.proc-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) 64px 96px 48px 62px 104px;
  align-items: center;
  gap: 6px;
  padding: 5px 10px;
  font-size: 12px;
  border-top: 1px solid var(--lr-border, #f1f1f1);
}
.proc-row:first-child { border-top: none; }
/* 多一列给"结束"按钮。只在按钮真的画出来时加(只读模式/不支持的平台没有这一列),
   不然表头和数据行会差一格。 */
.proc-table.has-act .proc-row { grid-template-columns: minmax(0, 1fr) 64px 96px 48px 62px 104px 52px; }
.proc-head { color: var(--lr-fg-muted); font-weight: 600; background: rgba(127, 127, 127, 0.06); }
.c-name { min-width: 0; display: flex; flex-direction: column; cursor: pointer; }
.c-name b { font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.c-name em {
  font-style: normal; color: var(--lr-fg-muted); font-size: 11px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
/* 弹层里的完整命令行。teleport 出去的元素仍带 scoped 标记,这条能生效。
   长路径没有空格可断,得允许硬折,否则弹层会被撑到屏幕外。 */
.proc-cmd {
  max-width: min(78vw, 420px);
  font-size: 12px; line-height: 1.5;
  word-break: break-all;
}
.proc-head .c-name { display: block; cursor: default; }
.c-pid, .c-thr { color: var(--lr-fg-muted); font-family: monospace; }
.c-user { color: var(--lr-fg-muted); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.c-num { text-align: right; font-variant-numeric: tabular-nums; }
.c-num i { font-style: normal; color: var(--lr-fg-muted); font-size: 11px; margin-left: 5px; }
.c-num.hot { color: #d03050; font-weight: 600; }
.c-act { text-align: right; }
/* 全局给 .n-button 的 44px 触控下限会把进程行撑成两倍高,一屏就少看好几个进程。
   这里按本仓库其他密排列表的惯例用 28px;点错也只是弹确认框,不会直接杀。 */
.kill-btn { min-height: 28px; height: 28px; padding: 0 6px; }
/* 确认气泡里的说明文字。进程名可能很长,给个上限免得把气泡撑出屏幕。 */
.kill-tip { max-width: min(70vw, 300px); font-size: 12px; line-height: 1.5; word-break: break-all; }
/* 窄屏(手机)只留名称 + 两个数字,PID/用户/线程折掉。 */
@media (max-width: 640px) {
  .proc-row { grid-template-columns: minmax(0, 1fr) 56px 92px; }
  .proc-table.has-act .proc-row { grid-template-columns: minmax(0, 1fr) 50px 84px 48px; }
  .proc-row .opt { display: none; }
}
.form { display: flex; flex-direction: column; gap: 8px; }
.form label { font-size: 12px; color: var(--lr-fg-muted); }
.backup-edit-actions { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
.backup-save-actions { display: flex; gap: 12px; }
.connection-result { margin-bottom: 12px; color: var(--lr-success, #25815b); font-size: 12px; white-space: pre-wrap; overflow-wrap: anywhere; }
.connection-error { color: var(--lr-danger); }
.row2 { display: flex; gap: 8px; align-items: center; }
.switch-row { display: flex; align-items: center; gap: 6px; }
.push-pane { display: flex; flex-direction: column; gap: 10px; max-width: 480px; }
.push-actions { display: flex; gap: 8px; }
</style>
