//go:build darwin

package sysproc

import (
	"errors"
	"syscall"
)

// ZombieOnlyGroupError reports whether err from SignalGroup is XNU's
// report that kill(-pgid) delivered no signal because every member of
// the process group has already exited. XNU keeps the group of an
// unreaped zombie leader registered, answers kill(-pgid) for it with
// EPERM — ESRCH only comes after the leader was reaped — and still
// signals the group successfully whenever a live member remains, so
// EPERM proves that nothing live was left to terminate. Linux signals
// zombie members as a successful no-op and keeps EPERM meaning a real
// refusal, so the Linux predicate never fires and Linux killpg
// behaviour is unchanged.
func ZombieOnlyGroupError(err error) bool {
	return errors.Is(err, syscall.EPERM)
}
