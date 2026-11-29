import { execFile } from 'node:child_process'
import { existsSync, realpathSync } from 'node:fs'
import path from 'node:path'
import { promisify } from 'node:util'
import { findExecutable } from '../config/probe.ts'
import type { Wish } from '../core/types.ts'

const execFileAsync = promisify(execFile)

export interface WorkspaceGitHubInfo {
  owner: string
  repo: string
  repoKey: string
  remoteUrl: string
  ghAvailable: boolean
}

export interface WorkspaceInfo {
  path: string
  canonicalPath: string
  name: string
  isGitRepo: boolean
  branch?: string
  github?: WorkspaceGitHubInfo
}

export interface IssueDependencyRef {
  number: number
  title: string
  state: string
}

export interface GitHubIssueSummary {
  number: number
  title: string
  url: string
  state: 'OPEN' | 'CLOSED'
  body: string
  labels: string[]
  assignees: string[]
  milestone?: { number: number; title: string }
  commentsCount: number
  createdAt: string
  updatedAt: string
  blockedBy: IssueDependencyRef[]
  blocking: IssueDependencyRef[]
}

export interface GitHubIssueComment {
  id: number
  author: string
  body: string
  createdAt: string
  url: string
}

export interface GitHubIssueDetail extends GitHubIssueSummary {
  comments: GitHubIssueComment[]
}

interface RawGitHubIssue {
  number: number
  title?: string
  html_url?: string
  state?: string
  body?: string | null
  pull_request?: unknown
  labels?: Array<{ name?: string }>
  assignees?: Array<{ login?: string }>
  milestone?: { number?: number; title?: string } | null
  comments?: number
  created_at?: string
  updated_at?: string
}

interface RawGitHubComment {
  id: number
  user?: { login?: string } | null
  body?: string | null
  created_at?: string
  html_url?: string
}

export function normalizeWorkspacePath(wsPath: string): string {
  const trimmed = wsPath.trim()
  if (!trimmed) return ''
  try {
    if (existsSync(trimmed)) return realpathSync(trimmed)
  } catch {
    // ignore realpath failures
  }
  return path.resolve(trimmed)
}

export function parseGitHubRemote(remoteUrl: string): { owner: string; repo: string; repoKey: string } | undefined {
  const cleaned = remoteUrl.trim()
  const match =
    cleaned.match(/^git@github\.com:([^/]+)\/(.+?)(?:\.git)?$/) ??
    cleaned.match(/^ssh:\/\/git@github\.com\/([^/]+)\/(.+?)(?:\.git)?$/) ??
    cleaned.match(/^https?:\/\/(?:[^@]+@)?github\.com\/([^/]+)\/(.+?)(?:\.git)?\/?$/)
  if (!match) return undefined
  const owner = match[1].trim()
  const repo = match[2].trim()
  if (!owner || !repo) return undefined
  return { owner, repo, repoKey: `${owner}/${repo}` }
}

