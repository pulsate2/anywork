<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { NCheckbox, NIcon, NPopover } from 'naive-ui'
import {
  AddOutline, RemoveOutline, ArrowUndoOutline, ChevronDownOutline,
  ChevronForwardOutline, FolderOpenOutline, FolderOutline, GitCompareOutline,
} from '@vicons/ionicons5'
import type { GitEntry } from '@/api/client'
import { fileIcon } from '@/utils/fileIcon'

const props = defineProps<{
  label: string
  entries: GitEntry[]
  scope: 'worktree' | 'staged' | 'untracked' | 'conflicted'
}>()
const emit = defineEmits<{
  open: [entry: GitEntry]
  stage: [entries: GitEntry[], reset: boolean]
  restore: [entries: GitEntry[]]
  'selection-change': [entries: GitEntry[]]
  view: []
}>()

interface Node {
  path: string
  name: string
  children: Node[]
  entries: GitEntry[]
  entry?: GitEntry
}
const collapsed = ref(new Set<string>())
const groupCollapsed = ref(false)
const selected = ref(new Set<string>())
let known = new Set<string>()
// 勾选用于提交前暂存和批量操作，不立即改变索引。刷新时保留已有文件的选择。
watch(() => props.entries, entries => {
  selected.value = new Set(entries.filter(e => selected.value.has(e.path)
    || (!known.has(e.path) && props.scope !== 'untracked')).map(e => e.path))
  known = new Set(entries.map(e => e.path))
}, { immediate: true })

const tree = computed(() => {
  const root: Node = { path: '', name: '', children: [], entries: [] }
  for (const entry of props.entries) {
    const parts = entry.path.split('/')
    let parent = root
    parts.forEach((name, i) => {
      const path = parts.slice(0, i + 1).join('/')
      let node = parent.children.find(n => n.path === path)
      if (!node) {
        node = { path, name, children: [], entries: [] }
        parent.children.push(node)
      }
      node.entries.push(entry)
      if (i === parts.length - 1) node.entry = entry
      parent = node
    })
  }
  function compact(nodes: Node[]): Node[] {
    return nodes.map(node => {
      while (!node.entry && node.children.length === 1 && !node.children[0]!.entry) {
        const child = node.children[0]!
        node = { ...child, name: `${node.name} / ${child.name}` }
      }
      return { ...node, children: compact(node.children) }
    }).sort((a, b) => Number(!!a.entry) - Number(!!b.entry)
      || a.name.localeCompare(b.name, undefined, { numeric: true }))
  }
  return compact(root.children)
})
const rows = computed(() => {
  const result: { node: Node; depth: number }[] = []
  function visit(nodes: Node[], depth: number) {
    for (const node of nodes) {
      result.push({ node, depth })
      if (!node.entry && !collapsed.value.has(node.path)) visit(node.children, depth + 1)
    }
  }
  visit(tree.value, 0)
  return result
})
const picked = computed(() => props.entries.filter(e => selected.value.has(e.path)))
watch(picked, entries => emit('selection-change', entries), { immediate: true })
const totals = computed(() => props.entries.reduce((sum, e) => ({
  add: sum.add + Math.max(0, e.add || 0), del: sum.del + Math.max(0, e.del || 0),
}), { add: 0, del: 0 }))
function checked(entries: GitEntry[]) {
  return entries.length > 0 && entries.every(e => selected.value.has(e.path))
}
function partial(entries: GitEntry[]) {
  return !checked(entries) && entries.some(e => selected.value.has(e.path))
}
function select(entries: GitEntry[], value: boolean) {
  const next = new Set(selected.value)
  entries.forEach(e => value ? next.add(e.path) : next.delete(e.path))
  selected.value = next
}
function toggle(path: string) {
  const next = new Set(collapsed.value)
  if (next.has(path)) next.delete(path)
  else next.add(path)
  collapsed.value = next
}
function code(entry: GitEntry) {
  if (props.scope === 'untracked') return 'U'
  if (props.scope === 'conflicted') return `${entry.x}${entry.y}`.trim()
  return (props.scope === 'staged' ? entry.x : entry.y).trim() || 'M'
}
function tone(entry: GitEntry) {
  const value = code(entry)
  return props.scope === 'conflicted' ? 'conflict' : value === 'D' ? 'deleted'
    : value === 'U' || value === 'A' ? 'added' : 'modified'
}
const stageTitle = computed(() => props.scope === 'staged' ? '取消暂存所选文件' : '暂存所选文件')

