package connector

import (
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// auditLedgerStatus is the bounded local view used by diagnostics and tests.
type auditLedgerStatus struct {
	Pending       int
	Permanent     int
	OpenAttempts  int
	PendingChecks int
	FirstPending  string
	FirstCheck    string
}

func (l *auditLedger) status() auditLedgerStatus {
	if l == nil {
		return auditLedgerStatus{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st := auditLedgerStatus{Pending: len(l.state.Pending)}
	for id, rec := range l.state.Pending {
		if rec.Permanent {
			st.Permanent++
		}
		if st.FirstPending == "" || id < st.FirstPending {
			st.FirstPending = id
		}
	}
	for _, rec := range l.state.Attempts {
		if rec.PendingCheck {
			st.PendingChecks++
			if st.FirstCheck == "" {
				st.FirstCheck = rec.Cause
			}
		} else {
			st.OpenAttempts++
		}
	}
	return st
}

func ledgerConflictPermanent(res protocol.AuditWriteResult) bool {
	return res.Outcome == protocol.AuditUnpreserved &&
		strings.Contains(strings.ToLower(res.Diagnostic), "conflict")
}
