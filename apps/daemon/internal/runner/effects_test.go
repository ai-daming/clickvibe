package runner

import (
	"errors"
	"testing"
)

func TestEffectBarrierAllowsConfirmationAndRejectsNewWritesAfterSeal(t *testing.T) {
	var barrier effectBarrier
	writeContext, finish, err := barrier.enter(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	done := barrier.seal()
	select {
	case <-done:
		t.Fatal("the existing write was not counted")
	default:
	}
	if _, _, err := barrier.enter(t.Context()); !errors.Is(err, ErrHotDetach) {
		t.Fatalf("new write after seal = %v", err)
	}
	_, finishConfirmation, err := barrier.enter(writeContext)
	if err != nil {
		t.Fatalf("existing write cannot confirm: %v", err)
	}
	finishConfirmation()
	finish()
	select {
	case <-done:
	default:
		t.Fatal("the effect barrier did not clear after confirmation")
	}
}
