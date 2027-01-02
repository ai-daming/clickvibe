package team

// Issue #1194: the selection record's device dimension. The device comes
// only from the actual claimed Runner's own opaque node identity, delivered
// by WithDevice; anything that is not that bounded shape leaves the device
// unknown, and a recovery rescan carries the spooled device through.

import (
	"testing"
	"time"
)

// TestSelectionDeviceFromClaimedRunner: the Runner's own opaque identity
// reaches the spooled pre-exec record and the recovery carry.
func TestSelectionDeviceFromClaimedRunner(t *testing.T) {
	tm, _, _, _ := productionClaimTeam(t)
	WithDevice("0123456789abcdef")(tm)
	j := &durableJournal{t: tm, inst: "run-d"}
	id := LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 4, Attempt: 1, Inst: "run-d"}
	if err := j.SpoolSelection(id, launchSelection{Position: 0, StartedAt: time.Now()}, launchSwitch{}); err != nil {
		t.Fatal(err)
	}
	spool := j.spoolDir(id)
	rec := requireSelection(t, spool)
	if rec.Device != "0123456789abcdef" {
		t.Fatalf("selection device = %q", rec.Device)
	}
	// The recovery rescan carries the spooled device into the carried
	// selection, so a salvaged launch keeps its device.
	carried, ok := spooledSelection(spool)
	if !ok || carried.Device != "0123456789abcdef" {
		t.Fatalf("carried device = %q (ok=%t)", carried.Device, ok)
	}
}

// TestWithDeviceRejectsNonOpaqueIdentity: a host name, a free-form label or
// any non-16-hex string is not the Runner's proven identity — the device
// stays unknown, never a guess.
func TestWithDeviceRejectsNonOpaqueIdentity(t *testing.T) {
	tm, _, _, _ := productionClaimTeam(t)
	for _, bad := range []string{"", "host.example", "dev-1", "0123456789ABCDEF", "0123456789abcde", "0123456789abcdef0"} {
		WithDevice(bad)(tm)
		if tm.device != "" {
			t.Fatalf("device %q accepted", bad)
		}
	}
	WithDevice("fedcba9876543210")(tm)
	if tm.device != "fedcba9876543210" {
		t.Fatalf("valid device rejected: %q", tm.device)
	}
}
