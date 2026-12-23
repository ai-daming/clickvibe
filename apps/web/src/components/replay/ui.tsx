import type { ReactNode } from 'react'
import type { OpsLocateTarget } from '../ops/contracts'

// Small presentational primitives shared by the replay sections. They are
// intentionally dumb: no data fetching, no scope decisions, no raw HTML.

export function Badge({
  children,
  tone,
}: {
  children: ReactNode
  tone?: 'ok' | 'off' | 'warn' | 'info'
}) {
  const cls =
    tone === 'ok'
      ? 'bg-ok/10 text-ok'
      : tone === 'off'
        ? 'bg-danger/10 text-danger'
        : tone === 'warn'
          ? 'bg-accentSoft text-accent'
          : tone === 'info'
            ? 'bg-surface text-inkMuted ring-1 ring-line'
            : 'bg-surface text-inkMuted ring-1 ring-line'
  return <span className={`rounded-full px-2 py-0.5 text-xs ${cls}`}>{children}</span>
}

export function Kv({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="text-xs">
      <span className="text-inkMuted">{label}：</span>
      <span className="break-words">{children}</span>
    </div>
  )
}

export function Note({
  tone,
  children,
  testId,
}: {
  tone?: 'warn' | 'danger' | 'muted'
  children: ReactNode
  testId?: string
}) {
  const cls =
    tone === 'danger'
      ? 'bg-danger/10 text-danger'
      : tone === 'warn'
        ? 'bg-accentSoft text-accent'
        : 'bg-surface text-inkMuted ring-1 ring-line'
  return (
    <div role="note" data-testid={testId} className={`rounded-lg px-3 py-2 text-xs ${cls}`}>
      {children}
    </div>
  )
}

export function LocateBtn({
  label,
  title,
  target,
  onLocate,
}: {
  label: string
  title?: string
  target: OpsLocateTarget
  onLocate?: (target: OpsLocateTarget) => void
}) {
  if (!onLocate) return null
  return (
    <button
      type="button"
      title={title}
      onClick={() => onLocate(target)}
      className="rounded border border-line px-2 py-0.5 text-xs hover:text-ink"
    >
      {label}
    </button>
  )
}

/** Only an https link with no userinfo credentials becomes clickable. */
export function safeHref(url: string | undefined): string | undefined {
  if (!url || !url.startsWith('https://') || /\s/.test(url)) return undefined
  const rest = url.slice('https://'.length)
  const authority = rest.split('/')[0]
  if (!authority || authority.includes('@')) return undefined
  return url
}
