export function Kv({ label, value }: { label: string; value: string }) {
  return (
    <div className="text-sm">
      <span className="text-inkMuted">{label}：</span>
      <span className="break-words">{value}</span>
    </div>
  )
}

export function Badge({ children, tone }: { children: string; tone?: 'ok' | 'off' | 'warn' }) {
  const cls =
    tone === 'ok'
      ? 'bg-ok/10 text-ok'
      : tone === 'off'
        ? 'bg-danger/10 text-danger'
        : tone === 'warn'
          ? 'bg-accentSoft text-accent'
          : 'bg-surface text-inkMuted ring-1 ring-line'
  return <span className={`rounded-full px-2 py-0.5 text-xs ${cls}`}>{children}</span>
}
