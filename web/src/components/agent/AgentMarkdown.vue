<script setup lang="ts">
import { useMessage } from 'naive-ui'
import { copyText, selectAllIn } from '@/utils/clipboard'
import { renderAgentMarkdown } from '@/utils/markdown'

defineProps<{ text: string; sessionId?: string }>()
const message = useMessage()
// 流式更新会替换 v-html，按 Markdown token 位置记住手动展开的块。
const expandedBlocks = new Set<number>()

function toggleBlock(button: HTMLButtonElement) {
  const index = Number(button.dataset.index)
  const expand = !expandedBlocks.has(index)
  if (expand) expandedBlocks.add(index)
  else expandedBlocks.delete(index)
  button.setAttribute('aria-expanded', String(expand))
  button.querySelector('span')!.textContent = expand ? '收起' : '展开'
  if (!expand) button.scrollIntoView({ block: 'nearest' })
}

async function onClick(event: MouseEvent) {
  const target = event.target instanceof Element ? event.target.closest('button') : null
  if (!(target instanceof HTMLButtonElement)) return
  if (target.matches('.agent-code-toggle')) return toggleBlock(target)
  if (!target.matches('.agent-code-copy')) return
  const block = target.closest('.agent-code')
  const code = block?.querySelector<HTMLElement>('pre > code')
  if (!code?.textContent) return
  if (await copyText(code.textContent)) {
    message.success('代码已复制')
  } else if (code.isConnected) {
    const toggle = block?.querySelector<HTMLButtonElement>('[aria-expanded="false"]')
    if (toggle) toggleBlock(toggle)
    selectAllIn(code)
    message.warning('复制失败，请手动复制已选中的代码')
  } else {
    message.error('复制失败，请重试')
  }
}
</script>

<template>
  <div class="agent-md-body" @click="onClick" v-html="renderAgentMarkdown(text, sessionId, expandedBlocks)" />
</template>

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
.agent-md-body .agent-code {
  margin: 0.6em 0; padding-top: 2px; border-radius: 6px;
  background: rgba(127, 127, 127, .12);
}
.agent-code-bar { display: flex; align-items: center; padding: 0 4px; }
.agent-code-copy { margin-left: auto; }
.agent-code button {
  padding: 0 8px; min-height: 32px;
  border: 0; border-radius: 4px; background: transparent; color: var(--lr-fg-muted);
  font: inherit; font-size: 12px; cursor: pointer; user-select: none;
}
.agent-code button:hover, .agent-code button:focus-visible {
  color: var(--lr-fg); background: rgba(127, 127, 127, .14);
}
.agent-code .agent-code-toggle {
  display: flex; align-items: center; justify-content: center; width: 100%; min-height: 40px;
  border-top: 1px solid var(--lr-border); border-radius: 0 0 6px 6px;
}
.agent-code-toggle[aria-expanded="true"] svg { transform: rotate(180deg); }
.agent-code-body { display: flex; padding-bottom: 8px; }
.agent-code-lines {
  flex: none; padding: 0 8px; border-right: 1px solid var(--lr-border);
  color: var(--lr-fg-muted); font: 12px/1.5 ui-monospace, monospace;
  text-align: right; white-space: pre; user-select: none;
}
.agent-md-body .agent-code pre { flex: 1; min-width: 0; margin: 0; padding: 0 10px; background: transparent; }
.agent-code pre code { display: block; width: max-content; line-height: 1.5; }
.agent-code:has([aria-expanded="false"]) :is(.agent-code-lines, pre > code) {
  max-height: calc(var(--preview-lines) * 1.5em);
  overflow: clip;
}
.agent-md-body pre {
  margin: 0.6em 0; padding: 8px 10px; border-radius: 6px;
  background: rgba(127, 127, 127, .12); overflow: auto; line-height: 1.5;
}
.agent-md-body pre code {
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
</style>
