package team

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func idleWaitFixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	// The stand-in replaces a package global until cleanup, so run serially
	// when it is needed. Otherwise keep the real sandbox and parallel fixture.
	if useSandboxStandinIfNestedDenied(t) {
		return launchFixture(t)
	}
	return parallelFixture(t)
}

func TestIdleWaitSpinBreakerAbortsOnThirdConsecutiveWait(t *testing.T) {
	repo, bin, dir := idleWaitFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-wait-abort"
	j.Digest = "d-idle-abort"

	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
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
		t.Fatal("expected idle cv_wait loop to abort")
	}
	if !strings.Contains(err.Error(), "cv_wait 3 consecutive times") {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := invocations(t, bin, "lead"); n != 3 {
		t.Fatalf("expected lead called 3 times, got %d", n)
	}
	notes := 0
	for _, ev := range sink.events {
		if ev.Kind == "note" && ev.To == "lead" && strings.Contains(ev.Text, "No workers are currently running") {
			notes++
		}
	}
	if notes != 2 {
		t.Fatalf("expected 2 guidance notes before abort, got %d", notes)
	}
}

func TestIdleWaitCounterResetsOnAssign(t *testing.T) {
	repo, bin, dir := idleWaitFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-wait-reset"
	j.Digest = "d-idle-reset"

	worker := fakeModelIn(t, bin, "worker", "", []string{
		`{"name":"cv_done","arguments":{"summary":"worker finished"}}`,
	})
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"do work"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"completed after reset"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           lead,
		Worker:         worker,
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("expected assign to reset idle wait counter, got error: %v", err)
	}
	if res.Status != "no_changes" {
		t.Fatalf("expected no_changes, got %+v", res)
	}
}
