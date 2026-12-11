package github

import "github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"

// BodyWriteRecovery classifies the known statusless GraphQL diagnostic as a
// readback-only uncertainty: the caller must read the PR back and never
// replay the write.
func (e *prBodyReadbackError) BodyWriteRecovery() codehost.BodyWriteRecovery {
	return codehost.BodyWriteReadbackOnly
}

// BodyWriteRecovery classifies a command failure: a transient PR body update
// may be reconciled and retried, everything else never recovers automatically.
func (e *commandError) BodyWriteRecovery() codehost.BodyWriteRecovery {
	if e.transientPRBodyUpdate {
		return codehost.BodyWriteReconcileAndRetry
	}
	return codehost.BodyWriteNotRecoverable
}
