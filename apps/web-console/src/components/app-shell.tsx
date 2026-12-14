import {
  BarChart3,
  BellRing,
  BookOpen,
  CheckCircle2,
  ListTodo,
  MessagesSquare,
  MessageSquarePlus,
  Settings2,
  TriangleAlert,
} from 'lucide-react'
import { type ComponentType, useState } from 'react'
import { matchPath, NavLink, Outlet, useLocation } from 'react-router'
import type { NodeInfo } from '@/api/node'
import { useNodeInfo } from '@/api/use-node-info'
import { AccountMenu } from '@/components/account-menu'
import { ChangePasswordDialog } from '@/components/change-password'
import { CommandPalette } from '@/components/command-palette'
import { ResyncRecoveryBadge } from '@/components/resync-recovery-badge'
import { StreamStatusPill } from '@/components/stream-status-pill'
import { Button } from '@/components/ui/button'
import { NodeToolbar } from '@/features/node/node-toolbar'
import { formatDaemonVersion } from '@/lib/format-daemon-version'
import { cn } from '@/lib/utils'
import { useSessionStore } from '@/session/store'
import { useEventStream } from '@/stream/use-event-stream'
import { ThemeSelect, useTheme } from '@/theme/theme-control'

interface NavItem {
  to: string
  label: string
  icon: ComponentType<{ className?: string; 'aria-hidden'?: boolean | 'true' | 'false' }>
}

const NAV_ITEMS: NavItem[] = [
  { to: '/tasks', label: 'Tasks', icon: ListTodo },
  { to: '/intakes', label: '提需求', icon: MessageSquarePlus },
  { to: '/board', label: '留言板', icon: MessagesSquare },
  { to: '/attention', label: 'Attention', icon: BellRing },
  { to: '/settings', label: 'Settings', icon: Settings2 },
  { to: '/stats', label: 'Stats', icon: BarChart3 },
]

const MAINTENANCE: NavItem = { to: '/maintenance', label: 'Maintenance Playbooks', icon: BookOpen }

/**
 * Responsive application shell.
 *
 * Desktop (>= 640px): fixed left sidebar with primary navigation plus a top
 * node-status bar. Mobile (< 640px): a single-line header and a fixed bottom
 * six-tab bar; the header never wraps and nothing overflows horizontally at
 * 360–390px (each tab truncates its label above the icon).
 *
 * On a task detail route (`/tasks/:id`) the mobile layout goes fullscreen:
 * the page owns its back link, state badge and tab bar, so the bottom
 * navigation and its reserved bottom padding disappear while the one-line
 * header keeps the stream connection feedback visible. The desktop sidebar
 * is unaffected.
 *
 * Account actions (change password, sign out) live in the account menu:
 * sidebar footer on desktop, header avatar on mobile. Account-scoped
 * feedback renders once at shell level so it is visible on both layouts.
 */
