<script setup lang="ts">
// 文件浏览器二级页:单个文件的 只读语法高亮预览 / 编辑 视图。
// 一级(FilesView)点某文件 → 路由到本页,查询参数带 path(绝对路径)与 name(展示标题);
// 从搜索结果点进来时还带 line(命中行号)与 q/regex/case(一级用的关键词和开关),
// 进页面后把关键词的全部命中标出来,当前项落在命中行上 —— 不只是滚到那一行。
// 图片走 <img>、压缩包走条目列表,都不读正文;markdown 只读时可切换渲染视图。
import { ref, computed, watch, onMounted, onBeforeUnmount, nextTick } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  NButton, NIcon, NSpin, NEmpty, NInput, NModal, useMessage,
} from 'naive-ui'
import {
  ChevronBackOutline, ChevronForwardOutline, SearchOutline, CreateOutline, SaveOutline,
  CloseOutline, ChevronUpOutline, ChevronDownOutline, SwapHorizontalOutline,
  ArrowUndoOutline, ArrowRedoOutline, EyeOutline, CodeOutline, DownloadOutline,
  OpenOutline, ReturnDownForwardOutline,
} from '@vicons/ionicons5'
import { api, type FsArchiveEntry, type FsSqliteInfo, type FsSqliteRows } from '@/api/client'
import { highlightCode } from '@/utils/highlight'
import { renderMarkdown } from '@/utils/markdown'
import { fileIcon, isArchivePath, isHtmlPath, isImagePath, isMarkdownPath, isSqlitePath } from '@/utils/fileIcon'

const route = useRoute()
const router = useRouter()
const message = useMessage()

const path = (route.query.path as string) || ''
const name = ref((route.query.name as string) || basename(path))
// Agent links resolve against their session workspace and may refer to its
// attachment directory. Keep reads on that API instead of the file browser.
const agentId = typeof route.query.agent === 'string' ? route.query.agent : ''
const downloadUrl = agentId ? api.agentArtifactDownloadUrl(agentId, path) : api.fsDownloadUrl(path)
const inlineUrl = agentId ? api.agentArtifactUrl(agentId, path, true) : api.fsInlineUrl(path)

function basename(p: string): string {
  const trimmed = p.replace(/\/+$/, '')
  return trimmed.split('/').pop() || p
}

const MAX_EDIT = 512 * 1024

// 按扩展名一次定型:图片/压缩包/sqlite 库都是二进制,读正文只会拿到 400。
const kind = agentId ? (route.query.kind === 'image' ? 'image' : 'text')
  : isImagePath(path) ? 'image' : isArchivePath(path) ? 'archive' : isSqlitePath(path) ? 'sqlite' : 'text'
const isMd = isMarkdownPath(path)
const isHtml = isHtmlPath(path)
// 搜索结果带过来的命中行号(没有则 0)。
const targetLine = Number(route.query.line) || 0
// 一级搜索的关键词与开关。带了关键词就在本页复用文件内搜索那套命中标记,
// 让人落地先看见高亮的内容;点文件名那行进来(没有 line)则定位到第一处命中。
const initialQ = (route.query.q as string) || ''

// ---- 内容加载 ----
const content = ref('')
const editText = ref('')
const loadError = ref('')
const loading = ref(false)
const archiveEntries = ref<FsArchiveEntry[]>([])
const archiveTruncated = ref(false)

// ---- sqlite 数据库预览 ----
// 左侧表列表 + 右侧数据表格。行数据按页取(后端 LIMIT/OFFSET),行数未知(-1)
// 时只能翻页到底才知道有没有更多,首页没有数据就停。
const sqliteTables = ref<FsSqliteInfo['tables']>([])
const sqliteTable = ref('') // 当前表名
const sqliteColumns = ref<FsSqliteRows['columns']>([])
const sqliteData = ref<FsSqliteRows['rows']>([])
const sqliteTotal = ref(0) // -1 = 未知(超大表 COUNT 超时)
const sqlitePage = ref(0)
const sqlitePageSize = 200 // 与后端 SqliteRowsLimit 保持一致
const sqliteCounting = ref(false) // 正在取某页数据

const sqlitePages = computed(() => {
  if (sqliteTotal.value < 0) return 0
  return Math.max(1, Math.ceil(sqliteTotal.value / sqlitePageSize))
})

function sqliteCountText(n: number): string {
  if (n < 0) return '行数未知'
  return n.toLocaleString() + ' 行'
}

async function openSqliteTable(table: string) {
  sqliteTable.value = table
  sqlitePage.value = 0
  await loadSqlitePage()
}

async function loadSqlitePage() {
  sqliteCounting.value = true
  try {
    const out = await api.fsSqliteRows(path, sqliteTable.value, sqlitePage.value * sqlitePageSize)
    sqliteColumns.value = out.columns
    sqliteData.value = out.rows
    sqliteTotal.value = out.total
  } catch (e: any) {
    message.error(`读取表失败:${e?.message || e || '未知错误'}`)
    sqliteData.value = []
  } finally {
    sqliteCounting.value = false
  }
}

async function sqliteGoto(delta: number) {
  const next = sqlitePage.value + delta
  if (next < 0) return
  // 行数未知(-1)时允许一直往后翻,由"本页为空"止步。
  if (sqliteTotal.value >= 0 && next >= sqlitePages.value) return
  sqlitePage.value = next
  await loadSqlitePage()
  if (sqliteTotal.value < 0 && !sqliteData.value.length && next > 0) {
    // 翻过头了:退回上一页,并把它当最后一页。
    sqlitePage.value = next - 1
    await loadSqlitePage()
  }
}

// 单元格显示:BLOB(后端 "blob:" 前缀)截短显示;NULL 显示为 NULL 斜体占位。
function sqliteCellText(v: number | boolean | string | null): string {
  if (v === null) return 'NULL'
  if (typeof v === 'string' && v.startsWith('blob:')) {
    const b64 = v.slice(5)
    return `[BLOB ${Math.floor(b64.length * 3 / 4)} 字节]`
  }
  return String(v)
}

// ---- 单元格详情弹窗 ----
// 格子受 max-width + ellipsis 截断,点开看完整值。BLOB 给 base64 原文(可复制)。
interface CellDetail {
  column: string
  type: string
  value: number | boolean | string | null
  blob: null | string // BLOB 的 base64 原文;非 blob 为 null
  text: string // 完整可读文本(BLOB 格子为空,详情区另行展示)
}
const cellDetail = ref<CellDetail | null>(null)

function openCellDetail(rowIdx: number, colIdx: number) {
  const col = sqliteColumns.value[colIdx]
  if (!col) return
  const v = sqliteData.value[rowIdx]?.[colIdx]
  if (v === undefined) return
  const isBlob = typeof v === 'string' && v.startsWith('blob:')
  cellDetail.value = {
    column: col.name,
    type: col.type || '',
    value: v,
    blob: isBlob ? v.slice(5) : null,
    text: isBlob ? '' : v === null ? 'NULL' : String(v),
  }
}



async function load() {
  if (!path) {
    loadError.value = '缺少文件路径参数'
    return
  }
  loading.value = true
  loadError.value = ''
  try {
    if (kind === 'archive') {
      const out = await api.fsArchiveList(path)
      archiveEntries.value = out.entries
      archiveTruncated.value = out.truncated
    } else if (kind === 'sqlite') {
      const out = await api.fsSqliteInfo(path)
      sqliteTables.value = out.tables
      if (out.tables.length) await openSqliteTable(out.tables[0].name)
    } else if (kind === 'text') {
      content.value = agentId ? await api.agentArtifactRead(agentId, path) : await api.fsRead(path)
      editText.value = content.value
      resetHistory()
    }
  } catch (e: any) {
    loadError.value = `无法读取文件:${e?.message || e || '未知错误'}`
    content.value = ''
    editText.value = ''
  } finally {
    loading.value = false
  }
  // 命中高亮/行号定位都要等 DOM 落地,并且必须在源码视图下才有行号栏与命中标记。
  if (content.value && (initialQ || targetLine)) {
    await nextTick()
    if (initialQ) highlightFromSearch()
    else scrollToLine(targetLine)
  }
}

// ---- 压缩包内的目录浏览 ----
// 后端给的是整包平铺列表(name = 包内完整路径),这里在前端按前缀切成一层层目录。
// 目录必须从路径里推,不能只信 dir 标记:有些包(尤其 7z)根本不写目录条目,
// 文件夹只存在于文件路径中间。
const archiveCwd = ref('') // 包内当前目录,'' = 包根,非空时以 / 结尾

interface ArchiveRow { name: string; dir: boolean; size: number }

