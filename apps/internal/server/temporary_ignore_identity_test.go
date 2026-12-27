package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// These tests pin the #951 Server-side identity and fresh-facts contract:
// a replay of a recorded protected create judges the SAME original facts
// (ignore label, this request's marker, the project's required label)
// against the fresh read, reporting a missing ignore label first, and no
// local receipt failure or failed backend read ever discards a known
// confirmed result.

// readbackFailuresReadOnlyDir makes dir temporarily unwritable and fails
// the test setup if the restriction does not actually apply (e.g. running
// as root), so a receipt write can be made to fail deterministically.
func readbackFailuresReadOnlyDir(t *testing.T, dir string) {
	t.Helper()
	probe := filepath.Join(dir, "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatalf("probe write failed before the restriction: %v", err)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatalf("probe cleanup: %v", err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if f, e := os.CreateTemp(dir, "probe*"); e == nil {
		f.Close()
		os.Remove(f.Name())
		t.Skip("write restriction is not effective in this environment (root?)")
	}
}

func TestTemporaryIgnoreReplayChecksFreshMarkerRequiredAndIgnoreFirst(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	h.fixture.issues = nil

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held", "b", "r")
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// A fresh read missing the request marker must not present the issue
	// as protected: a previous failed protected create must not turn into
	// a success just because the ignore label is still visible.
	h.externalRemoveLabel(issue.ID, "request:"+requestLabel(hash("demo", "r")))
	replayed, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held", "b", "r")
	if err == nil || replayed.ID != issue.ID {
		t.Fatalf("replay without the request marker = %q %v, want the known issue with an error", replayed.ID, err)
	}
	if err != nil && !strings.Contains(err.Error(), "marker") {
		t.Fatalf("marker error should name the missing marker, got %v", err)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1 (replay never re-creates)", h.count())
	}
	// The marker label itself is untouched by the replay.
	if stored, _ := h.Get(ctx, issue.ID); !slicesContain(stored.Labels, p.TemporaryIgnoreLabel) {
		t.Fatalf("the ignore label was disturbed by a read-only replay: %v", stored.Labels)
	}

	// Restore the marker, drop the required label: the replay reports the
	// required-label divergence with the identity preserved.
	h.externalSetLabel(issue.ID, "request:"+requestLabel(hash("demo", "r")))
	h.externalRemoveLabel(issue.ID, "ready")
	replayed, err = s.CreateWithTemporaryIgnore(ctx, "demo", "held", "b", "r")
	if err == nil || replayed.ID != issue.ID {
		t.Fatalf("replay without the required label = %q %v, want the known issue with an error", replayed.ID, err)
	}
	if !strings.Contains(err.Error(), "required label") {
		t.Fatalf("required-label error should name it, got %v", err)
	}

	// Missing ignore is reported FIRST: with both the ignore label and the
	// marker gone, the risk that matters is the lost protection.
	h.externalSetLabel(issue.ID, "ready")
	h.externalRemoveLabel(issue.ID, p.TemporaryIgnoreLabel)
	h.externalRemoveLabel(issue.ID, "request:"+requestLabel(hash("demo", "r")))
	replayed, err = s.CreateWithTemporaryIgnore(ctx, "demo", "held", "b", "r")
	if err == nil || replayed.ID != issue.ID {
		t.Fatalf("replay without any protection = %q %v, want the known issue with an error", replayed.ID, err)
	}
	if !strings.Contains(err.Error(), p.TemporaryIgnoreLabel) || strings.Contains(err.Error(), "marker") {
		t.Fatalf("the missing ignore label must be reported first, got %v", err)
	}
}

func slicesContain(labels []string, want string) bool {
	for _, v := range labels {
		if strings.EqualFold(v, want) {
			return true
		}
	}
	return false
}

