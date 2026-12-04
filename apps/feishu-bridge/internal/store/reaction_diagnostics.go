package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// RootReactionPersistenceCause classifies a local persistence failure into a
// fixed, bounded, single-line cause for the reaction persistence logs. It is
// shared by every root-reaction log site — the SSE desired-state warning and
// the delivery loop's claim/complete/park warnings — so the rendered
// diagnostics stay identical across those boundaries.
//
// Typed database/sql sentinels, known store sentinel errors and the modernc
// driver's sqlite result codes map to actionable categories (closed handle,
// lock contention, constraint violation, cancellation/interruption, disk
// failures); an unclassified typed code keeps a concise numeric suffix for
// triage. The context categories are deliberately generic — "cancelled" and
// "deadline exceeded" do not claim which window raised them, because callers
// run this against different contexts (the delivery loop's detached
// persistence grace window, the SSE flow's runtime context). The raw error
// text is never echoed: driver and trigger messages can embed SQL fragments,
// table/column names, file paths and arbitrary injected content — and the
// line must stay secret-redacted by construction.
func RootReactionPersistenceCause(err error) string {
	switch {
	case err == nil:
		return "unknown persistence failure"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, ErrNotFound):
		return "record not found"
	case errors.Is(err, ErrConflict):
		return "record state conflict"
	case errors.Is(err, sql.ErrTxDone):
		return "transaction already finished"
	case errors.Is(err, sql.ErrConnDone), err.Error() == "sql: database is closed":
		// A closed handle surfaces as the unexported errDBClosed text or, on
		// released connections, as the exported ErrConnDone sentinel.
		return "database handle closed"
	}
	var sqlErr *sqlite.Error
	if errors.As(err, &sqlErr) {
		// Primary result code: extended codes carry their reason in the
		// higher bits, so mask before matching.
		code := sqlErr.Code() & 0xff
		switch code {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return "database locked or busy"
		case sqlite3.SQLITE_CONSTRAINT:
			return "constraint violation"
		case sqlite3.SQLITE_INTERRUPT, sqlite3.SQLITE_ABORT:
			return "operation interrupted"
		case sqlite3.SQLITE_READONLY:
			return "database is read-only"
		case sqlite3.SQLITE_IOERR:
			return "disk i/o failure"
		case sqlite3.SQLITE_FULL:
			return "database full"
		case sqlite3.SQLITE_CANTOPEN:
			return "cannot open database file"
		case sqlite3.SQLITE_CORRUPT:
			return "database corruption detected"
		}
		return fmt.Sprintf("sqlite failure code=%d", code)
	}
	return "unknown persistence failure"
}