const archiveRows = computed<ArchiveRow[]>(() => {
  const prefix = archiveCwd.value
  const dirs = new Set<string>()
  const files: ArchiveRow[] = []
  for (const e of archiveEntries.value) {
    if (!e.name.startsWith(prefix)) continue
    const rest = e.name.slice(prefix.length).replace(/\/+$/, '')
    if (!rest) continue // 当前目录自己那条
    const slash = rest.indexOf('/')
    if (slash >= 0) dirs.add(rest.slice(0, slash))
    else if (e.dir) dirs.add(rest)
    else files.push({ name: rest, dir: false, size: e.size })
  }
  const cmp = (a: ArchiveRow, b: ArchiveRow) => a.name.localeCompare(b.name)
  // 目录优先,和文件列表页一致。
  return [...dirs].sort().map((name) => ({ name, dir: true, size: 0 })).concat(files.sort(cmp))
})

const archiveCrumbs = computed(() => {
  const out = [{ name: '/', prefix: '' }]
  let acc = ''
  for (const part of archiveCwd.value.split('/').filter(Boolean)) {
    acc += part + '/'
    out.push({ name: part, prefix: acc })
  }
  return out
})

function openArchiveRow(row: ArchiveRow) {
  if (row.dir) archiveCwd.value += row.name + '/'
}

// ---- markdown 渲染视图(F7,只读态可切) ----
// 从搜索结果进来时默认给源码(命中标记只存在于源码视图),否则 markdown 默认渲染态。
const mdRendered = ref(isMd && !targetLine && !initialQ)
const mdHtml = computed(() => (mdRendered.value ? renderMarkdown(content.value) : ''))

// ---- HTML 预览(只读态可切) ----
// 后端明确不把 html 当 inline 直出(见 internal/fs 的 inlineTypes:同源直出即同源 XSS),
// 这里也就不新增端点,直接把已读到的正文喂给 iframe srcdoc。
// sandbox 给 allow-scripts 但**不给** allow-same-origin:页面里的 JS 照跑(图表、交互类
// 页面才预览得出来),而帧是不透明源 —— 碰不到本应用的 DOM/Cookie/storage,也没有表单、
// 弹窗与顶层跳转。代价两条,都是明确的取舍:
//   1. 相对路径的 css/js/图片取不到(帧内的基准地址是本页地址,不是文件所在目录),
//      内联 <style>/<script> 不受影响;
//   2. 预览是"看"用的,编辑仍回源码 —— 所以 enterEdit / 搜索都会把它切回源码。
const htmlRendered = ref(isHtml && !targetLine && !initialQ)

// 自动换行:默认关(横向滚动 + 行号对齐是源码的精确读法);长行多的文件在手机上
// 滚来滚去烦,打开后按屏宽折行。随路由参数持久化,返回列表再进来不丢(同 GitFileView)。
const wrapping = ref(route.query.wrap === '1')
watch(() => wrapping.value, (v) => {
  router.replace({ query: { ...route.query, wrap: v ? '1' : '0' } })
})

// ---- 编辑模式 ----
const editing = ref(false)

function enterEdit() {
  if (agentId) return
  if (content.value.length > MAX_EDIT) {
    message.warning('文件过大,超过 512KB,无法编辑')
    return
  }
  editText.value = content.value
  resetHistory()
  mdRendered.value = false // 渲染态没法编辑,切回源码
  htmlRendered.value = false // 同上
  editing.value = true
}

async function save() {
  if (agentId) return
  try {
    await api.fsWrite(path, editText.value)
    message.success('已保存')
    content.value = editText.value
    editing.value = false
  } catch (e: any) {
    message.error(`保存失败:${e?.message || e || '未知错误'}`)
  }
}

function cancelEdit() {
  editText.value = content.value
  resetHistory()
  editing.value = false
}

// ---- 撤销 / 恢复(F6) ----
// v-model 的程序化赋值会清掉 textarea 自带的 undo 栈(替换、撤销本身都会触发),
// 所以自己维护快照栈。连续输入 800ms 内合并成一帧,免得一个字一步。
interface Snapshot { text: string; start: number; end: number }
const COALESCE_MS = 800
const HISTORY_MAX = 200
const undoStack = ref<Snapshot[]>([])
const redoStack = ref<Snapshot[]>([])
let lastPushAt = 0
let composing = false

const editorEl = ref<HTMLElement | null>(null)
const gutterEl = ref<HTMLElement | null>(null)
const inputEl = ref<HTMLTextAreaElement | null>(null)

function resetHistory() {
  undoStack.value = []
  redoStack.value = []
  lastPushAt = 0
}

function snapshot(): Snapshot {
  const el = inputEl.value
  return { text: editText.value, start: el?.selectionStart ?? 0, end: el?.selectionEnd ?? 0 }
}

// force = 结构性改动(替换、开始输入法组合),必定单独占一帧。
function pushUndo(force = false) {
  if (composing) return
  const now = Date.now()
  if (!force && undoStack.value.length && now - lastPushAt < COALESCE_MS) return
  lastPushAt = now
  undoStack.value.push(snapshot())
  if (undoStack.value.length > HISTORY_MAX) undoStack.value.shift()
  redoStack.value = []
}

function applySnapshot(s: Snapshot) {
  editText.value = s.text
  lastPushAt = 0 // 撤销之后的下一次输入另起一帧
  nextTick(() => {
    const el = inputEl.value
    if (!el) return
    el.focus()
    el.setSelectionRange(s.start, s.end)
  })
}

function undo() {
  const prev = undoStack.value.pop()
  if (!prev) return
  redoStack.value.push(snapshot())
  applySnapshot(prev)
}

function redo() {
  const next = redoStack.value.pop()
  if (!next) return
  undoStack.value.push(snapshot())
  applySnapshot(next)
}

// beforeinput 时 editText 还是改动前的值,正好用来存快照。
function onBeforeInput() {
  if (editing.value) pushUndo()
}

// 输入法组合期间 beforeinput 会逐字触发,整段组合只留组合前的一帧。
function onCompositionStart() {
  if (editing.value) pushUndo(true)
  composing = true
}

function onCompositionEnd() {
  composing = false
  lastPushAt = Date.now()
}

// 桌面端快捷键:接管 Ctrl+Z / Ctrl+Shift+Z / Ctrl+Y,别让浏览器自己那套残缺的 undo 插手。
function onEditorKeydown(e: KeyboardEvent) {
  if (!editing.value || !(e.ctrlKey || e.metaKey)) return
  const k = e.key.toLowerCase()
  if (k === 'z' && !e.shiftKey) {
    e.preventDefault()
    undo()
  } else if (k === 'y' || (k === 'z' && e.shiftKey)) {
    e.preventDefault()
    redo()
  }
}

// 点最后一行下方的空白:textarea 的高度必须贴合内容(否则光标会和高亮层错开),
// 那片空白落在滚动容器自己身上,textarea 收不到事件 —— 补一手,把焦点交给它、
// 光标落到文末,和常见编辑器的行为一致。右侧空白由 CSS 让 .ce-body grow 吃掉,不用管。
function onEditorMouseDown(e: MouseEvent) {
  if (e.target !== editorEl.value) return // 只处理落在容器自身空白上的点击
  const el = inputEl.value
  if (!el) return
  e.preventDefault() // 默认行为会把焦点收到容器上,反而抢掉 textarea 的
  el.focus()
  // 容器上下各有 8px padding,点上沿那条窄缝时甩到文末很突兀:按落点在内容上方还是
  // 下方分别落到文首/文末。
  const box = preEl.value?.getBoundingClientRect()
  const pos = box && e.clientY < box.top ? 0 : editText.value.length
  el.setSelectionRange(pos, pos)
}

// ---- 搜索(预览定位 / 编辑态替换共用) ----
// 关键词/开关从一级搜索带过来时直接沿用,并把搜索行展开:既解释了满屏高亮的来由,
// 也能就地按上一个/下一个在同一文件的命中间走。
//
// 当前屏幕上的原始文本:编辑态是编辑缓冲,预览态是已加载的正文。搜索、行号、
// 高亮、替换全都按这一份算 —— 早先搜索扫的是 content,编辑态下改过内容再搜,
// 命中下标属于旧文本、mark 却画在新文本上,标记落点和 N/M 计数都是错的。
const displayText = computed(() => (editing.value ? editText.value : content.value))

const searchQ = ref(initialQ)
const searchRegex = ref(route.query.regex === '1')
const searchCase = ref(route.query.case === '1')
const searchOpen = ref(Boolean(initialQ)) // 顶部工具栏「搜索」按钮是否展开输入行
const replaceOpen = ref(false) // 顶部工具栏「替换」按钮是否展开「替换为」那一行
const hits = ref<{ start: number; end: number }[]>([])
const hitIndex = ref(-1) // -1 = 未定位(无当前命中)

// 查找行(关键词 + 正则/大小写开关 + 上一个/下一个)只有一份,替换直接复用它 ——
// 两个查找框各写一遍关键词、开关只挂在其中一行上,是纯粹的重复。所以只要搜索或替换
// 有一个开着,这行就得在;editing 兜一手:退出编辑态后 replaceOpen 不该再撑着它。
const findOpen = computed(() => searchOpen.value || (editing.value && replaceOpen.value))

// 搜索钮 = 查找行的开关。关掉时连替换一起收:替换离了查找框没法用。
function toggleSearch() {
  if (findOpen.value) closeFind()
  else searchOpen.value = true
}