// TestRemoveTemporaryIgnoreKeepsIssueWhenReadFails proves a failed backend
// read never discards the bound issue identity: the initial label read
// before the removal, and the read-only reconciliation after an ambiguous
// removal, both return the known issue with the error.
func TestRemoveTemporaryIgnoreKeepsIssueWhenReadFails(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()

	created, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// The initial fresh read fails: the removal must not run, and the
	// already bound issue must travel with the error.
	h.getErr, h.getFailNth = errors.New("backend read unavailable"), 1
	kept, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err == nil || kept.ID != created.ID {
		t.Fatalf("removal after a failed read = %q %v, want the known issue with an error", kept.ID, err)
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.RemovePending {
		t.Fatal("a failed pre-removal read must not bind a pending removal")
	}

	// The removal itself lands but its response is lost, and the read-only
	// reconciliation then fails too: the pre-call known issue still travels
	// with the error instead of a zero record.
	h.loseRemove = true
	// The removal lands but loses its response, and the read-only
	// reconciliation read fails too (the next Get after the pre-read).
	h.getErr, h.getFailNth = errors.New("reconciliation read unavailable"), 3
	kept, err = s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err == nil || kept.ID != created.ID {
		t.Fatalf("ambiguous removal with a failed reconcile = %q %v, want the known issue with an error", kept.ID, err)
	}
	if !hasTemporaryIgnore(kept) {
		t.Fatalf("the pre-call issue should still show the label: %v", kept.Labels)
	}

	// The write landed; the stored issue no longer carries it.
	if stored, _ := h.Get(ctx, created.ID); hasTemporaryIgnore(stored) {
		t.Fatalf("the lost-response removal did not land: %v", stored.Labels)
	}
}

// TestTemporaryIgnoreReceiptFailureKeepsKnownResult proves a failed local
// receipt write never discards a known confirmed backend result: the
// create success path, the ambiguous recovery adopt path and the removal
// success path all return the freshest verified issue alongside the error.
func TestTemporaryIgnoreReceiptFailureKeepsKnownResult(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	h.fixture.issues = nil
	requestsDir := filepath.Join(root, "requests")

	// 1. The create succeeds remotely, but the receipt write fails: the
	// returned issue keeps its identity, and a later replay adopts it
	// from the backend facts without a second create.
	var restore func()
	h.duringCreate = func() {
		readbackFailuresReadOnlyDir(t, requestsDir)
		restore = func() {
			if err := os.Chmod(requestsDir, 0o700); err != nil {
				t.Errorf("restore requests dir: %v", err)
			}
		}
	}
	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held", "b", "r")
	h.duringCreate = nil
	if restore != nil {
		restore()
	}
	if err == nil || issue.ID == "" {
		t.Fatalf("create with a failed receipt = %q %v, want the known issue with an error", issue.ID, err)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}
	replayed, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held", "b", "r")
	if err != nil || replayed.ID != issue.ID || !hasTemporaryIgnore(replayed) {
		t.Fatalf("replay after the receipt failure = %q %v, want the same protected issue", replayed.ID, err)
	}
	if h.count() != 1 {
		t.Fatalf("replay re-created the issue (remote creates = %d)", h.count())
	}

	// 2. The removal lands remotely, but the receipt write fails: the
	// confirmed removal result travels with the error instead of being
	// discarded, and the pending state reconciles read-only afterwards.
	h.duringRemove = func() {
		readbackFailuresReadOnlyDir(t, requestsDir)
	}
	removed, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r")
	h.duringRemove = nil
	restore()
	if err == nil || removed.ID != issue.ID {
		t.Fatalf("removal with a failed receipt = %q %v, want the confirmed result with an error", removed.ID, err)
	}
	if hasTemporaryIgnore(removed) {
		t.Fatalf("the confirmed removal still reports the label: %v", removed.Labels)
	}
	current, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r")
	if err != nil || hasTemporaryIgnore(current) {
		t.Fatalf("follow-up removal = %q %v labels %v, want a clean confirmed absence", current.ID, err, current.Labels)
	}
}

// TestCreateReceiptFailureKeepsKnownIssueAndJoinedErrors reproduces the
// create gap: a host that lands the write and returns the known issue
// WITH a readback failure, a marker search that cannot confirm it, and a
// receipt write that then fails must still return the known issue
// together with BOTH errors — never a zero record.
func TestCreateReceiptFailureKeepsKnownIssueAndJoinedErrors(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	h.loseCreateReadout = true
	h.laggy = true // the marker search cannot confirm the landed write
	requestsDir := filepath.Join(root, "requests")
	h.duringCreate = func() { readbackFailuresReadOnlyDir(t, requestsDir) }

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	h.duringCreate = nil
	if e := os.Chmod(requestsDir, 0o700); e != nil {
		t.Fatalf("restore requests dir: %v", e)
	}
	if err == nil || issue.ID == "" {
		t.Fatalf("known issue lost to a receipt failure = %q %v, want the issue with joined errors", issue.ID, err)
	}
	for _, want := range []string{"readback lost", "requests"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error should keep both the host failure and the receipt failure (missing %q): %v", want, err)
		}
	}
	// Only the digest-only pre-bind receipt ever landed; the issue stays
	// bound to the payload so later recovery never re-creates blindly.
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.Digest != temporaryIgnoreIntent("t", "b") || rec.Issue.ID != "" {
		t.Fatalf("receipt = %+v, want digest-only after the failed persistence", rec)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}
}

