import { apiGet, apiPut, ApiError } from '../../api/client'

const path = '/api/model-quota-plans'

export type QuotaUse = {
  node: string
  scope: string
  role: string
  project?: string
  identity?: string
  position: number
  model?: string
  cli?: string
  provider?: string
  subject?: string
}

export type PlanQuota = {
  data_state: string
  attempt?: {
    state: string
    reason?: string
    attempt_at?: string
    source_node?: string
    source_credential_id?: string
  }
  snapshot?: {
    observed_at: string
    tier?: string
    windows?: { kind: string; used_ratio?: number; reset_at?: string }[]
  }
  snapshot_source_node?: string
  snapshot_source_credential_id?: string
  snapshot_stale?: boolean
  conflict?: boolean
}

export type QuotaMember = {
  credential_id: string
  uses: QuotaUse[]
  quota?: PlanQuota
}

export type QuotaPlan = {
  id: string
  name?: string
  status: 'confirmed' | 'unconfirmed'
  members: QuotaMember[]
  quota?: PlanQuota
}

export type QuotaPlanView = {
  revision: number
  plans: QuotaPlan[]
}

export type QuotaCommand =
  | { action: 'confirm'; credential_ids: string[]; name: string }
  | { action: 'rename'; plan_id: string; name: string }
  | { action: 'move'; credential_id: string; plan_id: string }
  | { action: 'move'; credential_id: string; confirm: boolean; name?: string }

function checkView(view: QuotaPlanView): QuotaPlanView {
  if (!Number.isSafeInteger(view?.revision) || view.revision < 0 || !Array.isArray(view.plans)) {
    throw new ApiError(200, '服务返回了无法识别的套餐视图')
  }
  return view
}

export async function readQuotaPlans() {
  return checkView(await apiGet<QuotaPlanView>(path))
}

export async function writeQuotaPlans(revision: number, command: QuotaCommand) {
  return checkView(await apiPut<QuotaPlanView>(path, { revision, ...command }))
}
