import { Activity, BarChart3, BellRing, ListTodo, LogOut, MousePointerClick, Settings2 } from 'lucide-react'
import type { ComponentType, ReactNode } from 'react'
import { matchPath, NavLink, Outlet, useLocation } from 'react-router'
import { useNodeInfo } from '@/api/use-node-info'
import { ResyncRecoveryBadge } from '@/components/resync-recovery-badge'
import { StreamStatusPill } from '@/components/stream-status-pill'
import { Button } from '@/components/ui/button'
import { cn } from '@/lib/utils'
import { useSessionStore } from '@/session/store'
import { useEventStream } from '@/stream/use-event-stream'

interface NavItem {
  to: string
  label: string
  icon: ComponentType<{ className?: string; 'aria-hidden'?: boolean | 'true' | 'false' }>
}

const NAV_ITEMS: NavItem[] = [
  { to: '/tasks', label: 'Tasks', icon: ListTodo },
  { to: '/attention', label: 'Attention', icon: BellRing },
  { to: '/settings', label: 'Settings', icon: Settings2 },
  { to: '/stats', label: 'Stats', icon: BarChart3 },
]

/**
 * Responsive application shell.
 *
 * Desktop (>= 640px): fixed left sidebar with primary navigation plus a top
 * node-status bar. Mobile (< 640px): a single-line header and a fixed bottom
 * four-tab bar; the header never wraps and nothing overflows horizontally at
 * 360–390px.
 *
 * On a task detail route (`/tasks/:id`) the mobile layout goes fullscreen:
 * the page owns its back link, state badge and tab bar, so the bottom
 * navigation and its reserved bottom padding disappear while the one-line
 * header keeps the stream connection feedback visible. The desktop sidebar
 * is unaffected.
 */
export function AppShell() {
  const { status, reconnect } = useEventStream()
  const logout = useSessionStore((s) => s.logout)
  const { pathname } = useLocation()
  const isTaskDetail = matchPath('/tasks/:id', pathname) !== null

  return (
    <div className="flex h-dvh bg-background">
      <a
        href="#main-content"
        className="sr-only focus:not-sr-only focus:absolute focus:left-2 focus:top-2 focus:z-50 focus:rounded focus:bg-primary focus:min-h-10 focus:px-3 focus:py-2 focus:text-primary-foreground"
      >
        Skip to content
      </a>

      {/* Desktop sidebar */}
      <aside className="hidden w-60 shrink-0 flex-col border-r border-sidebar-border bg-sidebar sm:flex">
        <div className="flex items-center gap-2 px-4 pb-3 pt-4">
          <span className="flex size-8 items-center justify-center rounded-lg bg-primary text-primary-foreground">
            <MousePointerClick aria-hidden className="size-4" />
          </span>
          <span className="min-w-0">
            <span className="block truncate text-sm font-semibold">ClickVibe</span>
            <span className="block truncate text-xs text-muted-foreground">Web Console</span>
          </span>
        </div>
        <nav aria-label="Primary" data-testid="sidebar-nav" className="flex-1 space-y-1 overflow-y-auto px-2 py-2">
          {NAV_ITEMS.map((item) => (
            <NavLink
              key={item.to}
              to={item.to}
              className={({ isActive }) =>
                cn(
                  'flex min-h-10 items-center gap-2.5 rounded-lg px-3 text-sm font-medium text-sidebar-foreground transition-colors',
                  isActive
                    ? 'bg-sidebar-accent text-sidebar-accent-foreground'
                    : 'hover:bg-sidebar-accent/60 hover:text-sidebar-accent-foreground',
                )
              }
            >
              <item.icon aria-hidden className="size-4 shrink-0" />
              {item.label}
            </NavLink>
          ))}
        </nav>
        <div className="border-t border-sidebar-border px-3 py-3">
          <NodeIdentity />
          <Button
            variant="outline"
            size="sm"
            className="mt-2 w-full justify-start"
            onClick={logout}
            data-testid="logout"
          >
            <LogOut aria-hidden className="size-4" />
            Sign out
          </Button>
        </div>
      </aside>

      <div className="flex min-w-0 flex-1 flex-col">
        {/* Node status bar (desktop) / one-line header (mobile) */}
        <header className="flex h-12 shrink-0 items-center gap-2 overflow-hidden whitespace-nowrap border-b bg-card px-3 sm:h-14 sm:px-4">
          <span className="flex min-w-0 items-center gap-1.5 sm:hidden">
            <span className="flex size-6 shrink-0 items-center justify-center rounded-md bg-primary text-primary-foreground">
              <MousePointerClick aria-hidden className="size-3.5" />
            </span>
            <span className="truncate text-sm font-semibold">ClickVibe</span>
          </span>
          <DesktopNodeStatus />
          <span className="ml-auto flex min-w-0 shrink-0 items-center gap-1.5">
            <StreamStatusPill status={status} />
            <Button
              variant="ghost"
              size="icon"
              aria-label="Sign out"
              onClick={logout}
              className="sm:hidden"
              data-testid="logout-mobile"
            >
              <LogOut aria-hidden className="size-4" />
            </Button>
          </span>
        </header>

        {(status.state === 'reconnecting' || status.state === 'disconnected') && (
          <div className="flex min-w-0 shrink-0 items-center gap-2 border-b bg-card px-3 py-1.5 text-xs text-muted-foreground sm:px-4">
            <p role="status" className="min-w-0 flex-1 wrap-anywhere" data-testid="stream-reason">
              {status.reason}
            </p>
            {status.state === 'disconnected' && (
              <Button variant="outline" className="shrink-0" onClick={reconnect}>
                Reconnect
              </Button>
            )}
          </div>
        )}

        <main
          id="main-content"
          className={cn(
            'min-w-0 flex-1 overflow-y-auto',
            // The task detail page is fullscreen on mobile: no bottom-nav
            // reserved padding, so its own flex/tab layout fills the viewport.
            isTaskDetail ? 'pb-0 sm:pb-0' : 'pb-[calc(3.5rem+env(safe-area-inset-bottom))] sm:pb-0',
          )}
        >
          <Outlet />
        </main>

        {/* Mobile bottom tabs — hidden entirely on a task detail route. */}
        {!isTaskDetail && (
          <nav
            aria-label="Primary"
            data-testid="bottom-tabs"
            className="fixed inset-x-0 bottom-0 z-20 grid grid-cols-4 border-t bg-card pb-[env(safe-area-inset-bottom)] sm:hidden"
          >
            {NAV_ITEMS.map((item) => (
              <NavLink
                key={item.to}
                to={item.to}
                className={({ isActive }) =>
                  cn(
                    'flex min-h-14 min-w-0 flex-col items-center justify-center gap-0.5 text-xs font-medium',
                    isActive ? 'text-primary' : 'text-muted-foreground hover:text-foreground',
                  )
                }
              >
                {({ isActive }) => (
                  <>
                    <item.icon aria-hidden className="size-5 shrink-0" />
                    <span className="truncate px-1">{item.label}</span>
                    <span className="sr-only">{isActive ? ' (current page)' : ''}</span>
                  </>
                )}
              </NavLink>
            ))}
          </nav>
        )}
      </div>
    </div>
  )
}

