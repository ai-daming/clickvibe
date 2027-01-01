package protocol

import (
	"context"
	"errors"
	"fmt"
)

// ErrDeskWriteRefused is the sentinel wrapped by every desk write-time
// authorization refusal. A caller (or host) can test it with errors.Is to
// distinguish "refused before any write" from an uncertain external
// outcome: a refused write never reached the backend.
var ErrDeskWriteRefused = errors.New("desk write refused before any write")

// DeskWriteOp names the external write a desk write-time gate is asked to
// authorize. The values match DeskReceipt.Op.
type DeskWriteOp string

const (
	// DeskWriteCreate is the issue-creation write (one atomic write that
	// carries the temporary-ignore label from birth).
	DeskWriteCreate     DeskWriteOp = "create"
	DeskWriteDependency DeskWriteOp = "dependency"
	// DeskWriteRelease is the temporary-ignore label removal write.
	DeskWriteRelease DeskWriteOp = "release"
)

// DeskWriteGate is the write-time authorization checkpoint between a
// prepared desk operation and its actual external write. The desk
// execution (DeskPrepare/DeskRelease) puts one gate into the host call's
// context; the host consults it immediately before issuing its external
// write — for the Local backend after the write content is fully prepared
// and before the pm branch ref is updated, for the GitHub backend after
// the preflight and before the GraphQL mutation. Hosts without a gate in
// the context behave exactly as before (historical single-item paths are
// untouched).
//
// The gate is read-only at write time: it re-checks the durable series
// facts and either allows the write or refuses it with a DeskError whose
// Unwrap is ErrDeskWriteRefused. A refusal is always a zero-write
// outcome; the caller reconciles by reading, never by retrying the write
// against a stale authorization.
type DeskWriteGate interface {
	// AllowWrite judges one external write named by op for the item bound
	// to requestID. A nil return authorizes the write; a non-nil return
	// refuses it before any external mutation. The gate never performs
	// external writes of its own: an old pending attempt with an unknown
	// outcome is refused and settled from read-only facts.
	AllowWrite(op DeskWriteOp, requestID string) error
}

// deskWriteGateKey is the unexported context key of the write gate.
type deskWriteGateKey struct{}

// WithDeskWriteGate returns a context carrying gate for the host calls
// made with it.
func WithDeskWriteGate(ctx context.Context, gate DeskWriteGate) context.Context {
	return context.WithValue(ctx, deskWriteGateKey{}, gate)
}

// DeskWriteGateOf returns the context's write gate, or nil when the call
// carries no desk context (historical behaviour applies unchanged).
func DeskWriteGateOf(ctx context.Context) DeskWriteGate {
	gate, _ := ctx.Value(deskWriteGateKey{}).(DeskWriteGate)
	return gate
}

// DeskWriteRefusal consults the context's write gate for one write. It
// returns nil when no gate is present (the historical path) or the gate
// allows the write; otherwise it returns a zero-write PreflightError
// wrapping the gate's refusal, so the caller can distinguish "refused
// before any write" from an uncertain external outcome.
func DeskWriteRefusal(ctx context.Context, op DeskWriteOp, requestID string) error {
	gate := DeskWriteGateOf(ctx)
	if gate == nil {
		return nil
	}
	if err := gate.AllowWrite(op, requestID); err != nil {
		return &PreflightError{Err: fmt.Errorf("%w: %v", ErrDeskWriteRefused, err)}
	}
	return nil
}

// Unwrap lets a desk refusal be recognized as ErrDeskWriteRefused across
// host and transport boundaries while still carrying its structured
// conflict body.
func (e *DeskError) Unwrap() error { return ErrDeskWriteRefused }
