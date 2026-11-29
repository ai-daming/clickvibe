import { useEffect, useState } from 'react'
import type { DecisionPackage } from '../types.ts'

interface DecisionCardProps {
  wishId: string
  pkg: DecisionPackage
  editable: boolean
  busy: boolean
  onSubmit: (answers: Record<string, string>) => Promise<void>
}

export function DecisionCard(props: DecisionCardProps) {
  const { pkg, editable, busy } = props
  const [answers, setAnswers] = useState<Record<string, string>>({})

  useEffect(() => {
    const initial: Record<string, string> = {}
    for (const q of pkg.questions) {
      if (q.answer) {
        initial[q.id] = q.answer
      }
    }
    setAnswers(initial)
  }, [props.wishId, pkg.revision, pkg.questions])

  const allAnswered = pkg.questions.length > 0 && pkg.questions.every((q) => (answers[q.id] ?? '').trim().length > 0)
  const hasAnyRecommended = pkg.questions.some((q) => Boolean(q.recommended))

  function applyRecommendedAll() {
    const next: Record<string, string> = { ...answers }
    for (const q of pkg.questions) {
      if (q.recommended) next[q.id] = q.recommended
      else if (q.options.length > 0 && !next[q.id]) next[q.id] = q.options[0]
    }
    setAnswers(next)
  }

  return (
    <section className={editable ? 'cv-card cv-card-highlight' : 'cv-card'}>
      <div className="cv-card-head">
        <span className="cv-section-title">
          {editable ? `决策包 R${pkg.revision} · 需要你拍板` : `已拍板决策包 R${pkg.revision}`}
        </span>
        {editable && hasAnyRecommended ? (
          <button type="button" className="cv-btn cv-btn-sm" disabled={busy} onClick={applyRecommendedAll}>
            全部采用推荐
          </button>
        ) : null}
      </div>

      {pkg.summary ? <div className="cv-question-body">{pkg.summary}</div> : null}

      {pkg.derivedDecisions && pkg.derivedDecisions.length > 0 ? (
        <details className="cv-details">
          <summary>Planner 已自行推导 ({pkg.derivedDecisions.length})</summary>
          <ul className="cv-ul">
            {pkg.derivedDecisions.map((item, idx) => (
              <li key={idx}>{item}</li>
            ))}
          </ul>
        </details>
      ) : null}

      {pkg.investigationNotes ? (
        <details className="cv-details">
          <summary>现场调研笔记</summary>
          <div className="cv-question-body" style={{ whiteSpace: 'pre-wrap' }}>
            {pkg.investigationNotes}
          </div>
        </details>
      ) : null}

      {pkg.questions.map((q, idx) => {
        const value = answers[q.id] ?? ''
        const isCustom = value !== '' && !q.options.includes(value)

        return (
          <div key={q.id} className="cv-question">
            <div className="cv-question-title">
              {idx + 1}. {q.title}
            </div>
            {q.question ? <div className="cv-question-body">{q.question}</div> : null}

            {editable ? (
              <>
                {q.options.length > 0 ? (
                  <div className="cv-option-list">
                    {q.options.map((opt) => {
                      const selected = value === opt
                      const isRec = q.recommended === opt
                      return (
                        <button
                          key={opt}
                          type="button"
                          className="cv-option-btn"
                          data-selected={selected ? 'true' : 'false'}
                          disabled={busy}
                          onClick={() => setAnswers((prev) => ({ ...prev, [q.id]: opt }))}
                        >
                          <span>{opt}</span>
                          {isRec ? <span className="cv-pill cv-pill-business">推荐</span> : null}
                        </button>
                      )
                    })}
                  </div>
                ) : null}

                <input
                  className="cv-input"
                  disabled={busy}
                  placeholder={
                    q.options.length > 0
                      ? '或输入自定义决定 / 补充约束…'
                      : q.recommended
                        ? `推荐：${q.recommended}`
                        : '输入你的决定…'
                  }
                  value={isCustom || q.options.length === 0 ? value : ''}
                  onChange={(e) => setAnswers((prev) => ({ ...prev, [q.id]: e.target.value }))}
                />
              </>
            ) : (
              <div className="cv-hint">
                已拍板：<strong>{q.answer || '（未填写）'}</strong>
              </div>
            )}
          </div>
        )
      })}

      {editable ? (
        <div className="cv-row" style={{ justifyContent: 'flex-end', marginTop: 2 }}>
          <button
            type="button"
            className="cv-btn cv-btn-primary"
            disabled={busy || !allAnswered}
            onClick={() => void props.onSubmit(answers)}
          >
            {busy ? '正在锁定契约…' : '确认拍板并锁定契约'}
          </button>
        </div>
      ) : null}
    </section>
  )
}
