<script setup lang="ts">
// 工具调用的详情内容(不带弹窗壳):编辑类 diff、ApplyPatch/CodexDiff、
// 截断信封兜底、结果、图片。从 ToolDetailModal 抽出,供两处复用 ——
// 全局详情弹窗(ToolDetailModal)与子 agent 过程弹窗(StepsModal)的右栏。
import { computed, ref } from 'vue'
import { NModal } from 'naive-ui'
import type { AgentToolCall } from '@/api/client'
import DiffView from './DiffView.vue'
import { agentToolImageUrls, isViewImageTool } from '@/utils/agentResources'

const props = defineProps<{
  // null = 没有选中(过程弹窗右栏的空态)。
  call: AgentToolCall | null
  // 会话 id:tool_result 的 image 块经 /api/agent/sessions/{id}/files/{name} 取。
  sessionId?: string
}>()

// ---- 参数解析 ----
// 严格 parse:args 是 JSON 字符串。截断的非法 JSON 返回 null。
function parseArgs(c: AgentToolCall | null): Record<string, unknown> | null {
  try {
    const v = c?.args ? JSON.parse(c.args) : null
    return v && typeof v === 'object' ? v as Record<string, unknown> : null
  } catch { return null }
}

// 截断兜底:后端信封形态 {"truncated":true,"raw":"…前缀…"} 的参数虽 parse 不回
// 结构,diff/摘要都取不到字段,但 raw 前缀是合法 JSON 的开头 —— 再 parse 一次,
// 能解出对象就把已到手的部分当参数用(仅丢了被截字段的后半,前面字段仍可渲染)。
function parseArgsLenient(c: AgentToolCall | null): Record<string, unknown> | null {
  const strict = parseArgs(c)
  if (strict) return strict
  const raw = c?.args
  if (!raw) return null
  // raw 是被截断的 JSON 字符串原文(自身带引号与转义):先解出一层拿到原文,
  // 剥掉截断提示后补一个收尾引号,常能把外层对象解出来 —— 截断多落在字符串
  // 值中间,补上引号和收尾括号后其余字段(如 file_path)完整可用。
  try {
    const env = JSON.parse(raw) as { truncated?: boolean; raw?: string }
    if (!env || env.truncated !== true || typeof env.raw !== 'string') return null
    let body = env.raw
    const cut = body.lastIndexOf('…(已截断)')
    if (cut >= 0) body = body.slice(0, cut)
    for (const patched of [body + '"}', body + '"', body]) {
      try {
        const v = JSON.parse(patched)
        if (v && typeof v === 'object') return v as Record<string, unknown>
      } catch { /* 下一种补法 */ }
    }
  } catch { /* 不是信封形态 */ }
  return null
}

// 摘要行给一眼能认出的关键参数:命令(Bash 的 command)、路径、文件名。
// 这些键都没有时【不】退到"第一个值"——那只会显示一个孤零零的 ok / true 之类,
// 认不出是什么(用户实测)。交给 command 走原文:整个参数 JSON 摆出来,不藏。
const brief = computed(() => {
  const args = parseArgs(props.call)
  if (!args) return ''
  for (const key of ['command', 'file_path', 'path', 'notebook_path', 'pattern', 'url', 'query', 'task_name', 'description', 'message', 'prompt', 'task_id', 'target']) {
    if (typeof args[key] === 'string' && (args[key] as string)) return args[key] as string
  }
  return ''
})

// 完整命令/参数值:能解析出 command 等关键值就单取它,解析不出再贴 args 原文。
const command = computed(() => brief.value || props.call?.args || '')

