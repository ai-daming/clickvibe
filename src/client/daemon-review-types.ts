// #198 PR/review typed contract (moved verbatim from daemon-client.ts to keep
// the client module within the source size policy; identical public exports
// are preserved via type-only re-export from daemon-client.ts).

export interface DaemonPrReviewEvidence {
  sha: string
  verdict: 'approve' | 'request_changes' | 'unmerged'
  summary?: string
  report_url?: string
  /** 审查轮次（#198）。 */
  round?: number
  /** true = 历史 head/修订的证据；仅可查，不代表当前结论。 */
  historical?: boolean
}

export interface DaemonPullRequest {
  number: number
  url: string
  head_sha: string
  merged: boolean
  review?: { rounds?: number; verdict?: string; evidence?: DaemonPrReviewEvidence[] }
  reports?: string[]
}

/** 脱敏后的结构化报告体（#198）；路径/原始过程不投影。 */
export interface DaemonReviewFinding {
  severity?: string
  files?: string[]
  summary?: string
  location?: string
  contract_anchor?: string
}

export interface DaemonReviewStatus {
  command?: string
  status?: string
  exit?: number
}

export interface DaemonReviewReport {
  scope: 'wave' | 'pr'
  wave?: number
  pr?: number
  round: number
  verdict: 'approve' | 'request_changes' | 'unmerged'
  base?: string
  head?: string
  contract?: string
  task_revision?: number
  updated_at?: string
  /** true = 历史 head/修订的报告；仅可查，不代表当前结论。 */
  historical?: boolean
  report?: {
    approved?: boolean
    findings?: DaemonReviewFinding[]
    checks?: DaemonReviewStatus[]
    tests?: DaemonReviewStatus[]
    /** 契约验收逐项核对结果（字符串）。 */
    contract_acceptance?: string
    /** 审查后冻结上下文漂移清单；空 = 已核对且未漂移。 */
    post_review_drift?: string[]
    hold_reason?: string
    unroutable?: Array<{ finding?: string; file?: string; reason?: string }>
    /** 热修实际动作列表（journal 原始体不上投影）；chunk 为确切 chunk id。 */
    hotfix?: Array<{
      session_id?: string
      chunk?: string
      resumed?: boolean
      head?: string
      round?: number
    }>
  }
  /** 后端归档 Markdown 原文；前端按纯文本安全渲染。 */
  markdown?: string
}

export interface DaemonTaskReview {
  history: DaemonReviewReport[]
}