// TestRemoveAbsenceReceiptFailureKeepsFreshResult reproduces the removal
// gap where a fresh read already proves the label absent and only the
// receipt write fails: the confirmed absence must travel with the error
// and zero remote writes, never a zero record.
func TestRemoveAbsenceReceiptFailureKeepsFreshResult(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	created, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	h.externalUnsetLabel(created.ID)
	readbackFailuresReadOnlyDir(t, filepath.Join(root, "requests"))

	current, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if e := os.Chmod(filepath.Join(root, "requests"), 0o700); e != nil {
		t.Fatalf("restore requests dir: %v", e)
	}
	if err == nil || current.ID != created.ID || hasTemporaryIgnore(current) {
		t.Fatalf("confirmed absence lost to a receipt failure = %q %v labels %v, want the fresh read with the error", current.ID, err, current.Labels)
	}
	if h.removeCount() != 0 {
		t.Fatalf("confirmed absence must never re-delete: removals = %d", h.removeCount())
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.IgnoreRemoved {
		t.Fatal("the receipt failure must not have recorded a confirmed removal")
	}
}

// TestRemovePendingPersistFailureKeepsFreshRead reproduces the gap where
// persisting the removal intent fails after the fresh read verified the
// label: the fresh read must travel with the error, no removal may run,
// and no pending marker may be recorded.
func TestRemovePendingPersistFailureKeepsFreshRead(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	created, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	requestsDir := filepath.Join(root, "requests")
	h.onGet, h.getHookNth = func() { readbackFailuresReadOnlyDir(t, requestsDir) }, 1 // the pre-removal fresh read

	current, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	h.onGet, h.getHookNth = nil, 0
	if e := os.Chmod(requestsDir, 0o700); e != nil {
		t.Fatalf("restore requests dir: %v", e)
	}
	if err == nil || current.ID != created.ID || !hasTemporaryIgnore(current) {
		t.Fatalf("fresh pre-call read lost to a persist failure = %q %v labels %v", current.ID, err, current.Labels)
	}
	if h.removeCount() != 0 {
		t.Fatalf("no removal may run when the intent never persisted: removals = %d", h.removeCount())
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.RemovePending {
		t.Fatal("a failed intent persistence must not leave a pending marker")
	}
}

// TestRemoveSuccessWithFailedReadbackStaysPending reproduces the gap
// where the host removal lands but the Server's fresh readback then
// fails: the old code fell back to the stale pre-call snapshot and
// claimed a fresh readback "still shows" the label. The fix reports that
// the latest state could not be read, keeps the removal pending, and a
// follow-up call reconciles to confirmed absence with zero further
// writes.
func TestRemoveSuccessWithFailedReadbackStaysPending(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	created, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Get call 1 is the pre-removal fresh read; call 2 is the post-removal
	// readback, which fails after the removal already landed.
	h.getErr, h.getFailNth = errors.New("readback unavailable"), 2

	current, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err == nil || current.ID != created.ID {
		t.Fatalf("unverifiable removal = %q %v, want the known issue with an explicit read failure", current.ID, err)
	}
	if !strings.Contains(err.Error(), "latest state could not be read") || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("the error must report the unreadable state and the pending removal, got %v", err)
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if !rec.RemovePending || rec.IgnoreRemoved {
		t.Fatalf("receipt = %+v, want the removal kept pending and unconfirmed", rec)
	}
	if h.removeCount() != 1 {
		t.Fatalf("removals = %d, want 1", h.removeCount())
	}

	// The removal did land; a follow-up call reads the facts and confirms
	// the absence read-only, without deleting again.
	confirmed, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err != nil || confirmed.ID != created.ID || hasTemporaryIgnore(confirmed) {
		t.Fatalf("follow-up reconciliation = %q %v labels %v, want confirmed absence", confirmed.ID, err, confirmed.Labels)
	}
	if h.removeCount() != 1 {
		t.Fatalf("the follow-up must reconcile read-only: removals = %d", h.removeCount())
	}
	rec = receiptOnDisk(t, root, "demo", "r")
	if rec.RemovePending || !rec.IgnoreRemoved {
		t.Fatalf("receipt = %+v, want the pending removal reconciled to confirmed", rec)
	}
}

// TestRemovePreflightKeepsHostFreshEvidence reproduces the gap where the
// host's no-write error result carries a fresher read of the issue (an
// external label change landed before the refusal) and the old code
// discarded it in favour of the stale pre-call snapshot. The host's
// latest evidence travels with the error — never treated as proof of
// success — the pending marker is unbound, and nothing is written.
func TestRemovePreflightKeepsHostFreshEvidence(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	created, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	h.duringRemove = func() { h.externalSetLabel(created.ID, "team") }
	h.preflightRemoveWith = errors.New("guarded removal refused before any write")

	current, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err == nil || current.ID != created.ID {
		t.Fatalf("preflight refusal = %q %v, want the issue with the error", current.ID, err)
	}
	if !slicesContain(current.Labels, "team") {
		t.Fatalf("the host's fresher evidence (external team label) was discarded: %v", current.Labels)
	}
	if !hasTemporaryIgnore(current) {
		t.Fatalf("a no-write refusal must not report the label gone: %v", current.Labels)
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.RemovePending {
		t.Fatal("a no-write refusal must unbind the pending marker")
	}
	if h.removeCount() != 0 {
		t.Fatalf("a preflight refusal writes nothing: removals = %d", h.removeCount())
	}
	if stored, _ := h.Get(ctx, created.ID); !slicesContain(stored.Labels, "team") {
		t.Fatalf("the external label was disturbed: %v", stored.Labels)
	}
}

// TestRemoveGuardRefusesWhenOwnershipUnverifiable proves the Server's
// pre-write removal guard: when host.RecoverCreate cannot verify that the
// issue carries this request's marker — the search fails, or it cannot
// find the marker at all — no removal write runs and the known issue with
// its label intact travels with the error.
func TestRemoveGuardRefusesWhenOwnershipUnverifiable(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()

	created, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// 1. The marker search itself fails: ownership cannot be verified,
	// the label must be left unchanged.
	cause := errors.New("marker search unavailable")
	h.recoverOnce = func() (p.Issue, bool, error) { return p.Issue{}, false, cause }
	kept, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err == nil || kept.ID != created.ID {
		t.Fatalf("removal with a failed marker search = %q %v, want the known issue with an error", kept.ID, err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("the search failure must travel with the error: %v", err)
	}
	if h.removeCount() != 0 {
		t.Fatalf("a failed marker search ran a removal (removals = %d)", h.removeCount())
	}
	if stored, _ := h.Get(ctx, created.ID); !hasTemporaryIgnore(stored) {
		t.Fatalf("the ignore label was disturbed: %v", stored.Labels)
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.RemovePending || rec.IgnoreRemoved {
		t.Fatalf("a refused removal must not bind pending or removed state: %+v", rec)
	}

	// 2. The search runs but cannot find the marker: same refusal, and a
	// later call with the search healthy may still remove.
	h.recoverOnce = func() (p.Issue, bool, error) { return p.Issue{}, false, nil }
	kept, err = s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err == nil || kept.ID != created.ID {
		t.Fatalf("removal with an unresolved marker = %q %v, want the known issue with an error", kept.ID, err)
	}
	if h.removeCount() != 0 {
		t.Fatalf("an unresolved marker ran a removal (removals = %d)", h.removeCount())
	}
	if stored, _ := h.Get(ctx, created.ID); !hasTemporaryIgnore(stored) {
		t.Fatalf("the ignore label was disturbed: %v", stored.Labels)
	}
	if rec := receiptOnDisk(t, root, "demo", "r"); rec.RemovePending {
		t.Fatalf("a refused removal must not bind pending state: %+v", rec)
	}

	// The guard is not sticky: with the search healthy again, the same
	// call removes the label exactly once and readback confirms absence.
	removed, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err != nil || removed.ID != created.ID || hasTemporaryIgnore(removed) {
		t.Fatalf("removal after a healthy search = %q %v labels %v, want a confirmed removal", removed.ID, err, removed.Labels)
	}
	if h.removeCount() != 1 {
		t.Fatalf("removals = %d, want exactly 1", h.removeCount())
	}
}

// TestRemoveGuardRefusesWhenMarkerPointsToAnotherIssue proves the other
// half of the pre-write guard: when the marker search resolves this
// request to a different issue, the label on the recorded issue must stay
// and the known issue must travel with the error.
func TestRemoveGuardRefusesWhenMarkerPointsToAnotherIssue(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()

	created, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// A look-alike issue elsewhere carries the marker (an external copy,
	// a fork, or a stale mirror): the guard must refuse, not delete by
	// the receipt's word alone.
	other := p.Issue{ID: "other-issue", Title: "copy", Labels: []string{p.TemporaryIgnoreLabel, "team"}}
	h.recoverOnce = func() (p.Issue, bool, error) { return other, true, nil }
	kept, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err == nil || kept.ID != created.ID {
		t.Fatalf("removal with a foreign marker hit = %q %v, want the known issue with an error", kept.ID, err)
	}
	if h.removeCount() != 0 {
		t.Fatalf("a foreign marker hit ran a removal (removals = %d)", h.removeCount())
	}
	if stored, _ := h.Get(ctx, created.ID); !hasTemporaryIgnore(stored) {
		t.Fatalf("the ignore label was disturbed: %v", stored.Labels)
	}
	// The look-alike exists only as the canned search hit; the guard
	// refused before any write, so there is nothing on the backend to
	// disturb and the recorded issue keeps its label.
	if rec := receiptOnDisk(t, root, "demo", "r"); rec.RemovePending || rec.IgnoreRemoved {
		t.Fatalf("a refused removal must not bind pending or removed state: %+v", rec)
	}
}
