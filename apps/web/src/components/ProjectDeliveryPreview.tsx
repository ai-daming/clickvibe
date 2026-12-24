import { useEffect, useState } from 'react'
import { FlaskConical, Lock, TriangleAlert } from 'lucide-react'
import { apiGet } from '../api/client'
import type { ApprovalPreviewView, Item } from '../api/types'

// Candidate delivery-rule preview (#847). A trial computation only: it
// reuses the Server's own delivery judgment for one verifiable candidate,
// never writes configuration, never mutates the candidate or any approval,
// and never stands in for the effective rule above it. The console has no
// rule-save capability in this version — delivery rules come from the
// Server's startup configuration — so this component renders that
// documented limitation and the existing management entry instead of a
// write switch.
interface Props {
  project: string
  /** The candidate to preview; absent or lacking a head means nothing to compute. */
  candidate?: Item
}

const MODE_LABEL: Record<ApprovalPreviewView['mode'], string> = {
  manual: '全部人工',
  branch: '按规则：目标分支受保护',
  paths: '按规则：命中受保护路径',
  auto: '自动：此候选无需人工审批',
  unknown: '无法试算',
}

const short = (value: string) => <code className="rounded bg-surface px-1">{value.slice(0, 12)}</code>

export default function ProjectDeliveryPreview({ project, candidate }: Props) {
  const head = typeof candidate?.pr?.head === 'string' ? candidate.pr.head : ''
  const base = typeof candidate?.pr?.base === 'string' ? candidate.pr.base : ''
  const issue = candidate?.issue?.id ?? ''
  const [preview, setPreview] = useState<ApprovalPreviewView | null>(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)

  useEffect(() => {
    if (!project || !head || !base) return
    let current = true
    setLoading(true)
    setError('')
    apiGet<ApprovalPreviewView>(
      `/api/approval/preview?project=${encodeURIComponent(project)}&head=${encodeURIComponent(head)}&base=${encodeURIComponent(base)}`,
    )
      .then((data) => {
        if (!current) return
        // A preview bound to another candidate never stands in for this one.
        if (data.head && data.head !== head) return
        setPreview(data)
        setLoading(false)
      })
      .catch((err) => {
        if (!current) return
        setPreview(null)
        setError(err instanceof Error ? err.message : '请求失败')
        setLoading(false)
      })
    return () => {
      current = false
    }
  }, [project, head, base])

  const computable = !!(project && head && base)
  return (
    <section
      aria-label={`交付规则试算：${project || '未知'}`}
      data-testid="project-preview"
      className="space-y-3 text-xs"
    >
      <div className="rounded-lg border border-line bg-surface px-3 py-3">
        <div className="flex flex-wrap items-center gap-1.5 text-sm font-medium">
          <FlaskConical size={15} aria-hidden="true" className="text-accent" />
          <span>候选试算</span>
          <span data-testid="project-preview-scope" className="text-xs font-normal text-inkMuted">
            试算结果，不是生效值
          </span>
        </div>
        {!computable ? (
          <p data-testid="project-preview-empty" className="mt-1.5 break-words leading-5 text-inkMuted">
            当前没有可试算的候选（需要项目内一个带候选提交与基线的工单）。生效规则以上方「生效规则」为准。
          </p>
        ) : (
          <>
            <p className="mt-1.5 break-words text-inkMuted">
              候选 {short(head)} · 基线 {short(base)}
              {issue ? ` · Issue #${issue}` : ''}
            </p>
            {loading && !preview && (
              <p role="status" data-testid="project-preview-loading" className="mt-1.5 text-inkMuted">
                正在按现有交付判断试算…
              </p>
            )}
            {error && (
              <p role="alert" data-testid="project-preview-error" className="mt-1.5 break-words text-danger">
                试算读取失败：{error}。未得到结果前不推断为自动合并。
              </p>
            )}
            {preview && (
              <div data-testid="project-preview-result" className="mt-1.5 space-y-1">
                <p className="break-words font-medium text-ink">
                  <span data-testid="project-preview-mode">{MODE_LABEL[preview.mode] ?? preview.mode}</span>
                  {preview.branch_wide ? '（整份业务改动门禁）' : ''}
                </p>
                {preview.reason && (
                  <p className="break-words leading-5 text-ink">
                    {preview.mode === 'unknown' ? '试算未得出结论：' : '试算依据：'}
                    {preview.reason}
                  </p>
                )}
                {preview.error && (
                  <p
                    role="alert"
                    data-testid="project-preview-unknown"
                    className="break-words leading-5 text-danger"
                  >
                    <TriangleAlert size={13} aria-hidden="true" className="mr-1 inline" />
                    {preview.error}。数据不足时不推断为自动合并，请以实际交付为准。
                  </p>
                )}
                {preview.protected_paths_hit && preview.protected_paths_hit.length > 0 && (
                  <p className="break-all leading-5 text-inkMuted">
                    命中受保护路径：{preview.protected_paths_hit.join('、')}
                  </p>
                )}
                <p className="break-words leading-5 text-inkMuted">
                  试算只读配置与候选，不写配置、不改变当前候选或审批结果；实际生效值以「生效规则」为准。
                </p>
              </div>
            )}
          </>
        )}
      </div>
      <div
        data-testid="project-preview-limit"
        className="flex items-start gap-2 rounded-lg bg-surfaceRaised px-3 py-2 text-inkMuted"
      >
        <Lock size={15} aria-hidden="true" className="mt-0.5 shrink-0" />
        <div className="min-w-0 space-y-1">
          <div className="font-medium text-ink">当前版本不支持在控制台保存交付规则</div>
          <p className="break-words leading-5">
            交付规则来自 Server 的启动配置（server.json）的 manual、protected_branches 与
            protected_paths，控制台没有可安全写入该配置并回读的入口。修改规则请使用现有管理入口：编辑
            server.json 中对应项目的交付设置（保留其他设置），然后重启 Server 使配置生效。
          </p>
          <p className="break-words leading-5">
            重启后请回到本页「刷新项目资料」核对实际生效值；修改设置不能代替人工批准或绕开必需检查。
          </p>
        </div>
      </div>
    </section>
  )
}
