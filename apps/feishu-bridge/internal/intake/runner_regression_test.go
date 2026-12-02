package intake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Regression: Store.Messages already returns rows in admission (ORDER BY id)
// sequence. Runner must not re-sort by (CreatedAt, MessageID): two messages
// with the same millisecond timestamp and reverse-lexical MessageIDs must
// keep their append/arrival order in history turns and the unhandled batch.
func TestRegressionSameMsReverseLexicalMessageIDsPreserveArrivalOrder(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := store.Intake{
		ID: "intake-ord", Bot: "main-bot", ChatID: "oc_chat",
		Repo: "1b-coach/mr-1b", RootMessageID: "om_root",
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	if _, err := fs.CreateIntake(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-time.Second) // older than the debounce window
	msgs := []store.Message{
		{IntakeID: in.ID, MessageID: "om_99", SenderOpenID: "ou_req", Role: RoleUser, Text: "first arrived, lexically larger", CreatedAt: ts},
		{IntakeID: in.ID, MessageID: "om_11", SenderOpenID: "ou_req", Role: RoleUser, Text: "second arrived, lexically smaller", CreatedAt: ts},
	}
	for _, m := range msgs {
		if _, err := fs.AddMessage(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}

	svc.processIntake(context.Background(), in)

	if ag.callCount() != 1 {
		t.Fatalf("intake calls = %d, want 1", ag.callCount())
	}
	req := ag.calls[0]
	if len(req.Turns) != 2 {
		t.Fatalf("turns = %d, want 2", len(req.Turns))
	}
	// Arrival order must be preserved, not re-sorted by MessageID.
	if req.Turns[0].MessageID != "om_99" || req.Turns[1].MessageID != "om_11" {
		t.Fatalf("turn order = [%s, %s], want [om_99, om_11]",
			req.Turns[0].MessageID, req.Turns[1].MessageID)
	}
	// The unhandled batch's last row (the debounce watermark) must be the
	// later-arrived message with the lexically smaller ID.
	handled := 0
	fs.mu.Lock()
	for _, m := range fs.msgs {
		if m.IntakeID == in.ID && m.Role == RoleUser && m.Handled {
			handled++
		}
	}
	fs.mu.Unlock()
	if handled != 2 {
		t.Fatalf("handled user rows = %d, want 2", handled)
	}
}

// Regression: processIntake must not unconditionally clear the failure
// backoff at the end of the switch; a Dedupe failure inside handleComplete
// must leave the backoff active with no CreateIssue attempt.
func TestRegressionDedupeFailureKeepsBackoffAndSkipsCreateIssue(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{{
		Intent:            IntentComplete,
		Draft:             &Draft{Title: "t", Goal: "g", AcceptanceCriteria: "a"},
		DecisionMessageID: "om_done",
	}}}
	ag.dedupeFn = func(DedupeRequest) (DedupeResult, error) {
		return DedupeResult{}, errors.New("dedupe down")
	}
	gh := &fakeGH{issues: []IssueRef{{Number: 7, Title: "similar", URL: "https://github.com/1b-coach/mr-1b/issues/7"}}}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := store.Intake{
		ID: "intake-dup", Bot: "main-bot", ChatID: "oc_chat",
		Repo: "1b-coach/mr-1b", RootMessageID: "om_root2",
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	if _, err := fs.CreateIntake(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: in.ID, MessageID: "om_done", SenderOpenID: "ou_req",
		Role: RoleUser, Text: "可以了", CreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	svc.processIntake(context.Background(), in)

	svc.mu.Lock()
	until, active := svc.failureBackoff[in.ID]
	svc.mu.Unlock()
	if !active || time.Now().After(until) {
		t.Fatalf("failureBackoff not active: now=%v until=%v active=%v", time.Now(), until, active)
	}
	if n := gh.createCount(); n != 0 {
		t.Fatalf("CreateIssue calls = %d, want 0", n)
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
}

// failingDupStore embeds fakeStore but always fails SetDuplicate, simulating
// a persistence failure after a validated duplicate was found.
type failingDupStore struct {
	*fakeStore
}

func (f *failingDupStore) SetDuplicate(ctx context.Context, id, key string) error {
	return errors.New("store down")
}

// Regression: when handleComplete finds a validated existing issue but
// SetDuplicate fails, it must NOT fall through to createIssue — the
// proposer's reuse/new choice is mandatory. The failure must leave the
// backoff active with the batch unhandled and state collecting.
func TestRegressionSetDuplicateFailureKeepsBackoffAndSkipsCreateIssue(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{{
		Intent:            IntentComplete,
		Draft:             &Draft{Title: "t", Goal: "g", AcceptanceCriteria: "a"},
		DecisionMessageID: "om_done",
	}}}
	ag.dedupeFn = func(DedupeRequest) (DedupeResult, error) {
		return DedupeResult{DuplicateIssue: 7}, nil
	}
	gh := &fakeGH{issues: []IssueRef{{Number: 7, Title: "similar", URL: "https://github.com/1b-coach/mr-1b/issues/7"}}}
	be := &failingDupStore{fakeStore: fs}
	svc, _, _ := newTestService(t, be, ag, gh)

	in := store.Intake{
		ID: "intake-dupfail", Bot: "main-bot", ChatID: "oc_chat",
		Repo: "1b-coach/mr-1b", RootMessageID: "om_root3",
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	if _, err := fs.CreateIntake(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: in.ID, MessageID: "om_done", SenderOpenID: "ou_req",
		Role: RoleUser, Text: "可以了", CreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	svc.processIntake(context.Background(), in)

	if n := gh.createCount(); n != 0 {
		t.Fatalf("CreateIssue calls = %d, want 0", n)
	}
	svc.mu.Lock()
	until, active := svc.failureBackoff[in.ID]
	svc.mu.Unlock()
	if !active || time.Now().After(until) {
		t.Fatalf("failureBackoff not active: now=%v until=%v active=%v", time.Now(), until, active)
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
}
