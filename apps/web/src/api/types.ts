// DTOs mirroring the Server's /api/* JSON contract. All fields the UI reads
// are optional-friendly: older servers may omit derived fields and the UI
// must still render from what exists.

export interface Issue {
  id: string
  title: string
  body: string
  url?: string
  closed?: boolean
}

export interface PR {
  id: string
  url?: string
  branch: string
  head: string
  base: string
  merged?: boolean
  closed?: boolean
}

export interface Proposal {
  title: string
  body: string
  reason?: string
  digest: string
  id?: string
}

export interface ProgressSummary {
  stage: string
  pulse: string
  needs_action: boolean
  terminal?: boolean
  active_at?: string
  issue_url?: string
  pr_url?: string
}

export interface Item {
  question_id?: string
  project: string
  issue: Issue
  status: string
  detail?: string
  pr: PR
  proposal?: Proposal
  progress?: ProgressSummary
}

export interface Attachment {
  name: string
  ref: string
  id?: string
  content_type?: string
  size?: number
  description?: string
}

export interface Message {
  draft_version?: number
  at: string
  role: string // user | assistant | server | lead | private
  text: string
  // Bound Web uploads keep a local attachment-only carrier with the round's
  // request id; the issue discussion merges those bytes onto the comment.
  request_id?: string
  attachments?: Attachment[]
}

export interface Duplicate {
  id: string
  title: string
}

export interface DraftView {
  version: number
  title: string
  body: string
  duplicates?: Duplicate[]
}

export interface DraftRecord extends DraftView {
  at: string
}

export interface ConfirmRecord {
  issue_id: string
  url?: string
  title?: string
  at: string
}

export interface RoundEvent {
  seq?: number
  phase?: string
  summary?: string
  at?: string
}

export interface RoundState {
  state: 'running' | 'done' | 'failed'
  seq?: number
  ref?: string
  events?: RoundEvent[]
  error?: string
}

export interface ConvView {
  id: string
  kind: string
  project: string
  issue_id?: string
  issue_url?: string
  reused?: boolean
  archived_at?: string
  messages: Message[]
  drafts: DraftRecord[]
  confirms: Record<string, ConfirmRecord>
  dev_round?: string
  round?: RoundState
  updated_at: string
}

export interface ProjectsResponse {
  projects: string[]
  model_enabled: boolean
}

export interface ItemsResponse {
  items: Item[]
}

export interface TalkTurn {
  conversation_id: string
  reply: string
  question?: string
  draft?: DraftView
  item?: Item
  ready_to_develop?: boolean
  dev_round?: string
}

export interface ConfirmResult {
  issue: Issue
}

// ---- collaboration view (GET /api/logs/collaboration) ----

export interface CollabDelegation {
  round?: number
  task?: string
  result?: string
  commits?: string[]
  commands?: number
}

export interface CollabMember {
  id: string
  session?: string
  role?: string
  specialist?: string
  name?: string
  active?: boolean
  rounds?: CollabDelegation[]
}

export interface ReviewRound {
  round?: number
  reviewer?: string
  decision?: string
  kind?: string
  summary?: string
  object?: string
}

export interface Finding {
  id?: string
  severity?: string
  status?: string
  unit?: string
  summary?: string
}

export interface CollabReview {
  rounds: ReviewRound[]
  findings?: Finding[]
  ready: boolean
  reasons?: string[]
  approval?: number
}

export interface CollabDelivery {
  hold?: string
  partial?: string
  pending?: string
  pr?: PR
  review?: ReviewRound
}

export interface CollabReport {
  project: string
  issue: string
  members: CollabMember[]
  unattributed?: number
  active_session?: string
  review: CollabReview
  delivery?: CollabDelivery
  progress?: ProgressSummary
  latest_event?: { time: string; agent: string; kind: string }
}
