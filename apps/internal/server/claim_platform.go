package server

import (
	"context"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The claim entry stores the Runner's optional platform declaration in the
// request context after the ordinary bearer authorization, so the dispatch
// paths read a request-local fact instead of stored state. A claim that
// enters through Server.Claim directly — or a request without a usable
// ClaimPlatformHeader — reads as unknown. Unknown is never a satisfied
// mandatory condition; this wave only establishes the declaration, the
// ordinary and queue dispatch judgments are unchanged until #1022 wave 2.
type claimPlatformKey struct{}

// claimContext attaches the request's optional platform declaration to the
// authenticated request context. A missing or malformed header stays
// absent: unknown is never a satisfied mandatory condition.
func claimContext(ctx context.Context, header string) context.Context {
	if plat, ok := p.ParseRunnerPlatform(header); ok {
		ctx = context.WithValue(ctx, claimPlatformKey{}, plat)
	}
	return ctx
}

// claimPlatformOf extracts the request-local platform declaration. The
// bool result is false — and the value unknown — whenever the request did
// not carry a valid declaration.
func claimPlatformOf(ctx context.Context) (p.RunnerPlatform, bool) {
	plat, ok := ctx.Value(claimPlatformKey{}).(p.RunnerPlatform)
	if !ok || plat.Unknown() {
		return p.RunnerPlatform{}, false
	}
	return plat, true
}
