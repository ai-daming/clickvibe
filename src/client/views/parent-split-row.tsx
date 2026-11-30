import React from 'react'
import type { DraftItem } from '../sub-issues-draft.ts'

/**
 * One editable draft row (#199). Dependency inputs keep RAW editable strings
 * so commas and partially typed values survive every keystroke; parsed values
 * are derived for validation/display only — the server always receives typed
 * distinct numbers/refs from the reviewed draft. Malformed numeric fragments
 * surface as visible validation and block submission.
 */
export function ParentSplitRow(props: {
  index: number
  item: DraftItem
  onChange: (next: DraftItem) => void
  onRemove: () => void
  onMalformed: (malformed: boolean) => void
  disabled: boolean
}) {
  const { item, onChange, onRemove, onMalformed, disabled } = props
  const [rawDeps, setRawDeps] = React.useState(() => item.depends_on.join(', '))
  const [rawRefs, setRawRefs] = React.useState(() => item.depends_on_refs.join(', '))
  const parsedDeps = parseRawNumbers(rawDeps)
  const malformedDeps = rawDeps.trim() !== '' && parsedDeps.invalid.length > 0
  React.useEffect(() => {
    onMalformed(malformedDeps)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [malformedDeps])
  const syncDeps = (raw: string) => {
    setRawDeps(raw)
    const parsed = parseRawNumbers(raw)
    if (!parsed.invalid.length) onChange({ ...item, depends_on: parsed.values })
  }
  const syncRefs = (raw: string) => {
    setRawRefs(raw)
    onChange({ ...item, depends_on_refs: parseRawRefs(raw) })
  }
  return (
    <div className="cv-task-item">
      <div className="cv-task-head">
        <span className="cv-mono">{item.ref || `#${props.index + 1}`}</span>
        <button type="button" className="cv-icon-btn" onClick={onRemove} disabled={disabled} aria-label="移除该条">
          ✕
        </button>
      </div>
      <input
        aria-label={`条目 ${item.ref} 标题`}
        placeholder="Sub-Issue 标题"
        value={item.title}
        disabled={disabled}
        onChange={(ev) => onChange({ ...item, title: ev.target.value })}
      />
      <textarea
        aria-label={`条目 ${item.ref} 描述`}
        placeholder="描述 / 验收标准"
        value={item.body}
        disabled={disabled}
        rows={2}
        onChange={(ev) => onChange({ ...item, body: ev.target.value })}
      />
      <div className="cv-wish-meta">
        <input
          className="cv-mono"
          aria-label={`条目 ${item.ref} 已知依赖编号`}
          placeholder="依赖 #（逗号分隔，如 201, 202）"
          value={rawDeps}
          disabled={disabled}
          onChange={(ev) => syncDeps(ev.target.value)}
        />
        <input
          className="cv-mono"
          aria-label={`条目 ${item.ref} 批内依赖引用`}
          placeholder="依赖 ref（逗号分隔，批内稳定引用）"
          value={rawRefs}
          disabled={disabled}
          onChange={(ev) => syncRefs(ev.target.value)}
        />
      </div>
      {malformedDeps ? (
        <div className="cv-hint">依赖编号含非数字片段：{parsedDeps.invalid.join('、')}（提交前需修正）</div>
      ) : null}
    </div>
  )
}

/** Lenient number-list parsing for the raw input: valid ints + named invalid fragments. */
function parseRawNumbers(raw: string): { values: number[]; invalid: string[] } {
  const values: number[] = []
  const invalid: string[] = []
  for (const token of raw.split(/[,,\s]+/)) {
    const t = token.trim().replace(/^#/, '')
    if (t === '') continue
    const n = Number(t)
    if (Number.isInteger(n) && n > 0) values.push(n)
    else invalid.push(t)
  }
  return { values: [...new Set(values)], invalid }
}

function parseRawRefs(raw: string): string[] {
  return [
    ...new Set(
      raw
        .split(',')
        .map((s) => s.trim())
        .filter(Boolean),
    ),
  ]
}