// 纯查看类工具的路径:这类调用的参数主体就是文件路径,单独拎成标题行显示
// (见模板 .tool-path),而不是当"命令"塞进灰底参数块 —— 弹窗里得一眼看见
// 看的是哪个文件,长路径换行铺开,不省略。
const PATH_TOOLS = ['Read', 'NotebookRead', 'LS', 'view_image']
const readPath = computed(() => {
  const c = props.call
  if (!c || (!PATH_TOOLS.includes(c.tool) && !isViewImageTool(c.tool))) return ''
  const args = parseArgsLenient(c)
  for (const k of ['file_path', 'notebook_path', 'path', 'target', 'image_path', 'imagePath', 'local_image_path', 'localImagePath']) {
    const v = args?.[k]
    if (typeof v === 'string' && v) return v
  }
  return ''
})

// ---- 编辑类工具的 diff ----
interface DiffBlock { old: string; new: string; path?: string }

// ApplyPatch(codex filechange):changes 数组每项 {path, kind:{type}, diff}。
// add:diff 是文件全文;delete:全文即被删内容(放 old 侧);update:codex 实测
// diff 给的就是新内容文本,旧文不随通知来。
const patchDiff = computed<DiffBlock[] | null>(() => {
  if (props.call?.tool !== 'ApplyPatch') return null
  const args = parseArgs(props.call)
  if (!args || !Array.isArray(args.changes)) return null
  const blocks: DiffBlock[] = []
  for (const e of args.changes) {
    if (!e || typeof e !== 'object') continue
    const path = typeof (e as any).path === 'string' ? (e as any).path : ''
    const diff = typeof (e as any).diff === 'string' ? (e as any).diff : ''
    const kind = (e as any)?.kind?.type || ''
    if (!path || !diff) continue
    if (kind === 'delete') blocks.push({ old: diff, new: '', path })
    else blocks.push({ old: '', new: diff, path })
  }
  return blocks.length ? blocks : null
})

// ApplyPatch 的文件清单(解析不出 diff 时兜底列文件)。
const patchFiles = computed<string[] | null>(() => {
  if (props.call?.tool !== 'ApplyPatch') return null
  const args = parseArgs(props.call)
  if (!args) return null
  const out: string[] = []
  if (Array.isArray(args.changes)) {
    for (const e of args.changes) {
      if (e && typeof e === 'object') {
        const v = (e as any).path ?? (e as any).file ?? (e as any).filePath ?? (e as any).file_path
        if (typeof v === 'string' && v) out.push(v)
      }
    }
  } else if (args.changes && typeof args.changes === 'object') {
    for (const k of Object.keys(args.changes as object)) out.push(k)
  }
  return out.length ? out : null
})

// CodexDiff:unified diff 解析成 per-file 的 old/new 文本对。
// 按 "diff --git" 边界分文件;单文件没头也兜得住。行级归类:hunk 外跳过,
// +→new,-→old,空格→两侧。
function parseUnifiedDiff(text: string): DiffBlock[] {
  const blocks: DiffBlock[] = []
  let oldLines: string[] = []
  let newLines: string[] = []
  let fileName = ''
  let inHunk = false
  const flush = () => {
    if (oldLines.length || newLines.length || fileName) {
      blocks.push({ old: oldLines.join('\n'), new: newLines.join('\n'), path: fileName })
    }
    oldLines = []; newLines = []; fileName = ''; inHunk = false
  }
  for (const line of text.split('\n')) {
    if (line.startsWith('diff --git')) { flush(); continue }
    if (line.startsWith('+++ b/') || line.startsWith('+++ ')) {
      // 裸多文件 patch(pi 的 move、批次合并)无 diff --git 分隔,文件边界只剩
      // --- / +++ 头对:正收着上一个文件的 hunk 时遇到新 +++ 头,先 flush 切块,
      // 否则两文件的增删行糊成一块、路径还取了后一个。
      if (inHunk) flush()
      fileName = line.replace(/^\+\+\+ (b\/)?/, '')
      continue
    }
    if (line.startsWith('---') || line.startsWith('index ')
      || line.startsWith('new file mode') || line.startsWith('deleted file mode')) continue
    if (line.startsWith('@@')) { inHunk = true; continue }
    if (!inHunk) continue
    if (line.startsWith('+')) newLines.push(line.substring(1))
    else if (line.startsWith('-')) oldLines.push(line.substring(1))
    else if (line.startsWith(' ')) { oldLines.push(line.substring(1)); newLines.push(line.substring(1)) }
    else if (line === '\\ No newline at end of file') continue
    else if (line === '') { oldLines.push(''); newLines.push('') }
  }
  flush()
  return blocks
}

