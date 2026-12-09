package runner

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPiAbortDuringReservedPromptIssue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	ds := mockPiWorkerSessions(t, NewPiTurns(1))
	cfg := mockSessionConfig(t)
	first := ds.New(ShimIdentity{TaskID: "fixture", ActorID: "canceled", Role: "worker"})
	defer func() {
		cancel()
		_ = first.Close()
	}()
	if err := first.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	issuing := make(chan struct{})
	issueCtx := context.WithValue(ctx, workerIssueKey{}, func(ctx context.Context) error {
		close(issuing)
		<-ctx.Done()
		return ctx.Err()
	})
	sent := make(chan error, 1)
	go func() { sent <- first.Send(issueCtx, "canceled", SendSteer) }()
	select {
	case <-issuing:
	case <-ctx.Done():
		t.Fatalf("did not enter prompt issue: %v", ctx.Err())
	}
	if err := first.Abort(ctx); err != nil {
		t.Fatalf("abort during prompt issue: %v", err)
	}
	select {
	case err := <-sent:
		if !errors.Is(err, errPiAdmission) || !errors.Is(err, context.Canceled) {
			t.Fatalf("prompt issue after abort: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("prompt issue did not stop: %v", ctx.Err())
	}

	nextCfg := mockSessionConfig(t)
	next := ds.New(ShimIdentity{TaskID: "fixture", ActorID: "next", Role: "worker"})
	defer next.Close()
	if err := next.Start(ctx, nextCfg); err != nil {
		t.Fatal(err)
	}
	if err := next.Send(ctx, "SETTLE", SendSteer); err != nil {
		t.Fatalf("next prompt after abort: %v", err)
	}
	if got := piWireCount(cfg.WorkDir, "prompt"); got != 0 {
		t.Fatalf("canceled Pi prompt writes = %d, want 0", got)
	}
	if got := piWireCount(nextCfg.WorkDir, "prompt"); got != 1 {
		t.Fatalf("next Pi prompt writes = %d, want 1", got)
	}
}
