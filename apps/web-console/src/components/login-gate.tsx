import { Loader2, MousePointerClick, ShieldAlert, TriangleAlert } from 'lucide-react'
import type { FormEvent } from 'react'
import { useState } from 'react'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useSessionStore } from '@/session/store'
import { ThemeSelect } from '@/theme/theme-control'

/**
 * Bearer-token login gate.
 *
 * The token is verified against `GET /api/v1/node/info` before it is ever
 * persisted; failures render an actionable, redacted, single-line diagnostic
 * that names the recovery action for the exact failure kind.
 */
export function LoginGate() {
  const login = useSessionStore((s) => s.login)
  const bootstrap = useSessionStore((s) => s.bootstrap)
  const loginBusy = useSessionStore((s) => s.loginBusy)
  const notice = useSessionStore((s) => s.notice)
  const bootError = useSessionStore((s) => s.bootError)
  const [token, setToken] = useState('')

  const onSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (!loginBusy) void login(token)
  }

  return (
    <main className="flex min-h-dvh items-center justify-center bg-background p-4">
      <div className="w-full max-w-sm" data-testid="login-gate">
        <div className="mb-6 flex flex-col items-center text-center">
          <span className="mb-3 flex size-12 items-center justify-center rounded-xl bg-primary text-primary-foreground">
            <MousePointerClick aria-hidden className="size-6" />
          </span>
          <h1 className="text-lg font-semibold">ClickVibe Web Console</h1>
          <p className="mt-1 text-sm text-muted-foreground">Sign in with the daemon control token to view this node.</p>
        </div>

        {bootError !== null && (
          <div
            role="alert"
            data-testid="boot-error"
            className="mb-4 rounded-lg border border-amber-300 bg-amber-50 p-3 text-sm text-amber-900 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
          >
            <div className="flex items-start gap-2">
              <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
              <p className="min-w-0 wrap-anywhere">{bootError}</p>
            </div>
            <Button variant="outline" className="mt-2 w-full" onClick={() => void bootstrap()}>
              Retry connection
            </Button>
          </div>
        )}

        {notice !== null && (
          <div
            role={notice.kind === 'error' ? 'alert' : 'status'}
            id={notice.kind === 'error' ? 'login-error' : undefined}
            data-testid={notice.kind === 'expired' ? 'expired-notice' : 'login-error'}
            className={
              notice.kind === 'expired'
                ? 'mb-4 rounded-lg border border-amber-300 bg-amber-50 p-3 text-sm text-amber-900 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300'
                : 'mb-4 rounded-lg border border-red-300 bg-red-50 p-3 text-sm text-red-900 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300'
            }
          >
            <div className="flex items-start gap-2">
              {notice.kind === 'expired' ? (
                <ShieldAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
              ) : (
                <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
              )}
              <p className="min-w-0 wrap-anywhere">{notice.message}</p>
            </div>
          </div>
        )}

        <form onSubmit={onSubmit} className="rounded-xl border bg-card p-4 shadow-sm">
          <label htmlFor="control-token" className="mb-1.5 block text-xs font-medium text-muted-foreground">
            Control token
          </label>
          <Input
            id="control-token"
            type="password"
            name="password"
            autoComplete="off"
            spellCheck={false}
            autoFocus
            required
            value={token}
            onChange={(event) => setToken(event.target.value)}
            placeholder="Paste the daemon control token"
            aria-invalid={notice?.kind === 'error' ? true : undefined}
            aria-describedby={notice?.kind === 'error' ? 'login-error' : undefined}
            data-testid="token-input"
          />
          <Button
            type="submit"
            className="mt-3 w-full"
            disabled={loginBusy}
            aria-busy={loginBusy}
            data-testid="sign-in"
          >
            {loginBusy ? (
              <>
                <Loader2 aria-hidden className="size-4 animate-spin" />
                Verifying token…
              </>
            ) : (
              'Sign in'
            )}
          </Button>
          <p className="mt-3 text-xs leading-relaxed text-muted-foreground">
            The token is sent only as an <code className="font-mono">Authorization: Bearer</code> header and is stored
            locally after the daemon verifies it.
          </p>
        </form>

        <div className="mt-4">
          <ThemeSelect testId="theme-select-login" />
        </div>
      </div>
    </main>
  )
}