const popupPath = ref<string | null>(null)
let holdTimer: ReturnType<typeof setTimeout> | undefined
let holdStart: { x: number; y: number } | undefined
let heldPath: string | null = null
function cancelHold() {
  clearTimeout(holdTimer)
  holdTimer = undefined
  holdStart = undefined
}
function startHold(event: PointerEvent, node: Node) {
  if (!event.isPrimary || event.button !== 0) return
  cancelHold()
  heldPath = null
  popupPath.value = null
  holdStart = { x: event.clientX, y: event.clientY }
  holdTimer = setTimeout(() => {
    heldPath = node.path
    popupPath.value = node.path
    cancelHold()
  }, 500)
}
function moveHold(event: PointerEvent) {
  if (holdStart && Math.hypot(event.clientX - holdStart.x, event.clientY - holdStart.y) > 8) cancelHold()
}
function showPath(node: Node) {
  cancelHold()
  heldPath = node.path
  popupPath.value = node.path
}
function activate(node: Node) {
  // 长按释放后浏览器还会派发 click，不能在气泡刚打开时跳转或折叠目录。
  if (heldPath === node.path) {
    heldPath = null
    return
  }
  popupPath.value = null
  if (node.entry) emit('open', node.entry)
  else toggle(node.path)
}
watch(() => props.entries, () => {
  cancelHold()
  popupPath.value = null
})
onBeforeUnmount(cancelHold)
</script>

<template>
  <section class="changes-group" :aria-label="label">
    <div class="group-head">
      <button class="tree-toggle" :aria-label="`${groupCollapsed ? '展开' : '折叠'}${label}`"
        :aria-expanded="!groupCollapsed" @click="groupCollapsed = !groupCollapsed">
        <n-icon :component="groupCollapsed ? ChevronForwardOutline : ChevronDownOutline" />
      </button>
      <n-checkbox size="small" :checked="checked(entries)" :indeterminate="partial(entries)"
        :aria-label="`选择${label}中的所有文件`" @update:checked="select(entries, $event)" />
      <button class="group-label" :aria-expanded="!groupCollapsed" @click="groupCollapsed = !groupCollapsed">{{ label }}</button>
      <span class="stats"><span v-if="totals.add" class="add">+{{ totals.add }}</span><span v-if="totals.del" class="del">−{{ totals.del }}</span></span>
      <div class="group-actions">
        <button v-if="scope === 'worktree' || scope === 'staged'" class="action" title="查看全部差异" aria-label="查看全部差异" @click="emit('view')"><n-icon :component="GitCompareOutline" /></button>
        <button v-if="scope !== 'conflicted'" class="action" :title="stageTitle" :aria-label="stageTitle"
          :disabled="!picked.length" @click="emit('stage', picked, scope === 'staged')"><n-icon :component="scope === 'staged' ? RemoveOutline : AddOutline" /></button>
        <button class="action" :title="scope === 'untracked' ? '删除所选文件' : '撤回所选文件'"
          :aria-label="scope === 'untracked' ? '删除所选文件' : '撤回所选文件'" :disabled="!picked.length"
          @click="emit('restore', picked)"><n-icon :component="ArrowUndoOutline" /></button>
      </div>
      <span class="count" :title="`${picked.length} 个已选择，共 ${entries.length} 个文件`">{{ entries.length }}</span>
    </div>
    <div v-if="!groupCollapsed" class="tree-rows">
      <div v-for="{ node, depth } in rows" :key="node.path" class="tree-row"
        :class="[{ directory: !node.entry }, node.entry && tone(node.entry)]"
        :style="{ '--depth': depth }">
        <span v-for="level in depth" :key="level" class="indent-guide" :style="{ '--guide-level': level }" aria-hidden="true" />
        <button v-if="!node.entry" class="tree-toggle" :aria-expanded="!collapsed.has(node.path)"
          :aria-label="`${collapsed.has(node.path) ? '展开' : '折叠'} ${node.path}`" @click="toggle(node.path)">
          <n-icon :component="collapsed.has(node.path) ? ChevronForwardOutline : ChevronDownOutline" />
        </button>
        <span v-else class="toggle-space" />
        <n-checkbox size="small" :checked="checked(node.entries)" :indeterminate="partial(node.entries)"
          :aria-label="`选择 ${node.path}`" @update:checked="select(node.entries, $event)" />
        <n-popover trigger="manual" placement="top-start" :show="popupPath === node.path"
          :show-arrow="false" @clickoutside="popupPath = null">
          <template #trigger>
            <button class="node-label" :title="node.entry?.orig ? `${node.entry.orig} → ${node.path}` : node.path"
              :aria-expanded="node.entry ? undefined : !collapsed.has(node.path)"
              @pointerdown="startHold($event, node)" @pointermove="moveHold"
              @pointerup="cancelHold" @pointerleave="cancelHold" @pointercancel="cancelHold"
              @contextmenu.prevent="showPath(node)" @click="activate(node)">
              <n-icon v-if="!node.entry" class="file-icon folder" :component="collapsed.has(node.path) ? FolderOutline : FolderOpenOutline" />
              <n-icon v-else class="file-icon" :component="fileIcon(node.path).icon" :color="fileIcon(node.path).color" />
              <span class="node-name">{{ node.name }}</span>
            </button>
          </template>
          <div class="path-popup">
            <div v-if="node.entry?.orig" class="original-path">原路径：{{ node.entry.orig }}</div>
            <div>{{ node.path }}</div>
          </div>
        </n-popover>
        <template v-if="node.entry">
          <span class="stats"><span v-if="(node.entry.add || 0) > 0" class="add">+{{ node.entry.add }}</span><span v-if="(node.entry.del || 0) > 0" class="del">−{{ node.entry.del }}</span></span>
          <div class="file-actions">
            <button v-if="scope !== 'conflicted'" class="action" :title="scope === 'staged' ? '取消暂存' : '暂存'"
              :aria-label="scope === 'staged' ? `取消暂存 ${node.path}` : `暂存 ${node.path}`"
              @click="emit('stage', [node.entry], scope === 'staged')"><n-icon :component="scope === 'staged' ? RemoveOutline : AddOutline" /></button>
            <button class="action" :title="scope === 'untracked' ? '删除文件' : '撤回改动'"
              :aria-label="`${scope === 'untracked' ? '删除' : '撤回'} ${node.path}`"
              @click="emit('restore', [node.entry])"><n-icon :component="ArrowUndoOutline" /></button>
          </div>
          <span class="status" :title="node.entry.raw">{{ code(node.entry) }}</span>
        </template>
      </div>
    </div>
  </section>
