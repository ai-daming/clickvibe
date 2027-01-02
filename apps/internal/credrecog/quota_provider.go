package credrecog

// Issue #1195: the vendor side of the shared BigModel quota collection —
// the one fixed quota endpoint's HTTP call and the response parsing. The
// scheduling, sendability and history rules live in quota.go; everything
// here is about talking to the provider and reading its answer.
//
// Vendor rules:
//
//   - The quota endpoint is exactly https://open.bigmodel.cn/api/monitor/
//     usage/quota/limit, GET, with the raw API key as the Authorization
//     value (no Bearer prefix) — the publicly verified shape of the
//     provider's own monitoring client. No redirect is ever followed; a
//     redirect is a failed attempt, which closes the door on open-redirect
//     and credential-forwarding attacks.
//   - A single attempt never runs longer than its own timeout even if the
//     caller's context is generous, and a response bigger than the limit is
//     not parseable evidence. A read that hits the bound classifies as a
//     timeout like any other incomplete attempt.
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
//     vendor-provided 0..100 shares converted to fractions; a reset time
//     this version cannot represent stays absent rather than poisoning the
//     report's JSON.
//   - The plan tier is only the provider's allowlisted level value
//     (lite/pro/max); an unknown level is omitted and the readable windows
//     are kept — one unsupported label never rolls back valid window
//     facts. A legal level with no readable window returns the tier-only
//     snapshot (a vendor fact, not zero usage); a response with no
//     verifiable fact at all is a failure.
//   - Failure classification is fixed and redacted: timeout, denied
//     (rejected credential or permission), rate-limited, or
//     unexpected-response. An HTTP 200 business failure (success=false)
//     carrying 401 or 429 classifies the same way as the transport-level
//     status; anything this version does not understand — including a
//     redirect, an oversized body or an unrecognized structure — is an
//     unexpected response. The raw response never leaves this file.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The fixed quota endpoint and the per-attempt bounds.
const (
	// BigModelQuotaURL is the only quota endpoint this collector contacts.
	BigModelQuotaURL      = "https://open.bigmodel.cn/api/monitor/usage/quota/limit"
	quotaAttemptTimeout   = 15 * time.Second
	maxQuotaResponseBytes = 1 << 20 // 1 MiB
	// maxQuotaResetMillis is the largest reset timestamp this version maps:
	// the last millisecond JSON can represent (year 9999). Anything beyond
	// is not a reportable fact — a window that carries nothing else stays
	// out, and the report's JSON is never rejected for one absurd value.
	maxQuotaResetMillis = int64(253402300799000)
)

// errQuotaRedirect is the internal sentinel a refused redirect produces;
// it is classified as an unexpected response and never carries the
// redirect target.
var errQuotaRedirect = errors.New("quota redirect refused")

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
// level is the vendor's plan label: only an allowlisted value becomes the
// tier, an unknown level is omitted while its readable windows are kept.
func snapshotFromLimits(limits []quotaLimitEntry, level string, now time.Time) (protocol.CredentialQuotaSnapshot, error) {
	snap := protocol.CredentialQuotaSnapshot{ObservedAt: now}
	if protocol.ValidCredentialQuotaTier(level) {
		snap.Tier = level
	}
	seen := map[string]bool{}
	for _, e := range limits {
		kind, ok := quotaWindowKind(e)
		if !ok {
			continue // a window this vocabulary does not name stays out
		}
		if seen[kind] {
			return protocol.CredentialQuotaSnapshot{}, errors.New("response names a window twice")
		}
		w := protocol.CredentialQuotaWindow{Kind: kind}
		if e.Percentage != nil {
			if *e.Percentage < 0 || *e.Percentage > 100 {
				return protocol.CredentialQuotaSnapshot{}, errors.New("response carries an impossible percentage")
			}
			ratio := *e.Percentage / 100
			w.UsedRatio = &ratio
		}
		if e.NextResetTime != nil && *e.NextResetTime > 0 && *e.NextResetTime <= maxQuotaResetMillis {
			reset := time.UnixMilli(*e.NextResetTime)
			w.ResetAt = &reset
		}
		if w.UsedRatio == nil && w.ResetAt == nil {
			// An entry with no readable fact is not reported as a window.
			continue
		}
		seen[kind] = true
		snap.Windows = append(snap.Windows, w)
	}
	if len(snap.Windows) == 0 && snap.Tier == "" {
		// Nothing the protocol can verify: not a snapshot, never a zero.
		return protocol.CredentialQuotaSnapshot{}, errors.New("response carries no verifiable fact")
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
		// A body read that hit its bound is a timeout like any other
		// incomplete attempt, not an unexpected response.
		return protocol.CredentialQuotaSnapshot{}, quotaTransportReason(err), err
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
