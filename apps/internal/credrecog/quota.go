package credrecog

// Issue #1195: the shared, node-side provider quota collection for the
// domestic Zhipu (BigModel) Coding Plan, used verbatim by the Runner and
// the Intake reporting loops. The collection happens where the credential
// lives: it sends the locally valid credential material only to the one
// trusted, confirmed domestic BigModel service identity, keeps the key and
// the raw vendor response in this process's memory, and derives only the
// redacted protocol observation — never the key, never response free text.
//
// Trusted-source rules, all fixed:
//
//   - The quota endpoint is exactly https://open.bigmodel.cn/api/monitor/
//     usage/quota/limit, GET, with the raw API key as the Authorization
//     value (no Bearer prefix) — the publicly verified shape of the
//     provider's own monitoring client. No redirect is ever followed; a
//     redirect is a failed attempt, which closes the door on open-redirect
//     and credential-forwarding attacks.
//   - A credential is sent only when its own service identity matches a
//     confirmed domestic BigModel identity: the Pi builtin domestic Coding
//     Plan provider (zai-coding-cn), or a custom service whose endpoint
//     evidence is exactly the confirmed Pi OpenAI-compatible URL
//     (https://open.bigmodel.cn/api/coding/paas/v4) or the confirmed
//     Claude URL (https://open.bigmodel.cn/api/anthropic). An endpoint that
//     merely looks similar — a different host, path or scheme — is never
//     trusted, and a provider label alone never earns trust.
//   - Credentials are deduplicated by their actual local material across
//     every safely matching candidate: one key on this host is queried at
//     most once per attempt, and the single observation is attached to
//     every identified credential ID that shares the material — Pi and
//     Claude Code may derive different credential IDs for the same key
//     (their service identities differ) and both carry the same snapshot.
//     Different keys are always isolated: each is queried and reported
//     separately.
//
// Response rules:
//
//   - Both known response shapes are understood: the enveloped object
//     ({"success":true,"code":200,"data":{"level":...,"limits":[...]}}) and
//     the bare limits array some accounts return (no envelope, therefore no
//     plan tier — the tier stays omitted, never defaulted).
//   - Windows are mapped by the explicit unit/number pairs the vendor
//     sends: unit 3 / number 5 is the confirmed five-hour window, unit 6 /
//     number 1 the weekly window (both for the legacy TOKENS_LIMIT and the
//     new CREDIT_LIMIT types), and a legacy TIME_LIMIT with unit 5 /
//     number 1 is the confirmed MCP monthly window. Every other unit or
//     number stays out — the window vocabulary is closed. Missing
//     percentage or reset times stay absent (never zero); percentages are
//     vendor-provided 0..100 shares converted to fractions.
//   - The plan tier is only the provider's allowlisted level value
//     (lite/pro/max); anything else keeps the tier empty. A tier is an
//     observed fact, never a reliable plan identity.
//   - Failure classification is fixed and redacted: timeout, denied
//     (rejected credential or permission), rate-limited, or
//     unexpected-response. An HTTP 200 business failure (success=false)
//     carrying 401 or 429 classifies the same way as the transport-level
//     status; anything this version does not understand — including a
//     redirect, an oversized body or an unrecognized structure — is an
//     unexpected response.
//   - A failed attempt never invents a snapshot: the previous success is
//     kept with its own observation time, or the state is unknown when no
//     success history exists. A successful observation becomes fresh; it
//     ages into stale after the freshness bound.
//
// The collector runs strictly beside the business loops: every attempt is
// bounded by its own timeout and the reporting loops already run in their
// own goroutine, so a slow or failing provider can never delay claiming,
// heartbeats or the discussion path.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The one trusted domestic BigModel service identity set and the fixed
// quota endpoint. These are the values confirmed against the provider's
// own tooling; nothing else is trusted.
const (
	// BigModelQuotaURL is the only quota endpoint this collector contacts.
	BigModelQuotaURL = "https://open.bigmodel.cn/api/monitor/usage/quota/limit"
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

// Quota attempt bounds. A single attempt never runs longer than its own
// timeout even if the caller's context is generous, and a response bigger
// than the limit is not parseable evidence.
const (
	quotaAttemptTimeout   = 15 * time.Second
	maxQuotaResponseBytes = 1 << 20 // 1 MiB
	quotaFreshnessBound   = 15 * time.Minute
)

// DefaultQuotaTransport, when set, replaces the HTTP transport every
// collector uses when its own Transport is nil. Production leaves it nil
// (the real network transport); the reporting-loop entries that build
// their collector internally get their tests through it.
var DefaultQuotaTransport http.RoundTripper

// errQuotaRedirect is the internal sentinel a refused redirect produces;
// it is classified as an unexpected response and never carries the
// redirect target.
var errQuotaRedirect = errors.New("quota redirect refused")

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

// QuotaCredential is one identified credential's local collection input:
// the derived redacted ID the report links observations to, and the
// credential material that stays in this process's memory only. It is
// never logged, serialized or sent anywhere but to the trusted provider.
type QuotaCredential struct {
	ID       string
	Material string
	Service  protocol.ServiceIdentity
}

// QuotaCredentialOf extracts the quota collection input of one recognized
// evidence, ok=false when the evidence is not an identified credential or
// the derived ID could not be formed. The material stays local memory.
func QuotaCredentialOf(ev Evidence, key []byte) (QuotaCredential, bool) {
	if ev.State != protocol.CredentialStateIdentified {
		return QuotaCredential{}, false
	}
	id, err := protocol.DeriveCredentialID(key, ev.Service, ev.Subject, ev.material)
	if err != nil {
		return QuotaCredential{}, false
	}
	return QuotaCredential{ID: id, Material: ev.material, Service: ev.Service}, true
}

// QuotaSink accumulates the identified credentials one report cycle
// recognized, deduplicated by credential ID. It holds local material only
// and lives for a single recognition pass in the reporting goroutine.
type QuotaSink struct {
	creds []QuotaCredential
	seen  map[string]bool
}

// NewQuotaSink returns an empty sink.
func NewQuotaSink() *QuotaSink { return &QuotaSink{seen: map[string]bool{}} }

// Add records one recognized evidence's collection input. Unknown or
// unidentifiable evidences add nothing.
func (s *QuotaSink) Add(ev Evidence, key []byte) {
	if s == nil {
		return
	}
	qc, ok := QuotaCredentialOf(ev, key)
	if !ok || s.seen[qc.ID] {
		return
	}
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	s.seen[qc.ID] = true
	s.creds = append(s.creds, qc)
}

// Credentials returns the accumulated collection inputs in recognition
// order.
func (s *QuotaSink) Credentials() []QuotaCredential {
	if s == nil {
		return nil
	}
	return s.creds
}

// The vendor response's bounded shapes. Extra vendor fields are ignored;
// the fields this version maps are read exactly.
type quotaLimitEntry struct {
	Type          string   `json:"type"`
	Unit          int      `json:"unit"`
	Number        int      `json:"number"`
	Percentage    *float64 `json:"percentage"`
	NextResetTime *int64   `json:"nextResetTime"`
}

type quotaData struct {
	Level  string            `json:"level"`
	Limits []quotaLimitEntry `json:"limits"`
}

type quotaEnvelope struct {
	Success *bool      `json:"success"`
	Code    int        `json:"code"`
	Data    *quotaData `json:"data"`
}

// parseQuotaResponse decodes one successful HTTP response body. now is the
// attempt time the snapshot is stamped with. The bare array variant carries
// no tier. The second return is a fixed failure reason for an HTTP-200
// business failure, "" when the body is a success payload.
func parseQuotaResponse(body []byte, now time.Time) (protocol.CredentialQuotaSnapshot, string, error) {
	var arr []quotaLimitEntry
	if err := json.Unmarshal(body, &arr); err == nil {
		snap, serr := snapshotFromLimits(arr, "", now)
		if serr != nil {
			return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, serr
		}
		return snap, "", nil
	}
	var env quotaEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, errors.New("response is not a known shape")
	}
	if env.Success == nil || !*env.Success {
		// HTTP 200 business failure: classify by the vendor's business code,
		// never by its message text.
		switch env.Code {
		case 401, 403:
			return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonDenied, errors.New("business failure denied")
		case 429:
			return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonRateLimited, errors.New("business failure rate limited")
		}
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, errors.New("business failure unrecognized")
	}
	if env.Data == nil {
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, errors.New("response carries no data")
	}
	snap, serr := snapshotFromLimits(env.Data.Limits, strings.ToLower(strings.TrimSpace(env.Data.Level)), now)
	if serr != nil {
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, serr
	}
	return snap, "", nil
}

