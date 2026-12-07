import { Dialog } from '@base-ui/react/dialog'
import { Loader2 } from 'lucide-react'
import { type FormEvent, useRef, useState } from 'react'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useSessionStore } from '@/session/store'
import { validateNewPassword } from '@/session/validation'

export interface ChangePasswordDialogProps {
  open: boolean
  onOpenChange(open: boolean): void
}

/**
 * Change-password dialog (Base UI Dialog) for the signed-in user.
 *
 * The username is shown as a read-only semantic field so password managers
 * attribute the credential change correctly. The confirmation match is
 * checked with the shared helper for immediate feedback; the values are
 * then sent as-is and the store re-validates, reporting failures through
 * `accountNotice`. The dialog stays open on failure and closes on success.
 */
export function ChangePasswordDialog({ open, onOpenChange }: ChangePasswordDialogProps) {
  const username = useSessionStore((s) => s.user?.username ?? '')
  const changePassword = useSessionStore((s) => s.changePassword)
  const accountBusy = useSessionStore((s) => s.accountBusy)
  const accountNotice = useSessionStore((s) => s.accountNotice)
  const busy = accountBusy !== null
  const [current, setCurrent] = useState('')
  const [next, setNext] = useState('')
  const [confirm, setConfirm] = useState('')
  const [confirmError, setConfirmError] = useState<string | null>(null)
  const [submitted, setSubmitted] = useState(false)
  const currentRef = useRef<HTMLInputElement>(null)

  const resetFields = () => {
    setCurrent('')
    setNext('')
    setConfirm('')
    setConfirmError(null)
    setSubmitted(false)
  }

  const handleOpenChange = (open: boolean) => {
    if (!open && busy) return
    if (!open) resetFields()
    onOpenChange(open)
  }

  const onSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (busy) return
    const mismatch = validateNewPassword(next, confirm)
    setConfirmError(mismatch)
    if (mismatch !== null) return
    setSubmitted(true)
    void changePassword(current, next).then((changed) => {
      if (changed) {
        resetFields()
        onOpenChange(false)
      }
    })
  }

  return (
    <Dialog.Root open={open} onOpenChange={handleOpenChange}>
      <Dialog.Portal>
        <Dialog.Backdrop className="fixed inset-0 z-40 bg-black/50" />
        <Dialog.Popup
          initialFocus={currentRef}
          data-testid="change-password-dialog"
          className="fixed left-1/2 top-1/2 z-50 max-h-[calc(100dvh-2rem)] w-[calc(100%-2rem)] max-w-sm -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border bg-card p-4 shadow-xl"
        >
          <Dialog.Title className="text-lg font-semibold">Change password</Dialog.Title>
          <Dialog.Description className="mt-1 text-sm text-muted-foreground">
            Choose a new password for this console account.
          </Dialog.Description>
          <form method="post" onSubmit={onSubmit} noValidate className="mt-3">
            <label htmlFor="account-username" className="mb-1.5 block text-xs font-medium text-muted-foreground">
              Username
            </label>
            <Input
              id="account-username"
              type="text"
              autoComplete="username"
              name="username"
              readOnly
              value={username}
              className="opacity-70"
              data-testid="account-username"
            />
            <label htmlFor="current-password" className="mb-1.5 mt-3 block text-xs font-medium text-muted-foreground">
              Current password
            </label>
            <Input
              id="current-password"
              type="password"
              autoComplete="current-password"
              name="current-password"
              required
              disabled={busy}
              value={current}
              onChange={(event) => setCurrent(event.target.value)}
              ref={currentRef}
              data-testid="current-password"
            />
            <label htmlFor="new-password" className="mb-1.5 mt-3 block text-xs font-medium text-muted-foreground">
              New password
            </label>
            <Input
              id="new-password"
              type="password"
              autoComplete="new-password"
              name="new-password"
              required
              disabled={busy}
              value={next}
              onChange={(event) => {
                setNext(event.target.value)
                setConfirmError(null)
              }}
              aria-invalid={confirmError !== null ? true : undefined}
              aria-describedby={confirmError !== null ? 'confirm-new-password-error' : undefined}
              data-testid="new-password"
            />
            <label
              htmlFor="confirm-new-password"
              className="mb-1.5 mt-3 block text-xs font-medium text-muted-foreground"
            >
              Confirm new password
            </label>
            <Input
              id="confirm-new-password"
              type="password"
              autoComplete="new-password"
              name="confirm-password"
              required
              disabled={busy}
              value={confirm}
              onChange={(event) => {
                setConfirm(event.target.value)
                setConfirmError(null)
              }}
              aria-invalid={confirmError !== null ? true : undefined}
              aria-describedby={confirmError !== null ? 'confirm-new-password-error' : undefined}
              data-testid="confirm-new-password"
            />
            {confirmError !== null && (
              <p id="confirm-new-password-error" role="alert" className="mt-1 text-xs text-red-700 dark:text-red-400">
                {confirmError}
              </p>
            )}
            {submitted && accountNotice?.kind === 'error' && (
              <p
                role="alert"
                data-testid="account-notice"
                className="mt-3 text-sm wrap-anywhere text-red-700 dark:text-red-400"
              >
                {accountNotice.message}
              </p>
            )}
            <div className="mt-4 flex justify-end gap-2">
              <Button type="button" variant="outline" onClick={() => handleOpenChange(false)} disabled={busy}>
                Cancel
              </Button>
              <Button type="submit" disabled={busy} aria-busy={busy} data-testid="change-password-submit">
                {busy ? (
                  <>
                    <Loader2 aria-hidden className="size-4 animate-spin" />
                    Changing…
                  </>
                ) : (
                  'Change password'
                )}
              </Button>
            </div>
          </form>
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  )
}
