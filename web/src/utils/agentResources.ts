import { api, type AgentToolCall } from '@/api/client'

export function isViewImageTool(tool: string): boolean {
  return /(?:^|[._:/])view_?image$/i.test(tool)
}

// Only local file references are rewritten. External URLs, anchors and app API
// links keep their existing meaning. Never allow javascript:/data: as files.
function unquotePath(value: string): string {
  let path = value.trim()
  const pairs = [['"', '"'], ["'", "'"], ['`', '`'], ['“', '”'], ['‘', '’'], ['<', '>']]
  for (;;) {
    const pair = pairs.find(([start, end]) => path.length >= start.length + end.length && path.startsWith(start) && path.endsWith(end))
    if (!pair) return path
    path = path.slice(pair[0].length, -pair[1].length).trim()
  }
}

export function agentLocalReference(href: string): { path: string; line?: number } | null {
  let raw = unquotePath(href)
  let line: number | undefined
  const stripLocation = (value: string) => {
    const match = value.match(/(?::([1-9]\d*)(?::[1-9]\d*)?(?:-[1-9]\d*)?|#L([1-9]\d*)(?:[-:]L?[1-9]\d*)?)$/i)
    if (!match) return value
    const number = Number(match[1] || match[2])
    if (Number.isSafeInteger(number)) line = number
    return value.slice(0, match.index)
  }
  // Remove citations before scheme detection: session.go:282 is a source
  // location, whereas https:/javascript: must retain their URL meaning.
  raw = stripLocation(raw)
  let path = raw
  if (/^sandbox:/i.test(raw)) {
    path = raw.slice(8)
    if (path.startsWith('//')) return null
    try { path = decodeURIComponent(path) } catch { return null }
  } else if (/^file:/i.test(raw)) {
    try {
      const url = new URL(raw)
      if (url.hostname && url.hostname.toLowerCase() !== 'localhost') return null
      if (url.search) return null
      path = decodeURIComponent(url.pathname)
      if (/^\/[a-z]:\//i.test(path)) path = path.slice(1)
    } catch { return null }
  } else {
    if (raw.startsWith('//') || raw.startsWith('#') || raw.startsWith('?') || raw.startsWith('/api/')) return null
    if (!/^[a-z]:[\\/]/i.test(raw) && /^[a-z][\w+.-]*:/i.test(raw)) return null
    try { path = decodeURIComponent(raw) } catch { return null }
  }
  path = stripLocation(unquotePath(path))
  return path && !/[\x00\r\n]/.test(path) ? { path, line } : null
}

export function agentLocalPath(href: string): string | null {
  return agentLocalReference(href)?.path ?? null
}

export function agentToolImageUrls(call: AgentToolCall | null, sessionId?: string): string[] {
  if (!call || !sessionId) return []
  if (call.images?.length) return [...new Set(call.images.map(name => api.agentFileUrl(sessionId, name)))]
  if (!isViewImageTool(call.tool) || call.state === 'error') return []
  try {
    const args = JSON.parse(call.args || '{}')
    for (const key of ['path', 'file_path', 'image_path', 'imagePath', 'local_image_path', 'localImagePath']) {
      if (typeof args?.[key] === 'string' && args[key]) {
        return [api.agentArtifactUrl(sessionId, args[key], true)]
      }
    }
  } catch { /* Invalid/truncated arguments cannot identify a local image. */ }
  return []
}
