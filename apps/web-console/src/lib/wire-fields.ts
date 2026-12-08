// Issue declarations can arrive before the daemon has validated the short
// branch name. Ignore malformed names for display without rejecting the task.
export function readBranchName(value: unknown): string | undefined {
  if (
    typeof value !== 'string' ||
    value === '' ||
    value.startsWith('-') ||
    value.startsWith('refs/') ||
    value.endsWith('.') ||
    value.includes('..') ||
    value.includes('@{') ||
    /[\s\p{Cc}~^:?*[\\]/u.test(value) ||
    value.split('/').some((part) => part === '' || part.startsWith('.') || part.endsWith('.lock'))
  ) {
    return undefined
  }
  return value
}

export function readTaskBranches(task: {
  branch?: unknown
  base_branch?: unknown
  effective_base_branch?: unknown
  base_branch_error?: unknown
}) {
  const diagnostic = typeof task.base_branch_error === 'string' ? task.base_branch_error : undefined
  return {
    branch: readBranchName(task.branch),
    base_branch: diagnostic || task.base_branch === '' ? '' : readBranchName(task.base_branch),
    effective_base_branch: readBranchName(task.effective_base_branch),
    base_branch_error: diagnostic,
  }
}

export function readAttentionRefs(value: unknown): Record<string, string> {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return {}
  return Object.fromEntries(
    Object.entries(value).filter(
      ([key, ref]) =>
        // A redacted marker may contain characters that a short Git ref cannot.
        typeof ref === 'string' && (key !== 'protected_branch' || (ref !== '' && !/[\s\p{Cc}]/u.test(ref))),
    ),
  )
}
