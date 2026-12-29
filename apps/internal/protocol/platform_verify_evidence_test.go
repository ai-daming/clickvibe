package protocol

// Optional per-command evidence validation and dedup (#1021): the selected
// toolchain facts and the separate locked-restore outcome are compatible
// additive fields — they validate, they ride on passed, failed and untested
// command results alike, and receipts differing only in them are not
// duplicates.

import (
	"testing"
	"time"
)

func evidenceTestResult() PlatformVerifyCommandResult {
	start := verifyTestTime()
	code := 0
	return PlatformVerifyCommandResult{
		Name:      "smoke",
		Argv:      []string{"npm", "test"},
		Outcome:   PlatformVerifyPassed,
		StartedAt: start,
		EndedAt:   start.Add(time.Second),
		ExitCode:  &code,
		Tools: []PlatformVerifyToolEvidence{{
			Tool:    "node",
			Version: "22.14.0",
			Actual:  "22.14.0",
			NPM:     "11.20.0",
			Source:  "managed",
			Entry:   "/opt/tools/node-22.14.0/bin/node",
		}},
		Restore: &PlatformVerifyRestoreEvidence{
			Argv:      []string{"npm", "ci", "--ignore-scripts"},
			Outcome:   PlatformVerifyPassed,
			StartedAt: start.Add(-5 * time.Second),
			EndedAt:   start.Add(-time.Second),
			ExitCode:  &code,
		},
	}
}

func TestPlatformVerifyCommandEvidenceValidates(t *testing.T) {
	res := evidenceTestResult()
	if err := res.Validate(); err != nil {
		t.Fatalf("valid evidence rejected: %v", err)
	}
	// Evidence also validates on an untested command whose restore ran and
	// failed: the original stayed unstarted while the restore really ran.
	unstarted := PlatformVerifyCommandResult{
		Name:    "npm-test",
		Argv:    []string{"npm", "test"},
		Outcome: PlatformVerifyUntested,
		Cause:   PlatformVerifyPreparationCause + "dependency restore npm ci --ignore-scripts (exit 18); original command did not run",
		Restore: &PlatformVerifyRestoreEvidence{
			Argv:      []string{"npm", "ci", "--ignore-scripts"},
			Outcome:   PlatformVerifyFailed,
			StartedAt: verifyTestTime(),
			EndedAt:   verifyTestTime().Add(time.Second),
			ExitCode:  verifyIntPtr(18),
			Cause:     "exited abnormally: lock source unavailable",
		},
	}
	if err := unstarted.Validate(); err != nil {
		t.Fatalf("untested command with a run restore rejected: %v", err)
	}
	bad := evidenceTestResult()
	bad.Tools[0].Source = "downloaded"
	if err := bad.Validate(); err == nil {
		t.Fatal("unknown tool source must be rejected")
	}
	bad = evidenceTestResult()
	bad.Tools[0].Actual = "v22.14.0\ninjected"
	if err := bad.Validate(); err == nil {
		t.Fatal("multiline tool evidence must be rejected")
	}
	bad = evidenceTestResult()
	bad.Restore.Outcome = PlatformVerifyUntested
	if err := bad.Validate(); err == nil {
		t.Fatal("a restore evidence outcome must be passed or failed")
	}
	bad = evidenceTestResult()
	bad.Restore.EndedAt = time.Time{}
	if err := bad.Validate(); err == nil {
		t.Fatal("restore evidence requires an ordered window")
	}
	bad = evidenceTestResult()
	bad.Restore.Outcome = PlatformVerifyFailed
	bad.Restore.Cause = ""
	if err := bad.Validate(); err == nil {
		t.Fatal("a failed restore must name its cause")
	}
	bad = evidenceTestResult()
	bad.Restore.Outcome = PlatformVerifyPassed
	bad.Restore.ExitCode = verifyIntPtr(18)
	if err := bad.Validate(); err == nil {
		t.Fatal("a passed restore cannot carry a non-zero exit code")
	}
}

func TestPlatformVerifyCommandEvidenceIsNotADuplicate(t *testing.T) {
	base := evidenceTestResult()
	clone := base
	clone.Restore = &PlatformVerifyRestoreEvidence{
		Argv:      base.Restore.Argv,
		Outcome:   base.Restore.Outcome,
		StartedAt: base.Restore.StartedAt,
		EndedAt:   base.Restore.EndedAt,
		ExitCode:  base.Restore.ExitCode,
		Cause:     base.Restore.Cause,
	}
	if !base.Equal(clone) {
		t.Fatal("equal evidence must dedupe as an exact replay regardless of pointer identity")
	}
	changed := base
	changed.Restore = &PlatformVerifyRestoreEvidence{
		Argv: base.Restore.Argv, Outcome: PlatformVerifyFailed,
		StartedAt: base.Restore.StartedAt, EndedAt: base.Restore.EndedAt,
		ExitCode: base.Restore.ExitCode, Cause: base.Restore.Cause,
	}
	if base.Equal(changed) {
		t.Fatal("a different restore outcome must not dedupe")
	}
	changed = base
	changed.Tools = append([]PlatformVerifyToolEvidence(nil), base.Tools...)
	changed.Tools[0].Actual = ""
	if base.Equal(changed) {
		t.Fatal("a different actual version must not dedupe")
	}
	changed = evidenceTestResult()
	changed.Tools = nil
	changed.Restore = nil
	if base.Equal(changed) {
		t.Fatal("dropped evidence must not dedupe")
	}
	if changed.Equal(base) {
		t.Fatal("dropped evidence must not dedupe (reversed)")
	}
}
