package github

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// ErrIntakeIssueUnsent reports that a transient connection failure positively
// proves the intake issue POST never began: the instrumented transport failed
// while resolving, dialing or handshaking, before any request byte could be
// written. Only this positive transport evidence carries the sentinel — never
// CLI text, never a generic timeout, never a post-send or partial-write
// failure. A single adapter call makes at most one POST and never replays or
// falls back, so callers treat every other outcome (including received HTTP
// errors and lost receipts) as ambiguous and reconcile via the persisted
// intake marker before they may repeat the create. errors.Is is the only
// supported check; the transient transport cause stays unwrappable for
// errors.As.
var ErrIntakeIssueUnsent = errors.New("GitHub intake issue create was not sent")

const (
	// intakeAPIBase is the only REST base the intake create POST talks to,
	// matching the `gh api --hostname github.com` scope of every other call.
	intakeAPIBase = "https://api.github.com"
	// intakeCreateBudget bounds the whole single-shot operation — the gh
	// auth token lookup plus the one POST — like the CLI command budget.
	intakeCreateBudget = 60 * time.Second
	// intakeReceiptLimit bounds the captured response body before parsing.
	intakeReceiptLimit = 1 << 20
	// intakeTokenLimit bounds the accepted auth token length.
	intakeTokenLimit = 512
)

// intakeCauseError pairs a fixed bounded single-line message with a typed,
// still-unwrappable cause. The raw cause never rides the message: it is
// rendered only through the bounded, credential-redacted summary.
type intakeCauseError struct {
	message string
	cause   error
}

func (e *intakeCauseError) Error() string { return e.message }

func (e *intakeCauseError) Unwrap() error { return e.cause }

// intakeUnsentError marks a positively proven pre-send failure. Unwrap
// exposes both the sentinel (for errors.Is) and the transient transport
// cause (for errors.As).
type intakeUnsentError struct {
	message string
	cause   error
}

func (e *intakeUnsentError) Error() string { return e.message }

func (e *intakeUnsentError) Unwrap() []error { return []error{ErrIntakeIssueUnsent, e.cause} }

// intakeHTTPStatusError is the typed cause of a received non-2xx response.
// The receipt body is never echoed, retained or formatted: when the captured
// body is a complete, bounded, recognized GitHub JSON error envelope, reason
// carries the useful validation or permission text as one bounded,
// credential-redacted single line; unrecognized bodies keep the status as
// the only dynamic fact.
type intakeHTTPStatusError struct {
	status int
	reason string
}

func (e *intakeHTTPStatusError) Error() string {
	if e.reason == "" {
		return fmt.Sprintf("create intake issue: GitHub returned HTTP %d", e.status)
	}
	return fmt.Sprintf("create intake issue: GitHub returned HTTP %d (%s)", e.status, e.reason)
}

const (
	// intakeReasonLimit bounds the reason extracted from a recognized error
	// envelope, so the whole cause still survives the Daemon's persisted
	// failure line and the Bridge's notice clipping.
	intakeReasonLimit = 160
	// intakeReasonFactLimit bounds how many facts render into the reason.
	// The top-level message counts as one fact, so with a message present at
	// most two envelope error entries render.
	intakeReasonFactLimit = 3
)

// intakeErrorEnvelope is the recognized GitHub REST error envelope shape.
// encoding/json ignores unknown object keys, so ordinary metadata such as
// documentation_url is dropped by design: only the allowlisted fields are
// read, and only their recognized string values can ever render. A body
// counts as an error envelope only when the top-level message is a present,
// non-empty string; a null, non-string or empty message means the body is
// not recognized and no reason is extracted at all.
type intakeErrorEnvelope struct {
	Message string          `json:"message"`
	Errors  json.RawMessage `json:"errors"`
}

// intakeValidationError is one recognized errors entry: either a plain
// string or an object whose message/resource/field/code keys hold plain
// strings. A field that is absent or JSON null contributes nothing; a field
// with any other invalid value (number, bool, object, array) fails the entry
// decode, so arbitrary nested values are skipped whole — never rendered
// partially.
type intakeValidationError struct {
	Message  *string `json:"message"`
	Resource *string `json:"resource"`
	Field    *string `json:"field"`
	Code     *string `json:"code"`
}

