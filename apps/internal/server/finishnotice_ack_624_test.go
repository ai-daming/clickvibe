package server

// The Server must not clear the terminal notice's persisted identifier the
// moment the in-memory notification queue accepts a callback: a crash while
// the subscriber is still waiting would lose the completion notice. The
// identifier stays owed until the channel callback has actually returned; a
// restarted Server then replays the same stable id and the receivers' own
// persisted dedup prevents any duplicate line.

import (
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestFinishNoticeStaysOwedUntilSubscriberCallbackReturns(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &waitMergeGate{gated: &gated{fixture: f, state: "pending"}}
	s.hosts[pr.Name] = gate
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	got := make(chan p.Comment, 4)
	s.OnIssueMessage(func(it p.Item, c p.Comment) {
		if it.Project == pr.Name && it.Issue.ID == j.Issue.ID && c.Role == "server" {
			got <- c
			<-release
		}
	})
	// CI passes during the due re-drive: no lease is live, the terminal
	// decision arms the completion notice and emits it to the subscriber.
	gate.state = ""
	dueReconcile(t, s, 1)
	id := hash(pr.Name+"/"+j.Issue.ID, "finish")
	select {
	case c := <-got:
		if c.RequestID != id {
			t.Fatalf("the notice carries the stable identifier: %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the completion notice never reached the subscriber")
	}
	// The subscriber is still blocked in its callback: the persisted
	// identifier must remain owed, unlike the old clear-on-enqueue window.
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Hold != "closed" || d.FinishNotice != id {
		t.Fatalf("the notice stays owed while the callback is in flight: %+v", d)
	}

	// A restarted Server over the same records finds the owed identifier and
	// re-announces the very same stable id; its working subscriber accepts
	// and settles the marker.
	s2 := restart(t, s, pr)
	replayed := make(chan p.Comment, 4)
	s2.OnIssueMessage(func(it p.Item, c p.Comment) {
		if it.Project == pr.Name && it.Issue.ID == j.Issue.ID && c.Role == "server" {
			replayed <- c
		}
	})
	if job, err := s2.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	select {
	case c := <-replayed:
		if c.RequestID != id {
			t.Fatalf("the restarted Server must replay the same identifier: %+v", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the restarted Server lost the owed completion notice")
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.FinishNotice != "" {
		t.Fatalf("the accepted replay settles the persisted identifier: %+v", d)
	}
	// A further pass of the settled terminal never emits again.
	if job, err := s2.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	select {
	case c := <-replayed:
		t.Fatalf("a settled notice must not re-emit: %+v", c)
	case <-time.After(50 * time.Millisecond):
	}
}
