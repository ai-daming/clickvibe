import { Menu } from '@base-ui/react/menu'
import { ChevronUp, CircleUserRound, KeyRound, Loader2, LogOut } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { useSessionStore } from '@/session/store'

/**
 * Signed-in account menu (Base UI Menu): shows the username read-only and
 * hosts the two account actions — change password and sign out.
 *
 * Mounted twice by the shell: once for the desktop sidebar footer and once
 * for the mobile header (`mobile`). Sign-out surfaces its progress through the shared
 * `accountBusy === 'logout'` flag; feedback goes through the shell-level
 * `account-notice` toast so it stays visible on mobile too.
 */
export function AccountMenu({ mobile = false, onChangePassword }: { mobile?: boolean; onChangePassword(): void }) {
  const username = useSessionStore((s) => s.user?.username ?? null)
  const logout = useSessionStore((s) => s.logout)
  const accountBusy = useSessionStore((s) => s.accountBusy)
  const logoutBusy = accountBusy === 'logout'

  const itemClassName =
    'flex min-h-10 cursor-pointer items-center gap-2 rounded px-3 text-sm outline-none data-highlighted:bg-muted'

  return (
    <Menu.Root>
      <Menu.Trigger
        render={
          mobile ? (
            <Button variant="ghost" size="icon" aria-label="Account" className="sm:hidden" />
          ) : (
            <Button variant="outline" size="sm" className="mt-2 w-full justify-start" />
          )
        }
        data-testid={mobile ? 'account-menu-mobile' : 'account-menu'}
      >
        <CircleUserRound aria-hidden className="size-4 shrink-0" />
        {!mobile && (
          <>
            <span className="min-w-0 flex-1 truncate text-left">{username ?? 'Account'}</span>
            <ChevronUp aria-hidden className="size-4 shrink-0 text-muted-foreground" />
          </>
        )}
      </Menu.Trigger>
      <Menu.Portal>
        <Menu.Positioner
          side={mobile ? 'bottom' : 'top'}
          align={mobile ? 'end' : 'start'}
          sideOffset={mobile ? 8 : 4}
          className="z-30"
        >
          <Menu.Popup className="w-56 rounded-md border bg-card p-1 text-card-foreground shadow-lg">
            <div className="min-w-0 px-3 py-2">
              <p className="text-xs text-muted-foreground">Signed in as</p>
              <p className="truncate text-sm font-medium">{username ?? '—'}</p>
            </div>
            <Menu.Separator className="my-1 h-px bg-border" />
            <Menu.Item
              className={itemClassName}
              data-testid={mobile ? 'change-password-mobile' : 'change-password'}
              disabled={accountBusy !== null}
              onClick={onChangePassword}
            >
              <KeyRound aria-hidden className="size-4 shrink-0" />
              Change password…
            </Menu.Item>
            <Menu.Item
              className={`${itemClassName} data-disabled:pointer-events-none data-disabled:opacity-50`}
              disabled={accountBusy !== null}
              data-testid={mobile ? 'logout-mobile' : 'logout'}
              onClick={() => logout()}
            >
              {logoutBusy ? (
                <Loader2 aria-hidden className="size-4 shrink-0 animate-spin" />
              ) : (
                <LogOut aria-hidden className="size-4 shrink-0" />
              )}
              Sign out
            </Menu.Item>
          </Menu.Popup>
        </Menu.Positioner>
      </Menu.Portal>
    </Menu.Root>
  )
}