// intakeEnvelopeReason renders the useful validation or permission facts of
// a recognized GitHub error envelope: the required top-level message plus
// recognized error entries, joined with "; ", up to intakeReasonFactLimit
// facts total. An errors entry renders as its plain string, its message, or
// the classic validation triple as "resource field code"; entries with
// invalid or nested values render nothing. ok is false when the body lacks
// a recognized top-level message, i.e. it is not treated as an error
// envelope.
func intakeEnvelopeReason(env intakeErrorEnvelope) (reason string, ok bool) {
	if strings.TrimSpace(env.Message) == "" {
		return "", false
	}
	parts := []string{env.Message}
	var entries []json.RawMessage
	_ = json.Unmarshal(env.Errors, &entries) // a null or non-array errors field contributes no entries
	for _, raw := range entries {
		if len(parts) >= intakeReasonFactLimit {
			break
		}
		var entry string
		if err := json.Unmarshal(raw, &entry); err != nil {
			entry = parseIntakeValidationError(raw)
		}
		if strings.TrimSpace(entry) != "" {
			parts = append(parts, entry)
		}
	}
	return strings.Join(parts, "; "), true
}

// parseIntakeValidationError renders one errors entry when it is an object
// carrying only recognized validation keys with string values: the message
// when present, else the resource/field/code triple. Absent or null fields
// contribute nothing; any other invalid value rejects the whole entry, so
// arbitrary nested payload renders as empty, never as a partial echo of
// unknown data.
func parseIntakeValidationError(raw json.RawMessage) string {
	var v intakeValidationError
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	if v.Message != nil {
		return *v.Message
	}
	var fields []string
	for _, s := range []*string{v.Resource, v.Field, v.Code} {
		if s != nil {
			fields = append(fields, *s)
		}
	}
	return strings.Join(fields, " ")
}

// intakeReceiptReason extracts the useful validation or permission reason
// from a COMPLETE GitHub error receipt under the recognized envelope shapes.
// An oversized capture is incomplete and never parsed; unrecognized bodies
// — HTML pages, gateway noise, malformed JSON, unknown shapes — yield no
// reason, so the status alone identifies the failure. The exact request
// token is screened out first: the shared redaction vocabulary cannot know
// an opaque token, so an echoed credential could otherwise surface. The
// result is credential-redacted, folded onto one line and only then clipped
// under the shared redaction vocabulary; the raw envelope text never
// outlives this local value.
func (c *Client) intakeReceiptReason(receipt []byte, token string) string {
	if len(receipt) > intakeReceiptLimit {
		return ""
	}
	var env intakeErrorEnvelope
	if err := json.Unmarshal(receipt, &env); err != nil {
		return ""
	}
	reason, recognized := intakeEnvelopeReason(env)
	if !recognized {
		return ""
	}
	if token != "" {
		reason = strings.ReplaceAll(reason, token, redacted)
	}
	return c.redactedBoundedReason(reason)
}

// redactedBoundedReason renders an already token-screened reason under the
// shared redaction vocabulary: proxy credentials first, then the shared CLI
// credential spans on the intact text, control folding onto one line, and
// only then the bounded clip — redaction always precedes clipping, so no
// credential can be cut open by the budget.
func (c *Client) redactedBoundedReason(reason string) string {
	line := strings.Join(strings.Fields(mapControlsToSpace(RedactDiagnostic(c.Proxy.RedactURLCredentials(reason)))), " ")
	runes := []rune(line)
	if len(runes) > intakeReasonLimit {
		return string(runes[:intakeReasonLimit]) + "..."
	}
	return line
}

// summarizeIntakeEvidence renders transport or receipt evidence as one
// bounded line under the shared redaction vocabulary, with the configured
// proxy credentials folded in first.
func (c *Client) summarizeIntakeEvidence(detail string) string {
	return SummarizeDiagnostic(c.Proxy.RedactURLCredentials(detail))
}

// intakeTraceEvent is one positively observed pre-send outcome.
type intakeTraceEvent struct {
	stage string // resolve, connect or TLS handshake
	err   error  // nil records a completed stage
}

// intakeCreateTrace records the transport stage progress of exactly one
// POST. Hooks fire on the caller's goroutine inside client.Do, but the mutex
// keeps every observation ordered under any transport goroutine layout.
//
// Classification relies on positive stage evidence, never on absence:
//   - GotConn means a connection was fully established (dial, proxy tunnel
//     and TLS) and handed to the round trip, so any later failure happened in
//     the write/response window where partial writes are possible;
//   - WroteHeaders/WroteRequest mean request bytes were written;
//   - the failure must be the LAST positively observed stage event and no
//     TLS handshake may have succeeded anywhere: an HTTPS request is written
//     only after a successful handshake, so a trailing failed resolve, dial
//     or handshake positively proves no request byte was written. A trailing
//     successful stage — e.g. a proxy CONNECT refusal after the proxy dial
//     succeeded, a window indistinguishable from a write failure — stays
//     ambiguous.
type intakeCreateTrace struct {
	mu           sync.Mutex
	events       []intakeTraceEvent // chronological resolve/connect/TLS outcomes
	gotConn      bool
	wroteHeaders bool
	wroteRequest bool
}

