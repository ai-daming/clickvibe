package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Dispatch-side freshness gate for wait-notice rows (issue #455 release
// hardening). The enqueue-side gate classifies with the evidence available
// when the SSE frame was handled; this gate re-compares the journaled
// episode identity against the daemon's live external_wait_episode
// projection immediately before the row's FIRST outbound send, so a row
// that sat in the outbox past a confirmed recovery — or past a later
// episode — never delivers. Past the first attempt the generic outbox
// policy takes over: the marker never lets the gate re-run, retries keep
// the same payload and stable Feishu UUID, and an attempted send is never
// reinterpreted as unsent. Only rows carrying a WaitNotice journal are
// gated; every other outbox kind is untouched and Daemon-side recovery is
// never blocked by a parked notice.

type waitNoticeFreshness int

const (
	waitNoticeFresh waitNoticeFreshness = iota
	waitNoticeStale
	waitNoticeUndecided
)

// waitNoticeFreshnessReadTimeout bounds the single pure detail read the
// gate may spend before the send.
const waitNoticeFreshnessReadTimeout = 2 * time.Second

// deliverWaitNoticeGate runs the pre-send freshness gate for one
// wait-notice row. It reports false when the row was handled here (kept
// pending or cancelled) and true when the dispatch may proceed to its
// single-dispatch claim and send.
func (a *App) deliverWaitNoticeGate(ctx context.Context, item store.Outbox, p *store.OutboundPayload) bool {
	if p.WaitNotice == nil || p.WaitNotice.EpisodeStartedAt == "" || p.WaitNotice.TaskID == "" {
		// A degenerate journal has no identity to compare: deliver per the
		// generic policy, never cancel on absence of bookkeeping.
		return true
	}
	verdict, cause := a.waitNoticeFreshness(ctx, item, p.WaitNotice)
	switch verdict {
	case waitNoticeUndecided:
		a.logger().Warn("wait notice freshness check failed; kept pending",
			"key", item.Key, "phase", "wait-notice:freshness", "cause", cause)
		return false
	case waitNoticeStale:
		cancelled, err := a.Store.CancelWaitNoticeRow(ctx, item.Key)
		if err != nil {
			a.logger().Error("stale wait notice cancellation failed; kept pending",
				"key", item.Key, "phase", "wait-notice:freshness",
				"cause", store.RootReactionPersistenceCause(err))
			return false
		}
		if cancelled {
			a.logger().Warn("stale wait notice cancelled before dispatch",
				"key", item.Key, "phase", "wait-notice:freshness", "cause", cause)
		}
		return false
	}
	return true
}

// claimWaitTextDispatch claims the durable single-dispatch checkpoint of a
// wait text row (issue #455 release hardening). The caller must have
// verified the payload marker is absent — an existing marker is a prior
// attempt with unknown outcome and parks before this helper runs. It
// reports false when the row was handled (kept pending after a claim
// failure) and true when the one send may proceed.
func (a *App) claimWaitTextDispatch(ctx context.Context, item store.Outbox, kind string) bool {
	claimed, err := a.Store.MarkWaitTextDispatching(ctx, item.Key)
	if err != nil {
		a.logger().Error("wait text dispatch claim failed; kept pending",
			"key", item.Key, "phase", kind, "cause", store.RootReactionPersistenceCause(err))
		return false
	}
	if !claimed {
		// Lost race with a prior attempt's claim: its outcome is unknown.
		a.parkWaitText(ctx, item, kind, "dispatch checkpoint claimed by a previous delivery attempt")
		return false
	}
	return true
}

// parkWaitText parks a wait text row after an ambiguous or already-claimed
// dispatch: parked rows never re-enter delivery, so no second remote write
// can happen without operator reconciliation. The cause is the bounded,
// single-line, redacted send diagnostic.
func (a *App) parkWaitText(ctx context.Context, item store.Outbox, kind, cause string) {
	if _, err := a.Store.ParkWaitTextRow(ctx, item.Key); err != nil {
		a.logger().Error("wait text parking failed; row stays pending",
			"key", item.Key, "phase", kind, "cause", cause,
			"persist_cause", store.RootReactionPersistenceCause(err))
		return
	}
	a.logger().Warn("wait text parked for operator reconciliation",
		"key", item.Key, "phase", kind, "cause", cause)
}

// waitNoticeFreshness classifies a never-attempted wait-notice row against
// the daemon's live episode projection. Cancellation needs positive
// evidence (a successful read proving the episode ended, moved to another
// issue, or was superseded by a different identity, or the task/binding
// being gone); a read failure or unsettled ownership is undecided — the row
// stays pending under the existing retry deadline and nothing is posted
// after an indeterminate check. An older daemon without the projection
// falls back to terminal states and the parked overlay identity; with no
// contradicting evidence the notice delivers (disclosed compatibility
// limit: an active attempt is indistinguishable from a recovered task).
func (a *App) waitNoticeFreshness(ctx context.Context, item store.Outbox, journal *store.WaitNoticeJournal) (waitNoticeFreshness, string) {
	route, ok := a.Config.Route(item.Bot, item.ChatID)
	if !ok {
		return waitNoticeUndecided, "notice chat has no configured route"
	}
	owner, ok := a.Bridge.Owners[strings.ToLower(strings.TrimSpace(route.Repo))]
	if !ok || owner == nil {
		return waitNoticeUndecided, "repository owner is not configured"
	}
	binding, err := a.Store.BindingByIssue(ctx, journal.IssueKey)
	if errors.Is(err, store.ErrNotFound) {
		return waitNoticeStale, "the bound issue has no binding anymore"
	}
	if err != nil {
		return waitNoticeUndecided, store.RootReactionPersistenceCause(err)
	}
	if binding.Bot != item.Bot || binding.ChatID != item.ChatID ||
		(binding.RootMessageID != "" && item.RootMessageID != "" && binding.RootMessageID != item.RootMessageID) {
		return waitNoticeStale, "binding no longer matches the notice topic"
	}
	if binding.TaskID != journal.TaskID {
		return waitNoticeStale, "the binding superseded the noticed task"
	}
	if binding.DaemonNodeID != journal.NodeID {
		if binding.DaemonNodeID == "" {
			return waitNoticeUndecided, "bound task ownership is unsettled"
		}
		return waitNoticeStale, "the task moved to another daemon node"
	}
	readCtx, cancel := context.WithTimeout(ctx, waitNoticeFreshnessReadTimeout)
	defer cancel()
	detail, err := owner.Task(readCtx, journal.TaskID)
	if err != nil {
		var apiErr *daemonclient.Error
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return waitNoticeStale, "the noticed task no longer exists"
		}
		return waitNoticeUndecided, owner.ErrorSummary(err)
	}
	if !strings.EqualFold(strings.TrimSpace(detail.IssueKey), journal.IssueKey) {
		return waitNoticeStale, "the live read names another issue"
	}
	switch detail.State {
	case "merged", "cancelled", "reconcile":
		return waitNoticeStale, "the task reached " + detail.State + "; the episode provably ended"
	}
	first, live, known := detail.WaitEpisodeIdentity()
	if known {
		if !live {
			return waitNoticeStale, "the daemon knows no live wait episode"
		}
		if !first.Equal(parseRFC3339Nano(journal.EpisodeStartedAt)) {
			return waitNoticeStale, "a different wait episode superseded the notice"
		}
		return waitNoticeFresh, ""
	}
	// Older daemon fallback.
	if overlay := detail.ExternalWait; overlay != nil {
		if !overlay.FirstFailedAt.Equal(parseRFC3339Nano(journal.EpisodeStartedAt)) {
			return waitNoticeStale, "the parked overlay identity changed"
		}
		return waitNoticeFresh, ""
	}
	return waitNoticeFresh, "older daemon without contradicting evidence"
}

// parseRFC3339Nano parses a journaled episode identity; a malformed value
// yields the zero time, which never compares equal to a real identity and
// therefore reads as stale on a known-projection daemon.
func parseRFC3339Nano(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}
