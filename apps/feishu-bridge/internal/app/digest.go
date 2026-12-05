package app

// The scheduled attention digest stage (issue #242): one supervised loop
// that, inside each configured trigger window, scans the route's daemon for
// open attentions past the minimum age and posts exactly one group-level
// digest card per bot/chat/repo/window. Dispatch rests on a permanent
// insert-once SQLite claim keyed by the window's civil identity (local date
// + trigger wall clock encoded as UTC): the row's existence alone suppresses
// every future post for that window, so a crash or an unknown outcome can
// never be followed by another send. Only a confirmed Feishu card refusal
// permits one immediate distinct-UUID text fallback inside the same call.
// Every physical POST is restricted to the same currently active window via
// its #239 gate, which rechecks the window after claiming.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	// digestTickEvery is the scheduling tick; windows are wall-minute
	// intervals, so a 30s tick cannot straddle one.
	digestTickEvery = 30 * time.Second
)

// runAttentionDigest is the supervised digest stage. It exits only when the
// drain context is cancelled; per-pass errors are logged with bounded,
// redacted single-line causes and never fail the bridge (failure
// isolation), matching the read-only, skip-and-continue contract.
func (a *App) runAttentionDigest(drain, _ context.Context) error {
	sched, err := newDigestSchedule(*a.Config.AttentionReminder)
	if err != nil {
		// Config validated at load; a failure here is a programming error
		// and must surface through supervision.
		return err
	}
	ticker := time.NewTicker(digestTickEvery)
	defer ticker.Stop()
	for drain.Err() == nil {
		a.digestPass(drain, sched)
		select {
		case <-drain.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

// digestPass performs one scheduling tick. Disabled stages are never
// spawned; quiet windows return before any SQLite read or HTTP call.
func (a *App) digestPass(drain context.Context, sched *digestSchedule) {
	a.digestPassAt(drain, sched)
}

// digestPassAt is digestPass with the clock read from a.now() so scheduling
// behavior is deterministically testable.
func (a *App) digestPassAt(drain context.Context, sched *digestSchedule) {
	now := a.now()
	win, ok := sched.activeWindow(now)
	if !ok {
		// Quiet: no claim reads, no snapshot reads, no writes.
		return
	}
	// One bounded, parallel snapshot pass — and one shared downstream
	// index — is used by every due route.
	var (
		snapshots  *digestSnapshots
		downstream map[string]int
	)
	getSnapshots := func() *digestSnapshots {
		if snapshots == nil {
			snapshots = a.digestNodeSnapshots(drain)
			downstream = digestDownstream(snapshots)
		}
		return snapshots
	}
	var routes sync.WaitGroup
	defer routes.Wait()
	for _, route := range a.Config.Routes {
		if drain.Err() != nil {
			return
		}
		client := a.Routing[lowerRepo(route.Repo)]
		if client == nil {
			a.logger().Warn("digest route has no owning daemon node", "repo", route.Repo)
			continue
		}
		bot := a.Bots[route.Bot]
		if bot == nil {
			a.logger().Warn("digest route references unknown bot", "bot", route.Bot, "repo", route.Repo)
			continue
		}
		repo, err := store.CanonicalRepo(route.Repo)
		if err != nil {
			a.logger().Warn("digest route has an unusable repo key", "repo", route.Repo)
			continue
		}
		key := store.DigestKey{Bot: route.Bot, ChatID: route.ChatID, Repo: repo, WindowStart: win.identity()}
		claimed, err := a.Store.DigestClaimExists(drain, key)
		if err != nil {
			a.logger().Warn("digest claim lookup failed",
				"repo", route.Repo, "cause", store.RootReactionPersistenceCause(err))
			continue
		}
		if claimed {
			// This window is permanently claimed: dispatched, refused into
			// text, throttled, or left uncertain by a crashed process. Its
			// post budget is spent; nothing is rebuilt or re-sent.
			continue
		}
		snap := getSnapshots()
		routes.Go(func() {
			items, notices, mentions := a.digestRouteItems(drain, client, route, snap, downstream, now, sched.minAge)
			if len(items) == 0 {
				return
			}
			a.dispatchDigestCard(drain, sched, bot, key, digestPayload{
				heading:  digestPayloadHeading(len(items), sched.triggerLabel(win.triggerMin)),
				items:    items,
				notices:  notices,
				mentions: mentions,
			})
		})
	}
}

// dispatchDigestCard performs the window's single card dispatch. The
// permanent ClaimDigest insert runs inside the transport's beforeDispatch
// gate, immediately before the one POST, and the gate rechecks that the
// currently active window is still exactly this one — a physical POST may
// only ever go out inside its own window. Outcomes:
//   - acknowledged          → delivered (the claim remains as the dedupe marker)
//   - confirmed card refusal → one immediate distinct-UUID text fallback
//   - gate refused (claimed elsewhere / window passed) → nothing was sent
//   - anything uncertain after the claim → suppressed forever by the claim
//   - before the claim      → nothing sent and nothing journaled
func (a *App) dispatchDigestCard(ctx context.Context, sched *digestSchedule, bot *feishu.Client,
	key store.DigestKey, payload digestPayload) {
	content := digestCardContentFromPayload(payload)
	claimed := false
	gate := func(gateCtx context.Context) error {
		if !sched.sameActive(a.now(), key.WindowStart) {
			return errDigestWindowPassed
		}
		first, err := a.Store.ClaimDigest(gateCtx, key)
		if err != nil {
			return errors.New("digest claim: " + store.RootReactionPersistenceCause(err))
		}
		if !first {
			return errDigestClaimBlocked
		}
		claimed = true
		// Recheck after claiming: the POST may only proceed while the same
		// window is still the active one. A failed recheck leaves the claim
		// in place, permanently suppressing this window.
		if !sched.sameActive(a.now(), key.WindowStart) {
			return errDigestWindowPassed
		}
		return nil
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	_, err := bot.SendDigestCard(sendCtx, key.ChatID, digestUUIDKey(key), content, payload.mentions, gate)
	var throttled *feishu.AttentionReplyThrottled
	switch {
	case err == nil:
		a.logger().Info("attention digest delivered", "repo", key.Repo,
			"window_start", key.WindowStart.Unix())
	case errors.Is(err, feishu.ErrAttentionCardRefused) && claimed:
		// Feishu definitively processed and refused the card write. This —
		// and only this — permits the immediate distinct-UUID text fallback
		// in the same call; no later pass may resume it.
		a.logger().Warn("digest card rejected; attempting text fallback",
			"repo", key.Repo, "cause", err.Error())
		a.dispatchDigestText(ctx, sched, bot, key, payload)
	case errors.As(err, &throttled) && claimed:
		// A confirmed throttle is not a delivery and grants no fallback: the
		// claim stays and the window is spent.
		a.logger().Warn("digest dispatch throttled; window suppressed", "repo", key.Repo,
			"cause", err.Error())
	case errors.Is(err, errDigestClaimBlocked):
		// Another writer owns this window: nothing was sent.
		a.logger().Warn("digest dispatch blocked; window claimed elsewhere",
			"repo", key.Repo)
	case errors.Is(err, errDigestWindowPassed):
		a.logger().Warn("digest dispatch suppressed; window no longer active",
			"repo", key.Repo)
	default:
		if claimed {
			// Dispatched but not acknowledged: the claim suppresses every
			// future post for this window. Never replayed, never fallen back.
			if ctx.Err() == nil {
				a.logger().Warn("digest dispatch outcome unknown; window suppressed",
					"repo", key.Repo, "cause", err.Error())
			}
			return
		}
		// Failed before the claim (auth, render, gate store error): nothing
		// was sent and nothing was journaled; the next pass retries from
		// scratch.
		if ctx.Err() == nil {
			a.logger().Warn("digest card dispatch blocked before dispatch; kept unclaimed",
				"repo", key.Repo, "cause", err.Error())
		}
	}
}

// dispatchDigestText attempts one text fallback after a confirmed card refusal.
// The gate checks the original window immediately before the POST.
func (a *App) dispatchDigestText(ctx context.Context, sched *digestSchedule, bot *feishu.Client,
	key store.DigestKey, payload digestPayload) {
	text := digestTextFromPayload(payload, len(payload.mentions))
	gate := func(context.Context) error {
		if !sched.sameActive(a.now(), key.WindowStart) {
			return errDigestWindowPassed
		}
		return nil
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	_, err := bot.SendAttentionText(sendCtx, key.ChatID, digestTextUUIDKey(key), text, payload.mentions, gate)
	if errors.Is(err, errDigestWindowPassed) {
		a.logger().Warn("digest text fallback suppressed; window no longer active", "repo", key.Repo)
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("digest text fallback not confirmed; window remains claimed",
				"repo", key.Repo, "cause", err.Error())
		}
		return
	}
	a.logger().Info("attention digest text fallback delivered", "repo", key.Repo,
		"window_start", key.WindowStart.Unix())
}

func digestEnabled(cfg *config.Config) bool {
	return cfg != nil && cfg.AttentionReminder != nil && cfg.AttentionReminder.Enabled
}
