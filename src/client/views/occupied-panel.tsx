import React from 'react'
import { createPortal } from 'react-dom'
import { PANEL_MIN, resolveDesktopPanelWidth, resolvePanelLayout } from '../panel-layout.ts'
import { panelPrefs, setPanelOpen } from '../panel-state.ts'
import { DaemonOverview } from './daemon-overview.tsx'

/**
 * Anchors inside shell.overlay while portalling to document.body and pushing #root
 * via --cv-sidebar-width so ClickVibe sits cleanly beside the DSH conversation.
 */
export function OccupiedPanel() {
  const [portalHost, setPortalHost] = React.useState<HTMLDivElement | null>(null)
  const [viewportWidth, setViewportWidth] = React.useState(() => window.innerWidth)
  const [desktopWidth, setDesktopWidth] = React.useState(() =>
    resolveDesktopPanelWidth(window.innerWidth, panelPrefs.desktopWidth),
  )
  const layout = resolvePanelLayout(viewportWidth, desktopWidth)
  const layoutRef = React.useRef(layout)
  const dragRef = React.useRef<{ x: number; width: number } | null>(null)
  const dragFrameRef = React.useRef<number | null>(null)
  const pendingWidthRef = React.useRef<number | null>(null)

  React.useLayoutEffect(() => {
    const root = document.getElementById('root')
    if (!root) return

    const host = document.createElement('div')
    host.className = 'cv-panel-slot'
    document.body.appendChild(host)
    root.classList.add('cv-panel-host-open')
    setPortalHost(host)

    return () => {
      if (dragFrameRef.current !== null) cancelAnimationFrame(dragFrameRef.current)
      document.body.removeAttribute('data-cv-panel-dragging')
      root.classList.remove('cv-panel-host-open')
      document.documentElement.style.removeProperty('--cv-sidebar-width')
      host.remove()
    }
  }, [])

  React.useEffect(() => {
    let frame: number | null = null
    const onResize = () => {
      if (frame !== null) return
      frame = requestAnimationFrame(() => {
        frame = null
        setViewportWidth(window.innerWidth)
      })
    }
    window.addEventListener('resize', onResize)
    return () => {
      window.removeEventListener('resize', onResize)
      if (frame !== null) cancelAnimationFrame(frame)
    }
  }, [])

  React.useLayoutEffect(() => {
    layoutRef.current = layout
    if (!portalHost) return
    portalHost.toggleAttribute('data-cv-mobile', layout.mobile)
    portalHost.style.width = layout.mobile ? '100vw' : `${layout.panelWidth}px`
    document.documentElement.style.setProperty('--cv-sidebar-width', `${layout.pushWidth}px`)
  }, [layout.mobile, layout.panelWidth, layout.pushWidth, portalHost])

  const applyDragWidth = (width: number) => {
    if (!portalHost) return
    portalHost.style.width = `${width}px`
    document.documentElement.style.setProperty('--cv-sidebar-width', `${width}px`)
  }

  const scheduleDragWidth = (width: number) => {
    pendingWidthRef.current = width
    if (dragFrameRef.current !== null) return
    dragFrameRef.current = requestAnimationFrame(() => {
      dragFrameRef.current = null
      const pending = pendingWidthRef.current
      if (pending !== null) {
        pendingWidthRef.current = null
        applyDragWidth(pending)
      }
    })
  }

  const onPointerDown = (event: React.PointerEvent<HTMLDivElement>) => {
    event.preventDefault()
    event.currentTarget.setPointerCapture(event.pointerId)
    event.currentTarget.setAttribute('data-dragging', '')
    dragRef.current = { x: event.clientX, width: layoutRef.current.panelWidth }
    document.body.setAttribute('data-cv-panel-dragging', '')
  }

  const onPointerMove = (event: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current
    if (!drag || !event.currentTarget.hasPointerCapture(event.pointerId)) return
    scheduleDragWidth(resolveDesktopPanelWidth(window.innerWidth, drag.width - (event.clientX - drag.x)))
  }

  const finishDrag = (event: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current
    if (!drag || !event.currentTarget.hasPointerCapture(event.pointerId)) return
    const width =
      pendingWidthRef.current ?? resolveDesktopPanelWidth(window.innerWidth, drag.width - (event.clientX - drag.x))
    if (dragFrameRef.current !== null) {
      cancelAnimationFrame(dragFrameRef.current)
      dragFrameRef.current = null
    }
    pendingWidthRef.current = null
    applyDragWidth(width)
    event.currentTarget.releasePointerCapture(event.pointerId)
    event.currentTarget.removeAttribute('data-dragging')
    dragRef.current = null
    document.body.removeAttribute('data-cv-panel-dragging')
    panelPrefs.desktopWidth = width
    setDesktopWidth(width)
  }

  const onResizerKeyDown = (event: React.KeyboardEvent<HTMLDivElement>) => {
    const delta = event.key === 'ArrowLeft' ? 24 : event.key === 'ArrowRight' ? -24 : 0
    if (delta === 0) return
    event.preventDefault()
    const next = resolveDesktopPanelWidth(window.innerWidth, layoutRef.current.panelWidth + delta)
    panelPrefs.desktopWidth = next
    setDesktopWidth(next)
  }

  if (!portalHost) return null

  return createPortal(
    <>
      {!layout.mobile ? (
        <div
          className="cv-panel-resizer"
          role="separator"
          aria-orientation="vertical"
          aria-label="调整 ClickVibe 面板宽度"
          aria-valuemin={PANEL_MIN}
          aria-valuemax={Math.max(PANEL_MIN, Math.round(viewportWidth * 0.7))}
          aria-valuenow={layout.panelWidth}
          tabIndex={0}
          onPointerDown={onPointerDown}
          onPointerMove={onPointerMove}
          onPointerUp={finishDrag}
          onPointerCancel={finishDrag}
          onKeyDown={onResizerKeyDown}
        />
      ) : null}
      <DaemonOverview onClose={() => setPanelOpen(false)} />
    </>,
    portalHost,
  )
}
