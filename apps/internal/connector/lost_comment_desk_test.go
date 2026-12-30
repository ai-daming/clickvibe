package connector

// lostCommentDesk wraps a mockDesk for the shared-topic disclosure gate
// harness, which builds an engine over it and reads the desk through the
// embedded mock.
type lostCommentDesk struct {
	*mockDesk
}
