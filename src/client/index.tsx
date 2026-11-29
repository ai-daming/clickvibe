import type { ClientContext } from '@deepseek-ai/dsh-client-runtime/client'
import type {} from '@deepseek-ai/dsh-client-ui-conversation/client'
import type { LayoutController } from '@deepseek-ai/dsh-client-ui-layout/client'
import type { SidebarFooterActionOwnerProps } from '@deepseek-ai/dsh-client-ui-sidebar/client'
import { readDshWorkspaces, setClientContext } from './dsh-bridge.ts'
import { isPanelOpen, openComposerWithSeed, PANEL_ID, setPanelOpen, usePanelState } from './panel-state.ts'
import { installStyles } from './styles.ts'
import { OccupiedPanel } from './views/occupied-panel.tsx'

export type _SlotLoaders = [typeof LayoutController, SidebarFooterActionOwnerProps]

export const name = 'clickvibe-client'
export const inject = ['slots']

function SidebarToggleButton(props: { wide: boolean }) {
  const snap = usePanelState()
  return (
    <button
      type="button"
      className="cv-toggle"
      title="ClickVibe 2.0 事项与异步交付面板"
      onClick={() => setPanelOpen(!isPanelOpen())}
    >
      <span>{props.wide ? 'ClickVibe' : 'CV'}</span>
      {snap.pendingDecisionCount > 0 ? <span className="cv-toggle-badge">{snap.pendingDecisionCount}</span> : null}
    </button>
  )
}

function ComposerWishButton(props: { input?: { readonly draft?: string } }) {
  return (
    <button
      type="button"
      className="cv-composer-trigger"
      title="把当前想法沉淀为 ClickVibe 事项或 GitHub Issue"
      onClick={() => {
        const { activeWorkspace } = readDshWorkspaces()
        openComposerWithSeed({
          prompt: props.input?.draft?.trim() || undefined,
          workspace: activeWorkspace?.path,
        })
      }}
    >
      ✦ 发起事项
    </button>
  )
}

export function apply(ctx: ClientContext): void {
  const slots = ctx.get('slots')
  if (slots === undefined) return
  setClientContext(ctx)

  ctx.effect(() => {
    const disposers: Array<() => void> = [installStyles()]

    disposers.push(
      slots.inject('conversation.input.left', () =>
        slots.register({ name: 'conversation.input.left', id: `${PANEL_ID}-composer-wish`, order: 20 }, (props) => (
          <ComposerWishButton input={props.input} />
        )),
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
      setClientContext(null)
    }
  }, 'clickvibe-v2: native DSH styles, composer trigger, occupied panel, and sidebar toggle')
}