// snapshotFromLimits maps the vendor's limits into the protocol snapshot.
// tier must already be an allowlisted value or empty.
func snapshotFromLimits(limits []quotaLimitEntry, tier string, now time.Time) (protocol.CredentialQuotaSnapshot, error) {
	snap := protocol.CredentialQuotaSnapshot{ObservedAt: now, Tier: tier}
	seen := map[string]bool{}
	mapped := false
	for _, e := range limits {
		kind, ok := quotaWindowKind(e)
		if !ok {
			continue // a window this vocabulary does not name stays out
		}
		if seen[kind] {
			return protocol.CredentialQuotaSnapshot{}, errors.New("response names a window twice")
		}
		seen[kind] = true
		w := protocol.CredentialQuotaWindow{Kind: kind}
		if e.Percentage != nil {
			if *e.Percentage < 0 || *e.Percentage > 100 {
				return protocol.CredentialQuotaSnapshot{}, errors.New("response carries an impossible percentage")
			}
			ratio := *e.Percentage / 100
			w.UsedRatio = &ratio
		}
		if e.NextResetTime != nil && *e.NextResetTime > 0 {
			reset := time.UnixMilli(*e.NextResetTime)
			w.ResetAt = &reset
		}
		if w.UsedRatio == nil && w.ResetAt == nil {
			// An entry with no readable fact is not reported as a window.
			seen[kind] = false
			continue
		}
		snap.Windows = append(snap.Windows, w)
		mapped = true
	}
	if !mapped {
		return protocol.CredentialQuotaSnapshot{}, errors.New("response carries no readable window")
	}
	if err := snap.Validate(); err != nil {
		return protocol.CredentialQuotaSnapshot{}, err
	}
	return snap, nil
}