export function AppShell() {
  const { status, reconnect } = useEventStream()
  const [passwordOpen, setPasswordOpen] = useState(false)
  const { pathname } = useLocation()
  const { data: node } = useNodeInfo()
  const { resolved } = useTheme()
  const wordmarkSrc = `/clickvibe-logo-${resolved}.svg`
  const isTaskDetail = matchPath('/tasks/:id', pathname) !== null

  return (
    <div className="flex h-dvh bg-background">
      {!passwordOpen && <AccountNotice />}
      <ChangePasswordDialog open={passwordOpen} onOpenChange={setPasswordOpen} />
      <a
        href="#main-content"
        className="sr-only focus:not-sr-only focus:absolute focus:left-2 focus:top-2 focus:z-50 focus:rounded focus:bg-primary focus:min-h-10 focus:px-3 focus:py-2 focus:text-primary-foreground"
      >
        Skip to content
      </a>

      {/* Desktop sidebar */}
      <aside className="hidden w-60 shrink-0 flex-col border-r border-sidebar-border bg-sidebar sm:flex">
        <div className="flex flex-col gap-1 px-4 pb-3 pt-4">
          <BrandWordmark key={wordmarkSrc} src={wordmarkSrc} className="h-10 w-[152px]" testId="shell-wordmark" />
          <span className="block truncate text-xs text-muted-foreground" data-testid="shell-subtitle">
            Web Console
          </span>
        </div>
        <nav aria-label="Primary" data-testid="sidebar-nav" className="flex-1 space-y-1 overflow-y-auto px-2 py-2">
          {[...NAV_ITEMS, MAINTENANCE].map((item) => (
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
          <NodeIdentity node={node} />
          <ThemeSelect testId="theme-select-sidebar" className="mt-2" />
          <AccountMenu onChangePassword={() => setPasswordOpen(true)} />
        </div>
      </aside>

      <div className="flex min-w-0 flex-1 flex-col">
        {/* Node status bar (desktop) / one-line header (mobile) */}
        <header className="flex h-12 shrink-0 items-center gap-2 overflow-hidden whitespace-nowrap border-b bg-card px-3 sm:h-14 sm:px-4">
          <span className="flex min-w-0 items-center gap-1.5 sm:hidden">
            <BrandWordmark
              key={wordmarkSrc}
              src={wordmarkSrc}
              className="h-[30px] w-28"
              testId="shell-wordmark-mobile"
            />
            {node && (
              <span className="min-w-0 truncate text-xs text-muted-foreground" data-testid="mobile-node-version">
                {formatDaemonVersion(node.version)}
              </span>
            )}
          </span>
          <DesktopNodeStatus node={node} />
          <span className="ml-auto flex min-w-0 shrink-0 items-center gap-1.5">
            <CommandPalette />
            <StreamStatusPill status={status} />
            {!isTaskDetail && (
              <NavLink
                to={MAINTENANCE.to}
                aria-label={MAINTENANCE.label}
                title={MAINTENANCE.label}
                className={({ isActive }) =>
                  cn(
                    'grid size-10 shrink-0 place-items-center rounded-md sm:hidden',
                    isActive ? 'bg-accent text-primary' : 'text-muted-foreground hover:bg-accent',
                  )
                }
              >
                <MAINTENANCE.icon aria-hidden className="size-5" />
              </NavLink>
            )}
            <AccountMenu mobile onChangePassword={() => setPasswordOpen(true)} />
          </span>
        </header>

        <NodeToolbar />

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
            className="fixed inset-x-0 bottom-0 z-20 grid grid-cols-6 border-t bg-card pb-[env(safe-area-inset-bottom)] sm:hidden"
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

/**
 * Global toast for account-scoped feedback (sign-out and password change
 * results). Fixed placement keeps it visible above the header on mobile
 * and desktop alike, no matter which surface triggered it.
 */
function AccountNotice() {
  const notice = useSessionStore((s) => s.accountNotice)
  if (notice === null) return null
  return (
    <div
      role={notice.kind === 'error' ? 'alert' : 'status'}
      data-testid="account-notice"
      className={cn(
        'fixed inset-x-3 top-14 z-50 max-w-sm rounded-lg border p-3 text-sm shadow-lg sm:inset-x-auto sm:right-4 sm:top-16 sm:w-96',
        notice.kind === 'error'
          ? 'border-red-300 bg-red-50 text-red-900 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300'
          : 'border-emerald-300 bg-emerald-50 text-emerald-900 dark:border-emerald-500/40 dark:bg-emerald-500/10 dark:text-emerald-300',
      )}
    >
      <div className="flex items-start gap-2">
        {notice.kind === 'error' ? (
          <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
        ) : (
          <CheckCircle2 aria-hidden className="mt-0.5 size-4 shrink-0" />
        )}
        <p className="min-w-0 wrap-anywhere">{notice.message}</p>
      </div>
    </div>
  )
}

/** Keyed by source so a theme change resets the image error state. */
function BrandWordmark({ src, className, testId }: { src: string; className: string; testId: string }) {
  const [failed, setFailed] = useState(false)
  return (
    <span data-testid={testId} className={cn('inline-flex shrink-0 items-center', className)}>
      {failed ? (
        <span className="text-sm font-semibold">ClickVibe</span>
      ) : (
        <img src={src} alt="ClickVibe" className="h-full w-full object-contain" onError={() => setFailed(true)} />
      )}
    </span>
  )
}

/** Node identity in the sidebar footer (desktop). */
function NodeIdentity({ node }: { node: NodeInfo | undefined }) {
  const recovery = useSessionStore((state) => state.resync)
  return (
    <div className="min-w-0 text-xs text-muted-foreground" data-testid="sidebar-node">
      {node ? (
        <>
          <span className="block truncate font-medium text-sidebar-foreground">{node.node_id}</span>
          <span className="block truncate" data-testid="sidebar-node-version">
            {formatDaemonVersion(node.version)}
          </span>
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

/** Node identity and recovery marker in the desktop top bar. */
function DesktopNodeStatus({ node }: { node: NodeInfo | undefined }) {
  if (!node) return null
  return (
    <span className="hidden min-w-0 items-center gap-3 text-sm sm:flex" data-testid="header-node-status">
      <span className="flex min-w-0 items-center gap-1.5">
        <span
          aria-hidden
          className={cn('size-2 shrink-0 rounded-full', node.healthy ? 'bg-emerald-500' : 'bg-red-500')}
        />
        <span className="truncate font-medium">{node.node_id}</span>
        <span className="max-w-24 truncate text-xs text-muted-foreground" data-testid="desktop-node-version">
          {formatDaemonVersion(node.version)}
        </span>
      </span>
      <ResyncRecoveryBadge />
    </span>
  )
}