// Edit: old_string → new_string;Write: 全新内容(old 为空);
// MultiEdit: edits 数组逐个展开(顺序即生效顺序)。
const diffBlocks = computed<DiffBlock[] | null>(() => {
  const c = props.call
  if (!c) return null
  const t = c.tool
  if (t === 'ApplyPatch') return patchDiff.value
  if (t === 'CodexDiff') {
    const args = parseArgsLenient(c)
    if (args && typeof args.unified_diff === 'string') {
      const blocks = parseUnifiedDiff(args.unified_diff)
      return blocks.length ? blocks : null
    }
    return null
  }
  // pi 编辑类:后端把结果的标准 unified patch 挂在 call.diff 上(edit/
  // replace_match/insert/copy/move),直接解析呈现。
  if (typeof c.diff === 'string' && c.diff) {
    const blocks = parseUnifiedDiff(c.diff)
    if (blocks.length) return blocks
  }
  // pi 的 write:无 patch,按 start 入参的 content/path 当新建内容呈现。
  if (t === 'write') {
    const a = parseArgsLenient(c)
    const content = typeof a?.content === 'string' ? a.content : ''
    const path = typeof a?.path === 'string' ? a.path : typeof a?.file_path === 'string' ? a.file_path : ''
    return content ? [{ old: '', new: content, path }] : null
  }
  if (t !== 'Edit' && t !== 'MultiEdit' && t !== 'Write' && t !== 'NotebookEdit') return null
  const args = parseArgsLenient(c)
  if (!args) return null
  const filePath = typeof args.file_path === 'string' ? args.file_path : ''
  if (t === 'MultiEdit' && Array.isArray(args.edits)) {
    const blocks: DiffBlock[] = []
    for (const e of args.edits) {
      if (e && typeof e === 'object' && typeof (e as any).old_string === 'string' && typeof (e as any).new_string === 'string') {
        blocks.push({ old: (e as any).old_string, new: (e as any).new_string })
      }
    }
    return blocks.length ? blocks : null
  }
  // Write 的内容字段两种形态:content(常规)或 code_content(部分 flavor)。
  const content = typeof args.content === 'string' ? args.content
    : typeof args.code_content === 'string' ? args.code_content : ''
  const oldStr = typeof args.old_string === 'string' ? args.old_string : ''
  const newStr = t === 'Write' ? content : (typeof args.new_string === 'string' ? args.new_string : '')
  if (t !== 'Write' && oldStr === '' && newStr === '') return null
  return [{ old: oldStr, new: newStr, path: filePath }]
})

// 该次结果里的图片(有会话 id 且带图才有)。
const imageUrls = computed(() => agentToolImageUrls(props.call, props.sessionId))
const lightbox = ref<string | null>(null)
// n-modal 要 v-model:show;lightbox 值本身只是 url。
const lightboxOpen = computed({
  get: () => !!lightbox.value,
  set: (v: boolean) => { if (!v) lightbox.value = null },
})
</script>