// Esc 专用:必须幂等 —— 面板上的 keydown 和输入框里的 keyup 会各来一次,
// 用 toggleSearch 的话第二次又给开回来了。
function closeFind() {
  searchOpen.value = false
  replaceOpen.value = false
}

const preEl = ref<HTMLElement | null>(null)

// 依据开关构造搜索正则。非正则模式转义特殊字符;g 或 gi 视大小写。
function buildRegex(q: string): RegExp {
  const src = searchRegex.value ? q : q.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  return new RegExp(src, searchCase.value ? 'g' : 'gi')
}

// 记录上一次搜索的"指纹"(关键词+开关),用于判断重复点击时是否要"下一个"。
// 用 ref 是为了让模板能判断"这次搜索到底跑过没有":命中数/无命中只有在搜过
// 之后才有意义 —— 光看输入框里有没有字,刚打第一个字就会报"无命中"。
const lastSig = ref('')

function sigOf() {
  return searchQ.value + '|' + (searchRegex.value ? 1 : 0) + (searchCase.value ? 1 : 0)
}

// 输入框里的关键词/开关与上次真正搜过的那次一致 —— 不一致(还没搜、或搜完又改了)
// 就把计数藏起来,免得拿旧结果糊弄当前的关键词。
const searchDone = computed(() => Boolean(lastSig.value) && sigOf() === lastSig.value)

// 收集全文命中下标。正则模式下 q 可能是后端(Go RE2)编得过、JS 编不过的写法,
// 也可能是用户正打到一半的半截正则,一律按"无命中"处理,别让异常炸出去。
function collectHits(q: string): { start: number; end: number }[] {
  const found: { start: number; end: number }[] = []
  if (!q) return found
  let re: RegExp
  try {
    re = buildRegex(q)
  } catch {
    return found
  }
  let m: RegExpExecArray | null
  // 用 exec 循环收集所有命中下标(RegExp 带 g,lastIndex 自动推进)。
  while ((m = re.exec(displayText.value)) !== null) {
    found.push({ start: m.index, end: m.index + m[0].length })
    // 空命中会死循环:手动推进 lastIndex。
    if (m[0].length === 0) re.lastIndex++
  }
  return found
}

function doSearch() {
  if (!searchQ.value) {
    hits.value = []
    hitIndex.value = -1
    lastSig.value = ''
    return
  }
  // 命中标记只存在于源码视图里,渲染态搜索先切回源码。
  mdRendered.value = false
  htmlRendered.value = false
  const sig = sigOf()
  hits.value = collectHits(searchQ.value)
  // 关键:若这次与上次是同一查询(关键词/开关都没变),重复点击视为"跳到下一个命中"。
  if (sig === lastSig.value && hits.value.length) {
    hitIndex.value = (hitIndex.value + 1 + hits.value.length) % hits.value.length
    scrollToHit()
    return
  }
  lastSig.value = sig
  hitIndex.value = hits.value.length ? 0 : -1
  scrollToHit()
}

function gotoHit(next: number) {
  if (!hits.value.length) return
  hitIndex.value = (hitIndex.value + next + hits.value.length) % hits.value.length
  scrollToHit()
}

// 定位当前命中:滚到它,并把 .current 记在它身上(其余命中只留浅底色)。
// class 是直接改 DOM 而不是掺进 displayHtml 的:后者会让每次"上一个/下一个"
// 都把全文重新过一遍 highlightCode,大文件上按一下卡一下。
// displayHtml 一变,mark 节点整批重建,current 自然消失,再由这里重新标上。
// scroll=false:只把 current 补回去,不动视口 —— 编辑时每敲一个字 mark 都会重建,
// 这时候把视口拽到当前命中上会让人没法打字。
function scrollToHit(smooth = true, scroll = true) {
  requestAnimationFrame(() => {
    const marks = preEl.value?.querySelectorAll<HTMLElement>('mark.hit')
    if (!marks) return
    marks.forEach((m) => m.classList.remove('current'))
    if (hitIndex.value < 0 || hitIndex.value >= hits.value.length) return
    const el = marks[hitIndex.value]
    if (!el) return
    el.classList.add('current')
    if (scroll) el.scrollIntoView({ block: 'center', behavior: smooth ? 'smooth' : 'auto' })
  })
}

// 命中下标是"搜索那一刻"算出来的绝对偏移,编辑态下正文每敲一个字就全体失效:
// 不重收的话 mark 会整体错位、N/M 也不再对得上,而替换用的是当下的 editText。
// 只在搜过一次(lastSig 非空)之后才跟,免得没用搜索的人白白扫全文。
watch(displayText, () => {
  if (!lastSig.value || !searchQ.value) return
  hits.value = collectHits(searchQ.value)
  if (hitIndex.value >= hits.value.length) hitIndex.value = hits.value.length - 1
  scrollToHit(false, false)
})

// 关键词或开关一改,上次那次搜索的结果就作废:标记和计数一起撤掉,回到"还没搜"的状态。
// 不这么做的话,屏幕上留着旧关键词的 mark、计数却按新关键词藏了,两边说的不是一回事。
watch([searchQ, searchRegex, searchCase], () => {
  if (sigOf() === lastSig.value) return // 改回和上次一样的条件,原结果仍然有效
  lastSig.value = ''
  hitIndex.value = -1
  if (hits.value.length) hits.value = []
})

// 第 n 行(1 起)在正文里的字符区间,end 指向行末(不含换行)。
function lineBounds(n: number): { start: number; end: number } {
  const text = displayText.value
  let start = 0
  for (let i = 1; i < n; i++) {
    const nl = text.indexOf('\n', start)
    if (nl < 0) return { start: text.length, end: text.length }
    start = nl + 1
  }
  const nl = text.indexOf('\n', start)
  return { start, end: nl < 0 ? text.length : nl }
}

// 落地该把哪一处设成当前:先找命中行上的第一处,退而找该行之后的第一处,
// 再退到全文第一处 —— 文件可能在搜索之后被改过,行号未必还对得上。
function hitAtLine(n: number): number {
  const { start, end } = lineBounds(n)
  const onLine = hits.value.findIndex((h) => h.start >= start && h.start <= end)
  if (onLine >= 0) return onLine
  const after = hits.value.findIndex((h) => h.start >= start)
  return after >= 0 ? after : 0
}

// 从一级搜索结果进页:标出关键词的全部命中,当前项落在命中行那一处。
// 正文里一处都不命中(文件已改、或该正则在 JS 里不成立)就退回只滚到行号。
function highlightFromSearch() {
  hits.value = collectHits(searchQ.value)
  lastSig.value = sigOf() // 展开的搜索行里再回车一次 = 下一个,而不是从头再来
  if (!hits.value.length) {
    hitIndex.value = -1
    if (targetLine) scrollToLine(targetLine)
    return
  }
  hitIndex.value = targetLine ? hitAtLine(targetLine) : 0
  scrollToHit(false) // 刚进页面直接落位,不做跨半个文件的平滑滚动
}

const currentHit = computed(() =>
  hitIndex.value >= 0 && hitIndex.value < hits.value.length ? hitIndex.value + 1 : 0)

// 滚到指定行(F3:从搜索结果带 line 进来时定位)。
// 行号栏的 <span> 与代码行同处一条流内,拿它做锚点即可,不用猜行高;
// scrollIntoView 会把沿路每一层滚动容器都带到位,不必关心究竟哪层在滚。
function scrollToLine(n: number) {
  const el = gutterEl.value?.children[n - 1] as HTMLElement | undefined
  el?.scrollIntoView({ block: 'center' })
}

// ---- 渲染(预览/编辑共用):命中切片包进 <mark class="hit">,其余片段走 highlightCode 高亮。
// 单独抽出,让 content(预览)与 editText(编辑)都经过同一套命中高亮逻辑。
function renderHighlight(text: string): string {
  if (!text) return ''
  if (!hits.value.length) return highlightCode(text, path)
  let out = ''
  let pos = 0
  for (const h of hits.value) {
    if (h.start > pos) out += highlightCode(text.slice(pos, h.start), path)
    // 命中段本身也过 highlightCode,保留语法色,外层再包 mark。
    out += `<mark class="hit">${highlightCode(text.slice(h.start, h.end), path)}</mark>`
    pos = h.end
  }
  if (pos < text.length) out += highlightCode(text.slice(pos), path)
  return out
}

// 行号 1..N,基于当前展示文本的换行数,编辑态随换行实时更新。
const gutterLines = computed<number[]>(() => {
  const n = displayText.value.split('\n').length
  return Array.from({ length: n }, (_, i) => i + 1)
})

