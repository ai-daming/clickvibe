import { Users } from 'lucide-react'

// Issue #1081: 团队与规范 is a reserved empty shell — the identity and
// snippet management forms arrive with C2a (issue tracker). It renders the
// same aside/main layout as the other entries so the console grid is
// unchanged, and it owns no state, fetches nothing and exposes no forms.
export default function TeamArea() {
  return (
    <>
      <aside className="cv-side" aria-label="团队导航">
        <div className="cv-group">团队与规范</div>
        <div className="cv-version">身份与规范管理将随后续版本上线</div>
      </aside>
      <main aria-label="团队与规范" className="cv-main">
        <div className="cv-bar">
          <Users size={17} /> 团队与规范
        </div>
        <div className="cv-page">
          <section className="rounded-lg border border-line bg-surfaceRaised p-4 text-sm text-inkMuted">
            <h2 className="mb-1 text-sm font-semibold text-ink">团队身份与规范片段</h2>
            <p>统一管理全局与各项目的成员身份、提示词与规范片段的入口正在建设中。</p>
          </section>
        </div>
      </main>
    </>
  )
}
