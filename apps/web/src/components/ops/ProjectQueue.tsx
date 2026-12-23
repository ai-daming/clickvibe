import type { ReactNode } from 'react'
import {
  ChevronDown,
  FileText,
  GitBranch,
  GitMerge,
  Layers,
  ShieldCheck,
  SlidersHorizontal,
  TriangleAlert,
} from 'lucide-react'
import type { ProjectStatusView } from '../../api/types'

function repositoryLabel(kind: string) {
  if (kind === 'local') return '本地仓库'
  if (kind === 'github') return 'GitHub'
  return kind || '类型未知'
}

// System overview keeps the policies visible for side-by-side comparison.
export function RuntimeProjectCard({ project, children }: { project: ProjectStatusView; children: ReactNode }) {
  const { name, base, kind, manual, require_spec, queue, queue_error } = project
  return (
    <article
      aria-label={name}
      data-testid="runtime-project"
      className="min-w-0 overflow-hidden rounded-xl border border-line bg-surfaceRaised"
    >
      <div className="flex flex-wrap items-center justify-between gap-2 px-4 pt-4">
        <div className="flex min-w-0 items-center gap-2.5">
          <span className="grid h-9 w-9 shrink-0 place-items-center rounded-[10px] bg-accentSoft text-accent">
            <Layers size={19} strokeWidth={1.75} aria-hidden="true" />
          </span>
          <div className="min-w-0">
            <h4 className="break-all text-[15px] font-semibold leading-5">{name}</h4>
            <span className="block text-xs leading-[18px] text-inkMuted">{repositoryLabel(kind)}</span>
          </div>
        </div>
        <code
          title={`目标分支：${base || '未知'}`}
          className="inline-flex min-w-0 items-center gap-1 rounded-md bg-surface px-2 py-1 text-xs text-inkMuted"
        >
          <GitBranch size={13} aria-hidden="true" />
          <span className="sr-only">目标分支：</span>
          <span className="break-all">{base || '未知'}</span>
        </code>
      </div>
      <div className="flex flex-wrap gap-x-4 gap-y-2 px-4 py-3.5 text-xs">
        <span className={`flex items-center gap-1.5 ${manual ? 'text-accent' : 'text-inkMuted'}`}>
          <ShieldCheck size={15} aria-hidden="true" />
          {manual ? '需人工审批' : '无需人工审批'}
        </span>
        <span className={`flex items-center gap-1.5 ${require_spec ? 'text-accent' : 'text-inkMuted'}`}>
          <FileText size={15} aria-hidden="true" />
          {require_spec ? '需实施说明' : '无需实施说明'}
        </span>
      </div>
      <div className="flex flex-wrap items-center justify-between gap-2 border-t border-line bg-surface px-4 py-2.5 text-xs">
        <span className="flex items-center gap-1.5 font-medium">
          <GitMerge size={14} aria-hidden="true" /> 合并队列
        </span>
        {queue_error ? (
          <span className="flex items-center gap-1 text-danger">
            <TriangleAlert size={14} aria-hidden="true" /> 合并队列暂不可用
          </span>
        ) : queue.length ? (
          <span className="font-medium tabular-nums text-accent">{queue.length} 张工单</span>
        ) : (
          <span className="text-inkMuted">暂无排队工单</span>
        )}
      </div>
      {!queue_error && queue.length > 0 && <div className="space-y-2 p-3">{children}</div>}
    </article>
  )
}

function QueueRules({ project }: { project: ProjectStatusView }) {
  const rules = [
    ['项目', project.name],
    ['类型', repositoryLabel(project.kind)],
    ['人工审批', project.manual ? '需要审批' : '无需审批'],
    ['实施说明', project.require_spec ? '必须提供' : '无需提供'],
  ]
  return (
    <details className="group border-b border-line">
      <summary className="flex cursor-pointer list-none items-center gap-2 px-4 py-3.5 text-[13px] text-inkMuted hover:bg-surface sm:px-5 [&::-webkit-details-marker]:hidden">
        <GitBranch size={16} />
        <span className="shrink-0">目标分支</span>
        <code className="min-w-0 break-all rounded bg-accentSoft px-1.5 py-0.5 text-accent">
          {project.base || '未知'}
        </code>
        <span className="ml-auto flex shrink-0 items-center gap-1.5 text-ink">
          <SlidersHorizontal size={14} /> 合并规则
          <ChevronDown size={15} className="text-inkMuted group-open:rotate-180" />
        </span>
      </summary>
      <dl className="grid grid-cols-2 gap-4 border-t border-line bg-surface px-5 py-4 sm:grid-cols-4">
        {rules.map(([label, value]) => (
          <div key={label}>
            <dt className="text-xs text-inkMuted">{label}</dt>
            <dd className="mt-1 break-all text-sm font-medium">{value}</dd>
          </div>
        ))}
      </dl>
    </details>
  )
}

function EmptyQueue() {
  return (
    <div className="flex flex-col items-center px-5 py-14 text-center sm:py-20">
      <div aria-hidden="true" className="relative mb-5 grid h-16 w-48 place-items-center text-accent">
        <svg className="absolute inset-0" viewBox="0 0 192 64" fill="none" stroke="#b3c6fb" strokeWidth="1.5">
          <path d="M8 17h22c18 0 18 15 34 15h64c16 0 16-15 34-15h22" />
          <path d="M8 47h22c18 0 18-15 34-15h64c16 0 16 15 34 15h22" strokeDasharray="3 4" />
          <g fill="white">
            <circle cx="8" cy="17" r="3.5" />
            <circle cx="184" cy="17" r="3.5" />
            <circle cx="8" cy="47" r="3.5" />
            <circle cx="184" cy="47" r="3.5" />
          </g>
        </svg>
        <span className="relative rounded-2xl border border-blue-100 bg-white p-3 shadow-[0_4px_14px_#315edf16] ring-[5px] ring-blue-50">
          <GitMerge size={27} strokeWidth={1.8} />
        </span>
      </div>
      <h3 className="text-base font-semibold">暂无待合并工单</h3>
      <p className="mt-2 text-sm leading-6 text-inkMuted">工单进入队列后，可以在这里查看合并顺序和等待原因。</p>
    </div>
  )
}

export default function ProjectQueue({ project, children }: { project?: ProjectStatusView; children: ReactNode }) {
  return (
    <div className="overflow-hidden rounded-xl border border-line bg-surfaceRaised">
      {project && <QueueRules project={project} />}
      {!project || project.queue_error ? (
        <p role="alert" className="flex items-center justify-center gap-2 px-4 py-12 text-sm text-danger">
          <TriangleAlert size={16} /> 合并队列暂不可用，请稍后刷新。
        </p>
      ) : project.queue.length === 0 ? (
        <EmptyQueue />
      ) : (
        <div className="divide-y divide-line [&>div]:rounded-none [&>div]:bg-transparent [&>div]:p-5 [&>div]:text-sm">
          {children}
        </div>
      )}
    </div>
  )
}
