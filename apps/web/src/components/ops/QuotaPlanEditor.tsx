import { useState } from 'react'
import type { QuotaCommand, QuotaMember, QuotaPlan } from './quotaPlansApi'
import { tiers } from './QuotaReading'

export type QuotaEdit =
  | { kind: 'confirm' }
  | { kind: 'rename'; plan: QuotaPlan }
  | { kind: 'move'; member: QuotaMember; from: QuotaPlan }

export function hasConfirmedPlan(plan: QuotaPlan) {
  return plan.status === 'confirmed'
}

export function quotaPlanLabel(plan: QuotaPlan) {
  return plan.name || '未命名套餐'
}

const control = 'rounded-md border border-line bg-surface px-2 py-1 text-sm text-ink'

export default function QuotaPlanEditor({
  edit, plans, unconfirmed, onSave, onCancel,
}: {
  edit: QuotaEdit
  plans: QuotaPlan[]
  unconfirmed: QuotaMember[]
  onSave: (command: QuotaCommand) => void
  onCancel: () => void
}) {
  const [name, setName] = useState(edit.kind === 'rename' ? edit.plan.name ?? '' : '')
  const [ids, setIds] = useState<string[]>([])
  const [destination, setDestination] = useState('')
  const showName = edit.kind !== 'move' || destination === 'independent'
  const tooLong = showName && new TextEncoder().encode(name.trim()).length > 200
  const invalid = tooLong || (edit.kind === 'confirm' && (ids.length === 0 || ids.length > 64))
    || (edit.kind === 'move' && !destination)
  const title = edit.kind === 'confirm' ? '确认凭据归属' : edit.kind === 'rename' ? '修改套餐名称' : '调整凭据归属'
  const canMoveOut = edit.kind === 'move' && hasConfirmedPlan(edit.from)
  return (
    <form
      aria-label={title}
      className="space-y-3 rounded-lg border border-line bg-surface px-3 py-3 text-sm"
      onSubmit={(event) => {
        event.preventDefault()
        if (invalid) return
        if (edit.kind === 'confirm') onSave({ action: 'confirm', credential_ids: ids, name: name.trim() })
        else if (edit.kind === 'rename') onSave({ action: 'rename', plan_id: edit.plan.id, name: name.trim() })
        else if (destination === 'independent') {
          onSave({ action: 'move', credential_id: edit.member.credential_id, confirm: true, name: name.trim() })
        } else if (destination === 'unconfirmed') {
          onSave({ action: 'move', credential_id: edit.member.credential_id, confirm: false })
        } else {
          onSave({ action: 'move', credential_id: edit.member.credential_id, plan_id: destination })
        }
      }}
    >
      {edit.kind === 'confirm' && (
        <fieldset className="space-y-2">
          <legend className="font-semibold">选择待确认凭据</legend>
          <p className="text-inkMuted">选择一把确认为独立套餐，选择多把确认为共享套餐。确认只更新控制台里的归属。</p>
          {unconfirmed.map((member) => (
            <label key={member.credential_id} className="flex items-start gap-2 break-all">
              <input
                type="checkbox"
                className="mt-1"
                checked={ids.includes(member.credential_id)}
                onChange={(event) => {
                  const checked = event.currentTarget.checked
                  setIds((current) => checked ? [...current, member.credential_id] : current.filter((id) => id !== member.credential_id))
                }}
              />
              <span>
                <code>{member.credential_id}</code>
                {member.uses?.length > 0 && (
                  <span className="ml-2 text-inkMuted">
                    {[...new Set(member.uses.map((use) => `${use.node} / ${use.role}`))].join('、')}
                  </span>
                )}
              </span>
            </label>
          ))}
          {ids.length > 64 && <p role="alert">一次最多确认 64 把凭据。</p>}
        </fieldset>
      )}
      {edit.kind === 'move' && (
        <label className="flex flex-wrap items-center gap-2">
          调整到
          <select value={destination} onChange={(event) => setDestination(event.target.value)} className={`${control} max-w-full`}>
            <option value="">选择归属</option>
            {canMoveOut && <option value="unconfirmed">移出套餐，恢复待确认</option>}
            {canMoveOut && edit.from.members.length > 1 && <option value="independent">拆出为独立套餐</option>}
            {plans.filter((plan) => hasConfirmedPlan(plan) && plan.id !== edit.from.id).map((plan) => {
              const tier = tiers[plan.quota?.snapshot?.tier ?? '']
              return <option key={plan.id} value={plan.id}>移入 {quotaPlanLabel(plan)}{tier ? ` · ${tier}` : ''} · {plan.id}</option>
            })}
          </select>
        </label>
      )}
      {showName && (
        <label className="flex flex-wrap items-center gap-2">
          套餐名称（可选）
          <input value={name} onChange={(event) => setName(event.target.value)} className={`${control} max-w-full`} />
        </label>
      )}
      {tooLong && <p role="alert">套餐名称不能超过 200 字节。</p>}
      <div className="flex flex-wrap gap-2">
        <button type="submit" className="cv-btn cv-btn-primary" disabled={invalid}>
          {edit.kind === 'confirm' && ids.length > 1 ? '确认共享套餐' : edit.kind === 'confirm' ? '确认独立套餐' : '保存'}
        </button>
        <button type="button" className="cv-btn" onClick={onCancel}>取消</button>
      </div>
    </form>
  )
}
