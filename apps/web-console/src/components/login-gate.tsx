import { Loader2, MousePointerClick, ShieldAlert, TriangleAlert } from 'lucide-react'
import { type FormEvent, useEffect, useState } from 'react'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useSessionStore } from '@/session/store'
import { validateNewPassword, validateUsername } from '@/session/validation'
import { ThemeSelect } from '@/theme/theme-control'

/**
 * Wait left before sign-in may be retried after a rate limit. Ticks a few
 * times per second while a `retryAt` deadline is pending so the disabled
 * submit button re-enables exactly when the delay has fully elapsed.
 */
function useRetryCountdown(retryAt: number | null): number {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (retryAt === null) return
    setNow(Date.now())
    const timer = window.setInterval(() => {
      const stamp = Date.now()
      setNow(stamp)
      if (stamp >= retryAt) window.clearInterval(timer)
    }, 250)
    return () => window.clearInterval(timer)
  }, [retryAt])
  if (retryAt === null) return 0
  return Math.max(0, retryAt - now)
}

/** Structural shape of the gate-level notice from the session store. */
interface GateNotice {
  kind: 'expired' | 'error' | 'conflict'
  message: string
}

/**
 * Unauthenticated gate for the `setup` and `anonymous` phases.
 *
 * - `setup`: first run with no admin account yet — renders the account
 *   creation form. A 409 conflict ("an admin already exists") stays visible
 *   until the user explicitly follows "Go to sign in" or re-probes the
 *   daemon via "Check status".
 * - `anonymous`: the regular sign-in form. A 429 rate limit disables manual
 *   retries until the store's `retryAt` delay has fully elapsed.
 *
 * Form values live only in component state — nothing is persisted. Inputs
 * are pre-validated with the shared helpers; the store re-validates every
 * submitted value and reports authoritative failures through `notice`.
 */
export function LoginGate() {
  const phase = useSessionStore((s) => s.phase)
  const bootError = useSessionStore((s) => s.bootError)
  const notice = useSessionStore((s) => s.notice)
  const bootstrap = useSessionStore((s) => s.bootstrap)
  const switchToLogin = useSessionStore((s) => s.switchToLogin)
  const isSetup = phase === 'setup'

  return (
    <main className="flex min-h-dvh items-center justify-center bg-background p-4">
      <div className="w-full max-w-sm" data-testid="login-gate">
        <div className="mb-6 flex flex-col items-center text-center">
          <span className="mb-3 flex size-12 items-center justify-center rounded-xl bg-primary text-primary-foreground">
            <MousePointerClick aria-hidden className="size-6" />
          </span>
          <h1 className="text-lg font-semibold">ClickVibe Web Console</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            {isSetup
              ? 'Create the first admin account for this node.'
              : 'Sign in with your console account to view this node.'}
          </p>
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
            <Button variant="outline" className="mt-2 w-full" onClick={() => void bootstrap()} data-testid="boot-retry">
              Retry connection
            </Button>
          </div>
        )}

        <AuthNotice notice={notice} onSwitchToLogin={switchToLogin} onCheckStatus={() => void bootstrap()} />

        {phase === 'setup' && <SetupForm />}
        {phase === 'anonymous' && <LoginForm />}

        <div className="mt-4">
          <ThemeSelect testId="theme-select-login" />
        </div>
      </div>
    </main>
  )
}

/**
 * Gate-level notices. `expired` is an informational session-expiry status,
 * `error` is a failed sign-in attempt, and `conflict` is a first-run 409:
 * the account already exists, so only the two explicit recovery actions
 * below resolve it.
 */
function AuthNotice({
  notice,
  onSwitchToLogin,
  onCheckStatus,
}: {
  notice: GateNotice | null
  onSwitchToLogin(): void
  onCheckStatus(): void
}) {
  if (notice === null) return null

  if (notice.kind === 'conflict') {
    return (
      <div
        role="alert"
        data-testid="setup-conflict"
        className="mb-4 rounded-lg border border-amber-300 bg-amber-50 p-3 text-sm text-amber-900 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
      >
        <div className="flex items-start gap-2">
          <ShieldAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
          <p className="min-w-0 wrap-anywhere">{notice.message}</p>
        </div>
        <div className="mt-2 grid gap-2">
          <Button variant="outline" className="w-full" onClick={onSwitchToLogin} data-testid="setup-switch-login">
            Go to sign in
          </Button>
          <Button variant="ghost" className="w-full" onClick={onCheckStatus} data-testid="setup-check-status">
            Check status
          </Button>
        </div>
      </div>
    )
  }

  const expired = notice.kind === 'expired'
  return (
    <div
      role={expired ? 'status' : 'alert'}
      id={expired ? undefined : 'login-error'}
      data-testid={expired ? 'expired-notice' : 'login-error'}
      className={
        expired
          ? 'mb-4 rounded-lg border border-amber-300 bg-amber-50 p-3 text-sm text-amber-900 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300'
          : 'mb-4 rounded-lg border border-red-300 bg-red-50 p-3 text-sm text-red-900 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300'
      }
    >
      <div className="flex items-start gap-2">
        {expired ? (
          <ShieldAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
        ) : (
          <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
        )}
        <p className="min-w-0 wrap-anywhere">{notice.message}</p>
      </div>
    </div>
  )
}

