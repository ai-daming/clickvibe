import { useState } from 'react'
import Logo from './components/Logo'
import NavTabs, { type View } from './components/NavTabs'

// App is the transitional shell scaffolded in #626. The two views are
// placeholders; the requirement workspace and the operations views land in
// their own follow-up issues.
export default function App() {
  const [view, setView] = useState<View>('workspace')
  return (
    <div className="mx-auto flex min-h-screen max-w-5xl flex-col">
      <header className="flex items-center gap-3 border-b border-line px-4 py-3">
        <Logo className="h-8 w-8" />
        <div className="flex flex-col">
          <span className="text-sm font-semibold">ClickVibe</span>
          <span className="text-xs text-inkMuted">需求工作台</span>
        </div>
        <nav aria-label="主导航" className="ml-auto">
          <NavTabs view={view} onChange={setView} />
        </nav>
      </header>
      <main className="flex-1 px-4 py-6">
        {view === 'workspace' ? (
          <section aria-label="需求工作台">
            <p className="text-inkMuted">需求工作台正在建设中，当前版本请使用旧版控制台。</p>
          </section>
        ) : (
          <section aria-label="运维与观察">
            <p className="text-inkMuted">运维与观察正在建设中，当前版本请使用旧版控制台。</p>
          </section>
        )}
      </main>
    </div>
  )
}
