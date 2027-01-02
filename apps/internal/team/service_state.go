package team

// The cross-platform service-project launch state (issue #1221). A Team
// launch for a service project records the Runner's trusted service state
// path in the context: the node sets it before team.Run and QueueVerify,
// the formal container checks resolve it through the checks context, and
// the platform-local sandbox boundaries read the same recorded fact to
// tighten their profiles for service launches. Ordinary projects record
// nothing and keep today's behavior.

import "context"

type serviceStateKey struct{}

// WithServiceState marks ctx as a service project launch and records path.
// An empty path records nothing: the launch stays ordinary.
func WithServiceState(ctx context.Context, path string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if path == "" {
		return ctx
	}
	return context.WithValue(ctx, serviceStateKey{}, path)
}

// serviceStatePath returns the recorded service state path, or "" for an
// ordinary launch.
func serviceStatePath(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	path, _ := ctx.Value(serviceStateKey{}).(string)
	return path
}
