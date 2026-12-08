package webauth

import "context"

// verifiedAdminKey keeps the verified identity separate from other context values.
type verifiedAdminKey struct{}

// WithVerifiedAdmin stores the authenticated admin's user ID on the
// request context. Call it only from the auth middleware after a verified
// admin cookie session — never from bearer-token paths — so downstream
// handlers can treat VerifiedAdmin as proof of an interactive admin login.
func WithVerifiedAdmin(ctx context.Context, userID int64) context.Context {
	return context.WithValue(ctx, verifiedAdminKey{}, userID)
}

// VerifiedAdmin returns the verified admin's user ID previously stored by
// WithVerifiedAdmin. The second result is false when no verified admin
// cookie session authenticated this request.
func VerifiedAdmin(ctx context.Context) (int64, bool) {
	userID, ok := ctx.Value(verifiedAdminKey{}).(int64)
	return userID, ok
}
