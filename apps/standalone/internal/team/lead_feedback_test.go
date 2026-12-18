package team

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// memSink satisfies the live-feedback contract with no pending feedback.
func (s *memSink) Feedback(context.Context) (string, error) { return "", nil }

type feedbackSink struct {
	*memSink
	// Simulate a request arriving after the first assignment.
	turns int
	err   error
}

func (s *feedbackSink) Feedback(context.Context) (string, error) {
	s.turns++
	if s.err != nil {
		return "", s.err
	}
	if s.turns == 1 {
		return "", nil
	}
	return "\nreply: keep both changes", nil
}

func TestLeadSeesAdditionAfterWorkerReturns(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/with-feedback"
	lead := fakeModel(t, dir, "lead", `if [ "$n" -gt 1 ]; then test "$(grep -c 'keep both changes' "$d.in-$n.md")" = 1 || exit 13; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"first","task":"make initial change"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"more","task":"implement addition"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `if [ "$n" = 2 ]; then grep -q 'keep both changes' "$d.in-2.md" || exit 14; fi
echo yes > "$n.txt"`, []string{
		`{"name":"cv_done","arguments":{"summary":"first"}}`,
		`{"name":"cv_done","arguments":{"summary":"more"}}`,
	})
	review := fakeModel(t, dir, "review", `test -f 1.txt && test -f 2.txt && grep -q 'keep both changes' "$d.in-1.md" || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"both present"}}`,
	})
	sink := &feedbackSink{memSink: &memSink{repo: repo}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r, e := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: review}, dir, sink)
	if e != nil || r.Status != "ready" || sink.turns != 3 || r.FeedbackDigest != p.FeedbackDigest("\nreply: keep both changes") || !strings.Contains(r.Evidence, "first") || !strings.Contains(r.Evidence, "more") {
		t.Fatal(e, r, sink.turns)
	}
}

func TestLeadFeedbackReadFailureStopsBeforeModel(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/read-failure"
	lead := fakeModel(t, dir, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"should not run"}}`})
	sink := &feedbackSink{memSink: &memSink{repo: repo}, err: errors.New("feedback unavailable")}
	_, e := Run(t.Context(), j, p.Models{Lead: lead}, dir, sink)
	if e == nil || !strings.Contains(e.Error(), "feedback unavailable") || sink.hasEvent("model_in", "Agent: lead") {
		t.Fatal(e, sink.kinds())
	}
}
