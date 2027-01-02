package credrecog

// Issue #1195: the shared, node-side provider quota collection for the
// domestic Zhipu (BigModel) Coding Plan, used verbatim by the Runner and
// the Intake reporting loops. The collection happens where the credential
// lives: it sends the locally valid credential material only to the one
// trusted, confirmed domestic BigModel service identity, keeps the key and
// the raw vendor response in this process's memory, and derives only the
// redacted protocol observation — never the key, never response free text.
//
// This file owns the collection scheduling: what may be collected, how the
// cycle budget and concurrency are bounded, how attempts rotate fairly
// across cycles, and how the history becomes redacted observations. The
// vendor HTTP call and response parsing live in quota_provider.go.
//
// Sendability rules, all fixed:
//
//   - Only an API-key credential's material may ever ride a request as the
//     Authorization value. An identified credential of any other subject —
//     an OAuth login (tokens, account identifiers), or anything this
//     version does not name — is never sent: under a trusted source it is
//     reported not-provided, and no request is formed for it at all.
//   - A credential is sent only when its own service identity matches a
//     confirmed domestic BigModel identity: the Pi builtin domestic Coding
//     Plan provider (zai-coding-cn), or a custom service whose endpoint
//     evidence is exactly the confirmed Pi OpenAI-compatible URL
//     (https://open.bigmodel.cn/api/coding/paas/v4) or the confirmed
//     Claude URL (https://open.bigmodel.cn/api/anthropic). An endpoint that
//     merely looks similar — a different host, path or scheme — is never
//     trusted, and a provider label alone never earns trust.
//   - The raw material never leaves credrecog: the sink and the collector
//     keep it in unexported fields and the collector's output carries only
//     the derived redacted ID. Credentials are deduplicated by their actual
//     material across every safely matching candidate: one key on this host
//     is queried at most once per attempt, and the single observation is
//     attached to every identified credential ID that shares the material —
//     Pi and Claude Code may derive different credential IDs for the same
//     key (their service identities differ) and both carry the same
//     snapshot. Different keys are always isolated.
//
// Scheduling rules:
//
//   - A collection cycle runs under its own fixed budget and inherits the
//     caller's lifetime: a slow or failing provider can never consume the
//     report's upload budget, the report always reaches the Server with
//     whatever the cycle observed, and an in-flight cycle stops when the
//     caller's context ends.
//   - Attempts over distinct keys run with a small bounded concurrency —
//     never more than the fixed limit in flight, and never more than one
//     attempt per key per cycle, so the provider sees no amplified load.
//   - When the cycle budget runs out before every key was attempted, the
//     remaining keys go first in the next cycle (rotation by the keys
//     actually attempted): no key starves because another is slow. A key
//     not attempted this cycle simply keeps its history.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The one trusted domestic BigModel service identity set. These are the
// values confirmed against the provider's own tooling; nothing else is
// trusted. The fixed quota endpoint lives with the vendor call in
// quota_provider.go.
const (
	// BigModelCodingBaseURL is the confirmed domestic Coding Plan
	// OpenAI-compatible endpoint (Pi).
	BigModelCodingBaseURL = "https://open.bigmodel.cn/api/coding/paas/v4"
	// BigModelAnthropicURL is the confirmed domestic Coding Plan Claude
	// endpoint (Claude Code).
	BigModelAnthropicURL = "https://open.bigmodel.cn/api/anthropic"
	// BigModelPiBuiltinProvider is Pi's documented builtin domestic Coding
	// Plan provider identity; its builtin endpoint is the confirmed
	// domestic Coding Plan URL above.
	BigModelPiBuiltinProvider = "zai-coding-cn"
)

// One collection cycle's bounds. The cycle budget is independent of the
// caller's operations deadline: the reporting loop's upload budget is never
// consumed by collection, and the in-flight cycle may finish within its own
// bound even if the surrounding loop is shutting down.
const (
	quotaCycleBudget           = 20 * time.Second
	quotaMaxConcurrentAttempts = 2
	quotaFreshnessBound        = 15 * time.Minute
)

// BigModelQuotaSource reports whether the credential's own service
// identity is a confirmed domestic BigModel Coding Plan source this
// collector may contact. Only exact endpoint evidence and the one Pi
// builtin domestic provider match; a label alone never does.
func BigModelQuotaSource(svc protocol.ServiceIdentity) bool {
	switch svc.Kind {
	case protocol.ServiceBuiltin:
		return svc.Name == BigModelPiBuiltinProvider
	case protocol.ServiceCustom:
		base := strings.TrimSuffix(strings.TrimSpace(svc.BaseURL), "/")
		return base == BigModelCodingBaseURL || base == BigModelAnthropicURL
	}
	return false
}

// quotaEntry is one identified credential's collection input. The raw
// material stays in this unexported field, in this process's memory only:
// it is never logged, serialized or sent anywhere but to the trusted
// provider, and the collector's output never carries it.
type quotaEntry struct {
	id string
	// material is the credential material. It is set only when sendable.
	material string
	service  protocol.ServiceIdentity
	// sendable: the credential is an API key whose material may ride the
	// request Authorization. An OAuth login (or any other subject) is never
	// sendable — its material is not even recorded.
	sendable bool
}