func (t *intakeCreateTrace) event(stage string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, intakeTraceEvent{stage: stage, err: err})
}

func (t *intakeCreateTrace) mark(flag *bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	*flag = true
}

// clientTrace wires the single-shot POST's transport observations.
func (t *intakeCreateTrace) clientTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		DNSDone: func(info httptrace.DNSDoneInfo) {
			t.event("DNS resolve", info.Err)
		},
		ConnectDone: func(network, addr string, err error) {
			t.event("connection", err)
		},
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			t.event("TLS handshake", err)
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.mark(&t.gotConn)
		},
		WroteHeaders: func() {
			t.mark(&t.wroteHeaders)
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			t.mark(&t.wroteRequest)
		},
	}
}

// unsentCause reports the transient transport cause, the observed stage and
// the positive proof that the POST never began. It fails closed: any
// established connection, any request write, any TLS success or a trailing
// successful stage keeps the outcome ambiguous.
func (t *intakeCreateTrace) unsentCause() (cause error, stage string, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gotConn || t.wroteHeaders || t.wroteRequest || len(t.events) == 0 {
		return nil, "", false
	}
	for _, e := range t.events {
		if e.stage == "TLS handshake" && e.err == nil {
			return nil, "", false
		}
	}
	last := t.events[len(t.events)-1]
	if last.err == nil || !transientIntakeConnectionFailure(last.err) {
		return nil, "", false
	}
	return last.err, last.stage, true
}

// transientIntakeConnectionFailure classifies transport causes that are
// retryable connection failures. It never inspects message text, so CLI
// output can never ground the classification, and it stays conservative:
// resolver "not found" answers, TLS protocol failures and cancellation are
// permanent or deliberate, not transient connection failures.
func transientIntakeConnectionFailure(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsTemporary || dnsErr.IsTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return true
	}
	for _, errno := range []error{
		syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EPIPE,
		syscall.ENETDOWN, syscall.ENETUNREACH, syscall.EHOSTUNREACH,
		syscall.ETIMEDOUT,
	} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// intakeProxySelector routes requests through the configured proxy with the
// same bypass semantics ApplyEnv installs for gh: gh consumes the same
// NO_PROXY environment through Go's vendored httpproxy, so the matcher below
// mirrors those rules entry by entry ("*", CIDR, IP, host:port, domain and
// leading-dot domains), plus the loopback/localhost rule useProxy applies
// before any entry.
func (c *Client) intakeProxySelector(proxy *url.URL) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if intakeProxyBypass(req.URL.Hostname(), intakeCanonicalPort(req.URL), c.Proxy.NoProxy) {
			return nil, nil
		}
		return proxy, nil
	}
}

// intakeCanonicalPort mirrors httpproxy's canonicalAddr port derivation:
// the URL's explicit port, else the scheme default.
func intakeCanonicalPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	case "socks5", "socks5h":
		return "1080"
	}
	return ""
}

