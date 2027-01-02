package team

// The Lead work-start capability context (#1064): before the Lead's first
// model turn, one bounded live query against the same claim-scoped
// capabilitySource the capability wait uses injects a deterministic,
// readable system note about the online Runner fleet: the caller's own
// Runner state, the other online platforms, the known model logins and
// known entries reported ready, and the runners that reported nothing or
// whose query failed. The note enumerates only validated platforms and
// restricted capability identifiers, aggregated with a fixed upper bound
// and an explicit "+N more" truncation marker; it never echoes a Runner
// ID, an arbitrary diagnostic, a credential or a host path. Unreported,
// unknown and query-failed states are always presented as unknown — never
// as absence — so the Lead cannot conclude "no Runner has it" from this
// note. The note is a point-in-time observation only; cv_wait with a
// capability requirement still re-queries live facts at handoff time, so
// freshness stays with the wait. A client without the capability
// interface (older Runner builds) injects nothing and keeps the ordinary
// behavior. The Intake entry follows the same verified-fact rule as every
// other capability: an explicit report (ready or unavailable) is shown,
// while an unreported or unknown state stays unknown — the default Runner
// does not observe Intake, so its own state remains unknown unless it
// actually reported one.

import (
	"context"
	"fmt"
	"runtime"
	"sort"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Enumeration safety bounds: an online fleet larger than these renders as
// the first N values plus an explicit "+N more" marker, never an
// unbounded list.
const (
	capabilityContextMaxPlatforms = 6
	capabilityContextMaxIDs       = 8
)

// capabilityContextNote performs the single bounded live query and renders
// the work-start note; "" means inject nothing. It fires once per run:
// later Lead turns keep the first observation, and cv_wait remains the
// path that re-reads live facts.
func (t *team) capabilityContextNote(ctx context.Context) string {
	t.mu.Lock()
	done := t.capabilityContextDone
	t.capabilityContextDone = true
	t.mu.Unlock()
	if done {
		return ""
	}
	src, ok := t.sink.(capabilitySource)
	if !ok {
		return ""
	}
	qctx, cancel := context.WithTimeout(ctx, capabilityQueryTimeout)
	defer cancel()
	facts, err := src.RunnerCapabilities(qctx)
	if err != nil {
		return capabilityContextUnknown("the live capability query failed")
	}
	if err := facts.Validate(); err != nil || facts.Runners == nil {
		return capabilityContextUnknown("no valid online capability report is available (older Server or Runner versions)")
	}
	return capabilityContextText(facts, src.CurrentRunnerID(), runtime.GOOS+"/"+runtime.GOARCH)
}

// capabilityContextUnknown is the fixed wording for every unknown
// conclusion: a failed query, a malformed view and an older Server all
// state the same bounded fact and forbid inferring absence.
func capabilityContextUnknown(cause string) string {
	return "Online capability context at work start: " + cause +
		"; the availability of every model login and entry is unknown. Do not infer that no Runner has a capability. " +
		"This view is a point-in-time observation; cv_wait with capability {kind,id} re-checks live facts at handoff."
}

// boundedList renders up to max sorted values with an explicit truncation
// marker for the remainder.
func boundedList(values []string, max int) string {
	sort.Strings(values)
	if len(values) <= max {
		return strings.Join(values, ", ")
	}
	return strings.Join(values[:max], ", ") + fmt.Sprintf(" … +%d more (truncated)", len(values)-max)
}

// capabilityContextText renders the deterministic work-start view from one
// validated facts snapshot. Only validated platform strings and restricted
// capability identifiers are enumerated; Runner IDs, diagnostics,
// credentials and paths never appear.
func capabilityContextText(facts p.OnlineCapabilityFacts, currentID, currentPlatform string) string {
	otherPlatforms := map[string]bool{}
	readyLogins := map[string]bool{}
	readyEntries := map[string]bool{}
	unreported := 0
	intakeReq := p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: "intake"}
	currentIntakeUnavailable := false
	elsewhereIntakeUnavailable := 0
	currentPlatformKnown := false
	currentLogins := map[string]bool{}
	currentEntries := map[string]bool{}
	for _, r := range facts.Runners {
		isCurrent := r.ID == currentID
		if r.Capabilities == nil {
			if isCurrent {
				currentPlatformKnown = false
			} else {
				unreported++
			}
			continue
		}
		if isCurrent {
			currentPlatformKnown = r.Capabilities.Platform != nil
		} else if r.Capabilities.Platform != nil {
			otherPlatforms[r.Capabilities.Platform.String()] = true
		}
		for _, m := range r.Capabilities.ModelLogins {
			if m.State != p.CapabilityReady {
				continue
			}
			if isCurrent {
				currentLogins[m.ID] = true
			} else {
				readyLogins[m.ID] = true
			}
		}
		for _, e := range entryCapabilities(r.Capabilities) {
			if isCurrent {
				currentEntries[e] = true
			} else {
				readyEntries[e] = true
			}
		}
		// The dedicated Intake entry follows the same verified-fact rule:
		// an explicit ready folds into the ready-entry lists, an explicit
		// unavailable is stated as such, and unknown or unreported stays
		// unknown — never absence.
		switch p.CapabilityState(r.Capabilities, &intakeReq) {
		case p.CapabilityReady:
			if isCurrent {
				currentEntries["intake"] = true
			} else {
				readyEntries["intake"] = true
			}
		case p.CapabilityUnavailable:
			if isCurrent {
				currentIntakeUnavailable = true
			} else {
				elsewhereIntakeUnavailable++
			}
		}
	}
	if !currentPlatformKnown {
		currentPlatform = runtime.GOOS + "/" + runtime.GOARCH
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Online capability context at work start (point-in-time): %d online Runner(s) visible. ", len(facts.Runners))
	fmt.Fprintf(&b, "This Runner: platform %s", currentPlatform)
	if ids := mapKeys(currentLogins); len(ids) > 0 {
		b.WriteString("; ready model login(s): " + boundedList(ids, capabilityContextMaxIDs))
	}
	if ids := mapKeys(currentEntries); len(ids) > 0 {
		b.WriteString("; ready entry(ies): " + boundedList(ids, capabilityContextMaxIDs))
	}
	if currentIntakeUnavailable {
		b.WriteString("; entry intake: unavailable")
	} else if !currentEntries["intake"] {
		b.WriteString("; entry intake: unknown (not verified by this Runner)")
	}
	if ids := mapKeys(otherPlatforms); len(ids) > 0 {
		b.WriteString(". Other online platform(s): " + boundedList(ids, capabilityContextMaxPlatforms))
	}
	if ids := mapKeys(readyLogins); len(ids) > 0 {
		b.WriteString(". Model login(s) reported ready elsewhere: " + boundedList(ids, capabilityContextMaxIDs))
	}
	if ids := mapKeys(readyEntries); len(ids) > 0 {
		b.WriteString(". Entry(ies) reported ready elsewhere: " + boundedList(ids, capabilityContextMaxIDs))
	}
	if elsewhereIntakeUnavailable > 0 {
		fmt.Fprintf(&b, ". Entry intake reported unavailable elsewhere: %d Runner(s)", elsewhereIntakeUnavailable)
	}
	if unreported > 0 {
		fmt.Fprintf(&b, ". %d online Runner(s) did not report capabilities (unknown)", unreported)
	}
	b.WriteString(". Unreported, unknown or query-failed availability is never absence. cv_wait with capability {kind,id} re-checks live facts at handoff.")
	return b.String()
}

// mapKeys is the sorted distinct key list of one aggregation set.
func mapKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// entryCapabilities returns the ids of the ready general entry
// observations of one Runner's capability block, matched by exact id from
// the final protocol's Entries list. The retired entry/platform-verify
// empty probe (#1187) is hidden on both sides — this Runner and the fleet
// view — because an old Runner's reported readiness for it no longer
// means anything: the actual cv_platform_verify result decides. The
// dedicated Intake field is handled separately by the caller through the
// shared protocol matcher: it uses the Runner's own report when one
// exists and keeps intake unknown when it does not.
func entryCapabilities(cap *p.RunnerCapabilities) []string {
	if cap == nil {
		return nil
	}
	var ids []string
	for _, e := range cap.Entries {
		if e.State == p.CapabilityReady && e.ID != "intake" && e.ID != p.PlatformVerifyEntry {
			ids = append(ids, e.ID)
		}
	}
	return ids
}