/** Sign-in form for the `anonymous` phase (username + current password). */
function LoginForm() {
  const login = useSessionStore((s) => s.login)
  const loginBusy = useSessionStore((s) => s.loginBusy)
  const notice = useSessionStore((s) => s.notice)
  const retryAt = useSessionStore((s) => s.retryAt)
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const waitMs = useRetryCountdown(retryAt)
  const retryBlocked = waitMs > 0
  const hasError = notice?.kind === 'error'

  const onSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    // Manual retries stay disabled through the whole rate-limit delay.
    if (loginBusy || retryBlocked) return
    void login(username, password)
  }

  return (
    <form method="post" onSubmit={onSubmit} noValidate className="rounded-xl border bg-card p-4 shadow-sm">
      <label htmlFor="login-username" className="mb-1.5 block text-xs font-medium text-muted-foreground">
        Username
      </label>
      <Input
        id="login-username"
        type="text"
        autoComplete="username"
        name="username"
        spellCheck={false}
        autoFocus
        required
        value={username}
        onChange={(event) => setUsername(event.target.value)}
        aria-invalid={hasError ? true : undefined}
        aria-describedby={hasError ? 'login-error' : undefined}
        data-testid="auth-username"
      />
      <label htmlFor="login-password" className="mb-1.5 mt-3 block text-xs font-medium text-muted-foreground">
        Password
      </label>
      <Input
        id="login-password"
        type="password"
        autoComplete="current-password"
        name="password"
        required
        value={password}
        onChange={(event) => setPassword(event.target.value)}
        aria-invalid={hasError ? true : undefined}
        data-testid="auth-password"
      />
      {retryBlocked && (
        <p
          role="status"
          data-testid="login-retry-wait"
          className="mt-2 text-xs tabular-nums text-amber-800 dark:text-amber-300"
        >
          Too many sign-in attempts. Retry available in {Math.ceil(waitMs / 1000)}s.
        </p>
      )}
      <Button
        type="submit"
        className="mt-3 w-full"
        disabled={loginBusy || retryBlocked}
        aria-busy={loginBusy}
        data-testid="sign-in"
      >
        {loginBusy ? (
          <>
            <Loader2 aria-hidden className="size-4 animate-spin" />
            Signing in…
          </>
        ) : (
          'Sign in'
        )}
      </Button>
    </form>
  )
}

/** First-run account creation form for the `setup` phase. */
function SetupForm() {
  const setup = useSessionStore((s) => s.setup)
  const busy = useSessionStore((s) => s.loginBusy)
  const hasConflict = useSessionStore((s) => s.notice?.kind === 'conflict')
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [confirm, setConfirm] = useState('')
  const [usernameError, setUsernameError] = useState<string | null>(null)
  const [passwordError, setPasswordError] = useState<string | null>(null)

  const onSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (busy || hasConflict) return
    const usernameProblem = validateUsername(username)
    const passwordProblem = validateNewPassword(password, confirm)
    setUsernameError(usernameProblem)
    setPasswordError(passwordProblem)
    if (usernameProblem !== null || passwordProblem !== null) return
    void setup(username, password)
  }

  return (
    <form method="post" onSubmit={onSubmit} noValidate className="rounded-xl border bg-card p-4 shadow-sm">
      <label htmlFor="setup-username" className="mb-1.5 block text-xs font-medium text-muted-foreground">
        Username
      </label>
      <Input
        id="setup-username"
        type="text"
        autoComplete="username"
        name="username"
        spellCheck={false}
        autoFocus
        required
        value={username}
        onChange={(event) => {
          setUsername(event.target.value)
          setUsernameError(null)
        }}
        aria-invalid={usernameError !== null ? true : undefined}
        aria-describedby={usernameError !== null ? 'setup-username-error' : undefined}
        data-testid="auth-username"
      />
      {usernameError !== null && (
        <p id="setup-username-error" role="alert" className="mt-1 text-xs text-red-700 dark:text-red-400">
          {usernameError}
        </p>
      )}
      <label htmlFor="setup-password" className="mb-1.5 mt-3 block text-xs font-medium text-muted-foreground">
        Password
      </label>
      <Input
        id="setup-password"
        type="password"
        autoComplete="new-password"
        name="password"
        required
        value={password}
        onChange={(event) => {
          setPassword(event.target.value)
          setPasswordError(null)
        }}
        aria-invalid={passwordError !== null ? true : undefined}
        aria-describedby={passwordError !== null ? 'setup-password-error' : undefined}
        data-testid="auth-password"
      />
      <label htmlFor="setup-confirm-password" className="mb-1.5 mt-3 block text-xs font-medium text-muted-foreground">
        Confirm password
      </label>
      <Input
        id="setup-confirm-password"
        type="password"
        autoComplete="new-password"
        name="confirm-password"
        required
        value={confirm}
        onChange={(event) => {
          setConfirm(event.target.value)
          setPasswordError(null)
        }}
        aria-invalid={passwordError !== null ? true : undefined}
        aria-describedby={passwordError !== null ? 'setup-password-error' : undefined}
        data-testid="auth-confirm-password"
      />
      {passwordError !== null && (
        <p id="setup-password-error" role="alert" className="mt-1 text-xs text-red-700 dark:text-red-400">
          {passwordError}
        </p>
      )}
      <Button
        type="submit"
        className="mt-3 w-full"
        disabled={busy || hasConflict}
        aria-busy={busy}
        data-testid="setup-submit"
      >
        {busy ? (
          <>
            <Loader2 aria-hidden className="size-4 animate-spin" />
            Creating account…
          </>
        ) : (
          'Create account'
        )}
      </Button>
    </form>
  )
}
