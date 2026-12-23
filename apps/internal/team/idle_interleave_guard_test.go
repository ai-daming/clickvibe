package team

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The #783 replay: empty cv_inbox turns interleaved between idle cv_wait
// calls must not restart the streak — the third fruitless cv_wait aborts.
func TestIdleWaitsCountAcrossEmptyInboxQueries(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-interleave"
	j.Digest = "d-idle-interleave"

	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_inbox","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_inbox","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"should never be reached"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           lead,
		Worker:         []string{"true"},
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	_, err := Run(context.Background(), j, models, dir, sink)
	if err == nil {
		t.Fatal("expected interleaved idle waits to abort")
	}
	if !strings.Contains(err.Error(), "cv_wait 3 consecutive times") ||
		!strings.Contains(err.Error(), "no new input") {
		t.Fatalf("unexpected stop cause: %v", err)
	}
	if n := invocations(t, bin, "lead"); n != 5 {
		t.Fatalf("expected lead called 5 times, got %d", n)
	}
}

// Genuine progress (a real assign) after idle waits must not be mis-stopped,
// and idle waits after real work still count toward the breaker.
func TestIdleWaitsStillCountAfterGenuineWork(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-after-work"
	j.Digest = "d-idle-after-work"

	worker := fakeModelIn(t, bin, "worker", "", []string{
		`{"name":"cv_done","arguments":{"summary":"worker finished"}}`,
	})
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"do work"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"should never be reached"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           lead,
		Worker:         worker,
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	_, err := Run(context.Background(), j, models, dir, sink)
	if err == nil {
		t.Fatal("expected idle waits after real work to still abort")
	}
	if !strings.Contains(err.Error(), "cv_wait 3 consecutive times") {
		t.Fatalf("unexpected stop cause: %v", err)
	}
}