// intakeProxyBypass reports whether (host, port) must connect directly, with
// the matching rules of Go's vendored httpproxy useProxy: an empty host never
// bypasses; localhost and any loopback IP always bypass; "*" bypasses
// everything; CIDR entries match by prefix containment; IP entries match
// exactly (never by suffix) with an optional port; domain entries match the
// host or any subdomain (only subdomains for leading-dot or "*." entries)
// with an optional port. Domain rules never apply to IP hosts.
func intakeProxyBypass(host, port string, noProxy []string) bool {
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	host = strings.ToLower(strings.TrimSpace(host))
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return true
	}
	all := false
	var cidrs []*net.IPNet
	type ipEntry struct {
		ip   net.IP
		port string
	}
	var ipEntries []ipEntry
	type domainEntry struct {
		host      string
		port      string
		matchHost bool
	}
	var domains []domainEntry
	add := func(raw string) {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			return
		}
		if p == "*" {
			all = true
			return
		}
		if _, pnet, err := net.ParseCIDR(p); err == nil {
			cidrs = append(cidrs, pnet)
			return
		}
		phost, pport, err := net.SplitHostPort(p)
		if err != nil {
			phost = p
		} else {
			if phost == "" {
				return // no host part: malformed entry, ignored like httpproxy
			}
			if phost[0] == '[' && phost[len(phost)-1] == ']' {
				phost = phost[1 : len(phost)-1]
			}
		}
		if pip := net.ParseIP(phost); pip != nil {
			ipEntries = append(ipEntries, ipEntry{ip: pip, port: pport})
			return
		}
		if phost == "" {
			return
		}
		if strings.HasPrefix(phost, "*.") {
			phost = phost[1:]
		}
		matchHost := false
		if phost[0] != '.' {
			matchHost = true
			phost = "." + phost
		}
		domains = append(domains, domainEntry{host: phost, port: pport, matchHost: matchHost})
	}
	for _, key := range []string{"NO_PROXY", "no_proxy"} {
		if value := os.Getenv(key); value != "" {
			for entry := range strings.SplitSeq(value, ",") {
				add(entry)
			}
		}
	}
	for _, raw := range noProxy {
		add(raw)
	}
	if all {
		return true
	}
	if ip != nil {
		for _, pnet := range cidrs {
			if pnet.Contains(ip) {
				return true
			}
		}
		for _, entry := range ipEntries {
			if entry.ip.Equal(ip) && (entry.port == "" || entry.port == port) {
				return true
			}
		}
		return false
	}
	for _, entry := range domains {
		if strings.HasSuffix(host, entry.host) || (entry.matchHost && host == entry.host[1:]) {
			if entry.port == "" || entry.port == port {
				return true
			}
		}
	}
	return false
}

// intakeAuthToken resolves the token through gh itself, so the create reuses
// the existing auth semantics (repository gh config dir, ambient tokens)
// without re-parsing credential stores. The token lives in memory only and
// never enters diagnostics; the gh lookup failure keeps its typed,
// credential-redacted CLI diagnostic.
func (c *Client) intakeAuthToken(ctx context.Context, repo config.Repo) (string, error) {
	out, err := c.Command(ctx, repo, "gh", "auth", "token", "--hostname", "github.com")
	if err != nil {
		return "", fmt.Errorf("create intake issue: auth token unavailable: %w", err)
	}
	token := strings.TrimSpace(string(out))
	if token == "" || len(token) > intakeTokenLimit ||
		strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || unicode.IsControl(r) }) {
		return "", errors.New("create intake issue: auth token unavailable: gh returned no usable token")
	}
	return token, nil
}

// intakeHTTPClient builds the single-shot client: one fresh transport
// pinned to HTTP/1.1, no keep-alive reuse (so the transport cannot
// implicitly replay the write on a pooled connection) and redirects
// disabled (3xx is returned as-is, never followed with a second request).
func (c *Client) intakeHTTPClient() (*http.Client, error) {
	transport := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
	}
	// The single-shot write is pinned to HTTP/1.1. Go's HTTP/2 stack retries
	// REFUSED_STREAM errors and qualifying GOAWAYs in place when the request
	// is replayable, even for POSTs on a fresh connection — independent of
	// DisableKeepAlives — so h2 negotiation must be off entirely. A nil
	// Protocols would leave the negotiation to transport defaults; pinning
	// keeps the write on HTTP/1.1 even if those defaults ever change.
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(false)
	transport.Protocols = protocols
	if c.intakeTLSRoots != nil {
		transport.TLSClientConfig.RootCAs = c.intakeTLSRoots
	}
	if c.Proxy.Enabled() {
		proxy, err := url.Parse(c.Proxy.URL)
		if err != nil || proxy.Host == "" {
			return nil, errors.New("create intake issue: configured proxy url is unusable")
		}
		transport.Proxy = c.intakeProxySelector(proxy)
	} else {
		transport.Proxy = http.ProxyFromEnvironment
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// intakeCreateRequest builds the single POST request. It strips GetBody as
// defense in depth: a populated GetBody marks the request replayable, and
// that is exactly what lets HTTP/2 stacks retry refused streams in place —
// one implicit replay is one POST too many for this write.
func intakeCreateRequest(ctx context.Context, base string, repo config.Repo, token string, payload []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		base+"/repos/"+repoSlug(repo)+"/issues", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "clickvibe-daemon intake issue create")
	return req, nil
}

