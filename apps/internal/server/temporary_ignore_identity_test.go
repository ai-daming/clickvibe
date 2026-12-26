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
