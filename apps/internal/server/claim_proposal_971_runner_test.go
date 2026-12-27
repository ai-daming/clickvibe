package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// The Runner side of #971, on the real production wiring that the in-process
// claim tests cannot observe: a real Runner poll loop (node.Serve) talks to a
// real Server over HTTP, and the issue with a pending body proposal must
// never reach the Runner's launch path — while other eligible work launches,
// while the proposal stays undecided across repeated polls, and it must
// launch again once the proposal is decided. The team round itself is the
// same documented scripted stand-in the suite uses elsewhere
// (TestQueuePollFullRunner): everything around it — poll, claim, dispatch,
// lease admission, result delivery — is the real Runner and Server code.
func TestClaim971RunnerPollSkipsPendingProposal(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	// The ordinary reply ends the question and leaves the proposal pending (#951).
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "收到，稍后决定"}); err != nil {
		t.Fatal(err)
	}
	// The second issue must be launchable; its earlier creation keeps the
	// scan order stable.
	later := time.Now().UTC().Add(time.Minute)
	f.issues = append(f.issues, p.Issue{ID: "other", Title: "work", Body: "goal", CreatedAt: later})
	// The original claim's lease is expired: only the pending proposal can
	// keep the issue out of the Runner's hands.
	s.leases.Lock()
	s.active[j.Claim].Until = s.now().Add(-time.Minute)
	s.leases.Unlock()

	web := httptest.NewServer(s.Handler("key", "admin", "pw", nil))
	defer web.Close()
	cfg := node.Config{Server: web.URL, Capacity: 1, PollSeconds: 1, Models: p.Models{Lead: []string{"no-lead"}, Worker: []string{"no-worker"}, Reviewer: []string{"no-reviewer"}}}
	var launched []string
	// Each Serve call is one independent once-pull — its own runtime
	// directory, the way `clickvibe-runner -once` runs as a fresh process
	// per pull.
	run := func(_ context.Context, job p.Job, _ p.Models, _ string, _ p.Sink, _ ...team.RunOption) (p.Result, error) {
		launched = append(launched, job.Issue.ID)
		return p.Result{Status: "needs_input", Summary: "held by the scripted round"}, nil
	}
	poll := func() {
		t.Helper()
		cfg.Runtime = t.TempDir()
		if err := node.Serve(ctx, cfg, "key", "", true, run); err != nil {
			t.Fatal(err)
		}
	}
	// Poll 1: only the untouched issue reaches the launch path.
	poll()
	if len(launched) != 1 || launched[0] != "other" {
		t.Fatalf("pending proposal must not dispatch its issue; other work must launch: %v", launched)
	}
	// Polls 2-4: the expired takeover tier also stays silent for the issue.
	for i := 0; i < 3; i++ {
		poll()
	}
	if len(launched) != 1 {
		t.Fatalf("pending proposal must keep the issue unlaunched across repeated polls: %v", launched)
	}

	// The decision resumes admission: a rejecting user hands the issue back
	// to the Runner on the original version.
	id := openProposalID(t, s, pr, j.Issue.ID)
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: id, RequestID: "web-rej-971r"}); err != nil {
		t.Fatal(err)
	}
	poll()
	if len(launched) != 2 || launched[1] != j.Issue.ID {
		t.Fatalf("the issue must launch after the proposal is rejected: %v", launched)
	}
}
