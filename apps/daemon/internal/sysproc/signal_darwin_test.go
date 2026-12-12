//go:build darwin

package sysproc

import (
	"errors"
	"syscall"
	"testing"
)

// TestZombieOnlyGroupErrorIsOnlyEPERM pins the width of the predicate the
// shim trusts to call a group cleanup clean: it answers for XNU's EPERM alone
// and for nothing a live member could have caused, so it can never grow into
// "any refusal is a clean stop".
func TestZombieOnlyGroupErrorIsOnlyEPERM(t *testing.T) {
	for _, err := range []error{nil, syscall.ESRCH, syscall.EINVAL, syscall.EPERM} {
		want := err == syscall.EPERM
		if got := ZombieOnlyGroupError(err); got != want {
			t.Fatalf("ZombieOnlyGroupError(%v) = %t, want %t", err, got, want)
		}
	}
	if !ZombieOnlyGroupError(errors.Join(syscall.EPERM)) {
		t.Fatal("ZombieOnlyGroupError lost a wrapped EPERM")
	}
}
