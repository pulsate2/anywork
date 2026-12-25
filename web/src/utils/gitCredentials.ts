// localStorage 只存服务端加密的凭据,不保存 Token、密码或解密密钥。
// 旧版按站点保存的条目不自动归给某个用户,需在新范围内重新确认并保存。
const STORAGE_KEY = 'lr.git.credentials.v2'

export interface SavedGitCredential {
  credential: string
  tokenOnly: boolean
}

function readAll(): Record<string, SavedGitCredential> {
  try {
    const value: unknown = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}')
    if (value && typeof value === 'object' && !Array.isArray(value)) {
      const entries: Record<string, SavedGitCredential> = {}
      for (const [scope, item] of Object.entries(value)) {
        if (item && typeof item === 'object' && typeof item.credential === 'string'
          && item.credential.startsWith('v1.') && item.credential.length <= 64 * 1024) {
          entries[scope] = { credential: item.credential, tokenOnly: item.tokenOnly === true }
        }
      }
      return entries
    }
  } catch { /* 存储不可用或内容损坏时仍可进行一次性认证。 */ }
  return {}
}

export function getGitCredential(scope: string): SavedGitCredential | null {
  return scope ? readAll()[scope] ?? null : null
}

export function saveGitCredential(scope: string, value: SavedGitCredential) {
  const entries = readAll()
  entries[scope] = value
  localStorage.setItem(STORAGE_KEY, JSON.stringify(entries))
}

export function removeGitCredential(scope: string) {
  const entries = readAll()
  delete entries[scope]
  if (Object.keys(entries).length) localStorage.setItem(STORAGE_KEY, JSON.stringify(entries))
  else localStorage.removeItem(STORAGE_KEY)
}
