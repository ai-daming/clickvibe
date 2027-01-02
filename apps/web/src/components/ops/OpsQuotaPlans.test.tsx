import { StrictMode } from 'react'
import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { jsonResponse } from '../../test/helpers'
import OpsQuotaPlans from './OpsQuotaPlans'
import type { PlanQuota, QuotaMember, QuotaPlan, QuotaPlanView } from './quotaPlansApi'

const endpoint = '/api/model-quota-plans'
const observed = '2026-10-01T11:10:00Z'
const attempted = '2026-10-01T11:12:00Z'
const reset = '2026-10-01T15:00:00Z'
const ids = ['a', 'b', 'c', 'd'].map((id) => `cred-${id.repeat(16)}`)
const planIDs = ['1', '2', '3', '4'].map((id) => `plan-${id.repeat(16)}`)

function quota(tier: string, node: string, id: string, ratio: number): PlanQuota {
  return {
    data_state: 'ok',
    attempt: { state: 'fresh', attempt_at: attempted, source_node: node, source_credential_id: id },
    snapshot: { observed_at: observed, tier, windows: [{ kind: 'five-hour', used_ratio: ratio, reset_at: reset }] },
    snapshot_source_node: node,
    snapshot_source_credential_id: id,
  }
}

const members: QuotaMember[] = ids.map((credential_id, index) => {
  const node = index % 2 === 0 ? 'runner-a' : 'runner-b'
  return {
    credential_id,
    uses: [{ node, scope: 'project', role: index % 2 === 0 ? 'lead' : 'worker', project: 'demo', model: 'glm', position: 0 }],
    quota: quota(index < 2 ? 'pro' : 'max', node, credential_id, index < 2 ? 0.2 : 0.6),
  }
})

function known(id: string, name: string, ...members: QuotaMember[]): QuotaPlan {
  return { id, name, members, quota: members[0].quota, status: 'confirmed' }
}

function pending(member: QuotaMember): QuotaPlan {
  return { id: member.credential_id, status: 'unconfirmed', members: [member], quota: member.quota }
}

const shared = known(planIDs[0], '共享 Pro', ...members.slice(0, 2))
const firstMax = known(planIDs[1], 'Max A', members[2])
const secondMax = known(planIDs[2], 'Max B', members[3])
const initial: QuotaPlanView = { revision: 0, plans: members.map(pending) }
const writeFailures: (409 | 500 | 'network')[] = [409, 500, 'network']

function useFetch(...responses: (() => Response | Promise<Response>)[]) {
  const fetch = vi.fn(async (path: string, init: RequestInit) => {
    expect(path).toBe(endpoint)
    expect(init.cache).toBe('no-store')
    const reply = responses.shift()
    if (!reply) throw new Error('Unexpected quota request')
    return reply()
  })
  vi.stubGlobal('fetch', fetch)
  return fetch
}

function writes(fetch: ReturnType<typeof useFetch>) {
  return fetch.mock.calls.filter(([, init]) => init.method === 'PUT').map(([, init]) => {
    expect(init.headers).toMatchObject({ 'Content-Type': 'application/json' })
    return JSON.parse(String(init.body))
  })
}

