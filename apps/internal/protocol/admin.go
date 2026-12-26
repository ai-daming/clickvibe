package protocol

import "context"

// adminKey carries the caller identity the Server authenticated with its own
// management credentials. Only the Server's own HTTP mux sets it, after the
// Basic credentials matched the configured console user and password; a
// request that never passed that check carries no admin identity, and the
// client cannot forge one — the value never comes from a header or body the
// caller controls.
type adminKey struct{}

// WithAdmin marks a request whose caller passed the Server's management
// authentication. user is the authenticated Basic username.
func WithAdmin(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, adminKey{}, user)
}

// AdminUser reports the management-authenticated caller identity the Server
// stamped on this request, if any.
func AdminUser(ctx context.Context) (string, bool) {
	u, ok := ctx.Value(adminKey{}).(string)
	return u, ok && u != ""
}
