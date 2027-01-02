import { useState } from 'react'
import type { OpsViewProps } from './contracts'
import OpsQuotaPlans from './OpsQuotaPlans'
import OpsRuntimeUsage from './OpsRuntimeUsage'
import OpsUsage from './OpsUsage'
import type { CredentialSelectionView } from './usageRuntimeContract'

export default function OpsModelUsage(props: OpsViewProps) {
  // Existing routes and one-shot locates open the original usage query.
  const [showRuntime, setShowRuntime] = useState(false)
  const [openedRuntime, setOpenedRuntime] = useState(false)
  const [evidence, setEvidence] = useState<CredentialSelectionView[]>([])
  const scope = evidence[0]
  return (
    <div className="min-w-0 space-y-4">
      <nav aria-label="模型用量视图" className="flex flex-wrap gap-2">
        <button
          type="button"
          className={showRuntime ? 'cv-btn cv-btn-primary' : 'cv-btn'}
          aria-pressed={showRuntime}
          onClick={() => {
            setOpenedRuntime(true)
            setShowRuntime(true)
          }}
        >
          运行与额度
        </button>
        <button
          type="button"
          className={showRuntime ? 'cv-btn' : 'cv-btn cv-btn-primary'}
          aria-pressed={!showRuntime}
          onClick={() => { setEvidence([]); setShowRuntime(false) }}
        >
          用量明细
        </button>
      </nav>
      {openedRuntime && (
        <div hidden={!showRuntime} className="space-y-4">
          <OpsRuntimeUsage {...props} onEvidence={(attempts) => { setEvidence(attempts); setShowRuntime(false) }} />
          <OpsQuotaPlans />
        </div>
      )}
      <div hidden={showRuntime || Boolean(scope)}>
        <OpsUsage {...props} />
      </div>
      {!showRuntime && scope && (
        <>
          <button type="button" className="cv-btn" onClick={() => setEvidence([])}>返回原用量查询</button>
          <OpsUsage
            {...props}
            project={scope.project ?? ''}
            lockedProject
            evidence={evidence}
            initialLocate={{
              project: scope.project,
              issue: scope.issue,
              channel: scope.record_channel,
              conversation: scope.record_conversation,
              agent: scope.source === 'team' ? scope.launch.member : undefined,
              role: scope.source === 'intake' ? 'intake' : undefined,
            }}
          />
        </>
      )}
    </div>
  )
}