/** Node identity in the sidebar footer (desktop). */
function NodeIdentity() {
  const { data } = useNodeInfo()
  const recovery = useSessionStore((state) => state.resync)
  return (
    <div className="min-w-0 text-xs text-muted-foreground" data-testid="sidebar-node">
      {data ? (
        <>
          <span className="block truncate font-medium text-sidebar-foreground">{data.node_id}</span>
          <span className="block truncate">v{data.version}</span>
        </>
      ) : (
        <span className="block truncate">Node status unavailable</span>
      )}
      <ResyncRecoveryBadge />
      {recovery !== null && (
        <span className="mt-1 block wrap-anywhere" role="status" aria-live="polite" data-testid="recovery-cause">
          {recovery.cause}
        </span>
      )}
    </div>
  )
}

/** Slot usage + health summary in the desktop top bar. */
function DesktopNodeStatus() {
  const { data } = useNodeInfo()
  if (!data) return null
  return (
    <span className="hidden min-w-0 items-center gap-3 text-sm sm:flex" data-testid="header-node-status">
      <span className="flex min-w-0 items-center gap-1.5">
        <span
          aria-hidden
          className={cn('size-2 shrink-0 rounded-full', data.healthy ? 'bg-emerald-500' : 'bg-red-500')}
        />
        <span className="truncate font-medium">{data.node_id}</span>
        <span className="max-w-24 truncate text-xs text-muted-foreground">v{data.version}</span>
      </span>
      <span className="hidden items-center gap-1 text-xs text-muted-foreground lg:flex" data-testid="header-slots">
        <Activity aria-hidden className="size-3.5" />
        <span className="tabular-nums">
          {data.slots.used}/{data.slots.capacity} slots
        </span>
        {data.draining && (
          <span className="rounded-full border border-amber-300 bg-amber-50 px-1.5 py-px font-medium text-amber-800">
            draining
          </span>
        )}
      </span>
      <ResyncRecoveryBadge />
    </span>
  )
}

export function Placeholder({
  icon: Icon,
  title,
  description,
  testId,
  children,
}: {
  icon: ComponentType<{ className?: string; 'aria-hidden'?: boolean | 'true' | 'false' }>
  title: string
  description: string
  testId: string
  children?: ReactNode
}) {
  return (
    <div className="mx-auto w-full max-w-3xl p-4 sm:p-6" data-testid={testId}>
      <div className="mb-4 flex items-center gap-2">
        <Icon aria-hidden className="size-5 text-primary" />
        <h1 className="text-lg font-semibold">{title}</h1>
      </div>
      <p className="mb-4 max-w-prose text-sm text-muted-foreground">{description}</p>
      {children}
    </div>
  )
}