function plan(title: string) {
  const card = screen.getByRole('heading', { name: title }).closest('article')
  if (!card) throw new Error(`Missing plan: ${title}`)
  return within(card)
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('model quota plan view', () => {
  it('renders one Pro window and two independent Max windows, and expands all four credentials with their bindings', async () => {
    useFetch(() => jsonResponse({ revision: 3, plans: [shared, firstMax, secondMax] }))
    render(<OpsQuotaPlans />)
    expect(await screen.findAllByRole('article')).toHaveLength(3)
    expect(screen.getAllByText('5 小时')).toHaveLength(3)
    expect(screen.getAllByText('已用 20%')).toHaveLength(1)
    expect(screen.getAllByText('已用 60%')).toHaveLength(2)
    const user = userEvent.setup()
    for (const title of ['共享 Pro', 'Max A', 'Max B']) {
      await user.click(plan(title).getByText(/凭据与使用方/))
    }
    expect(screen.getAllByText('5 小时')).toHaveLength(3)
    const listitems = screen.getAllByText(/项目 demo/).map((element) => element.closest('li')?.parentElement?.closest('li'))
    expect(listitems).toHaveLength(4)
    for (const [index, item] of listitems.entries()) {
      expect(item).toHaveTextContent(ids[index])
      expect(item).toHaveTextContent(index % 2 === 0 ? 'runner-a · lead' : 'runner-b · worker')
      expect(item).toHaveTextContent('候选 1')
    }
  })

  it('keeps equal unconfirmed keys separate and distinguishes state, freshness, source and absent fields', async () => {
    const failed: PlanQuota = {
      ...shared.quota!,
      data_state: 'conflict',
      snapshot_stale: true,
      conflict: true,
      attempt: { state: 'unavailable', reason: 'timeout', source_node: 'runner-b', source_credential_id: ids[1], attempt_at: attempted },
      snapshot: {
        ...shared.quota!.snapshot!,
        windows: [{ kind: 'weekly', used_ratio: 0 }, { kind: 'five-hour', reset_at: reset }],
      },
    }
    useFetch(() => jsonResponse({
      revision: 2,
      plans: [
        pending(members[2]), pending(members[3]),
        { ...shared, quota: failed },
        { ...firstMax, name: '无上报', quota: undefined },
        { ...secondMax, name: '未知', quota: { data_state: 'unknown', attempt: { state: 'unknown' } } },
        { ...known(planIDs[3], '未提供', members[3]), quota: { data_state: 'not-provided', attempt: { state: 'not-provided' } } },
      ].map((entry, index) => ({ ...entry, id: `fixture-${index}` })),
    }))
    render(<OpsQuotaPlans />)
    expect(await screen.findAllByRole('heading', { name: '待确认凭据' })).toHaveLength(2)
    expect(screen.getAllByText('已用 60%')).toHaveLength(2)
    expect(plan('共享 Pro').getByText(/可靠来源报告冲突/)).toBeVisible()
    expect(plan('共享 Pro').getByText(/额度读数（已过期）/)).toHaveTextContent(ids[0])
    expect(plan('共享 Pro').getByText(/最近查询：查询失败（超时）/)).toHaveTextContent(ids[1])
    const card = screen.getByRole('heading', { name: '共享 Pro' }).closest('article')!
    expect(card.querySelector(`time[datetime="${observed}"]`)).toBeVisible()
    expect(card.querySelector(`time[datetime="${attempted}"]`)).toBeVisible()
    expect(plan('共享 Pro').getByText('已用 0%')).toBeVisible()
    expect(plan('共享 Pro').getByText('用量未提供')).toBeVisible()
    expect(plan('无上报').getByText('缺少额度上报')).toBeVisible()
    expect(plan('未知').getByText('最近查询：额度未知')).toBeVisible()
    expect(plan('未提供').getByText('最近查询：未提供额度来源')).toBeVisible()
  })

  it('sends confirmation (including revision zero), rename, move, remove, split and independent confirmation through the protected API', async () => {
    const renamed = { ...shared, name: '研发 Pro' }
    const moved = { ...renamed, members: [...renamed.members, members[3]] }
    const split = known(planIDs[3], '独立套餐', members[1])
    const fetch = useFetch(
      () => jsonResponse(initial),
      () => jsonResponse({ revision: 1, plans: [shared, pending(members[2]), pending(members[3])] }),
      () => jsonResponse({ revision: 2, plans: [renamed, pending(members[2]), pending(members[3])] }),
      () => jsonResponse({ revision: 3, plans: [moved, pending(members[2])] }),
      () => jsonResponse({ revision: 4, plans: [renamed, pending(members[2]), pending(members[3])] }),
      () => jsonResponse({ revision: 5, plans: [{ ...renamed, members: [members[0]] }, split, pending(members[2]), pending(members[3])] }),
      () => jsonResponse({ revision: 6, plans: [{ ...renamed, members: [members[0]] }, split, firstMax, pending(members[3])] }),
    )
    render(<OpsQuotaPlans />)
    const user = userEvent.setup()
    const confirm = async (indices: number[], name?: string) => {
      await user.click(await screen.findByRole('button', { name: '确认凭据归属' }))
      for (const index of indices) await user.click(screen.getByRole('checkbox', { name: new RegExp(ids[index]) }))
      if (name) await user.type(screen.getByLabelText('套餐名称（可选）'), name)
      await user.click(screen.getByRole('button', { name: indices.length > 1 ? '确认共享套餐' : '确认独立套餐' }))
    }
    await confirm([0, 1], '共享 Pro')
    await screen.findByRole('heading', { name: '共享 Pro' })
    await user.click(plan('共享 Pro').getByRole('button', { name: '改名' }))
    await user.clear(screen.getByLabelText('套餐名称（可选）'))
    await user.type(screen.getByLabelText('套餐名称（可选）'), '研发 Pro')
    await user.click(screen.getByRole('button', { name: '保存' }))
    await screen.findByRole('heading', { name: '研发 Pro' })

    const change = async (index: number, destination: string, card?: string) => {
      const container = card
        ? screen.getByRole('heading', { name: card }).closest('article')!
        : screen.getByText(ids[index], { selector: 'header code' }).closest('article')!
      const summary = within(container).getByText(/凭据与使用方/)
      if (!summary.closest('details')?.open) await user.click(summary)
      const member = within(container).getByText(ids[index], { selector: 'li > div > code' }).closest('li')!
      await user.click(within(member).getByRole('button', { name: '调整归属' }))
      await user.selectOptions(screen.getByLabelText('调整到'), destination)
      if (destination === 'independent') await user.type(screen.getByLabelText('套餐名称（可选）'), '独立套餐')
      await user.click(screen.getByRole('button', { name: '保存' }))
      await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('已保存'))
    }
    await change(3, planIDs[0])
    await change(3, 'unconfirmed', '研发 Pro')
    await change(1, 'independent', '研发 Pro')
    await confirm([2])
    expect(await screen.findByRole('heading', { name: 'Max A' })).toBeInTheDocument()
    expect(writes(fetch)).toEqual([
      { revision: 0, action: 'confirm', credential_ids: ids.slice(0, 2), name: '共享 Pro' },
      { revision: 1, action: 'rename', plan_id: planIDs[0], name: '研发 Pro' },
      { revision: 2, action: 'move', credential_id: ids[3], plan_id: planIDs[0] },
      { revision: 3, action: 'move', credential_id: ids[3], confirm: false },
      { revision: 4, action: 'move', credential_id: ids[1], confirm: true, name: '独立套餐' },
      { revision: 5, action: 'confirm', credential_ids: [ids[2]], name: '' },
    ])
  })

  it.each(writeFailures)('after a %s write failure, reads authoritative state and requires a fresh action', async (failure) => {
    const fetch = useFetch(
      () => jsonResponse({ revision: 4, plans: [shared] }),
      () => {
        if (failure === 'network') throw new TypeError('failed to fetch')
        return new Response('private diagnostic', { status: failure })
      },
      () => jsonResponse({ revision: 5, plans: [{ ...shared, name: '读回的套餐' }] }),
      () => jsonResponse({ revision: 6, plans: [{ ...shared, name: '重新命名' }] }),
    )
    render(<OpsQuotaPlans />)
    const user = userEvent.setup()
    await user.click(await screen.findByRole('button', { name: '改名' }))
    await user.click(screen.getByRole('button', { name: '保存' }))
    expect(await screen.findByRole('heading', { name: '读回的套餐' })).toBeVisible()
    expect(screen.getByRole('alert')).toHaveTextContent(failure === 409 ? '提交发生冲突' : '无法确认保存结果')
    expect(screen.getByRole('alert')).toHaveTextContent('核对后重新选择操作')
    expect(screen.queryByText('private diagnostic')).toBeNull()
    expect(screen.queryByRole('button', { name: '保存' })).toBeNull()
    expect(screen.queryByRole('status')).toBeNull()
    expect(fetch).toHaveBeenCalledTimes(3)
    await user.click(screen.getByRole('button', { name: '改名' }))
    const name = screen.getByLabelText('套餐名称（可选）')
    expect(name).toHaveValue('读回的套餐')
    await user.clear(name)
    await user.type(name, '重新命名')
    await user.click(screen.getByRole('button', { name: '保存' }))
    expect(await screen.findByRole('heading', { name: '重新命名' })).toBeVisible()
    expect(writes(fetch).map((command) => command.revision)).toEqual([4, 5])
  })

  it('clears protected content if the write and read-back both lose admin access', async () => {
    const fetch = useFetch(
      () => jsonResponse({ revision: 1, plans: [shared] }),
      () => new Response('private diagnostic', { status: 401 }),
      () => new Response('private diagnostic', { status: 401 }),
    )
    render(<OpsQuotaPlans />)
    const user = userEvent.setup()
    await user.click(await screen.findByRole('button', { name: '改名' }))
    await user.click(screen.getByRole('button', { name: '保存' }))
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('套餐额度需要通过管理认证'))
    expect(screen.queryByRole('article')).toBeNull()
    expect(screen.queryByText(/private diagnostic|已保存/)).toBeNull()
    expect(writes(fetch)).toHaveLength(1)
  })

  it('locks other edits and refresh until the in-flight save is resolved', async () => {
    let deliver!: (response: Response) => void
    const fetch = useFetch(
      () => jsonResponse({ revision: 1, plans: [shared, firstMax] }),
      () => new Promise<Response>((resolve) => { deliver = resolve }),
    )
    render(<OpsQuotaPlans />)
    const user = userEvent.setup()
    await screen.findByRole('heading', { name: '共享 Pro' })
    await user.click(plan('共享 Pro').getByRole('button', { name: '改名' }))
    await user.click(screen.getByRole('button', { name: '保存' }))
    expect(screen.getByRole('button', { name: '刷新套餐' })).toBeDisabled()
    expect(plan('Max A').getByRole('button', { name: '改名' })).toBeDisabled()
    expect(screen.queryByRole('button', { name: '保存' })).toBeNull()
    expect(writes(fetch)).toHaveLength(1)
    await act(async () => deliver(jsonResponse({ revision: 2, plans: [shared, firstMax] })))
    expect(screen.getByRole('button', { name: '刷新套餐' })).toBeEnabled()
  })

  it('ignores a delayed first read discarded by StrictMode', async () => {
    let deliver!: (response: Response) => void
    useFetch(
      () => new Promise<Response>((resolve) => { deliver = resolve }),
      () => jsonResponse({ revision: 3, plans: [firstMax] }),
    )
    render(<StrictMode><OpsQuotaPlans /></StrictMode>)
    expect(await screen.findByRole('heading', { name: 'Max A' })).toBeVisible()
    await act(async () => deliver(jsonResponse({ revision: 2, plans: [shared] })))
    expect(screen.getByRole('heading', { name: 'Max A' })).toBeVisible()
    expect(screen.queryByRole('heading', { name: '共享 Pro' })).toBeNull()
  })
})