// quotaWindowKind maps one vendor limit entry onto the closed window
// vocabulary by its explicit unit/number pair. Only the confirmed pairs
// map; every other combination stays out.
func quotaWindowKind(e quotaLimitEntry) (string, bool) {
	switch e.Type {
	case "TOKENS_LIMIT", "CREDIT_LIMIT":
		switch {
		case e.Unit == 3 && e.Number == 5:
			return protocol.CredentialQuotaWindowFiveHour, true
		case e.Unit == 6 && e.Number == 1:
			return protocol.CredentialQuotaWindowWeekly, true
		}
	case "TIME_LIMIT":
		if e.Unit == 5 && e.Number == 1 {
			return protocol.CredentialQuotaWindowMCPMonthly, true
		}
	}
	return "", false
}

// fetchQuota performs one bounded quota attempt against the fixed trusted
// endpoint with the raw key. The returned reason is one of the fixed
// redacted reasons; the raw response never leaves this function.
func fetchQuota(ctx context.Context, transport http.RoundTripper, key string, now time.Time) (protocol.CredentialQuotaSnapshot, string, error) {
	actx, cancel := context.WithTimeout(ctx, quotaAttemptTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(actx, http.MethodGet, BigModelQuotaURL, nil)
	if err != nil {
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, err
	}
	// The publicly verified authentication shape: the raw key, no Bearer.
	req.Header.Set("Authorization", key)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{
		Transport: transport,
		// No redirect is ever followed: any redirect is a failed attempt,
		// which also refuses open-redirect credential forwarding.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errQuotaRedirect
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errQuotaRedirect) {
			// Never wrap the redirect target into the failure: the refused
			// redirect is the whole fact.
			return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, errQuotaRedirect
		}
		return protocol.CredentialQuotaSnapshot{}, quotaTransportReason(err), err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonDenied, fmt.Errorf("provider refused the attempt (%d)", resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonRateLimited, fmt.Errorf("provider rate-limited the attempt (%d)", resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, fmt.Errorf("provider answered unexpectedly (%d)", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxQuotaResponseBytes+1))
	if err != nil {
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, err
	}
	if len(body) > maxQuotaResponseBytes {
		return protocol.CredentialQuotaSnapshot{}, protocol.CredentialQuotaReasonUnexpectedResponse, errors.New("response exceeds the body limit")
	}
	snap, reason, perr := parseQuotaResponse(body, now)
	if perr != nil {
		return protocol.CredentialQuotaSnapshot{}, reason, perr
	}
	return snap, "", nil
}

// quotaTransportReason classifies one transport failure into the fixed
// redacted reasons.
func quotaTransportReason(err error) string {
	if errors.Is(err, errQuotaRedirect) {
		return protocol.CredentialQuotaReasonUnexpectedResponse
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return protocol.CredentialQuotaReasonTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return protocol.CredentialQuotaReasonTimeout
	}
	return protocol.CredentialQuotaReasonUnexpectedResponse
}

// quotaMemory is one distinct key material's observation history. It holds
// the credential material and the raw snapshot only in process memory.
type quotaMemory struct {
	material    string
	lastAttempt time.Time
	lastReason  string // fixed reason of the latest failed attempt; "" after a success
	snapshot    *protocol.CredentialQuotaSnapshot
}

// QuotaCollector keeps the node-side quota observation history across the
// reporting cycles of one installation. It is safe for concurrent use; the
// reporting loops call Collect once per cycle. Each installation keeps its
// own collector: co-hosted Runner and Intake installations do not share
// memory (independent installs, separate processes), so each deduplicates
// within itself and queries its own key at most once per cycle.
type QuotaCollector struct {
	// Transport, when set, replaces the HTTP transport for the trusted
	// provider call (test seam; production leaves it nil).
	Transport http.RoundTripper

	mu      sync.Mutex
	now     func() time.Time
	memory  map[string]*quotaMemory // by credential material
	lastRun []protocol.CredentialQuotaObservation
}

// NewQuotaCollector returns a collector with empty history.
func NewQuotaCollector() *QuotaCollector {
	return &QuotaCollector{now: time.Now, memory: map[string]*quotaMemory{}}
}

// Collect performs one bounded collection pass over the recognized
// credentials and returns the redacted observations for the report:
//
//   - credentials whose own source is not a confirmed BigModel identity
//     become an explicit not-provided observation — identified, but this
//     node has no supported quota source for them;
//   - the safely matching credentials are deduplicated by their actual
//     material, one attempt per distinct key per pass, and every ID
//     sharing the material carries the same observation;
//   - a failed attempt keeps the previous success (unavailable with one
//     fixed reason) or reports unknown when no success history exists.
//
// The returned observations are validated per element; the caller's report
// validation stays the authoritative whole-report gate.
func (c *QuotaCollector) Collect(ctx context.Context, creds []QuotaCredential) []protocol.CredentialQuotaObservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()

	// Deduplicate by actual material across the safely matching candidates;
	// different keys are always isolated.
	var order []string
	seenMaterial := map[string]bool{}
	byMaterial := map[string][]QuotaCredential{}
	for _, qc := range creds {
		byMaterial[qc.Material] = append(byMaterial[qc.Material], qc)
		if !seenMaterial[qc.Material] && BigModelQuotaSource(qc.Service) {
			seenMaterial[qc.Material] = true
			order = append(order, qc.Material)
		}
	}

	// One bounded attempt per distinct key.
	for _, material := range order {
		mem := c.memory[material]
		if mem == nil {
			mem = &quotaMemory{material: material}
			c.memory[material] = mem
		}
		mem.lastAttempt = now
		snap, reason, err := fetchQuota(ctx, c.transport(), material, now)
		if err == nil {
			mem.snapshot = &snap
			mem.lastReason = ""
		} else {
			if reason == "" {
				// Defensive: a fetch error always classifies.
				reason = protocol.CredentialQuotaReasonUnexpectedResponse
			}
			mem.lastReason = reason
		}
	}

	// Build one observation per credential ID, dropping history for
	// credentials that no longer exist on this node.
	observations := make([]protocol.CredentialQuotaObservation, 0, len(creds))
	seenID := map[string]bool{}
	for _, qc := range creds {
		if seenID[qc.ID] {
			continue
		}
		seenID[qc.ID] = true
		obs := c.buildObservation(qc, now)
		observations = append(observations, obs)
	}

	// Prune history for material this node no longer recognizes.
	present := map[string]bool{}
	for m := range byMaterial {
		present[m] = true
	}
	for m := range c.memory {
		if !present[m] {
			delete(c.memory, m)
		}
	}
	c.lastRun = observations
	return observations
}

// buildObservation turns one credential's collection history into its
// redacted observation at time now: fresh after a success whose snapshot is
// recent, stale when a retained success ages past the freshness bound
// (the loops re-attempt every cycle, so this state marks a snapshot kept
// across a period without a newer success), unavailable with one fixed
// reason and the retained old value after a failure, unknown without any
// history, and not-provided for an identified credential this node has no
// supported quota source for.
func (c *QuotaCollector) buildObservation(qc QuotaCredential, now time.Time) protocol.CredentialQuotaObservation {
	obs := protocol.CredentialQuotaObservation{CredentialID: qc.ID}
	if !BigModelQuotaSource(qc.Service) {
		// Identified but no supported quota source: an explicit
		// "not provided", never zero and never a guess.
		obs.State = protocol.CredentialQuotaStateNotProvided
		return obs
	}
	mem := c.memory[qc.Material]
	if mem == nil {
		// The key was not queried this pass (impossible for a matching
		// source, kept for safety): no history is knowable.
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
	obs.State = protocol.CredentialQuotaStateUnavailable
	obs.Reason = mem.lastReason
	obs.LastSuccess = mem.snapshot // retained old value, or nil = unknown history
	if obs.LastSuccess == nil {
		obs.State = protocol.CredentialQuotaStateUnknown
		obs.Reason = ""
	}
	return obs
}

// transport resolves the HTTP transport for one attempt.
func (c *QuotaCollector) transport() http.RoundTripper {
	if c.Transport != nil {
		return c.Transport
	}
	if DefaultQuotaTransport != nil {
		return DefaultQuotaTransport
	}
	return http.DefaultTransport
}
