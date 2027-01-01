package connector

// Scope round-trip (#957): the Connector owns one durable exact
// ProposalScope per conversation (ActiveScope) and applies Intake's typed
// scope disposition (dialog.ScopeOutcome) to it every capable round.
// Cards, authorization and execution all read this one stored scope —
// never a payload the model happened to emit again. A kept round must
// carry exactly the stored scope (program-checked field by field); only a
// replaced round may install a new scope, under a fresh start token; a
// paused round keeps the scope but invalidates the start entry; an
// invalidated round clears both. The legacy single-item behaviour of
// incapable callers is unchanged (no outcome, no active scope).

import (
	"crypto/rand"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// expireStartTokenLocked clears the「开始开发」token unless an active,
// non-paused multi-item scope currently owns it (#957): an ordinary
// follow-up that does not change the scope keeps both the scope and the
// start entry, so a cv_ready follow-up question (cost, model, …) can still
// start directly under the original scope. A token not bound to the active
// scope's round is always expired.
func expireStartTokenLocked(c *conversation) {
	if c.ActiveScope == nil || c.ActiveScope.Paused || c.DevRound != c.ActiveScope.Round {
		c.DevRound = ""
	}
}

// applyScopeOutcomeLocked applies one capable round's typed scope
// disposition to the conversation's durable scope and start token.
// Entered with e.mu held. turn.DevRound exposes a freshly minted token;
// c.DevRound is updated together with ActiveScope so the stored scope and
// the executable token are always one consistent fact. A kept or paused
// payload whose scope differs from the stored scope is refused (bounded
// 502, stored scope untouched): only the stored scope is ever executable.
func applyScopeOutcomeLocked(c *conversation, turn *Turn, out *dialog.ScopeOutcome) error {
	if out == nil {
		// Incapable caller round: no durable scope could exist, nothing to
		// apply; the legacy single-item behaviour is unchanged.
		return nil
	}
	if !out.Valid() {
		return unavailable
	}
	switch out.Disposition {
	case dialog.ScopeInvalid:
		c.ActiveScope = nil
		c.DevRound = ""
		return nil
	case dialog.ScopeReplaced:
		// A replacement may be a new scope, a duplicate-resolution update
		// or an explicit resume of a paused one; it always re-binds a
		// fresh start token, invalidating any earlier one.
		if err := out.Scope.Validate(); err != nil {
			return unavailable
		}
		token := rand.Text()
		c.ActiveScope = &ActiveScope{Round: token, Scope: *out.Scope}
		c.DevRound = token
		turn.DevRound = token
		return nil
	case dialog.ScopePaused:
		if c.ActiveScope == nil {
			// Nothing durable to pause; nothing to invalidate either.
			return nil
		}
		if out.Scope != nil {
			if err := requireSameScope(c.ActiveScope.Scope, *out.Scope); err != nil {
				return err
			}
		}
		c.ActiveScope.Paused = true
		c.DevRound = ""
		return nil
	default: // dialog.ScopeKept
		if c.ActiveScope == nil {
			// No durable scope yet. A nil echo (an ordinary single-item or
			// no-scope round) is a plain keep — the legacy behaviour. A named
			// scope is adopted durably, bound to a fresh start token.
			if out.Scope == nil {
				return nil
			}
			if out.Scope.Validate() != nil {
				return unavailable
			}
			token := rand.Text()
			c.ActiveScope = &ActiveScope{Round: token, Scope: *out.Scope}
			c.DevRound = token
			turn.DevRound = token
			return nil
		}
		if out.Scope != nil {
			if err := requireSameScope(c.ActiveScope.Scope, *out.Scope); err != nil {
				return err
			}
		}
		if c.ActiveScope.Paused && !out.Authorized {
			// Paused stays paused on an ordinary kept round; only a
			// replacement or an explicit authorization resumes it.
			return nil
		}
		if c.ActiveScope.Paused {
			c.ActiveScope.Paused = false
		}
		// Rebind only on an explicit authorization: a plain kept round
		// (cost/model follow-up, ordinary question) must never resurrect a
		// start token that was already consumed by a completed start (#957).
		// The entry comes back only through an explicitly authorized round.
		if c.DevRound == "" && out.Authorized {
			// The scope is active and executable again (e.g. an explicit
			// natural-language authorization of a paused scope): rebind the
			// stored scope to a fresh token so the execution entry has one
			// authoritative round identity.
			token := rand.Text()
			c.ActiveScope.Round = token
			c.DevRound = token
			turn.DevRound = token
		}
		return nil
	}
}

// requireSameScope refuses a kept/paused payload whose scope is not the
// stored one, field by field (local IDs, titles, bodies, dependencies and
// duplicate decisions — 同义改名不得误判缺项, 同名不同目标不得放行). The
// request id and duplicate candidate list are Intake bookkeeping (the
// version/digest binds them), not scope semantics.
func requireSameScope(stored, given dialog.ProposalScope) error {
	if given.Version != stored.Version || len(given.Items) != len(stored.Items) {
		return failStatus(502, "Intake", "范围回执与当前范围不一致，已保留当前范围，请重试")
	}
	for i, s := range stored.Items {
		g := given.Items[i]
		if g.LocalID != s.LocalID || g.Title != s.Title || g.Body != s.Body ||
			g.KeepIgnored != s.KeepIgnored || g.Decision != s.Decision || g.Reuse != s.Reuse ||
			!sameDepends(g.DependsOn, s.DependsOn) {
			return failStatus(502, "Intake", "范围回执与当前范围不一致，已保留当前范围，请重试")
		}
	}
	return nil
}

func sameDepends(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// scopeExecutableLocked reports whether the conversation's active scope
// may start right now: present, not paused, valid, and bound to the
// conversation's current start token.
func scopeExecutableLocked(c *conversation) bool {
	return c.ActiveScope != nil && !c.ActiveScope.Paused &&
		c.DevRound != "" && c.DevRound == c.ActiveScope.Round &&
		c.ActiveScope.Scope.Validate() == nil
}

// sanitizeLoadedScopeEntry repairs the legacy persisted combination of a
// completed start group and a still-live start token for the same round
// (writable only by a restart between the old separate saves). Loading is
// the last point where the combination is readable, so the entry is
// consumed here exactly as the shared completion transition would have:
// a retry click must never re-execute a finished group as a new one.
func sanitizeLoadedScopeEntry(c *conversation) {
	g := latestStartGroup(c.StartGroups)
	if g == nil || g.Phase != RoundDone {
		return
	}
	if c.ActiveScope != nil && g.Round == c.ActiveScope.Round && c.DevRound == g.Round {
		c.DevRound = ""
	}
}