// quotaCredentialOf extracts the collection input of one recognized
// evidence, ok=false when the evidence is not an identified credential or
// the derived ID could not be formed. Only an API-key credential is
// sendable: an OAuth account identifier must never become a request
// Authorization, even under a trusted source.
func quotaCredentialOf(ev Evidence, key []byte) (quotaEntry, bool) {
	if ev.State != protocol.CredentialStateIdentified {
		return quotaEntry{}, false
	}
	id, err := protocol.DeriveCredentialID(key, ev.Service, ev.Subject, ev.material)
	if err != nil {
		return quotaEntry{}, false
	}
	entry := quotaEntry{id: id, service: ev.Service, sendable: ev.Subject == protocol.CredentialSubjectAPIKey}
	if entry.sendable {
		entry.material = ev.material
	}
	return entry, true
}

// QuotaSink accumulates the identified credentials one report cycle
// recognized, deduplicated by credential ID. The entries' raw material
// stays inside this package's unexported fields; the sink exposes no
// credential set, only itself — the collector consumes it directly.
// It lives for a single recognition pass in the reporting goroutine.
type QuotaSink struct {
	entries []quotaEntry
	seen    map[string]bool
}

// NewQuotaSink returns an empty sink.
func NewQuotaSink() *QuotaSink { return &QuotaSink{seen: map[string]bool{}} }

// Add records one recognized evidence's collection input. Unknown or
// unidentifiable evidences add nothing.
func (s *QuotaSink) Add(ev Evidence, key []byte) {
	if s == nil {
		return
	}
	entry, ok := quotaCredentialOf(ev, key)
	if !ok || s.seen[entry.id] {
		return
	}
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	s.seen[entry.id] = true
	s.entries = append(s.entries, entry)
}

// quotaMemory is one distinct key material's observation history. It holds
// the credential material (as the map key) and the raw snapshot only in
// process memory.
type quotaMemory struct {
	lastAttempt time.Time
	lastReason  string // fixed reason of the latest failed attempt; "" after a success
	snapshot    *protocol.CredentialQuotaSnapshot
}

// QuotaCollector keeps the node-side quota observation history across the
// reporting cycles of one installation. Collect is called once per cycle,
// from the reporting loop's single goroutine. Each installation keeps its
// own collector: co-hosted Runner and Intake installations do not share
// memory (independent installs, separate processes), so each deduplicates
// within itself and queries its own key at most once per cycle.
type QuotaCollector struct {
	// transport, when set, replaces the HTTP transport for the trusted
	// provider call. Production uses NewQuotaCollector (nil transport, the
	// real network); tests inject a loopback transport through
	// NewQuotaCollectorWithTransport — internal dependency injection, no
	// global mutable seam.
	transport http.RoundTripper
	now       func() time.Time
	// rotate is the index the next cycle starts its attempts at, so keys a
	// budget-starved cycle skipped go first later. Touched only by Collect.
	rotate int
	// cycleBudget overrides quotaCycleBudget when positive (test use).
	cycleBudget time.Duration

	// mu guards memory against the bounded concurrent attempts of one
	// cycle; Collect itself runs on the reporting goroutine.
	mu     sync.Mutex
	memory map[string]*quotaMemory // by credential material
}

// NewQuotaCollector returns a production collector with empty history.
func NewQuotaCollector() *QuotaCollector {
	return &QuotaCollector{now: time.Now, memory: map[string]*quotaMemory{}}
}

// NewQuotaCollectorWithTransport returns a collector whose provider calls
// ride the given transport (the internal injection seam; production uses
// NewQuotaCollector).
func NewQuotaCollectorWithTransport(rt http.RoundTripper) *QuotaCollector {
	c := NewQuotaCollector()
	c.transport = rt
	return c
}

// WithCycleBudget overrides the collection cycle's fixed budget (the
// internal injection seam tests shorten the budget with, beside the
// transport injection; production keeps the fixed quotaCycleBudget).
func (c *QuotaCollector) WithCycleBudget(budget time.Duration) *QuotaCollector {
	c.cycleBudget = budget
	return c
}

