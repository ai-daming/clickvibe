import { useCallback, useEffect, useState } from 'react'
import { FileText, Users } from 'lucide-react'
import { listSnippets, type PromptSnippet } from '../api/team'
import IdentitySettings from './teamConfig/IdentitySettings'
import SnippetLibrary from './teamConfig/SnippetLibrary'

// Issue #1087 (Wave 2, shell slice): the 团队与规范 entry hosts two sub-tabs:
// 成员身份与提示词 (IdentitySettings) and 全局规范片段库 (SnippetLibrary).
//
// The shell owns the shared snippets list read (loading / error / retry).
// Both children stay mounted after their first visit — switching tabs only
// hides the inactive panel — so per-tab unsaved edits (drafts) survive
// switches. After a confirmed snippet create/edit/delete the shell updates
// the canonical snippets array immediately, so the identity tab's preview
// sees the fresh list without dropping its own drafts.

type TeamTab = 'identities' | 'snippets'

const TEAM_TABS: { id: TeamTab; label: string }[] = [
  { id: 'identities', label: '成员身份与提示词' },
  { id: 'snippets', label: '全局规范片段库' },
]

export default function TeamArea() {
  const [tab, setTab] = useState<TeamTab>('identities')
  const [visited, setVisited] = useState<Record<TeamTab, boolean>>({
    identities: true,
    snippets: false,
  })
  const [snippets, setSnippets] = useState<PromptSnippet[]>([])
  const [snippetsReady, setSnippetsReady] = useState(false)
  const [loadError, setLoadError] = useState<string | null>(null)
  const [reloading, setReloading] = useState(false)

  const loadSnippets = useCallback(async () => {
    setReloading(true)
    try {
      const res = await listSnippets()
      setSnippets(res.snippets)
      setSnippetsReady(true)
      setLoadError(null)
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : '加载失败，请稍后重试')
    } finally {
      setReloading(false)
    }
  }, [])

  useEffect(() => {
    void loadSnippets()
  }, [loadSnippets])

  const selectTab = (next: TeamTab) => {
    setTab(next)
    setVisited((prev) => (prev[next] ? prev : { ...prev, [next]: true }))
  }

  const handleSnippetsChange = (next: PromptSnippet[]) => {
    setSnippets(next)
    setSnippetsReady(true)
  }

  const activeLabel = TEAM_TABS.find((t) => t.id === tab)?.label ?? ''

  return (
    <>
      <aside className="cv-side" aria-label="团队导航">
        <div className="cv-group">团队与规范</div>
        <div role="tablist" aria-label="团队与规范子视图" aria-orientation="vertical">
          {TEAM_TABS.map((t) => (
            <button
              key={t.id}
              role="tab"
              className="cv-link"
              aria-selected={tab === t.id}
              onClick={() => selectTab(t.id)}
            >
              {t.id === 'identities' ? <Users size={15} /> : <FileText size={15} />}
              {t.label}
            </button>
          ))}
        </div>
      </aside>
      <main aria-label="团队与规范" className="cv-main">
        <div className="cv-bar">
          <Users size={17} /> 团队与规范 <span>/</span>
          <b>{activeLabel}</b>
        </div>
        <div className="cv-page">
          {loadError && (
            <div role="alert" className="cv-error">
              全局规范片段库加载失败：{loadError}
              <button type="button" className="cv-btn ml-2 px-2 py-0.5 text-xs" onClick={loadSnippets} disabled={reloading}>
                重试
              </button>
            </div>
          )}
          {/* Both panels stay mounted after the first visit; `hidden` keeps
              the inactive one out of the a11y tree without unmounting it. */}
          <div hidden={tab !== 'identities'}>
            {visited.identities && (
              <IdentitySettings snippets={snippets} snippetsReady={snippetsReady} />
            )}
          </div>
          <div hidden={tab !== 'snippets'}>
            {visited.snippets && (
              <SnippetLibrary
                snippets={snippets}
                snippetsReady={snippetsReady}
                loadError={loadError}
                onSnippetsChange={handleSnippetsChange}
              />
            )}
          </div>
        </div>
      </main>
    </>
  )
}
