package server

import (
	"context"
	"errors"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// #766: the public user Comment holds the issue's keyed lock, not the legacy
// project lock. While one issue's Comment is parked inside a slow Host call,
// a reply on another issue of the same project proceeds independently, the
// same issue's writes stay serialized behind it, a canceled waiter returns
// without writing, and read-only discussion queries and a live heartbeat
// keep running.
func TestCommentIssueLockParallelIssues(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	// A live team's heartbeat keeps renewing without the blocked issue.
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	f.issues = append(f.issues, p.Issue{ID: "second", Title: "other", Body: "goal", CreatedAt: time.Now().UTC()})
	// B is claimed and running on the second issue before A's host call
	// blocks: a new claim pass still serializes on the legacy project lock
	// in this batch, but B's own Spec write must not wait behind A.
	b, err := s.Claim(ctx)
	if err != nil || b.Claim == "" || b.Issue.ID != "second" {
		t.Fatal(err, b)
	}
	f.gateIssue = "opaque"
	f.commentGate = make(chan struct{})
	f.commentEntered = make(chan struct{})

	blocked := make(chan error, 1)
	go func() {
		blocked <- s.Comment(ctx, pr.Name, "opaque", p.Comment{Role: "user", Text: "A 的回复"})
	}()
	select {
	case <-f.commentEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("A's comment never reached the host")
	}

	// B's reply on another issue completes while A is still parked in the
	// host call; the read-only discussion view works at the same time.
	done := make(chan error, 1)
	go func() {
		done <- s.Comment(ctx, pr.Name, "second", p.Comment{Role: "user", Text: "B 的回复"})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("B's reply waited behind A's blocked host call")
	}
	if got := f.comments["second"]; len(got) != 1 || got[0].Text != "B 的回复" {
		t.Fatal(got)
	}
	if _, cs, err := s.Discussion(ctx, pr.Name, "second"); err != nil || len(cs) != 1 {
		t.Fatal(err, cs)
	}

	// B records its Spec while A is still parked inside the Host call.
	bi, err := s.hosts[pr.Name].Get(ctx, "second")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.recordSpec(ctx, b.Claim, digest(bi), "B 的实施计划"); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, "second")
	if err != nil || d.Spec != "B 的实施计划" || d.SpecDigest != digest(bi) {
		t.Fatal(err, d)
	}

	// The same issue stays serialized: a second reply on A neither enters
	// the host nor splits the key while A holds it.
	same := make(chan error, 1)
	go func() {
		same <- s.Comment(ctx, pr.Name, "opaque", p.Comment{Role: "user", Text: "A 的第二条"})
	}()
	select {
	case err := <-same:
		t.Fatalf("same-issue reply passed the held issue lock: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// A live team's heartbeat renews without touching any issue lock.
	lease, err := s.currentLease(j.Claim, true)
	if err != nil || !s.now().Before(lease.Until) {
		t.Fatal(err, lease)
	}

	// Canceling the waiting same-issue reply releases its keyed entry
	// without writing.
	cancelCtx, cancel := context.WithCancel(ctx)
	wait := make(chan error, 1)
	go func() {
		wait <- s.Comment(cancelCtx, pr.Name, "opaque", p.Comment{Role: "user", Text: "被取消的回复"})
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-wait:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled reply returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled reply never returned")
	}

	close(f.commentGate)
	if err := <-blocked; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-same:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("same-issue reply never followed the released holder")
	}
	if len(f.comments["opaque"]) != 2 {
		t.Fatal(f.comments["opaque"])
	}
}