// Collect performs one bounded collection pass over the sink's identified
// credentials and returns the redacted observations for the report:
//
//   - an identified credential that is not a sendable API key on a
//     confirmed BigModel source becomes an explicit not-provided
//     observation — identified, but this node has no supported quota
//     source for it, and no request is ever formed for it;
//   - the sendable credentials are deduplicated by their actual material,
//     one bounded attempt per distinct key per pass under the cycle's own
//     budget and the fixed concurrency limit, and every ID sharing the
//     material carries the same observation;
//   - when the budget runs out before every key was attempted, the
//     remaining keys go first in the next cycle;
//   - a failed attempt keeps the previous success (unavailable with one
//     fixed reason) or reports unavailable with no snapshot when no
//     success history exists — the protocol's unavailable + fixed reason +
//     nil LastSuccess is exactly "latest attempt failed, history unknown".
//
// The returned observations are validated per element; the caller's report
// validation stays the authoritative whole-report gate. The observations
// order follows the sink's recognition order.
func (c *QuotaCollector) Collect(ctx context.Context, sink *QuotaSink) []protocol.CredentialQuotaObservation {
	if sink == nil || len(sink.entries) == 0 {
		return nil
	}
	now := c.now()
	// The cycle's own budget on top of the caller's lifetime: the upload
	// budget stays untouched by slow providers, and an in-flight cycle
	// stops within this bound when the surrounding loop shuts down.
	budget := quotaCycleBudget
	if c.cycleBudget > 0 {
		budget = c.cycleBudget
	}
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// One attempt per distinct sendable material; every ID sharing the
	// material carries the same observation. Different keys stay isolated.
	var materials []string
	idsByMaterial := map[string][]string{}
	for _, e := range sink.entries {
		if !e.sendable || e.material == "" || !BigModelQuotaSource(e.service) {
			continue
		}
		if _, seen := idsByMaterial[e.material]; !seen {
			materials = append(materials, e.material)
		}
		idsByMaterial[e.material] = append(idsByMaterial[e.material], e.id)
	}

	// Attempt the distinct keys in rotated order, bounded concurrency, until
	// the cycle budget runs out. The rotation start advances by the keys
	// actually attempted, so a key a starved cycle skipped goes first next
	// cycle — no key starves behind a slower one.
	if len(materials) > 0 {
		start := c.rotate % len(materials)
		sem := make(chan struct{}, quotaMaxConcurrentAttempts)
		var wg sync.WaitGroup
		launched := 0
	attemptLoop:
		for i := range materials {
			material := materials[(start+i)%len(materials)]
			select {
			case <-cctx.Done():
				break attemptLoop
			case sem <- struct{}{}:
				if cctx.Err() != nil {
					<-sem
					break attemptLoop
				}
				launched++
				wg.Add(1)
				go func(material string) {
					defer func() { <-sem; wg.Done() }()
					c.attempt(cctx, material, now)
				}(material)
			}
		}
		wg.Wait()
		c.rotate = (c.rotate + launched) % len(materials)
	}

	// Build one observation per credential ID and prune history for
	// material this node no longer recognizes.
	observations := make([]protocol.CredentialQuotaObservation, 0, len(sink.entries))
	c.mu.Lock()
	for _, e := range sink.entries {
		observations = append(observations, c.buildObservation(e, now))
	}
	for m := range c.memory {
		if _, ok := idsByMaterial[m]; !ok {
			delete(c.memory, m)
		}
	}
	c.mu.Unlock()
	return observations
}

// attempt performs one bounded provider attempt for one distinct key and
// records the outcome in the key's history. reason is one of the fixed
// redacted reasons.
func (c *QuotaCollector) attempt(ctx context.Context, material string, now time.Time) {
	snap, reason, err := fetchQuota(ctx, c.transport, material, now)
	if err != nil && reason == "" {
		// Defensive: a fetch error always classifies.
		reason = protocol.CredentialQuotaReasonUnexpectedResponse
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	mem := c.memory[material]
	if mem == nil {
		mem = &quotaMemory{}
		c.memory[material] = mem
	}
	mem.lastAttempt = now
	if err == nil {
		mem.snapshot = &snap
		mem.lastReason = ""
	} else {
		mem.lastReason = reason
	}
}

// buildObservation turns one credential's collection history into its
// redacted observation at time now: fresh after a success whose snapshot is
// recent, stale when a retained success ages past the freshness bound,
// unavailable with one fixed reason and the retained old value (or no
// snapshot when no success history exists) after a failure, unknown while
// the key was never attempted, and not-provided for an identified
// credential this node has no supported quota source for. c.mu must be
// held.
func (c *QuotaCollector) buildObservation(e quotaEntry, now time.Time) protocol.CredentialQuotaObservation {
	obs := protocol.CredentialQuotaObservation{CredentialID: e.id}
	if !e.sendable || !BigModelQuotaSource(e.service) {
		// Identified but no supported quota source (an OAuth login, or a
		// source this collector must not contact): an explicit
		// "not provided", never zero and never a guess.
		obs.State = protocol.CredentialQuotaStateNotProvided
		return obs
	}
	mem := c.memory[e.material]
	if mem == nil {
		// The key was never attempted (an earlier cycle's budget went to
		// other keys first): no history is knowable.
		obs.State = protocol.CredentialQuotaStateUnknown
		return obs
	}
	obs.LastAttempt = mem.lastAttempt
	if mem.lastReason == "" {
		obs.State = protocol.CredentialQuotaStateFresh
		if mem.snapshot != nil && now.Sub(mem.snapshot.ObservedAt) > quotaFreshnessBound {
			obs.State = protocol.CredentialQuotaStateStale
		}
		obs.LastSuccess = mem.snapshot
		return obs
	}
	// The latest attempt failed. unavailable + the fixed reason + the
	// retained snapshot (or nil when no success ever happened) is the
	// protocol's honest failure shape; it is never downgraded to unknown.
	obs.State = protocol.CredentialQuotaStateUnavailable
	obs.Reason = mem.lastReason
	obs.LastSuccess = mem.snapshot
	return obs
}
