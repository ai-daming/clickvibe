//go:build linux

package sysproc

import (
	"syscall"
	"testing"
)

// TestZombieOnlyGroupErrorNeverFires pins that Linux keeps EPERM meaning a
// real refusal: the shim's clean-stop shortcut stays unreachable there.
func TestZombieOnlyGroupErrorNeverFires(t *testing.T) {
	if ZombieOnlyGroupError(syscall.EPERM) || ZombieOnlyGroupError(nil) {
		t.Fatal("ZombieOnlyGroupError fired on Linux")
	}
}
