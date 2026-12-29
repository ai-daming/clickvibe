// Selected Node.js runtime handoff for pnpm. Entry code selects and
// validates one absolute Node.js executable before acquiring pnpm; the
// probe must run the published pnpm launcher under that same runtime and
// never fall back to another cached or incidental PATH node.
package provision

import "context"

type nodeRuntimeKey struct{}

// WithNodeRuntime attaches the selected absolute Node.js executable path
// to ctx for an Acquire call. Only the pnpm functional probe consumes it:
// it runs the staged bin/pnpm launcher with that exact Node's bin
// directory prepended and refuses instead of trying any other Node when
// the selected runtime is unusable. The Acquire signature and all other
// tool families are unchanged.
func WithNodeRuntime(ctx context.Context, nodeExe string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, nodeRuntimeKey{}, nodeExe)
}

// nodeRuntimeFromContext returns the explicitly selected Node.js path, if
// any. A non-empty value means the caller pinned the runtime; the probe
// must not fall back to managed-cache or ambient PATH discovery.
func nodeRuntimeFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	v, _ := ctx.Value(nodeRuntimeKey{}).(string)
	return v, v != ""
}
