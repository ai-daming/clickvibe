// Caller version-constraint handoff for compatibility-line acquisition.
// The Runner entry derives simple comparator constraints (package.json
// engines.node ">=22.14.0") beside a declared compatibility line; the
// final selected release — reused from the cache or resolved from the
// official listing — must satisfy them, so the caller hands its own
// acceptance predicate in and every candidate concrete version is checked.
package provision

import "context"

type versionFilterKey struct{}

// WithVersionFilter attaches the caller's acceptance predicate for exact
// release tokens to ctx for one Acquire call. When set, the cache-reuse
// scan skips published releases the predicate rejects, and the Node.js
// compatibility-line resolution only accepts releases the predicate
// accepts: if the official listing has matching releases on the line but
// every one of them is rejected, resolution fails naming the declared
// constraints and asking for an exact version instead of downloading a
// release the caller would have to reject. The predicate must be a pure
// function of the exact version token. Without the option behavior is
// exactly as before; the Acquire signature and all other tool families
// are unchanged.
func WithVersionFilter(ctx context.Context, accept func(exactVersion string) bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, versionFilterKey{}, accept)
}

// versionFilterFromContext returns the caller's acceptance predicate, or
// nil when the caller set no constraint (accept everything).
func versionFilterFromContext(ctx context.Context) func(string) bool {
	if ctx == nil {
		return nil
	}
	f, _ := ctx.Value(versionFilterKey{}).(func(string) bool)
	return f
}

// acceptsVersion applies the caller's filter; a nil filter accepts
// everything.
func acceptsVersion(ctx context.Context, version string) bool {
	if f := versionFilterFromContext(ctx); f != nil {
		return f(version)
	}
	return true
}
