import { useCallback, useEffect, useRef, useState } from 'react'
import { ApiError } from '../../api/client'
import QuotaPlanEditor, { hasConfirmedPlan, quotaPlanLabel, type QuotaEdit } from './QuotaPlanEditor'
import QuotaReading, { tiers } from './QuotaReading'
import { readQuotaPlans, writeQuotaPlans, type QuotaCommand, type QuotaPlanView, type QuotaUse } from './quotaPlansApi'

const scopeLabels: Record<string, string> = { device: '设备默认', project: '项目配置', identity: '身份配置', unknown: '配置来源未知' }

function binding(use: QuotaUse) {
  return [
    scopeLabels[use.scope],
    use.project && `项目 ${use.project}`,
    use.identity && `身份 ${use.identity}`,
    use.subject,
    use.cli, use.provider, use.model,
    Number.isInteger(use.position) && `候选 ${use.position + 1}`,
  ].filter(Boolean).join(' · ')
}

function readError(err: unknown) {
  if (err instanceof ApiError) {
    if (err.status === 401 || err.status === 403) return '套餐额度需要通过管理认证。可以继续使用「用量明细」。'
    return err.message
  }
  return '套餐读取失败'
}

function writeError(err: unknown) {
  if (err instanceof ApiError) {
    if (err.status === 409) return '套餐归属已变更，提交发生冲突。'
    if (err.status === 401 || err.status === 403) return '管理认证失效，无法保存。'
    return `无法确认保存结果。${err.message}。`
  }
  return '无法确认保存结果。'
}

