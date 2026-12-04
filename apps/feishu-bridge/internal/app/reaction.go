package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// runRootReactions delivers durable dynamic root-topic reaction writes
// (bot-owned create/delete against Feishu reaction ids) on a dedicated
// supervised loop, fully separate from the text/card outbox and the SSE
// bridge node, so a slow or failing Feishu reaction API can never delay or
// cancel any primary app worker. Like the other loops it processes one
// bounded batch per tick and only returns when the runtime context is
// cancelled — no transient claim/store/API failure ever reaches the fatal
// supervisor.
func (a *App) runRootReactions(ctx context.Context) error {
	ticker := time.NewTicker(reactionPollEvery)
	defer ticker.Stop()
	for {
		a.pollRootReactions(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// pollRootReactions claims and delivers at most reactionBatchLimit root
// reaction operations per pass, in insertion order. Claim and store errors
// are transient by definition (the claim transaction either committed or
// not): they are logged and end the pass — the idempotent claim resumes on
// the next tick, never inside a tight loop, and no error is returned to the
// supervisor. Unknown records are the normal empty-queue answer.
func (a *App) pollRootReactions(ctx context.Context) {
	for range reactionBatchLimit {
		item, err := a.Store.ClaimRootReaction(ctx)
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				a.logger().Warn("root reaction claim failed; pass ends, resumed on next tick",
					"cause", reactionPersistCause(err))
			}
			return
		}
		a.deliverRootReaction(ctx, item)
		if ctx.Err() != nil {
			return
		}
	}
}

// deliverRootReaction performs one claimed dynamic reaction write against
// the exact root message: a claimed reaction id deletes that bot-owned
// reaction, an empty one creates the claimed desired emoji. ClaimRootReaction
// has already committed the frozen snapshot in its own single transaction,
// so no SQLite transaction is ever held while talking to Feishu.
func (a *App) deliverRootReaction(ctx context.Context, item store.RootReaction) {
	client := a.Bots[item.Bot]
	if client == nil {
		// Configuration drift: the owning bot has no transport. Park the
		// record for human reconciliation instead of spinning forever.
		a.parkRootReaction(item, errors.New("no feishu transport for the owning bot"), "dispatch")
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if item.ReactionID != "" {
		// Delete the reaction captured by the claim; a later desired change
		// (including cancellation) is claimed as a fresh operation after it.
		err := client.DeleteReaction(opCtx, item.MessageID, item.ReactionID)
		a.settleRootReaction(ctx, item, "", err, "delete")
		return
	}
	id, err := client.CreateReaction(opCtx, item.MessageID, item.DesiredEmoji)
	a.settleRootReaction(ctx, item, id, err, "create")
}

// settleRootReaction persists the outcome of one dispatched remote write. A
// local acknowledgement failure must never reopen the landed remote write:
// completion leaves the record in its sending state (the next writable
// restart parks it as uncertain), and a sending record is never claimable.
func (a *App) settleRootReaction(ctx context.Context, item store.RootReaction, reactionID string, remoteErr error, phase string) {
	if remoteErr != nil {
		// Any failed or ambiguous remote outcome — including a cancellation
		// after dispatch, where the write may still have landed — parks the
		// record as uncertain. Dynamic writes are never blindly retried.
		a.parkRootReaction(item, remoteErr, phase)
		return
	}
	if err := a.persistRootReactionOutcome(func(ctx context.Context) error {
		return a.Store.CompleteRootReaction(ctx, item, reactionID)
	}); err != nil && ctx.Err() == nil {
		a.logger().Error("root reaction completion failed; the landed write stays parked, never reopened",
			"phase", phase, "bot", item.Bot, "message", item.MessageID,
			"persist_cause", reactionPersistCause(err))
	}
}

// parkRootReaction marks a claimed item uncertain and logs the safe cause
// with the phase and limited routing context (bot and root message id only —
// the transport's cause strings are already bounded, single-line and
// secret-redacted, and nothing else from the exchange is ever echoed). The
// detached persistence window keeps the durable park effective even while
// the process is shutting down.
func (a *App) parkRootReaction(item store.RootReaction, cause error, phase string) {
	err := a.persistRootReactionOutcome(func(ctx context.Context) error {
		return a.Store.MarkRootReactionUncertain(ctx, item)
	})
	log := a.logger()
	if err != nil {
		// The uncertainty could not be persisted: the residual sending state
		// converts to uncertain on the next writable restart, and the remote
		// write is never reopened meanwhile (sending is not claimable).
		log.Warn("root reaction failed; could not persist uncertainty",
			"phase", phase, "bot", item.Bot, "message", item.MessageID,
			"cause", cause.Error(), "persist_cause", reactionPersistCause(err))
		return
	}
	log.Warn("root reaction failed; parked as uncertain",
		"phase", phase, "bot", item.Bot, "message", item.MessageID, "cause", cause.Error())
}

// reactionPersistCause classifies a local SQLite persistence failure into a
// fixed, bounded, single-line cause for the persist-failure logs. Typed
// database/sql sentinels and the modernc driver's sqlite result codes map to
// actionable categories (closed handle, lock contention, constraint
// violation, cancellation/interruption, disk-level failures); an unclassified
// typed code keeps a concise numeric suffix for triage. The raw error text is
// never echoed, because driver messages can embed SQL fragments,
// table/column names and file paths — and the line must stay
// secret-redacted by construction.
func reactionPersistCause(err error) string {
	switch {
	case err == nil:
		return "unknown persistence failure"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		// Only the detached persistence grace window carries a deadline here:
		// expiry means the outcome write itself stalled.
		return "persistence deadline exceeded"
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

// persistRootReactionOutcome runs a standalone store write on a short
// detached context so a cancelled or finished runtime context cannot lose
// the outcome of a remote write that already landed (or is already parked).
// The bound also caps the extra shutdown delay this persistence can cause.
func (a *App) persistRootReactionOutcome(fn func(context.Context) error) error {
	persistCtx, cancel := context.WithTimeout(context.Background(), reactionPersistGrace)
	defer cancel()
	return fn(persistCtx)
}