// 覆盖层要显示的语法高亮 HTML。末尾必须补一个 \n:pre 里最后那个换行不生成行框
// (`<pre>a\n</pre>` 只有一行高),而 textarea 的值 "a\n" 是实打实的两行。文件基本都以
// 换行结尾,于是高亮层比 textarea 矮一行,而 .ce-body 的高度就是高亮层的高度 ——
// height: 100% 的 textarea 也跟着矮一行:最后那行空白行既点不到,光标一旦落到文末
// 还会让 textarea 自己内部滚一行,从此整层文字和高亮错开,点倒数第二行反而落到末行行首。
// 补一个换行后,pre 的行框数恒等于 split('\n').length,与行号列、textarea 三边对齐。
const displayHtml = computed<string>(() => renderHighlight(displayText.value) + '\n')

// ---- wrap 模式的行号对齐 ----
// 折行把一个逻辑行摊成 N 个视觉行,自然堆叠的行号栏会整体窜位。量 DOM:
// 对每个逻辑行起点建 Range,取它相对 pre 顶部的 y(即该逻辑行首个视觉行),
// 把「本行 y 到下一行 y」写成行号 span 的高度 —— 行号栏总高恒等于 pre 高,
// 纵向滚动天然同步,行号钉在所属逻辑行的首个视觉行上。displayHtml 变化
// (编辑每敲一字)或容器尺寸变化(转屏/窗口缩放)后都要重算,统一走 rAF
// 合并到帧,同一帧内多次触发只算一次。
function syncWrapGutter() {
  const gutter = gutterEl.value
  const pre = preEl.value?.querySelector('pre')
  if (!gutter || !pre) return
  const spans = Array.from(gutter.children) as HTMLElement[]
  const text = displayText.value
  if (!spans.length || !text) return
  const lineH = parseFloat(getComputedStyle(pre).lineHeight) || 18
  // 逻辑行起点在全文中的字符偏移,与行号 span 一一对应。
  const lineStarts: number[] = [0]
  for (let i = 0; i < text.length; i++) {
    if (text.charCodeAt(i) === 10) lineStarts.push(i + 1)
  }
  if (lineStarts.length !== spans.length) return // displayHtml 还没跟上,等下一拍
  // hljs/mark 把正文切成多段 text node,Range 要落在具体节点上,先建偏移索引。
  const walker = document.createTreeWalker(pre, NodeFilter.SHOW_TEXT)
  const nodes: Text[] = []
  const nodeStarts: number[] = []
  let total = 0
  while (walker.nextNode()) {
    const t = walker.currentNode as Text
    if (!t.data) continue
    nodes.push(t)
    nodeStarts.push(total)
    total += t.data.length
  }
  const point = (off: number): [Text, number] | null => {
    for (let i = 0; i < nodes.length; i++) {
      if (off <= nodeStarts[i] + nodes[i].data.length) return [nodes[i], off - nodeStarts[i]]
    }
    return null
  }
  const range = document.createRange()
  const preTop = pre.getBoundingClientRect().top
  const tops: number[] = []
  let prevTop = 0
  for (let i = 0; i < lineStarts.length; i++) {
    const from = point(lineStarts[i])
    const end = i + 1 < lineStarts.length ? lineStarts[i + 1] : text.length
    const to = point(end)
    let top = -1
    if (from && to) {
      try {
        range.setStart(from[0], from[1])
        range.setEnd(to[0], to[1])
      } catch { /* 节点边界异常就走兜底 */ }
      // rects 按视觉行拆,首块就是该逻辑行的第一行;空行只有零高度的折叠矩形,
      // 拿不到就按"上一行顶 + 一行行高"兜底。
      const rects = range.getClientRects()
      if (rects.length) top = rects[0].top - preTop
    }
    if (top < 0) top = prevTop + lineH
    tops.push(top)
    prevTop = top
  }
  const preH = pre.getBoundingClientRect().height
  for (let i = 0; i < spans.length; i++) {
    const next = i + 1 < tops.length ? tops[i + 1] : preH
    spans[i].style.height = `${Math.max(lineH, next - tops[i])}px`
  }
}

function clearWrapGutter() {
  const gutter = gutterEl.value
  if (!gutter) return
  for (const s of gutter.children) (s as HTMLElement).style.height = ''
}

let wrapPending = false
function scheduleWrapGutter() {
  if (wrapPending) return
  wrapPending = true
  requestAnimationFrame(() => {
    wrapPending = false
    if (wrapping.value) syncWrapGutter()
  })
}

watch([displayHtml, wrapping], () => {
  if (!wrapping.value) {
    clearWrapGutter()
    return
  }
  scheduleWrapGutter()
})

// 折行点跟容器宽走:转屏/窗口缩放要重算。
let wrapObserver: ResizeObserver | null = null
onMounted(() => {
  if (!editorEl.value || typeof ResizeObserver === 'undefined') return
  wrapObserver = new ResizeObserver(scheduleWrapGutter)
  wrapObserver.observe(editorEl.value)
})
onBeforeUnmount(() => wrapObserver?.disconnect())

// ---- 替换(仅编辑模式) ----
// 查找词与正则/大小写开关都取上面那条查找行,这里只管「替换为」。
const replaceText = ref('')

function replaceAll() {
  if (!searchQ.value) {
    message.warning('请先输入查找内容')
    return
  }
  let re: RegExp
  try {
    re = buildRegex(searchQ.value)
  } catch {
    // 开着正则时用户可能打了半截表达式,别让异常炸出去。
    message.error('正则表达式无效')
    return
  }
  const count = (editText.value.match(re) || []).length
  if (!count) {
    message.warning('没有匹配内容')
    return
  }
  // String.replace 的替换串里 $ 是特殊记号($1 引用捕获组、$& 整个匹配、$$ 一个字面 $)。
  // 正则模式下这是能力,留着;非正则模式下查找侧已经转义成字面量了,替换侧也得对称,
  // 否则「把 a 换成 $&」会换出 a 自己。
  const rep = searchRegex.value ? replaceText.value : replaceText.value.replace(/\$/g, '$$$$')
  pushUndo(true) // 批量替换单独占一帧,一次撤销能整体还原
  editText.value = editText.value.replace(re, rep)
  message.success(`已替换 ${count} 处`)
}

function sizeHuman(n: number) {
  if (n < 1024) return n + ' B'
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB'
  return (n / 1024 / 1024).toFixed(1) + ' MB'
}

function goBack() {
  router.back()
}

onMounted(load)
</script>

