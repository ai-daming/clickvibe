import { useState } from 'react'
import type { OpsViewProps } from './contracts'
import OpsQuotaPlans from './OpsQuotaPlans'
import OpsUsage from './OpsUsage'

export default function OpsModelUsage(props: OpsViewProps) {
  // Existing routes and one-shot locates open the original usage query.
  const [showQuota, setShowQuota] = useState(false)
  const [openedQuota, setOpenedQuota] = useState(false)
  return (
    <div className="min-w-0 space-y-4">
      <nav aria-label="模型用量视图" className="flex flex-wrap gap-2">
        <button
          type="button"
          className={showQuota ? 'cv-btn cv-btn-primary' : 'cv-btn'}
          aria-pressed={showQuota}
          onClick={() => {
            setOpenedQuota(true)
            setShowQuota(true)
          }}
        >
          运行与额度
        </button>
        <button
          type="button"
          className={showQuota ? 'cv-btn' : 'cv-btn cv-btn-primary'}
          aria-pressed={!showQuota}
          onClick={() => setShowQuota(false)}
        >
          用量明细
        </button>
      </nav>
      {openedQuota && (
        <div hidden={!showQuota}>
          <OpsQuotaPlans />
        </div>
      )}
      <div hidden={showQuota}>
        <OpsUsage {...props} />
      </div>
    </div>
  )
}
