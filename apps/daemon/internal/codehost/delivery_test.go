package codehost

import (
	"errors"
	"fmt"
	"testing"
)

type fakeProviderBodyWriteError struct{ recovery BodyWriteRecovery }

func (e *fakeProviderBodyWriteError) Error() string { return "fake provider body write failure" }

func (e *fakeProviderBodyWriteError) BodyWriteRecovery() BodyWriteRecovery { return e.recovery }

func TestBodyWriteRecoveryFor(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want BodyWriteRecovery
	}{
		{"readback only wrapped", fmt.Errorf("write PR body: %w", &fakeProviderBodyWriteError{recovery: BodyWriteReadbackOnly}), BodyWriteReadbackOnly},
		{"reconcile and retry wrapped", fmt.Errorf("write PR body: %w", &fakeProviderBodyWriteError{recovery: BodyWriteReconcileAndRetry}), BodyWriteReconcileAndRetry},
		{"not recoverable wrapped", fmt.Errorf("write PR body: %w", &fakeProviderBodyWriteError{recovery: BodyWriteNotRecoverable}), BodyWriteNotRecoverable},
		{"unknown recovery value fails closed", fmt.Errorf("write PR body: %w", &fakeProviderBodyWriteError{recovery: BodyWriteRecovery(99)}), BodyWriteNotRecoverable},
		{"plain error", errors.New("write PR body: connection reset"), BodyWriteNotRecoverable},
		{"nil error", nil, BodyWriteNotRecoverable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BodyWriteRecoveryFor(tc.err); got != tc.want {
				t.Fatalf("BodyWriteRecoveryFor(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