<template>
  <div class="file-view page-content" :class="{ 'fv-html-mode': htmlRendered }">
    <!-- 顶部工具栏:固定在最上,滚动代码时始终可见。图标钮→点一下在下方展开对应输入行。 -->
    <div class="tom-bar">
      <div class="tom-row">
        <n-button quaternary size="small" title="返回列表" aria-label="返回列表" @click="goBack">
          <template #icon><n-icon :component="ChevronBackOutline" /></template>
        </n-button>
        <div class="fv-title">
          <div class="fv-path" :title="path">{{ name }}</div>
        </div>
        <div class="tom-tools">
          <n-button v-if="kind === 'text'" quaternary size="small" :type="findOpen ? 'primary' : 'default'"
            title="搜索" aria-label="搜索" @click="toggleSearch">
            <template #icon><n-icon :component="SearchOutline" /></template>
          </n-button>
          <n-button v-if="editing" quaternary size="small" :type="replaceOpen ? 'primary' : 'default'"
            title="替换" aria-label="替换" @click="replaceOpen = !replaceOpen">
            <template #icon><n-icon :component="SwapHorizontalOutline" /></template>
          </n-button>
          <template v-if="editing">
            <n-button quaternary size="small" :disabled="!undoStack.length"
              title="撤销" aria-label="撤销" @click="undo">
              <template #icon><n-icon :component="ArrowUndoOutline" /></template>
            </n-button>
            <n-button quaternary size="small" :disabled="!redoStack.length"
              title="恢复" aria-label="恢复" @click="redo">
              <template #icon><n-icon :component="ArrowRedoOutline" /></template>
            </n-button>
          </template>
          <!-- markdown 只读态:渲染视图 ↔ 源码视图 -->
          <n-button v-if="isMd && !editing" quaternary size="small" :type="mdRendered ? 'primary' : 'default'"
            :title="mdRendered ? '看源码' : '看渲染'" :aria-label="mdRendered ? '看源码' : '看渲染'"
            @click="mdRendered = !mdRendered">
            <template #icon><n-icon :component="mdRendered ? CodeOutline : EyeOutline" /></template>
          </n-button>
          <!-- html 只读态:页面预览 ↔ 源码视图。放在 markdown 那颗钮的位置与语义上,
               两者互斥(扩展名决定),不会同时出现。 -->
          <n-button v-if="isHtml && !editing" quaternary size="small" :type="htmlRendered ? 'primary' : 'default'"
            :title="htmlRendered ? '看源码' : '看预览'" :aria-label="htmlRendered ? '看源码' : '看预览'"
            @click="htmlRendered = !htmlRendered">
            <template #icon><n-icon :component="htmlRendered ? CodeOutline : EyeOutline" /></template>
          </n-button>
          <!-- html 的「外部打开」:浏览器新标签里直接看这一页。走后端那条 inline 直出
               (响应头带 CSP sandbox,见 internal/fs 的 sandboxedTypes)—— 新标签里的
               顶层文档框不住,只能靠响应头沙箱,所以不能像页内预览那样用 srcdoc。
               与页内预览的取舍一致:脚本放行,同源不给。 -->
          <n-button v-if="isHtml && !editing && !agentId" quaternary size="small" tag="a"
            :href="api.fsInlineUrl(path)" target="_blank" rel="noopener noreferrer"
            title="在浏览器新标签打开" aria-label="在浏览器新标签打开">
            <template #icon><n-icon :component="OpenOutline" /></template>
          </n-button>
          <!-- 自动换行:只作用于源码编辑器(markdown 渲染视图本来就折行,二进制类没有正文)。
               工具栏全是图标钮,跟着用图标:开=Return(U 形回车箭头,折行语义)高亮,
               关=同图标灰态。title/aria-label 兜底提示。 -->
          <n-button v-if="kind === 'text' && !mdRendered && !htmlRendered" quaternary size="small"
            :type="wrapping ? 'primary' : 'default'"
            :title="wrapping ? '自动换行:开' : '自动换行:关'" aria-label="自动换行"
            @click="wrapping = !wrapping">
            <template #icon><n-icon :component="ReturnDownForwardOutline" /></template>
          </n-button>
          <n-button v-if="kind !== 'text' || agentId" quaternary size="small" tag="a" :href="downloadUrl"
            title="下载" aria-label="下载">
            <template #icon><n-icon :component="DownloadOutline" /></template>
          </n-button>
          <template v-if="kind === 'text' && !editing && !agentId">
            <n-button quaternary size="small" type="primary" title="编辑" aria-label="编辑" @click="enterEdit">
              <template #icon><n-icon :component="CreateOutline" /></template>
            </n-button>
          </template>
          <template v-else-if="editing">
            <n-button quaternary size="small" type="primary" title="保存" aria-label="保存" @click="save">
              <template #icon><n-icon :component="SaveOutline" /></template>
            </n-button>
            <n-button quaternary size="small" title="取消" aria-label="取消" @click="cancelEdit">
              <template #icon><n-icon :component="CloseOutline" /></template>
            </n-button>
          </template>
        </div>
      </div>

      <!-- 查找行:搜索钮或替换钮展开。替换共用这里的关键词与正则/大小写开关。 -->
      <div v-if="findOpen" class="tom-panel" @keydown.esc="closeFind">
        <n-input v-model:value="searchQ" size="small" :placeholder="replaceOpen ? '查找' : '搜索当前文件'"
          class="tom-search" clearable @keyup.enter="doSearch" @keyup.esc="closeFind" />
        <n-button size="small" :type="searchRegex ? 'primary' : 'default'" quaternary
          title="正则" aria-label="正则" @click="searchRegex = !searchRegex">.*</n-button>
        <n-button size="small" :type="searchCase ? 'primary' : 'default'" quaternary
          title="区分大小写" aria-label="区分大小写" @click="searchCase = !searchCase">Aa</n-button>
        <n-button size="small" type="primary" title="搜索" aria-label="搜索" @click="doSearch">
          <template #icon><n-icon :component="SearchOutline" /></template>
        </n-button>
        <span class="tom-sep"></span>
        <span v-if="searchDone && hits.length" class="ft-counter">{{ currentHit }}/{{ hits.length }}</span>
        <span v-else-if="searchDone" class="ft-nohit">无命中</span>
        <n-button size="small" quaternary :disabled="!hits.length" title="上一个" aria-label="上一个" @click="gotoHit(-1)">
          <template #icon><n-icon :component="ChevronUpOutline" /></template>
        </n-button>
        <n-button size="small" quaternary :disabled="!hits.length" title="下一个" aria-label="下一个" @click="gotoHit(1)">
          <template #icon><n-icon :component="ChevronDownOutline" /></template>
        </n-button>
      </div>

      <!-- 替换行:只放「替换为」,查找词取上面那一行(仅编辑态) -->
      <div v-if="editing && replaceOpen" class="tom-panel" @keydown.esc="replaceOpen = false">
        <n-input v-model:value="replaceText" size="small" placeholder="替换为" class="tom-search"
          @keyup.enter="replaceAll" @keyup.esc="replaceOpen = false" />
        <n-button size="small" type="error" :disabled="!searchQ" title="全部替换" aria-label="全部替换" @click="replaceAll">
          <template #icon><n-icon :component="SwapHorizontalOutline" /></template>
        </n-button>
      </div>
    </div>

    <!-- 主体 -->
    <n-spin :show="loading" class="fv-body">
      <div v-if="loadError" class="fv-error">
        {{ loadError }}
        <!-- 文本类被拒(如超过 5MB)时工具栏没有下载钮,这里补一条退路。 -->
        <a v-if="kind === 'text'" class="fv-error-dl" :href="downloadUrl">下载文件</a>
      </div>

      <!-- 图片(F2a):走下载端点的 inline 模式,会话 Cookie 由浏览器自动带上。 -->
      <div v-else-if="kind === 'image'" class="fv-image">
        <img :src="inlineUrl" :alt="name" />
      </div>

      <!-- 压缩包(F2b):只列条目,不解压不读正文。目录可点进,层级在前端按路径前缀切。 -->
      <div v-else-if="kind === 'archive'" class="fv-archive">
        <div class="fa-crumb">
          <template v-for="(c, i) in archiveCrumbs" :key="c.prefix">
            <span v-if="i > 1" class="fa-sep">/</span>
            <button v-if="i < archiveCrumbs.length - 1" class="fa-seg" @click="archiveCwd = c.prefix">
              {{ c.name }}
            </button>
            <span v-else class="fa-seg current">{{ c.name }}</span>
          </template>
        </div>
        <div class="fa-head">
          {{ archiveRows.length }} 项
          <span v-if="archiveTruncated" class="fa-trunc">· 条目过多,整包仅读取前 {{ archiveEntries.length }} 条,可能不完整</span>
        </div>
        <n-empty v-if="!archiveRows.length" :description="archiveCwd ? '空目录' : '压缩包为空'" style="padding: 24px" />
        <div v-for="e in archiveRows" :key="e.name" class="fa-item" :class="{ 'fa-dir': e.dir }"
          :role="e.dir ? 'button' : undefined" :tabindex="e.dir ? 0 : undefined"
          @click="openArchiveRow(e)" @keydown.enter="openArchiveRow(e)">
          <n-icon class="fa-ico" :component="fileIcon(e.name, e.dir).icon" :color="fileIcon(e.name, e.dir).color" />
          <span class="fa-name">{{ e.name }}</span>
          <span v-if="!e.dir" class="fa-size">{{ sizeHuman(e.size) }}</span>
        </div>
      </div>

      <!-- sqlite 数据库:左侧表列表 + 右侧数据表格,只读分页。 -->
      <div v-else-if="kind === 'sqlite'" class="fv-sqlite">
        <div class="sq-side">
          <div class="sq-side-head">表</div>
          <div v-if="!sqliteTables.length" class="sq-empty">数据库中没有表</div>
          <button v-for="t in sqliteTables" :key="t.name" class="sq-table"
            :class="{ current: t.name === sqliteTable }" :title="t.name"
            @click="t.name !== sqliteTable && openSqliteTable(t.name)">
            <span class="sq-table-name">{{ t.name }}</span>
            <span class="sq-table-count">{{ sqliteCountText(t.count) }}</span>
          </button>
        </div>
        <div class="sq-main">
          <div class="sq-head">
            <span class="sq-table-title">{{ sqliteTable }}</span>
            <span v-if="sqliteTotal >= 0" class="sq-total">{{ sqliteTotal.toLocaleString() }} 行</span>
            <span v-else class="sq-total sq-unknown">行数未知</span>
          </div>
          <div class="sq-grid-wrap">
            <n-spin :show="sqliteCounting">
              <n-empty v-if="!sqliteData.length" :description="sqliteTable ? '表中没有数据' : '选择左侧的表'" style="padding: 24px" />
              <table v-else class="sq-grid">
                <thead>
                  <tr>
                    <th v-for="c in sqliteColumns" :key="c.name" :title="c.type || ''">
                      {{ c.name }}<span v-if="c.type" class="sq-coltype">{{ c.type }}</span>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(row, i) in sqliteData" :key="i">
                    <td v-for="(cell, j) in row" :key="j"
                      :class="{ 'sq-null': cell === null, 'sq-num': typeof cell === 'number' }"
                      role="button" :tabindex="0"
                      :title="`查看完整值:${sqliteCellText(cell)}`"
                      @click="openCellDetail(i, j)" @keydown.enter="openCellDetail(i, j)">
                      {{ sqliteCellText(cell) }}
                    </td>
                  </tr>
                </tbody>
              </table>
            </n-spin>
          </div>
          <div class="sq-pager">
            <n-button size="small" quaternary :disabled="sqlitePage === 0 || sqliteCounting"
              title="上一页" aria-label="上一页" @click="sqliteGoto(-1)">
              <template #icon><n-icon :component="ChevronBackOutline" /></template>
            </n-button>
            <span class="sq-page">
              {{ sqlitePage + 1 }}<template v-if="sqliteTotal >= 0"> / {{ sqlitePages }}</template>
            </span>
            <n-button size="small" quaternary
              :disabled="(sqliteTotal >= 0 && sqlitePage + 1 >= sqlitePages) || sqliteCounting"
              title="下一页" aria-label="下一页" @click="sqliteGoto(1)">
              <template #icon><n-icon :component="ChevronForwardOutline" /></template>
            </n-button>
          </div>
        </div>
      </div>

      <n-empty v-else-if="!editing && !content" description="文件内容为空" style="padding: 24px" />

      <!-- markdown 渲染视图(F7):只读态可切,渲染 HTML 由 markdown-it 生成(html: false)。 -->
      <div v-else-if="mdRendered" class="md-body" v-html="mdHtml"></div>

      <!-- HTML 预览:正文已经读进 content,直接 srcdoc 给帧,不额外发请求。 -->
      <iframe v-else-if="htmlRendered" class="fv-html" :srcdoc="content" sandbox="allow-scripts"
        :title="`预览 ${name}`"></iframe>

      <!-- 预览/编辑 共用编辑器:高亮 <pre> 打底 + 透明 <textarea> 覆盖,行号在左侧粘性栏。 -->
      <div v-else ref="editorEl" class="code-editor" :class="{ wrap: wrapping }" @mousedown="onEditorMouseDown">
        <div ref="gutterEl" class="ce-gutter">
          <span v-for="n in gutterLines" :key="n">{{ n }}</span>
        </div>
        <div ref="preEl" class="ce-body">
          <pre><code v-html="displayHtml"></code></pre>
          <textarea ref="inputEl" class="ce-input" :readonly="!editing" v-model="editText"
            spellcheck="false" aria-label="文件内容"
            @beforeinput="onBeforeInput" @compositionstart="onCompositionStart"
            @compositionend="onCompositionEnd" @keydown="onEditorKeydown"></textarea>
        </div>
      </div>
    </n-spin>

    <!-- 单元格详情:格子被 ellipsis 截断,点开看全量值(BLOB 给 base64 原文)。 -->
    <n-modal :show="!!cellDetail" preset="card" :title="cellDetail?.column" class="sq-cell-modal"
      @update:show="(v: boolean) => !v && (cellDetail = null)">
      <div v-if="cellDetail" class="sq-detail">
        <div v-if="cellDetail.type" class="sq-detail-type">{{ cellDetail.type }}</div>
        <div v-if="cellDetail.blob !== null" class="sq-detail-body mono">
          {{ cellDetail.blob }}
          <div class="sq-detail-hint">BLOB 的 base64 编码</div>
        </div>
        <div v-else class="sq-detail-body mono" :class="{ null: cellDetail.value === null }">
          {{ cellDetail.text }}
        </div>
      </div>
    </n-modal>
  </div>