export default function OpsQuotaPlans() {
  const [view, setView] = useState<QuotaPlanView | null>(null)
  const [edit, setEdit] = useState<QuotaEdit | null>(null)
  const [busy, setBusy] = useState<'reading' | 'saving' | null>('reading')
  const [error, setError] = useState('')
  const [status, setStatus] = useState('')
  const generation = useRef(0)
  const pending = useRef(false)

  const read = useCallback(async (request: number, failure = '') => {
    try {
      const current = await readQuotaPlans()
      if (request !== generation.current) return
      setView(current)
      setError(failure && `${failure}已读取当前套餐，请核对后重新选择操作。`)
    } catch (err) {
      if (request !== generation.current) return
      setView(null)
      setError(failure ? `${failure}读取当前套餐失败。 ${readError(err)}` : readError(err))
    } finally {
      if (request === generation.current) {
        pending.current = false
        setBusy(null)
      }
    }
  }, [])

  const refresh = useCallback(() => {
    if (pending.current) return
    pending.current = true
    setBusy('reading')
    setEdit(null)
    setError('')
    setStatus('')
    void read(++generation.current)
  }, [read])

  useEffect(() => {
    refresh()
    return () => {
      generation.current++
      pending.current = false
    }
  }, [refresh])

  const save = async (command: QuotaCommand) => {
    if (!view || !edit || pending.current) return
    pending.current = true
    const request = ++generation.current
    setBusy('saving')
    setEdit(null)
    setError('')
    setStatus('')
    try {
      const current = await writeQuotaPlans(view.revision, command)
      if (request !== generation.current) return
      setView(current)
      setStatus('套餐变更已保存。')
      pending.current = false
      setBusy(null)
    } catch (err) {
      if (request !== generation.current) return
      const failure = writeError(err)
      setView(null)
      setError(failure)
      setBusy('reading')
      await read(request, failure)
    }
  }

  const plans = view?.plans ?? []
  const unconfirmed = plans.filter((plan) => !hasConfirmedPlan(plan)).flatMap((plan) => plan.members)
  const editor = (activeEdit: QuotaEdit) => (
    <QuotaPlanEditor edit={activeEdit} plans={plans} unconfirmed={unconfirmed} onSave={save} onCancel={() => setEdit(null)} />
  )
  return (
    <section aria-labelledby="quota-plans-title" aria-busy={busy !== null} className="min-w-0 space-y-4">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div>
          <h2 id="quota-plans-title" className="text-base font-semibold">运行与额度</h2>
          <p className="text-sm text-inkMuted">全局套餐额度，仅管理员可查看和修改。用量明细的项目筛选只影响历史查询。</p>
        </div>
        <button type="button" className="cv-btn" disabled={busy !== null} onClick={refresh}>刷新套餐</button>
      </div>
      {error && <p role="alert" className="cv-error">{error}</p>}
      {(busy || status) && <p role="status" className="text-sm">{busy === 'saving' ? '正在保存套餐…' : busy ? '正在读取套餐…' : status}</p>}
      {view && plans.length === 0 && <p className="text-sm text-inkMuted">暂无套餐或凭据上报。</p>}
      {unconfirmed.length > 0 && (
        <div className="space-y-2">
          <button type="button" className="cv-btn" disabled={busy !== null || !!edit} onClick={() => setEdit({ kind: 'confirm' })}>
            确认凭据归属
          </button>
          {edit?.kind === 'confirm' && editor(edit)}
        </div>
      )}
      <div className="grid items-start gap-3 lg:grid-cols-2">
        {plans.map((plan) => {
          const confirmed = hasConfirmedPlan(plan)
          const tier = tiers[plan.quota?.snapshot?.tier ?? '']
          const conflict = plan.quota?.conflict || plan.quota?.data_state === 'conflict'
          return (
            <article key={plan.id} className="min-w-0 space-y-3 rounded-lg border border-line bg-surfaceRaised p-4">
              <header className="flex flex-wrap items-start justify-between gap-2">
                <div className="min-w-0 break-words">
                  <h3 className="font-semibold">{confirmed ? quotaPlanLabel(plan) : '待确认凭据'}</h3>
                  <p className="text-sm text-inkMuted">
                    {tier ?? '档位未提供'} · {confirmed ? plan.members.length > 1 ? '已确认共享' : '已确认独立' : '归属待确认'}
                  </p>
                  <code className="break-all text-xs text-inkMuted">{confirmed ? plan.id : plan.members[0]?.credential_id}</code>
                </div>
                {confirmed && (
                  <button type="button" className="cv-btn" disabled={busy !== null || !!edit} onClick={() => setEdit({ kind: 'rename', plan })}>改名</button>
                )}
              </header>
              {conflict && <p className="cv-error">可靠来源报告冲突，请核对凭据和来源。</p>}
              {edit?.kind === 'rename' && edit.plan.id === plan.id && editor(edit)}
              <QuotaReading quota={plan.quota} />
              <details className="border-t border-line pt-2">
                <summary className="cursor-pointer text-sm font-medium">凭据与使用方（{plan.members.length}）</summary>
                <ul className="mt-2 space-y-3">
                  {plan.members.map((member) => (
                    <li key={member.credential_id} className="space-y-2 rounded-lg border border-line p-3">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <code className="min-w-0 break-all text-sm">{member.credential_id}</code>
                        {(confirmed || plans.some(hasConfirmedPlan)) && (
                          <button type="button" className="cv-btn" disabled={busy !== null || !!edit} onClick={() => setEdit({ kind: 'move', from: plan, member })}>
                            调整归属
                          </button>
                        )}
                      </div>
                      {edit?.kind === 'move' && edit.member.credential_id === member.credential_id && editor(edit)}
                      <QuotaReading quota={member.quota} member />
                      {member.uses?.length ? (
                        <ul className="space-y-1 text-sm">
                          {member.uses.map((use, index) => (
                            <li key={index} className="break-words">
                              <b>{use.node}</b> · {use.role}
                              <p className="text-inkMuted">{binding(use)}</p>
                            </li>
                          ))}
                        </ul>
                      ) : <p className="text-sm text-inkMuted">暂无设备或角色上报使用此凭据</p>}
                    </li>
                  ))}
                </ul>
              </details>
            </article>
          )
        })}
      </div>
    </section>
  )
}
