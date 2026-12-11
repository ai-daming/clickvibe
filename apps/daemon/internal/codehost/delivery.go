package codehost

import "errors"

// BodyWriteRecovery classifies an uncertain body-write failure for the caller's
// recovery path: readback-only settles through an authoritative read, while
// reconcile-and-retry may replay a transient failure. The zero value never
// recovers automatically.
type BodyWriteRecovery int

const (
	// BodyWriteNotRecoverable marks a failure with no safe automatic recovery.
	BodyWriteNotRecoverable BodyWriteRecovery = iota
	// BodyWriteReadbackOnly marks an uncertain write that must never be
	// replayed; only an authoritative readback may settle it.
	BodyWriteReadbackOnly
	// BodyWriteReconcileAndRetry marks a transient failure that may be
	// reconciled and retried with bounded backoff.
	BodyWriteReconcileAndRetry
)

// BodyWriteRecoveryFor classifies err through a provider error implementing
// BodyWriteRecovery() BodyWriteRecovery, falling back to no recovery.
func BodyWriteRecoveryFor(err error) BodyWriteRecovery {
	var classifier interface {
		BodyWriteRecovery() BodyWriteRecovery
	}
	if errors.As(err, &classifier) {
		switch recovery := classifier.BodyWriteRecovery(); recovery {
		case BodyWriteReadbackOnly, BodyWriteReconcileAndRetry:
			return recovery
		default:
			return BodyWriteNotRecoverable
		}
	}
	return BodyWriteNotRecoverable
}