<template>
  <div class="tool-detail">
    <div v-if="readPath" class="tool-path">{{ readPath }}</div>
    <template v-if="diffBlocks">
      <DiffView
        v-for="(b, i) in diffBlocks" :key="i"
        :old="b.old" :new="b.new"
        :file-path="b.path || (i === 0 ? brief : '')"
      />
    </template>
    <!-- ApplyPatch 解析不出 diff(形态未知)时兜底列文件 -->
    <div v-else-if="patchFiles" class="patch-files">
      <div v-for="(f, i) in patchFiles" :key="i" class="patch-file">{{ f }}</div>
    </div>
    <!-- 路径已提成上面的标题行,这里不再重复一遍 -->
    <pre v-else-if="command && !readPath" class="tool-block">{{ command }}</pre>
    <pre v-if="call?.result" class="tool-block result">{{ call.result }}</pre>
    <div v-else-if="call?.state === 'running'" class="tool-wait">等待结果…</div>
    <div v-if="imageUrls.length" class="tool-imgs">
      <img v-for="(u, i) in imageUrls" :key="u" :src="u" :alt="`图片 ${i + 1}`" loading="lazy" @click="lightbox = u" />
    </div>
  </div>
  <!-- 点亮的原图:独立小弹窗,Cookie 认同所以 <img src> 直连 -->
  <n-modal v-model:show="lightboxOpen" preset="card" class="tool-modal" title="图片">
    <img v-if="lightbox" :src="lightbox" class="tool-lightbox" alt="图片" />
  </n-modal>
</template>

<!-- 弹窗内容 teleport 到 body,scoped 样式作用不到,放非 scoped 块。
     本组件在 ToolDetailModal(全局详情)与 StepsModal(子 agent 过程右栏)里
     都经 n-modal 渲染,规则跟着组件走,两处都能吃到。 -->
<style>
.n-card.n-modal.tool-modal:not(.steps-modal) {
  width: min(760px, calc(100vw - 32px));
  max-height: calc(100dvh - 48px);
  overflow: hidden;
  border-radius: 16px;
  background: var(--lr-bg-elevated);
  color: var(--lr-fg);
}
.n-card.n-modal.tool-modal:not(.steps-modal) > .n-card-header { flex: none; padding: 20px; }
.n-card.n-modal.tool-modal:not(.steps-modal) > .n-card-content { min-height: 0; padding: 0 20px 20px; overflow-y: auto; overscroll-behavior: contain; }
.tool-detail { display: flex; flex-direction: column; gap: 12px; }
.tool-modal .tool-block {
  margin: 0; padding: 8px 10px;
  border: 1px solid rgba(127, 127, 127, .14); border-radius: var(--lr-radius);
  font-family: ui-monospace, monospace; font-size: 12px; line-height: 1.5;
  white-space: pre-wrap; overflow-wrap: anywhere;
  max-height: 55vh; overflow: auto;
  color: var(--lr-fg);
}
.tool-modal .tool-block.result { background: rgba(127, 127, 127, .06); }
/* 查看类工具的文件路径(相当于 Edit 的 diff 头):长路径换行铺开,不省略 ——
   省略号一吃,弹窗里就认不出看的是哪个文件了。 */
.tool-modal .tool-path {
  padding: 6px 10px;
  border: 1px solid rgba(127, 127, 127, .14); border-radius: var(--lr-radius);
  background: rgba(127, 127, 127, .07);
  font-family: ui-monospace, monospace; font-size: 11px; line-height: 1.5;
  color: var(--lr-fg-muted);
  overflow-wrap: anywhere;
}
.tool-modal .tool-wait { padding: 8px 10px; font-size: 12px; color: var(--lr-fg-muted); }
.tool-modal .patch-files { display: flex; flex-direction: column; gap: 4px; }
.tool-modal .patch-file {
  font-family: ui-monospace, monospace; font-size: 12px; line-height: 1.5;
  color: var(--lr-fg); overflow-wrap: anywhere;
}
.tool-modal .tool-imgs { display: flex; gap: 8px; flex-wrap: wrap; }
.tool-modal .tool-imgs img {
  width: 96px; height: 96px; border-radius: 6px; cursor: zoom-in;
  border: 1px solid rgba(127, 127, 127, .2); object-fit: cover;
}
.tool-modal .tool-lightbox { max-width: 100%; max-height: 70vh; display: block; margin: 0 auto; }
</style>
