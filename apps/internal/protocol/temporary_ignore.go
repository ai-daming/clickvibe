package protocol

import "context"

// TemporaryIgnoreLabel is the exclusion label a temporary-ignore create
// attaches atomically with the project's required label and the request
// marker, so the new issue is never claimable from the moment it exists.
// It matches the exclusion label the Server claim admission already
// recognizes (server/project.go exclusionLabel).
const TemporaryIgnoreLabel = "clickvibe:ignore"

// TemporaryIgnoreHost is an optional host capability: create an issue that
// carries TemporaryIgnoreLabel from the moment of creation, and later
// remove only that label. Hosts that cannot attach a label in the same
// write as the create must not implement this interface: a create-then-
// label sequence leaves a window in which a Runner could claim the issue.
//
// Both methods belong to the request that produced the issue:
//
//   - Original request ownership. requestID identifies the original
//     create request of the issue. The host verifies, from repository
//     facts, that the issue carries that request's marker before writing.
//     When ownership cannot be established — no request marker, a marker
//     belonging to a different request, or the lookup itself fails — the
//     method fails closed and returns an error without modifying labels:
//     it never guesses.
//
//   - Fresh readback. The returned Issue is read back from the backend
//     after the write, so the caller sees the labels as the backend holds
//     them now, not as the write reported them. Callers must compare the
//     readback against expectations instead of trusting the write alone.
//
//   - Protection missing is a known issue plus an error. When the readback
//     does not show TemporaryIgnoreLabel after create, or still shows it
//     after remove where removal was expected to have taken effect
//     otherwise, the method returns the read-back Issue together with a
//     non-nil error naming the discrepancy: the caller reports the actual
//     risk and never claims the issue is protected.
//
//   - Only the temporary label changes. Removal removes only the label
//     this capability set; human-added and other labels, the required
//     project label and the request marker are preserved.
//
// Existing Create and Host behavior is untouched: ordinary creates never
// gain this label, and hosts without the capability keep working through
// Host alone.
type TemporaryIgnoreHost interface {
	Host
	// CreateWithTemporaryIgnore creates an issue whose labels include
	// TemporaryIgnoreLabel, the project's required label and the request
	// marker, in the same write. On success it returns the freshly read
	// back issue. If the readback lacks TemporaryIgnoreLabel it returns
	// the issue plus an error. When the backend cannot attach labels in
	// the same write as the create, it fails before any mutation instead
	// of falling back to create-then-label.
	CreateWithTemporaryIgnore(ctx context.Context, title, body, requestID string) (Issue, error)
	// RemoveTemporaryIgnore removes TemporaryIgnoreLabel from the issue
	// created by requestID, after verifying the issue's request marker,
	// and returns the freshly read back issue. It removes no other label.
	// If the readback still shows TemporaryIgnoreLabel it returns the
	// issue plus an error. Ownership that cannot be verified fails closed.
	RemoveTemporaryIgnore(ctx context.Context, issueID, requestID string) (Issue, error)
}

// TemporaryIgnore reports whether h offers the optional temporary-ignore
// capability, and returns it as such. ok is false for hosts that only
// implement Host, including backends that cannot attach a label in the
// same write as the create.
func TemporaryIgnore(h Host) (TemporaryIgnoreHost, bool) {
	t, ok := h.(TemporaryIgnoreHost)
	return t, ok
}

// TemporaryIgnoreProofHost is an optional host capability running parallel
// to TemporaryIgnoreHost: the same temporary-ignore create and removal,
// but each call carries an opaque proof credential so the backend can
// verify, from facts it obtained itself, that the caller of the removal is
// the one that performed the protected create. No host, Server, receipt or
// downstream logic is implemented here — this is the shared interface
// skeleton only.
//
// The proof returned by CreateWithTemporaryIgnoreProof is the bounded,
// opaque credential this host obtained from the original create response.
// The Server persists it with the same request and issue receipt; it is
// used only to verify a later removal by the same host. It must never be
// reconstructed or substituted from an ordinary read-back, a marker search,
// or a lost write response: none of those carry the credential.
type TemporaryIgnoreProofHost interface {
	Host
	// CreateWithTemporaryIgnoreProof behaves like CreateWithTemporaryIgnore
	// (same-write label attach, fresh readback, fail-closed) and additionally
	// returns the bounded opaque proof credential minted from the original
	// create response. If the create fails or the readback lacks
	// TemporaryIgnoreLabel, the proof value is unspecified and must not be
	// used.
	CreateWithTemporaryIgnoreProof(ctx context.Context, title, body, requestID string) (Issue, string, error)
	// RemoveTemporaryIgnoreWithProof behaves like RemoveTemporaryIgnore
	// (request-marker verification, only-this-label removal, fresh readback,
	// fail-closed on unverifiable ownership) and additionally requires proof
	// — the exact credential this host returned from the original
	// CreateWithTemporaryIgnoreProof for the same issue and request. A proof
	// that does not verify, or a credential that cannot be obtained from
	// stored facts, fails closed with zero writes: the label stays and the
	// error says why.
	RemoveTemporaryIgnoreWithProof(ctx context.Context, issueID, requestID, proof string) (Issue, error)
}

// TemporaryIgnoreProof reports whether h offers the proof-carrying variant
// of the temporary-ignore capability, and returns it as such. ok is false
// for hosts implementing only TemporaryIgnoreHost or only Host.
func TemporaryIgnoreProof(h Host) (TemporaryIgnoreProofHost, bool) {
	t, ok := h.(TemporaryIgnoreProofHost)
	return t, ok
}

// RequestMarkerVerifier is an optional host capability that judges one
// freshly read issue against the backend's own request-marker convention
// without any search: GitHub hides the marker in the issue body, the
// local backend carries it as a label. A replay of a recorded create
// uses it to check the original protected-create facts against the
// issue as the backend holds it now — a marker search that cannot run
// or confirm says nothing about what the fresh read itself shows.
type RequestMarkerVerifier interface {
	// IssueHasRequestMarker reports whether issue carries the create
	// request marker of requestID. It performs no I/O and never writes.
	IssueHasRequestMarker(issue Issue, requestID string) bool
}
