package protocol

import "context"

// HistoryOutcome is the actual terminal state of a historical issue
// (#843). It only reports evidence-backed facts: delivered requires real
// completion evidence, closed and cancelled come from the source host and
// the existing business facts. An item still open or with no verified
// terminal state leaves Outcome empty, and existing readers keep using
// the original Status field, which is unchanged.
type HistoryOutcome string

const (
	// OutcomeDelivered marks a historically delivered issue, backed by
	// verifiable completion evidence. A cancelled issue whose candidate
	// was partially merged before cancellation must not be marked
	// delivered.
	OutcomeDelivered HistoryOutcome = "delivered"
	// OutcomeClosed marks an issue closed on the source host without
	// delivery evidence.
	OutcomeClosed HistoryOutcome = "closed"
	// OutcomeCancelled marks an issue ClickVibe cancelled while the host
	// record may still exist (closed or even open on the host).
	OutcomeCancelled HistoryOutcome = "cancelled"
)

// HistoryPage is one page of a project-scoped historical issue listing
// (#843). Items reuse the existing Item type, optionally carrying
// HistoryOutcome in Item.Outcome; open items never appear here — this
// listing stays isolated from the default open-work query the Runner and
// to-do counts use.
//
// JSON shape agreed for /api/items/history:
//
//	{"items": [...], "next_cursor": "...", "partial": true, "reason": "..."}
//
// next_cursor is an opaque continuation token, present only when another
// page exists. partial and reason are optional: partial marks that the
// source could only be covered incompletely (page boundaries, missed
// records) and reason is a redacted, human-readable note of the known
// scope. A failed continuation keeps already-verified records: readers
// render the loaded page and surface the failure — never an empty or
// "complete" result.
type HistoryPage struct {
	Items      []Item `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	Partial    bool   `json:"partial,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// HistoryReader is the narrow optional capability for project-scoped
// history retrieval. It is deliberately separate from Desk and Host:
// servers and hosts that do not implement it keep their existing
// interfaces untouched; callers narrow with a type assertion. project
// names the configured project; cursor is "" for the first page and an
// opaque NextCursor token afterwards.
type HistoryReader interface {
	History(ctx context.Context, project, cursor string) (HistoryPage, error)
}

// DeliveredHistoryReader is the narrower optional capability for the
// delivered-only view (#978): a Server that can order delivered issues by
// their verifiable final completed-delivery time across the whole project
// implements it, and callers narrow with a type assertion. Callers without
// it keep the #977 source-order scan over HistoryReader pages, so every
// existing path is preserved. The cursor follows the same opaque
// first-page-""/NextCursor contract as HistoryReader.
type DeliveredHistoryReader interface {
	DeliveredHistory(ctx context.Context, project, cursor string) (HistoryPage, error)
}
