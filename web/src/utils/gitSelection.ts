import type { GitStatus } from '@/api/client'

export const gitSelectionScopes = ['staged', 'worktree', 'untracked', 'conflicted'] as const
export type GitSelectionScope = typeof gitSelectionScopes[number]
export type GitSelection = Record<GitSelectionScope, Record<string, boolean>>

const storageKey = (repoPath: string) => `lr.git.selection.v1:${repoPath}`
const stageAllStorageKey = (repoPath: string) => `lr.git.commitStageAll.v1:${repoPath}`

export function loadGitCommitStageAll(repoPath: string): boolean {
  try {
    return localStorage.getItem(stageAllStorageKey(repoPath)) !== 'false'
  } catch { return true }
}

export function saveGitCommitStageAll(repoPath: string, value: boolean) {
  try {
    localStorage.setItem(stageAllStorageKey(repoPath), String(value))
  } catch { /* 浏览器禁用存储时仍可在当前页面切换。 */ }
}

export function emptyGitSelection(): GitSelection {
  return { staged: {}, worktree: {}, untracked: {}, conflicted: {} }
}

export function saveGitSelection(repoPath: string, selection: GitSelection) {
  try {
    if (gitSelectionScopes.every(scope => !Object.keys(selection[scope]).length)) {
      localStorage.removeItem(storageKey(repoPath))
    } else {
      localStorage.setItem(storageKey(repoPath), JSON.stringify(selection))
    }
  } catch { /* 浏览器禁用存储时仍可在当前页面勾选。 */ }
}

export function loadGitSelection(repoPath: string, status: GitStatus): GitSelection {
  let saved: any
  try {
    saved = JSON.parse(localStorage.getItem(storageKey(repoPath)) || 'null')
  } catch { /* 内容损坏或存储不可用时使用原有默认选择。 */ }
  const selection = emptyGitSelection()
  for (const scope of gitSelectionScopes) {
    const entries = scope === 'worktree' ? status.unstaged : status[scope]
    // 同时记录 false，避免返回页面时把用户取消勾选的文件重新选中。
    selection[scope] = Object.fromEntries(entries.map(entry => {
      const previous = saved?.[scope]?.[entry.path]
      return [entry.path, typeof previous === 'boolean' ? previous : scope !== 'untracked']
    }))
  }
  // 只保留当前改动，提交或撤回后再次修改同名文件时使用默认选择。
  saveGitSelection(repoPath, selection)
  return selection
}
