package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// completedDecision is the terminal record the delivery chain saves only
// after merge, closure and decision save all verified. done marks a
// record saved after CompletedAt existed.
func completedDecision(id, head string, round int, done time.Time) decision {
	d := decision{Hold: "closed", Delivery: &delivery{
		Issue: id, PR: p.PR{ID: "pr-" + id, Head: head, Merged: true}, Review: p.Review{Round: round},
	}}
	if !done.IsZero() {
		d.Delivery.CompletedAt = done
	}
	return d
}

// writeCompletionEvent writes the terminal completion audit event exactly
// as auditDelivery authors it, into the issue's online event directory.
func writeCompletionEvent(t *testing.T, s *Server, pr p.Project, id, head string, round int, at time.Time) {
	t.Helper()
	req := deliveryReq(pr, p.Issue{ID: id}, "deliver", head, round)
	e := p.Event{
		Project: pr.Name, Issue: id, ID: "evt-" + id, Time: at.UTC().Format(time.RFC3339Nano),
		Agent: "server", Role: "server", Kind: deliveryKind, To: "deliver/confirmed",
		Candidate: head, ReviewRound: round,
		Text:  "交付完成：PR pr-" + id + " 已合入 " + pr.Base + "，工单已关闭。",
		Audit: &p.Audit{Source: "server", Outcome: attemptConfirmed, Effect: "交付完成", RequestID: req},
	}
	if err := os.MkdirAll(s.logdir(pr.Name, id), 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.logdir(pr.Name, id), e.ID+".json"), b, 0600); err != nil {
		t.Fatal(err)
	}
}

// The terminal decision's own atomic completion time wins without any
// event-store read; a record saved before the field existed falls back to
// its completion audit event, and a decision from a previous round never
// matches that event.
func TestCompletedDeliveryTimeAtomicThenAudit(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	atomic := time.Date(2025, 6, 2, 9, 0, 0, 0, time.UTC)
	audit := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	writeCompletionEvent(t, s, pr, "1", "h1", 2, audit)

	// Future delivery: the time saved atomically with the terminal hold.
	got, err := s.CompletedDeliveryTime(t.Context(), pr, "1", completedDecision("1", "h1", 2, atomic))
	if err != nil || !got.Equal(atomic) {
		t.Fatalf("atomic completion: %v %v", got, err)
	}

	// Legacy record (zero CompletedAt): the audit event supplies the
	// host-verified completion observation.
	got, err = s.CompletedDeliveryTime(t.Context(), pr, "1", completedDecision("1", "h1", 2, time.Time{}))
	if err != nil || !got.Equal(audit) {
		t.Fatalf("audit completion: %v %v", got, err)
	}

	// A previous delivery round's completion is not this cycle's: the
	// request identity binds the evidence to the current candidate.
	for _, d := range []decision{completedDecision("1", "h1", 3, time.Time{}), completedDecision("1", "h2", 2, time.Time{})} {
		got, err := s.CompletedDeliveryTime(t.Context(), pr, "1", d)
		if err != nil || !got.IsZero() {
			t.Fatalf("previous round read as delivered: %v %v", got, err)
		}
	}
}

// A non-terminal decision has no final completed delivery: pending
// chains, armed waits, holds, partial deliveries and cancels stay
// unknown without touching any evidence.
func TestCompletedDeliveryTimeNonTerminalStaysUnknown(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	writeCompletionEvent(t, s, pr, "1", "h1", 1, time.Now())

	cases := map[string]decision{
		"cancelled hold":   {Hold: "cancelled"},
		"plain closed":     {Hold: "closed"},
		"pending":          {Hold: "closed", Delivery: &delivery{Issue: "1", PR: p.PR{ID: "pr1", Merged: true}, Pending: "close"}},
		"unmerged":         {Hold: "closed", Delivery: &delivery{Issue: "1", PR: p.PR{ID: "pr1"}}},
		"armed wait":       {Hold: "closed", Delivery: &delivery{Issue: "1", PR: p.PR{ID: "pr1", Merged: true}}, Wait: &extWait{Kind: "close", Count: 1}},
		"partial delivery": {Hold: "closed", Delivery: &delivery{Issue: "1", PR: p.PR{ID: "pr1", Merged: true}}, Partial: "half"},
	}
	for name, d := range cases {
		got, err := s.CompletedDeliveryTime(t.Context(), pr, "1", d)
		if err != nil || !got.IsZero() {
			t.Fatalf("%s read as delivered: %v %v", name, got, err)
		}
	}
}

// A verifiable legacy record — a terminal decision whose completion event
// already moved into the per-issue archive — keeps participating; an
// equally terminal record with no completion evidence stays unknown, and
// a corrupt archive is an error, never a silent unknown.
func TestCompletedDeliveryTimeLegacyAndArchive(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	at := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)

	// Legacy with archived evidence: the event survives the archival
	// sweep and still supplies the delivery time.
	writeCompletionEvent(t, s, pr, "1", "h1", 1, at)
	a := issueArchive{Project: pr.Name, Issue: "1", EndedAt: at.Add(time.Hour), Phase: "compressed", Prints: map[string]string{}}
	if err := os.MkdirAll(s.iaDir(pr.Name, "1"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.packOnline(pr.Name, "1", s.logdir(pr.Name, "1"), a.EndedAt, &a); err != nil {
		t.Fatal(err)
	}
	got, err := s.CompletedDeliveryTime(t.Context(), pr, "1", completedDecision("1", "h1", 1, time.Time{}))
	if err != nil || !got.Equal(at) {
		t.Fatalf("archived completion: %v %v", got, err)
	}

	// Truly unknown legacy: terminal decision, no evidence anywhere.
	got, err = s.CompletedDeliveryTime(t.Context(), pr, "2", completedDecision("2", "hx", 1, time.Time{}))
	if err != nil || !got.IsZero() {
		t.Fatalf("unknown legacy read as delivered: %v %v", got, err)
	}

	// Unreadable evidence is an error, never an unknown.
	if err := os.MkdirAll(filepath.Join(s.iaDir(pr.Name, "3")), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.iaDir(pr.Name, "3"), issueArchiveFile), []byte("not an archive"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompletedDeliveryTime(t.Context(), pr, "3", completedDecision("3", "hx", 1, time.Time{})); err == nil {
		t.Fatal("corrupt archive accepted as unknown")
	}
}
