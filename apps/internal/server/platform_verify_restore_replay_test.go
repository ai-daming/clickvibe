package server

// Restore evidence blocks the automatic requery replay (#1021): a recorded
// restore outcome means the dependency restore really started a process in
// the candidate checkout, so an exact replay of the request never re-opens
// a fresh attempt — the restore's effects must be checked, not silently
// repeated. The same receipt without restore evidence (a verifiable
// never-started absence) still reopens, as before.

import (
	"net/http"
	"runtime"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func intOf(v int) *int { return &v }

func TestPlatformVerifyRestoreEvidenceReceiptIsNotReplayed(t *testing.T) {
	t.Parallel()
	s, _, _, _, binding := verifyFixture(t)
	key := s.owner(binding.Project, binding.Issue)
	req := verifyRequest(binding, p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH})
	if w, _ := verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	_, c := verifyClaimPoll(s, runtime.GOOS, runtime.GOARCH, "0123456789abcdef")
	if c.Lease == "" || c.Attempt != 1 {
		t.Fatalf("claim: %+v", c)
	}
	// The restore really ran and passed, but the bound elapsed before the
	// original command started: an all-untested receipt whose preparation
	// had real effects.
	cause := "preparation failed before start: verification bound elapsed during dependency restore npm ci --ignore-scripts before the command started; original command did not run"
	restoreReceipt := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   c.Attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyUntested,
		Commands: []p.PlatformVerifyCommandResult{{
			Name:    req.Commands[0].Name,
			Argv:    req.Commands[0].Argv,
			Outcome: p.PlatformVerifyUntested,
			Cause:   cause,
			Restore: &p.PlatformVerifyRestoreEvidence{
				Argv:      []string{"npm", "ci", "--ignore-scripts"},
				Outcome:   p.PlatformVerifyPassed,
				StartedAt: time.Now().UTC().Add(-time.Minute),
				EndedAt:   time.Now().UTC().Add(-30 * time.Second),
				ExitCode:  intOf(0),
			},
		}},
		Cause: cause,
		Gaps:  []string{"preparation failed before start: " + req.Commands[0].Name + ": bound elapsed during restore"},
	}
	w, dec := verifyPost(t, s, p.PlatformVerifyReceiptPath, restoreReceipt, p.PlatformVerifyLeaseHeader, c.Lease)
	var ack p.PlatformVerifyReceiptAck
	if err := dec(&ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("restore receipt: %d %+v %v %s", w.Code, ack, err, w.Body.String())
	}
	// The exact same request must NOT silently re-run the restore.
	w, dec = verifyPost(t, s, p.PlatformVerifyRequestPath, req, "X-ClickVibe-Claim", key)
	var st p.PlatformVerifyStatus
	if err := dec(&st); err != nil || st.State != p.PlatformVerifyUntested || st.Receipt == nil {
		t.Fatalf("a restore that ran must not reopen a fresh attempt: %d %+v %v %s", w.Code, st, err, w.Body.String())
	}
	if rc := st.Receipt.Commands[0].Restore; rc == nil || rc.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("restore evidence must stay readable in the accepted receipt: %+v", st.Receipt)
	}
}