export function parseIssueDependencyNumbers(body: string): number[] {
  if (!body) return []
  const found = new Set<number>()

  // 1. Parse explicit `## 依赖` / `## Dependencies` section (ClickVibe V1 convention)
  const sectionMatch = body.match(
    /(?:^|\n)#{1,3}\s*(?:依赖|前置依赖|Dependencies|Blocked\s*by)\s*\n([\s\S]*?)(?=\n#{1,3}\s|$)/i,
  )
  if (sectionMatch?.[1]) {
    for (const m of sectionMatch[1].matchAll(/#(\d+)\b/g)) {
      const n = Number(m[1])
      if (Number.isInteger(n) && n > 0) found.add(n)
    }
  }

  // 2. Parse inline `depends on #12` / `blocked by #12` / `依赖 #12`
  for (const m of body.matchAll(/(?:depends\s+on|blocked\s+by|依赖)\s*:?\s*#(\d+)\b/gi)) {
    const n = Number(m[1])
    if (Number.isInteger(n) && n > 0) found.add(n)
  }

  return [...found]
}

export async function inspectWorkspace(workspacePath: string): Promise<WorkspaceInfo> {
  const canonicalPath = normalizeWorkspacePath(workspacePath)
  const name = path.basename(canonicalPath) || workspacePath
  if (!canonicalPath || !existsSync(canonicalPath)) {
    return { path: workspacePath, canonicalPath, name, isGitRepo: false }
  }

  try {
    await execFileAsync('git', ['rev-parse', '--is-inside-work-tree'], { cwd: canonicalPath, timeout: 3000 })
  } catch {
    return { path: workspacePath, canonicalPath, name, isGitRepo: false }
  }

  let branch: string | undefined
  try {
    const { stdout } = await execFileAsync('git', ['rev-parse', '--abbrev-ref', 'HEAD'], {
      cwd: canonicalPath,
      timeout: 3000,
    })
    branch = stdout.trim() || undefined
  } catch {
    // ignore detached/empty repo
  }

  let github: WorkspaceGitHubInfo | undefined
  try {
    const { stdout } = await execFileAsync('git', ['remote', 'get-url', 'origin'], {
      cwd: canonicalPath,
      timeout: 3000,
    })
    const remoteUrl = stdout.trim()
    const parsed = parseGitHubRemote(remoteUrl)
    if (parsed) {
      github = {
        ...parsed,
        remoteUrl,
        ghAvailable: findExecutable('gh') !== undefined,
      }
    }
  } catch {
    // no origin remote
  }

  return {
    path: workspacePath,
    canonicalPath,
    name,
    isGitRepo: true,
    branch,
    github,
  }
}

export function buildGitHubIssueSummaries(rawList: RawGitHubIssue[]): GitHubIssueSummary[] {
  const pureIssues = rawList.filter((item) => item.pull_request === undefined && Number.isInteger(item.number))
  const byNumber = new Map<number, { title: string; state: 'OPEN' | 'CLOSED'; body: string }>()
  for (const item of pureIssues) {
    byNumber.set(item.number, {
      title: String(item.title ?? ''),
      state: String(item.state ?? 'open').toUpperCase() === 'CLOSED' ? 'CLOSED' : 'OPEN',
      body: String(item.body ?? ''),
    })
  }

  const blockingMap = new Map<number, IssueDependencyRef[]>()
  const depMap = new Map<number, number[]>()
  for (const item of pureIssues) {
    const deps = parseIssueDependencyNumbers(String(item.body ?? '')).filter((n) => n !== item.number)
    depMap.set(item.number, deps)
    const selfState = byNumber.get(item.number)?.state ?? 'OPEN'
    for (const depNum of deps) {
      const list = blockingMap.get(depNum) ?? []
      list.push({ number: item.number, title: String(item.title ?? ''), state: selfState })
      blockingMap.set(depNum, list)
    }
  }

  return pureIssues
    .filter((item) => String(item.state ?? 'open').toLowerCase() === 'open')
    .map((item) => {
      const deps = depMap.get(item.number) ?? []
      const blockedBy: IssueDependencyRef[] = deps.map((num) => {
        const target = byNumber.get(num)
        return target
          ? { number: num, title: target.title, state: target.state }
          : { number: num, title: '', state: 'UNKNOWN' }
      })
      return {
        number: item.number,
        title: String(item.title ?? ''),
        url: String(item.html_url ?? ''),
        state: 'OPEN' as const,
        body: String(item.body ?? ''),
        labels: (item.labels ?? []).map((l) => String(l.name ?? '')).filter(Boolean),
        assignees: (item.assignees ?? []).map((a) => String(a.login ?? '')).filter(Boolean),
        milestone:
          item.milestone?.title && Number.isInteger(item.milestone.number)
            ? { number: item.milestone.number!, title: item.milestone.title }
            : undefined,
        commentsCount: Number(item.comments ?? 0),
        createdAt: String(item.created_at ?? ''),
        updatedAt: String(item.updated_at ?? ''),
        blockedBy,
        blocking: blockingMap.get(item.number) ?? [],
      }
    })
}

const ISSUE_CACHE_TTL_MS = 30_000
const issueListCache = new Map<string, { at: number; issues: GitHubIssueSummary[] }>()
const inflightIssueLists = new Map<string, Promise<GitHubIssueSummary[]>>()

export async function listGitHubIssues(repoKey: string, forceRefresh = false): Promise<GitHubIssueSummary[]> {
  const ghBin = findExecutable('gh')
  if (!ghBin) throw new Error('未检测到 gh CLI，无法读取 GitHub Issues')

  if (!forceRefresh) {
    const cached = issueListCache.get(repoKey)
    if (cached && Date.now() - cached.at < ISSUE_CACHE_TTL_MS) {
      return cached.issues
    }
    const inflight = inflightIssueLists.get(repoKey)
    if (inflight) return inflight
  }

  const task = execFileAsync(ghBin, ['api', `repos/${repoKey}/issues?state=all&per_page=100`], {
    timeout: 15_000,
    maxBuffer: 8 * 1024 * 1024,
  })
    .then(({ stdout }) => {
      const raw = JSON.parse(stdout) as RawGitHubIssue[]
      const issues = buildGitHubIssueSummaries(Array.isArray(raw) ? raw : [])
      issueListCache.set(repoKey, { at: Date.now(), issues })
      return issues
    })
    .finally(() => {
      if (inflightIssueLists.get(repoKey) === task) {
        inflightIssueLists.delete(repoKey)
      }
    })

  inflightIssueLists.set(repoKey, task)
  return task
}

export async function getGitHubIssueDetail(repoKey: string, issueNumber: number): Promise<GitHubIssueDetail> {
  const ghBin = findExecutable('gh')
  if (!ghBin) throw new Error('未检测到 gh CLI')

  const [issueRes, commentsRes, listRes] = await Promise.all([
    execFileAsync(ghBin, ['api', `repos/${repoKey}/issues/${issueNumber}`], {
      timeout: 12_000,
      maxBuffer: 4 * 1024 * 1024,
    }),
    execFileAsync(ghBin, ['api', `repos/${repoKey}/issues/${issueNumber}/comments?per_page=50`], {
      timeout: 12_000,
      maxBuffer: 4 * 1024 * 1024,
    }),
    listGitHubIssues(repoKey, false).catch(() => [] as GitHubIssueSummary[]),
  ])

  const rawIssue = JSON.parse(issueRes.stdout) as RawGitHubIssue
  const rawComments = JSON.parse(commentsRes.stdout) as RawGitHubComment[]
  const cachedMatch = listRes.find((item) => item.number === issueNumber)
  const fallbackSummary = buildGitHubIssueSummaries([{ ...rawIssue, state: 'open' }])[0]

  const base: GitHubIssueSummary = cachedMatch ?? {
    ...fallbackSummary,
    state: String(rawIssue.state ?? 'open').toUpperCase() === 'CLOSED' ? 'CLOSED' : 'OPEN',
  }

  const comments: GitHubIssueComment[] = (Array.isArray(rawComments) ? rawComments : []).map((c) => ({
    id: c.id,
    author: c.user?.login || 'unknown',
    body: String(c.body ?? ''),
    createdAt: String(c.created_at ?? ''),
    url: String(c.html_url ?? ''),
  }))

  return {
    ...base,
    body: String(rawIssue.body ?? base.body),
    comments,
  }
}

export async function createGitHubIssue(
  repoKey: string,
  input: { title: string; body: string },
): Promise<{ number: number; url: string }> {
  const ghBin = findExecutable('gh')
  if (!ghBin) throw new Error('未检测到 gh CLI，无法创建 GitHub Issue')

  const { stdout } = await execFileAsync(
    ghBin,
    ['issue', 'create', '--repo', repoKey, '--title', input.title, '--body', input.body],
    { timeout: 15_000 },
  )
  const url = stdout.trim().split(/\r?\n/).pop()?.trim() ?? ''
  const match = url.match(/\/issues\/(\d+)$/)
  if (!match) {
    throw new Error(`创建 GitHub Issue 成功但未解析出编号: ${url}`)
  }
  issueListCache.delete(repoKey)
  return { number: Number(match[1]), url }
}

export async function postGitHubIssueComment(
  repoKey: string,
  issueNumber: number,
  body: string,
): Promise<{ url: string }> {
  const ghBin = findExecutable('gh')
  if (!ghBin) throw new Error('未检测到 gh CLI，无法评论 GitHub Issue')

  const { stdout } = await execFileAsync(
    ghBin,
    ['issue', 'comment', String(issueNumber), '--repo', repoKey, '--body', body],
    { timeout: 15_000 },
  )
  return { url: stdout.trim() }
}

export function formatWishPublishMarkdown(wish: Wish): string {
  const lines: string[] = [`## ClickVibe 2.0 交付进展：${wish.title}`, '']
  const latestVerdict = wish.reviewVerdicts[wish.reviewVerdicts.length - 1]

  if (latestVerdict) {
    lines.push(`### 验收审查（第 ${latestVerdict.round} 轮 · ${latestVerdict.passed ? '✅ LGTM 通过' : '⚠️ 待返工'}）`)
    if (latestVerdict.baseline) lines.push(`- **基线提交**：\`${latestVerdict.baseline}\``)
    if (latestVerdict.breakerState) lines.push(`- **Circuit Breaker**：\`${latestVerdict.breakerState}\``)
    lines.push('', latestVerdict.decisionBrief || latestVerdict.summary, '')
    if (latestVerdict.findings.length > 0) {
      lines.push('**审查要点：**')
      for (const f of latestVerdict.findings) lines.push(`- ${f}`)
      lines.push('')
    }
  }

  if (wish.contract) {
    lines.push(`### 锁定契约（R${wish.contract.revision} · \`${wish.contract.fingerprint}\`）`)
    lines.push(wish.contract.goal, '')
    if (wish.contract.tasks.length > 0) {
      lines.push('**任务进度：**')
      for (const t of wish.contract.tasks) {
        const icon = t.status === 'passed' ? '✅' : t.status === 'running' ? '🔄' : t.status === 'failed' ? '❌' : '⬜'
        lines.push(`- ${icon} \`${t.id}\` ${t.title}${t.outputSummary ? ` — ${t.outputSummary.slice(0, 140)}` : ''}`)
      }
      lines.push('')
    }
  }

  if (wish.decisionPackage && !wish.contract) {
    lines.push(`### Planner 调研与决策包（R${wish.decisionPackage.revision}）`)
    if (wish.decisionPackage.summary) lines.push(wish.decisionPackage.summary, '')
    for (const q of wish.decisionPackage.questions) {
      lines.push(`- **${q.title}**：${q.question}${q.answer ? `\n  - 已拍板：${q.answer}` : ''}`)
    }
  }

  return lines.join('\n').trim()
}

export function buildGitHubIssuePrompt(issue: GitHubIssueDetail, repoKey: string): string {
  const lines = [`GitHub Issue: ${repoKey}#${issue.number}`, `URL: ${issue.url}`, `Title: ${issue.title}`]
  if (issue.milestone) lines.push(`Milestone: ${issue.milestone.title}`)
  if (issue.labels.length > 0) lines.push(`Labels: ${issue.labels.join(', ')}`)
  if (issue.blockedBy.length > 0) {
    lines.push(
      `Dependencies (blockedBy): ${issue.blockedBy.map((d) => `#${d.number} (${d.state}) ${d.title}`).join('; ')}`,
    )
  }
  lines.push('', 'Issue Description:', issue.body || '(empty)')
  if (issue.comments.length > 0) {
    lines.push('', 'Recent Issue Comments:')
    for (const c of issue.comments.slice(-8)) {
      lines.push(`- @${c.author} (${c.createdAt}): ${c.body.slice(0, 800)}`)
    }
  }
  return lines.join('\n')
}