</template>

<style scoped>
.changes-group { --tree-indent: 18px; --tree-inset: 18px; --tree-toggle-width: 18px; --tree-gap: 6px; margin-bottom: 10px; font-size: 13px; }
.group-head, .tree-row { display: flex; align-items: center; gap: var(--tree-gap); min-width: 0; border-radius: 6px; }
.group-head { min-height: 30px; padding: 0 6px 0 0; background: rgba(127, 127, 127, .08); color: var(--lr-fg-muted); }
button { font: inherit; color: inherit; border: 0; background: transparent; padding: 0; cursor: pointer; }
button:focus-visible { outline: 2px solid var(--lr-accent); outline-offset: -2px; border-radius: 4px; }
.tree-toggle, .toggle-space { flex: 0 0 var(--tree-toggle-width); width: var(--tree-toggle-width); }
.tree-toggle { display: inline-flex; justify-content: center; align-items: center; align-self: stretch; color: var(--lr-fg-muted); }
.group-label { flex: 1; min-width: 0; text-align: left; white-space: nowrap; }
.count { flex: none; min-width: 18px; text-align: center; font-size: 12px; font-variant-numeric: tabular-nums; }
.tree-row { position: relative; min-height: 30px; padding: 0 6px 0 calc(var(--depth) * var(--tree-indent) + var(--tree-inset)); }
.tree-row:hover, .tree-row:focus-within { background: color-mix(in srgb, var(--lr-accent) 9%, transparent); }
.indent-guide { position: absolute; top: 0; bottom: 0; left: calc((var(--guide-level) - 1) * var(--tree-indent) + var(--tree-inset) + var(--tree-toggle-width) / 2); width: 1px; background: rgba(127, 127, 127, .16); pointer-events: none; }
.node-label { flex: 1; min-width: 0; display: flex; align-items: center; gap: 6px; text-align: left; align-self: stretch; user-select: none; -webkit-touch-callout: none; }
.path-popup { max-width: min(420px, calc(100vw - 48px)); white-space: pre-wrap; overflow-wrap: anywhere; user-select: text; }
.original-path { opacity: .75; margin-bottom: 4px; }
.node-name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.file-icon { flex: none; font-size: 16px; }
.folder { color: var(--lr-fg-muted); }
.modified { color: var(--lr-accent); }
.added, .add { color: var(--lr-diff-add); }
.deleted, .del { color: var(--lr-diff-del); }
.conflict { color: var(--lr-danger); }
.stats { display: inline-flex; flex: none; gap: 2.5px; font-size: 12px; font-variant-numeric: tabular-nums; }
.status { flex: none; min-width: 12px; text-align: center; font-size: 12px; }
.group-actions, .file-actions { display: flex; align-items: center; flex: none; gap: .5px; color: var(--lr-fg-muted); }
.group-actions, .file-actions, .status, .count { margin-left: calc(var(--tree-gap) / -2); }
.action { display: inline-flex; align-items: center; justify-content: center; width: 20px; height: 26px; border-radius: 4px; font-size: 16px; }
.action:hover:not(:disabled) { background: rgba(127, 127, 127, .14); color: var(--lr-fg); }
.action:disabled { cursor: default; opacity: .35; }
.file-actions { display: none; }
.tree-row:hover .file-actions, .tree-row:focus-within .file-actions { display: flex; }
.changes-group :deep(.n-checkbox) { flex: none; }
@media (max-width: 767px) {
  .changes-group { --tree-indent: 8px; --tree-inset: 0px; --tree-toggle-width: 12px; --tree-gap: 4px; }
  .node-label { gap: 4px; }
}
@media (hover: none) {
  .file-actions { display: flex; }
  .action { width: 22px; height: 32px; }
  .tree-row { min-height: 36px; }
}
</style>