</template>

<style scoped>
.file-view { display: flex; flex-direction: column; height: 100%; }
/* 顶部工具栏:sticky 固定在最上,代码滚动时始终可见。 */
.tom-bar {
  position: sticky;
  top: 0;
  z-index: 20;
  background: var(--lr-bg);
  box-shadow: 0 1px 0 rgba(127, 127, 127, 0.12);
  border-radius: var(--lr-radius);
  flex: none;
}
.tom-row {
  display: flex; align-items: center; gap: 6px;
  padding: 4px 0;
}
.fv-title {
  flex: 1; min-width: 0;
  display: flex; align-items: center; gap: 6px;
}
.fv-path {
  font-family: ui-monospace, monospace; font-size: 13px; font-weight: 600;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.tom-tools { flex: none; display: flex; align-items: center; gap: 2px; }
/* 搜索/替换 展开的输入行 */
.tom-panel {
  display: flex; align-items: center; gap: 4px;
  padding: 6px 0 8px;
  flex-wrap: nowrap;
}
.tom-search { width: 180px; }
.tom-sep { flex: 1; }
.ft-counter {
  flex: none; font-size: 12px; color: var(--lr-fg-muted);
  font-family: ui-monospace, monospace; white-space: nowrap;
}
.ft-nohit {
  flex: none; font-size: 12px; color: var(--lr-danger, #d03050);
  font-family: ui-monospace, monospace; white-space: nowrap;
}
.fv-body { flex: 1; min-height: 0; }
/* HTML 预览:iframe 要吃掉整屏。之所以要单独把页面钉在视口高上,是因为这一页平时
   是"内容撑高、整页滚动"的 —— .file-view 的 height: 100% 顺着往上找,碰到的是
   .app-root 的 min-height: 100%,而 min-height 不构成确定高度,百分比会回落成 auto
   (iframe 于是退回默认的 300×150 那个小方块)。
   钉住之后 .fv-body 的 flex: 1 才真拿到剩余高度,高度不用猜工具栏多高 —— 工具栏
   是 flex: none,展开搜索/替换行时自己变高,预览区跟着变矮。
   其余分支(图片/压缩包/sqlite/markdown/源码)不加这个类,照旧整页滚动。 */
.file-view.fv-html-mode { height: 100dvh; }
.fv-html-mode :deep(.n-spin-content) { height: 100%; }
.fv-html {
  display: block;
  width: 100%; height: 100%;
  border: 0;
  /* 帧内不留底色时文档画布是透明的,会透出本应用的页底(深色主题下尤其怪)。
     按浏览器默认给白底,和直接用浏览器打开这个文件观感一致。 */
  background: #fff;
}
.fv-error {
  margin: 8px 0; padding: 8px 12px; border-radius: 4px;
  color: var(--lr-danger, #d03050); background: rgba(208, 48, 80, 0.1);
  font-size: 13px;
}
.fv-error-dl {
  margin-left: 10px; color: var(--lr-accent, #4078f2); white-space: nowrap;
}
/* 图片预览:按容器宽度自适应,超高时容器滚动;棋盘底衬托透明像素。 */
.fv-image {
  overflow: auto;
  padding: 8px 0;
  text-align: center;
}
.fv-image img {
  max-width: 100%;
  height: auto;
  border-radius: 4px;
  background-image:
    linear-gradient(45deg, rgba(127, 127, 127, 0.12) 25%, transparent 25%, transparent 75%, rgba(127, 127, 127, 0.12) 75%),
    linear-gradient(45deg, rgba(127, 127, 127, 0.12) 25%, transparent 25%, transparent 75%, rgba(127, 127, 127, 0.12) 75%);
  background-size: 16px 16px;
  background-position: 0 0, 8px 8px;
}
/* 压缩包条目列表 */
.fv-archive { overflow: auto; padding: 4px 0 8px; }
/* 包内面包屑:可点的段是 <button>、当前段是 <span>,统一 flex 居中免得一上一下。 */
.fa-crumb {
  display: flex; align-items: center; gap: 2px;
  overflow-x: auto; white-space: nowrap;
  padding: 2px 0;
}
.fa-seg {
  flex: none; display: flex; align-items: center;
  min-height: 30px; padding: 0 6px;
  border: 0; background: none; border-radius: 6px;
  font: inherit; font-size: 13px; color: var(--lr-accent); cursor: pointer;
}
.fa-seg:active { background: rgba(127, 127, 127, 0.16); }
.fa-seg.current { color: var(--lr-fg-muted); cursor: default; }
.fa-seg.current:active { background: none; }
.fa-sep { flex: none; color: var(--lr-fg-muted); }
.fa-head {
  padding: 6px 2px; font-size: 12px; color: var(--lr-fg-muted);
}
.fa-trunc { color: var(--lr-danger, #d03050); }
.fa-item {
  display: flex; align-items: center; gap: 8px;
  padding: 6px 2px;
  border-bottom: 1px solid rgba(127, 127, 127, 0.12);
  font-size: 13px;
}
.fa-item.fa-dir { cursor: pointer; }
.fa-item.fa-dir:active { background: rgba(127, 127, 127, 0.12); }
.fa-ico { flex: none; font-size: 14px; }
.fa-name {
  flex: 1; min-width: 0;
  font-family: ui-monospace, monospace;
  overflow-wrap: anywhere;
}
.fa-size {
  flex: none; font-size: 12px; color: var(--lr-fg-muted);
  font-family: ui-monospace, monospace; white-space: nowrap;
}
/* sqlite 数据库预览:左侧表列表 + 右侧数据表格 */
.fv-sqlite {
  display: flex; gap: 8px;
  flex: 1; min-height: 0;
  padding: 4px 0 8px;
  overflow: hidden; /* 滚动下沉到 .sq-side 和 .sq-grid-wrap 各自处理 */
}
.sq-side {
  flex: none; width: 220px;
  overflow-y: auto;
  border-right: 1px solid rgba(127, 127, 127, 0.12);
}
.sq-side-head {
  padding: 6px 2px; font-size: 12px; color: var(--lr-fg-muted);
}
.sq-empty {
  padding: 12px 2px; font-size: 12px; color: var(--lr-fg-muted);
}
.sq-table {
  display: flex; align-items: center; justify-content: space-between; gap: 6px;
  width: 100%; min-height: 30px; padding: 4px 6px;
  border: 0; background: none; border-radius: 6px;
  font: inherit; font-size: 13px; text-align: left; cursor: pointer;
}
.sq-table:active { background: rgba(127, 127, 127, 0.16); }
.sq-table.current { background: rgba(64, 120, 242, 0.14); color: var(--lr-accent); }
.sq-table-name {
  min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  font-family: ui-monospace, monospace;
}
.sq-table-count {
  flex: none; font-size: 11px; color: var(--lr-fg-muted); white-space: nowrap;
}
.sq-main {
  flex: 1; min-width: 0;
  display: flex; flex-direction: column;
}
.sq-head {
  display: flex; align-items: baseline; gap: 8px;
  padding: 4px 2px 6px;
}
.sq-table-title {
  font-family: ui-monospace, monospace; font-size: 13px; font-weight: 600;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.sq-total { font-size: 12px; color: var(--lr-fg-muted); }
.sq-unknown { color: var(--lr-danger, #d03050); }
.sq-grid-wrap {
  flex: 1; min-height: 0; overflow: auto;
  border-radius: 4px;
}
/* 表格:粘性表头随滚动;单元格等宽字体,与代码区观感一致 */
.sq-grid {
  border-collapse: collapse;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12px;
}
.sq-grid th, .sq-grid td {
  padding: 4px 10px;
  border: 1px solid rgba(127, 127, 127, 0.2);
  white-space: nowrap; /* 宽表靠 .sq-grid-wrap 横向滚动 */
  text-align: left;
  max-width: 420px; overflow: hidden; text-overflow: ellipsis;
}
.sq-grid thead th {
  position: sticky; top: 0; z-index: 1;
  background: var(--lr-bg);
  font-weight: 600;
}
.sq-coltype {
  margin-left: 5px; font-size: 10px; font-weight: 400;
  color: var(--lr-fg-muted);
}
.sq-null { font-style: italic; color: var(--lr-fg-muted); }
.sq-num { text-align: right; }
/* 格子可点:截断的值点开看详情。触屏目标高度别用 td 上直接垫 padding 撑 ——
   44px 下限会破坏行内基线(见 naive 触控那条记忆),靠 td 自身的 4px 上下留白 +
   行密度已经够点;hover 给个底色提示可点。 */
.sq-grid td { cursor: pointer; }
.sq-grid td:hover { background: rgba(127, 127, 127, 0.1); }
.sq-grid td:focus-visible { outline: 2px solid var(--lr-accent); outline-offset: -2px; }
/* 单元格详情弹窗 */
.sq-cell-modal { width: min(640px, 92vw); }
.sq-detail { display: flex; flex-direction: column; gap: 6px; }
.sq-detail-type {
  font-size: 12px; color: var(--lr-fg-muted);
  font-family: ui-monospace, monospace;
}
.sq-detail-body {
  padding: 8px 10px; border-radius: 4px;
  background: rgba(127, 127, 127, 0.12);
  font-size: 12px; line-height: 1.6;
  white-space: pre-wrap; overflow-wrap: anywhere;
  max-height: 60vh; overflow: auto;
}
.sq-detail-body.null { font-style: italic; color: var(--lr-fg-muted); }
.sq-detail-body.mono { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
.sq-detail-hint {
  margin-top: 6px; font-size: 11px; color: var(--lr-fg-muted);
}
.sq-pager {
  display: flex; align-items: center; gap: 6px;
  padding: 6px 0 0;
}
.sq-page {
  font-size: 12px; color: var(--lr-fg-muted);
  font-family: ui-monospace, monospace;
}
/* 手机端(<768px,与 main.css 的导航断点一致):左右结构放不下,
   表列表改成顶部横向滚动的胶囊条,数据表格纵向接在下面。
   侧栏/主区的 DOM 不动,纯 CSS 换排:桌面左右、手机上下。 */
@media (max-width: 767px) {
  /* HTML 预览层在手机上照样钉住真实可见高度,不用 dvh:手机上 dvh 与真实视口常差
     一截(地址栏/WebView,见 main.css 那张全屏层的处理),差出来的部分是整个预览区
     的整体偏移。fixed + inset: 0 就是真实视口,层内的内边距已经留出底部导航的
     位置(padding-bottom 里的 72px + safe-area),导航不会被压住,也还能点。 */
  .file-view.fv-html-mode {
    position: fixed; inset: 0; z-index: 90;
    height: auto;
    background: var(--lr-bg);
  }
  .fv-sqlite { flex-direction: column; gap: 4px; }
  .sq-side {
    width: auto;
    display: flex; align-items: center; gap: 4px;
    overflow-x: auto; overflow-y: hidden; /* 单行胶囊条,横向滑选表 */
    border-right: 0;
    border-bottom: 1px solid rgba(127, 127, 127, 0.12);
    padding: 2px 2px 6px;
    flex: none;
  }
  .sq-side-head { display: none; } /* 胶囊本身就是表名,标题条是重复 */
  .sq-empty { flex: none; padding: 8px; font-size: 12px; color: var(--lr-fg-muted); }
  .sq-table {
    flex: none; width: auto;
    border-radius: 14px;
    padding: 0 10px;
    min-height: 32px;
    background: rgba(127, 127, 127, 0.1);
  }
  .sq-table-name { max-width: 140px; }
  .sq-table-count { font-size: 10px; }
  /* 表格单元格收窄留白;列多时照旧横向滚动,只是每列别那么宽 */
  .sq-grid th, .sq-grid td { padding: 4px 8px; max-width: 220px; }
}
/* 代码编辑器:单个滚动容器承载 行号栏 + 高亮 pre + 透明 textarea。 */
.code-editor {
  position: relative;
  overflow: auto; /* 纵向横向都在这滚动,行号栏内部 sticky 跟着走 */
  flex: 1;
  min-height: 0;
  display: flex;
  /* 必须 flex-start,不能用默认的 stretch:单行 flex 容器高度是确定的,stretch 会把
     .ce-body 的高度钉成容器高度(cross 轴的 min-height: auto 解析成 0,不按内容兜底),
     而 textarea 是 height: 100% —— 长文件下半截就没有 textarea 可点了。 */
  align-items: flex-start;
  padding: 8px 0;
  /* 共享字级:pre/code/textarea 全部继承,保证覆盖层像素对齐 */
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12px;
  line-height: 1.5;
  letter-spacing: normal;
  white-space: pre;
  overflow-wrap: normal;
  word-break: keep-all;
  tab-size: 4;
}
/* 行号栏:sticky 横向贴左,纵向随容器一起滚,天然与代码行对齐 */
.ce-gutter {
  position: sticky;
  left: 0;
  z-index: 2;
  flex: none;
  min-width: 14px;
  padding: 0 4px 0 0;
  text-align: right;
  user-select: none;
  color: var(--lr-fg-muted);
  background: var(--lr-bg);
}
.ce-gutter span { display: block; }
/* 高亮层:宽度基准贴合内容(max-content),textarea 才能精确覆盖到行尾。
   pre/code 的 UA 样式自带 font-family: monospace,会盖掉从 .code-editor 继承来的字体,
   于是高亮层和 textarea 用两种字体、字宽不同 —— 光标就会和文字逐渐错开。font: inherit 打掉它。
   flex: 1 0 auto —— max-content 只是"起点":全文都是短行时,余下的宽度得由它 grow 吃掉,
   否则右边那一大片空白落在 .code-editor 上,textarea 收不到 mousedown,点了不聚焦光标;
   shrink 保持 0,行比容器长时照旧溢出、由 .code-editor 横向滚动。 */
.ce-body { position: relative; flex: 1 0 auto; width: max-content; }
.ce-body pre { margin: 0; white-space: pre; font: inherit; }
.ce-body pre code { display: block; padding: 0; font: inherit; color: var(--lr-fg); }
/* 覆盖层 textarea:绝对铺满 .ce-body(= pre 同尺寸),透明文字只留光标。
   .ce-body 随内容变宽变高,textarea 一并长,纵向滚动时逐行仍与高亮对齐。 */
.ce-input {
  position: absolute;
  top: 0; left: 0;
  width: 100%; height: 100%;
  margin: 0; padding: 0; border: 0; outline: none; resize: none;
  background: transparent;
  color: transparent;
  -webkit-text-fill-color: transparent;
  caret-color: var(--lr-fg);
  font-family: inherit; font-size: inherit; line-height: inherit;
  letter-spacing: inherit; tab-size: inherit;
  white-space: pre; overflow-wrap: normal; word-break: keep-all;
  overflow: hidden;
}
.ce-input::selection { background: rgba(64, 120, 242, 0.35); }
/* 只读(预览)态:仍可点选/滚动,但光标不闪烁可输入 */
.ce-input[readonly] { user-select: none; }

/* 自动换行开:编辑器不再横向滚。核心在 .ce-body 收回容器宽 —— 基础样式的
   flex: 1 0 auto + width: max-content 是"贴合内容宽"的布局,不收回的话
   pre-wrap 仍按不折行的全文宽度把 body 撑出容器,正文被 overflow-x: hidden
   裁掉而不是折行(开成了"锁屏")。flex-basis 归 0 + min-width: 0 才真正
   钉死在容器宽上,pre-wrap 就地折行。高亮层 pre 与覆盖层 textarea 必须用
   同一条 white-space/overflow-wrap:两层折点一旦不一致,光标就与文字错开
   (叠层对齐是这套编辑器的命根子)。
   行号栏保留:折行后一个逻辑行占多个视觉行,行号改钉在所属逻辑行的首个
   视觉行上 —— 每行的视觉高度由 syncWrapGutter() 量 DOM 写进行号 span。 */
.code-editor.wrap { overflow-x: hidden; }
.code-editor.wrap .ce-body { flex: 1 1 0; min-width: 0; width: auto; }
.code-editor.wrap .ce-body pre,
.code-editor.wrap .ce-input {
  white-space: pre-wrap;
  overflow-wrap: break-word;
  word-break: normal;
}
</style>

<!-- 语法高亮令牌色 + 命中标记:非 scoped。v-html 注入的 <span class="hljs-*"> 与
     <mark class="hit"> 不带组件 scope 属性,scoped 选择器永远匹配不上,须用全局样式。
     .file-body 前缀限定作用域,映射到 --lr-* 令牌,浅/深主题自动适配。 -->
<style>
.ce-body :where(.hljs) { color: var(--lr-fg); }
.ce-body .hljs-attr, .ce-body .hljs-selector-tag, .ce-body .hljs-name { color: #c26; }
.ce-body .hljs-comment, .ce-body .hljs-quote { color: var(--lr-fg-muted); font-style: italic; }
.ce-body .hljs-keyword, .ce-body .hljs-selector-class, .ce-body .hljs-meta { color: #a626a4; }
.ce-body .hljs-string, .ce-body .hljs-regexp, .ce-body .hljs-addition { color: #3d8c3e; }
.ce-body .hljs-number, .ce-body .hljs-literal, .ce-body .hljs-deletion { color: #b76b01; }
.ce-body .hljs-title, .ce-body .hljs-title.function_, .ce-body .hljs-section,
.ce-body .hljs-built_in { color: #286983; }
.ce-body .hljs-type, .ce-body .hljs-class, .ce-body .hljs-selector-id { color: #4078f2; }
.ce-body .hljs-variable, .ce-body .hljs-params, .ce-body .hljs-property { color: var(--lr-fg); }
.ce-body .hljs-bullet, .ce-body .hljs-emphasis, .ce-body .hljs-strong {
  color: var(--lr-fg); font-weight: 600;
}
/* 搜索命中标记:命中仍保留语法色(mark 内嵌 hljs span),仅加底色高亮。 */
.ce-body mark.hit {
  background: rgba(255, 213, 0, 0.45);
  color: var(--lr-fg);
  border-radius: 2px;
  padding: 0;
}
/* 当前命中(上一个/下一个走到的那处、从搜索结果跳进来落在的那处):
   底色更重并描边,一屏几十处高亮时也能立刻认出停在哪。 */
.ce-body mark.hit.current {
  background: rgba(255, 145, 0, 0.6);
  box-shadow: 0 0 0 1px rgba(217, 108, 0, 0.9);
}
/* markdown 渲染视图(F7):v-html 注入的节点同样不带 scope 属性,须用全局样式。
   配色一律走 --lr-* 令牌或 rgba,浅/深主题自动适配,不必再写一份深色覆盖。 */
.md-body {
  overflow: auto;
  padding: 8px 2px 24px;
  font-size: 14px;
  line-height: 1.7;
  color: var(--lr-fg);
  overflow-wrap: anywhere;
}
.md-body > :first-child { margin-top: 0; }
.md-body h1, .md-body h2, .md-body h3,
.md-body h4, .md-body h5, .md-body h6 {
  margin: 1.4em 0 0.6em; line-height: 1.3; font-weight: 600;
}
.md-body h1 { font-size: 1.6em; }
.md-body h2 { font-size: 1.35em; }
.md-body h3 { font-size: 1.15em; }
.md-body h4, .md-body h5, .md-body h6 { font-size: 1em; }
.md-body h1, .md-body h2 {
  padding-bottom: 0.3em;
  border-bottom: 1px solid rgba(127, 127, 127, 0.24);
}
.md-body p, .md-body ul, .md-body ol, .md-body blockquote, .md-body table {
  margin: 0.7em 0;
}
.md-body ul, .md-body ol { padding-left: 1.5em; }
.md-body li { margin: 0.25em 0; }
.md-body a { color: var(--lr-accent, #4078f2); }
.md-body blockquote {
  padding: 0 0 0 12px;
  border-left: 3px solid rgba(127, 127, 127, 0.35);
  color: var(--lr-fg-muted);
}
.md-body hr {
  margin: 1.4em 0; border: 0;
  border-top: 1px solid rgba(127, 127, 127, 0.24);
}
.md-body img { max-width: 100%; height: auto; }
/* 行内 code 与围栏 pre.md-pre(见 utils/markdown.ts 的 highlight 回调) */
.md-body code {
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 0.88em;
  padding: 0.15em 0.35em;
  border-radius: 3px;
  background: rgba(127, 127, 127, 0.16);
}
.md-body pre.md-pre {
  margin: 0.8em 0; padding: 10px 12px;
  border-radius: 4px;
  background: rgba(127, 127, 127, 0.12);
  overflow: auto;
  line-height: 1.5;
}
.md-body pre.md-pre code {
  padding: 0; background: none; font-size: 12px;
  white-space: pre; overflow-wrap: normal;
}
/* 表格:窄屏靠外层 .md-body 横向滚动 */
.md-body table { border-collapse: collapse; }
.md-body th, .md-body td {
  padding: 5px 10px;
  border: 1px solid rgba(127, 127, 127, 0.28);
}
.md-body th { background: rgba(127, 127, 127, 0.12); font-weight: 600; }
/* 围栏代码块的令牌色:复用 .ce-body 那套定义,这里只做选择器映射。 */
.md-body .hljs-attr, .md-body .hljs-selector-tag, .md-body .hljs-name { color: #c26; }
.md-body .hljs-comment, .md-body .hljs-quote { color: var(--lr-fg-muted); font-style: italic; }
.md-body .hljs-keyword, .md-body .hljs-selector-class, .md-body .hljs-meta { color: #a626a4; }
.md-body .hljs-string, .md-body .hljs-regexp, .md-body .hljs-addition { color: #3d8c3e; }
.md-body .hljs-number, .md-body .hljs-literal, .md-body .hljs-deletion { color: #b76b01; }
.md-body .hljs-title, .md-body .hljs-title.function_, .md-body .hljs-section,
.md-body .hljs-built_in { color: #286983; }
.md-body .hljs-type, .md-body .hljs-class, .md-body .hljs-selector-id { color: #4078f2; }
@media (prefers-color-scheme: dark) {
  .ce-body .hljs-attr, .ce-body .hljs-selector-tag, .ce-body .hljs-name { color: #f7797b; }
  .ce-body .hljs-keyword, .ce-body .hljs-selector-class, .ce-body .hljs-meta { color: #d88cf6; }
  .ce-body .hljs-string, .ce-body .hljs-regexp, .ce-body .hljs-addition { color: #8fcc7a; }
  .ce-body .hljs-number, .ce-body .hljs-literal, .ce-body .hljs-deletion { color: #ffc37a; }
  .ce-body .hljs-title, .ce-body .hljs-title.function_, .ce-body .hljs-section,
  .ce-body .hljs-built_in { color: #7bd5ff; }
  .ce-body .hljs-type, .ce-body .hljs-class, .ce-body .hljs-selector-id { color: #9bb8ff; }
  .ce-body mark.hit { background: rgba(255, 213, 0, 0.35); }
  .ce-body mark.hit.current {
    background: rgba(255, 145, 0, 0.5);
    box-shadow: 0 0 0 1px rgba(255, 176, 66, 0.9);
  }
  .md-body .hljs-attr, .md-body .hljs-selector-tag, .md-body .hljs-name { color: #f7797b; }
  .md-body .hljs-keyword, .md-body .hljs-selector-class, .md-body .hljs-meta { color: #d88cf6; }
  .md-body .hljs-string, .md-body .hljs-regexp, .md-body .hljs-addition { color: #8fcc7a; }
  .md-body .hljs-number, .md-body .hljs-literal, .md-body .hljs-deletion { color: #ffc37a; }
  .md-body .hljs-title, .md-body .hljs-title.function_, .md-body .hljs-section,
  .md-body .hljs-built_in { color: #7bd5ff; }
  .md-body .hljs-type, .md-body .hljs-class, .md-body .hljs-selector-id { color: #9bb8ff; }
}
</style>
