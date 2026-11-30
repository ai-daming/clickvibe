import type { ClientContext } from '@deepseek-ai/dsh-client-runtime/client'
import type {} from '@deepseek-ai/dsh-client-ui-conversation/client'
import type { LayoutController } from '@deepseek-ai/dsh-client-ui-layout/client'
import type { SidebarFooterActionOwnerProps } from '@deepseek-ai/dsh-client-ui-sidebar/client'
import { setClientContext } from './dsh-bridge.ts'
import { getStoreState, subscribeStore } from './daemon-store.ts'
import { ComposerActions } from './composer-actions.tsx'
import { isPanelOpen, PANEL_ID, setPanelOpen, setPendingDecisionCount, usePanelState } from './panel-state.ts'
import { installStyles } from './styles.ts'
import { OccupiedPanel } from './views/occupied-panel.tsx'

export type _SlotLoaders = [typeof LayoutController, SidebarFooterActionOwnerProps]

export const name = 'clickvibe-client'
export const inject = ['slots']

function SidebarToggleButton(props: { wide: boolean }) {
  const snap = usePanelState()
  const label =
    snap.pendingDecisionCount > 0 ? `ClickVibe 面板（${snap.pendingDecisionCount} 项需要我）` : 'ClickVibe 面板'
  return (
    <button type="button" className="cv-toggle" aria-label={label} onClick={() => setPanelOpen(!isPanelOpen())}>
      <span>{props.wide ? 'ClickVibe' : 'CV'}</span>
      {snap.pendingDecisionCount > 0 ? (
        <span className="cv-toggle-badge" aria-hidden="true">
          {snap.pendingDecisionCount}
        </span>
      ) : null}
    </button>
  )
}

function OpenPanelButton() {
  return (
    <button
      type="button"
      className="cv-composer-trigger"
      title="打开 ClickVibe Daemon 总览面板"
      onClick={() => setPanelOpen(true)}
    >
      ✦ 打开 ClickVibe
    </button>
  )
}

export function apply(ctx: ClientContext): void {
  const slots = ctx.get('slots')
  if (slots === undefined) return
  setClientContext(ctx)

  ctx.effect(() => {
    const disposers: Array<() => void> = [installStyles()]

    // Shared watcher for the whole plugin lifetime: the sidebar attention
    // badge stays accurate while the panel is closed. Badge count and the
    // Attention lane use the same store source (countAttention).
    disposers.push(
      subscribeStore(() => {
        setPendingDecisionCount(getStoreState().attentionCount.total)
      }),
    )
    setPendingDecisionCount(getStoreState().attentionCount.total)

    disposers.push(
      slots.inject('conversation.input.left', () =>
        slots.register(
          { name: 'conversation.input.left', id: `${PANEL_ID}-composer-wish`, order: 20 },
          (zone: { session: { sessionId: string }; input: { draft: string; draftRev: number } }) => (
            <>
              <OpenPanelButton />
              <ComposerActions
                key={zone.session.sessionId}
                zone={{
                  session: { sessionId: zone.session.sessionId },
                  input: { draft: zone.input.draft, draftRev: zone.input.draftRev },
                }}
              />
            </>
          ),
        ),
      ),
    )

    disposers.push(
      slots.inject('shell.overlay', () =>
        slots.register({ name: 'shell.overlay', id: PANEL_ID, order: 20 }, () => {
          const snap = usePanelState()
          if (!snap.open) return null
          return <OccupiedPanel />
        }),
      ),
    )

    disposers.push(
      slots.inject('sidebar.footer.action', () =>
        slots.register({ name: 'sidebar.footer.action', id: PANEL_ID, order: 20 }, (props: { wide: boolean }) => (
          <SidebarToggleButton wide={props.wide} />
        )),
      ),
    )

    return () => {
      for (const dispose of disposers) dispose()
      setPendingDecisionCount(0)
      setClientContext(null)
    }
  }, 'clickvibe-v2: native DSH styles, composer trigger + #195 alignment actions, occupied panel, and sidebar toggle')
}
