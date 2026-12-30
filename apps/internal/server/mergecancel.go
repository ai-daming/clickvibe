package server

// Merge-chain cancellation boundaries (#1133).
//
// A Runner poll's Claim request used to own the whole delivery chain it
// drove: the poll HTTP context reached resolvePending → land → h.Merge,
// so a poll timeout or disconnect canceled the merge gate's pre-write
// verification and then the same dead context failed the post-write
// confirmation read — the record was misjudged as an unknown merge
// receipt and escalated to a manual needs_input notice.
//
// The claim handler now derives its context from the Server lifecycle
// (see SetLifecycle), so a poll connection's death no longer cancels an
// in-flight delivery chain while the server's own shutdown still does.
// As defense in depth, the merge chain itself treats context.Canceled as
// the transport/shutdown interruption it is: before any write it joins
// the typed transient pre-write recovery, and after a write it confirms
// through one bounded live read — never through the dead context, and
// never as a forged "receipt unknown".

import (
	"context"
	"time"
)

// mergeCancelBound bounds the live context the merge chain derives when
// its caller's context was already canceled: the bounded read or the
// persisted recovery completes inside it or fails on its own deadline —
// a server shutdown neither waits forever on it nor forges a receipt.
const mergeCancelBound = time.Minute

// liveCancelCtx returns a context fit for the merge chain's own reads and
// persisted recoveries after the caller's context was canceled. A live
// context passes through unchanged; a canceled one is replaced by a
// bounded context detached from it — the in-flight merge write and its
// confirmation or state restore still finish (or fail on their own
// bound), instead of the dead context turning a real outcome into a
// forged "context canceled" receipt. The parent Server lifecycle stays
// out of reach by design here: this context only serves the bounded
// confirmation and persistence of work whose outcome is already in
// flight, never new unbounded progression.
func liveCancelCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), mergeCancelBound)
}
