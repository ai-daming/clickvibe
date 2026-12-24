package protocol

import "errors"

// Web reply replay sentinels. Server.Act verifies an ID-carrying Web reply
// against the issue's real comment thread before writing, and returns these
// so transport layers can map them (409 for conflict, 503 for unknown)
// through errors.Is instead of string matching.
var (
	// ErrReplyConflict marks a Web reply retry that must not be applied: the
	// request ID already names a delivered comment with different content,
	// or the comment is present while the hold it answered is still set, or
	// the reply's expected status no longer matches. The console refreshes
	// the issue's latest facts and asks the user to re-decide.
	ErrReplyConflict = errors.New("web reply conflict")

	// ErrReplyUnknown marks a Web reply whose outcome cannot be determined
	// because the comment thread could not be read or the comment write was
	// not confirmed. The request may already have taken effect, so reconcile
	// the original request and issue facts before retrying. The cause
	// travels sanitized inside the wrapped error.
	ErrReplyUnknown = errors.New("web reply result unknown")
)