// CreateIntakeIssue creates the intake issue with one positively instrumented
// single-shot POST. Include the project admission label and requested labels
// together so discovery never observes a create-then-label gap.
//
// The POST runs on a fresh single-use transport whose httptrace hooks
// positively record the resolve/dial/handshake/write stages. When the
// transport fails while resolving, dialing or handshaking — before any
// request byte could be written — the error wraps ErrIntakeIssueUnsent with
// the transient connection cause. Every other failure (auth lookup, proxy
// misconfiguration, ambiguous transport failure, received HTTP error,
// malformed or unusable receipt) stays ambiguous without the sentinel and
// carries a typed cause with a bounded, single-line, credential-redacted
// diagnostic; none of them retry, replay or fall back.
//
// The caller owns reconciliation via the persisted intake marker before it
// may repeat the create.
func (c *Client) CreateIntakeIssue(ctx context.Context, repo config.Repo, title, body string, labels ...string) (CreatedIssue, error) {
	if !validRepo(repo.Repo) {
		return CreatedIssue{}, fmt.Errorf("create intake issue: invalid GitHub repository identity")
	}
	ctx, cancel := context.WithTimeout(ctx, intakeCreateBudget)
	defer cancel()

	token, err := c.intakeAuthToken(ctx, repo)
	if err != nil {
		return CreatedIssue{}, err
	}

	payload := struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels,omitempty"`
	}{Title: title, Body: body}
	if repo.RequiredLabel != "" {
		payload.Labels = []string{repo.RequiredLabel}
	}
	for _, label := range labels {
		if !strings.EqualFold(label, repo.RequiredLabel) {
			payload.Labels = append(payload.Labels, label)
		}
	}
	raw, err := json.Marshal(&payload)
	if err != nil {
		return CreatedIssue{}, fmt.Errorf("create intake issue: %w", err)
	}

	client, err := c.intakeHTTPClient()
	if err != nil {
		return CreatedIssue{}, err
	}
	base := intakeAPIBase
	if c.intakeAPIBaseOverride != "" {
		base = c.intakeAPIBaseOverride
	}

	trace := &intakeCreateTrace{}
	reqCtx := httptrace.WithClientTrace(ctx, trace.clientTrace())
	req, err := intakeCreateRequest(reqCtx, base, repo, token, raw)

	resp, err := client.Do(req)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		if cause, stage, unsent := trace.unsentCause(); unsent {
			return CreatedIssue{}, &intakeUnsentError{
				message: fmt.Sprintf("create intake issue: %s (%s failed before any request byte was written): %s",
					ErrIntakeIssueUnsent.Error(), stage, c.summarizeIntakeEvidence(cause.Error())),
				cause: cause,
			}
		}
		return CreatedIssue{}, &intakeCauseError{
			message: "create intake issue: outcome uncertain: " + c.summarizeIntakeEvidence(err.Error()),
			cause:   err,
		}
	}

	receipt, readErr := io.ReadAll(io.LimitReader(resp.Body, intakeReceiptLimit+1))
	resp.Body.Close()
	if readErr != nil {
		return CreatedIssue{}, &intakeCauseError{
			message: "create intake issue: outcome uncertain: GitHub receipt read failed: " +
				c.summarizeIntakeEvidence(readErr.Error()),
			cause: readErr,
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return CreatedIssue{}, &intakeHTTPStatusError{
			status: resp.StatusCode,
			reason: c.intakeReceiptReason(receipt, token),
		}
	}
	if len(receipt) > intakeReceiptLimit {
		return CreatedIssue{}, errors.New("create intake issue: outcome uncertain: GitHub receipt exceeded the capture limit")
	}

	var p struct {
		issuePayload
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(receipt, &p); err != nil {
		return CreatedIssue{}, &intakeCauseError{
			message: "create intake issue: outcome uncertain: malformed GitHub receipt: " +
				c.summarizeIntakeEvidence(err.Error()),
			cause: err,
		}
	}
	if p.Number <= 0 || p.isPR() || !matchesCreatedIssueURL(p.HTMLURL, repo, p.Number) {
		return CreatedIssue{}, errors.New("create intake issue: outcome uncertain: GitHub did not confirm the new intake issue identity")
	}
	if strings.TrimSpace(p.Title) == "" || p.Labels == nil {
		return CreatedIssue{}, errors.New("create intake issue: outcome uncertain: GitHub omitted the intake issue title or labels")
	}
	labels = labelNames(p.Labels)
	for _, name := range labels {
		if strings.TrimSpace(name) == "" {
			return CreatedIssue{}, errors.New("create intake issue: outcome uncertain: GitHub returned an invalid intake issue label")
		}
	}
	return CreatedIssue{Number: p.Number, URL: p.HTMLURL, Title: p.Title, Labels: labels}, nil
}
