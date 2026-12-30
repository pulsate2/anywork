// Markdown 渲染:只读预览用。
// html: false 让内联 HTML 被转义,配合 markdown-it 内置的 validateLink
// (拦掉 javascript:/vbscript:/file:/data: 链接),不需要再引 sanitizer。
import MarkdownIt from 'markdown-it'
import { highlightLang } from './highlight'
import { api } from '@/api/client'
import { agentLocalPath, agentLocalReference } from './agentResources'

const CODE_PREVIEW_LINES = 30

function agentCodeBlock(block: string, source: string, index: number, expanded: boolean) {
  // Markdown 围栏末尾的换行符不额外占一行，保留代码中的空行。
  const count = source.split('\n').length - Number(source.endsWith('\n'))
  const numbers = Array.from({ length: count }, (_, i) => i + 1).join('\n')
  const toggle = count > CODE_PREVIEW_LINES
    ? `<button type="button" class="agent-code-toggle" data-index="${index}" aria-expanded="${expanded}">
        <span>${expanded ? '收起' : '展开'}</span>（共 ${count} 行）
        <svg aria-hidden="true" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
          <path d="m5 9 7 7 7-7"/>
        </svg>
      </button>`
    : ''
  return `<div class="agent-code" style="--preview-lines:${CODE_PREVIEW_LINES}">
    <div class="agent-code-bar"><button type="button" class="agent-code-copy">复制代码</button></div>
    <div class="agent-code-body"><span class="agent-code-lines" aria-hidden="true">${numbers}</span>${block}</div>
    ${toggle}
  </div>\n`
}

function createMarkdown() {
  const md = new MarkdownIt({
    html: false,
    linkify: true,
    typographer: false,
    // 返回值以 <pre 开头时 markdown-it 不再套自己的外壳。
    highlight: (code, lang) => `<pre class="md-pre"><code>${highlightLang(code, lang)}</code></pre>`,
  })

  // 按钮放在 pre 外，横向滚动时仍可见，也不会混入复制内容。
  for (const type of ['fence', 'code_block']) {
    const render = md.renderer.rules[type]!
    md.renderer.rules[type] = (tokens, idx, options, env, self) => {
      const block = render(tokens, idx, options, env, self)
      if (!(env?.expandedBlocks instanceof Set) || !tokens[idx].content) return block
      return agentCodeBlock(block, tokens[idx].content, idx, env.expandedBlocks.has(idx))
    }
  }

  // 外链开新标签:预览里点链接不该把整个 SPA 导航走。
  const linkOpen = md.renderer.rules.link_open
  md.renderer.rules.link_open = (tokens, idx, options, env, self) => {
    tokens[idx].attrSet('target', '_blank')
    tokens[idx].attrSet('rel', 'noopener noreferrer')
    return linkOpen ? linkOpen(tokens, idx, options, env, self) : self.renderToken(tokens, idx, options)
  }
  return md
}

const md = createMarkdown()
// Agent-only renderer: sandbox:/file:/workspace links become authenticated
// resource URLs. Normal file previews retain markdown-it's file: prohibition.
const agentMd = createMarkdown()
const validateAgentLink = agentMd.validateLink.bind(agentMd)
agentMd.validateLink = (href) => agentLocalPath(href) !== null || validateAgentLink(href)
// Also make bare sandbox:/... and file:/... addresses clickable (outside code
// spans/blocks), as some Codex replies omit Markdown link syntax.
for (const scheme of ['sandbox:', 'file:']) {
  agentMd.linkify.add(scheme, {
    validate: (text, position) => {
      const match = text.slice(position).match(/^\/[^\s<>"'\]\)]+/)
      return match ? match[0].replace(/[.,;!?，。；！]+$/, '').length : 0
    },
    normalize: (match) => { match.url = match.raw },
  })
}
const agentLinkOpen = agentMd.renderer.rules.link_open
agentMd.renderer.rules.link_open = (tokens, idx, options, env, self) => {
  const reference = agentLocalReference(String(tokens[idx].attrGet('href') || ''))
  const sessionId = typeof env?.sessionId === 'string' ? env.sessionId : ''
  if (reference && sessionId) tokens[idx].attrSet('href', api.agentArtifactUrl(sessionId, reference.path, false, reference.line))
  return agentLinkOpen ? agentLinkOpen(tokens, idx, options, env, self) : self.renderToken(tokens, idx, options)
}
const agentImage = agentMd.renderer.rules.image
agentMd.renderer.rules.image = (tokens, idx, options, env, self) => {
  const path = agentLocalPath(String(tokens[idx].attrGet('src') || ''))
  const sessionId = typeof env?.sessionId === 'string' ? env.sessionId : ''
  if (path && sessionId) tokens[idx].attrSet('src', api.agentArtifactUrl(sessionId, path, true))
  tokens[idx].attrSet('loading', 'lazy')
  tokens[idx].attrSet('referrerpolicy', 'no-referrer')
  return agentImage ? agentImage(tokens, idx, options, env, self) : self.renderToken(tokens, idx, options)
}

export function renderMarkdown(src: string): string {
  return md.render(src)
}

export function renderAgentMarkdown(src: string, sessionId?: string, expandedBlocks = new Set<number>()): string {
  return (sessionId ? agentMd : md).render(src, { sessionId, expandedBlocks })
}

// 框线字符(含双线制):ASCII 示意图的特征。
const ART_CHARS = /[─│┌┐└┘├┤┬┴┼═║╔╗╚╝╠╣╦╩╬]/

// renderPreviewMarkdown AskUserQuestion 选项 preview 专用:preview 常见形态是
// 裸 ASCII 框线(没有 markdown 围栏),直接渲染会被当段落 —— 连续行并成一行、
// 行首空格折叠,框图糊掉。这里检测"无围栏但含框线字符"就整体包成代码块,
// 换行与空格在 <pre> 里原样保留。代价:这类内容里混的 markdown 标记会照字面
// 显示,可接受(示意图像素对齐优先于富文本)。
export function renderPreviewMarkdown(src: string): string {
  if (!/(```|~~~)/.test(src) && ART_CHARS.test(src)) {
    return md.render('```\n' + src + '\n```')
  }
  return md.render(src)
}
