package protocol

import (
	"errors"
	"fmt"
	"testing"
)

type plainErr struct{ msg string }

func (e plainErr) Error() string { return e.msg }

type waitableErr struct{ plainErr }

func (e waitableErr) Transient() bool { return true }

type wroteErr struct{ plainErr }

func (e wroteErr) WriteAttempted() bool { return true }

func TestIsTransientKeysOnType(t *testing.T) {
	t.Parallel()
	if IsTransient(nil) {
		t.Fatal("nil is not transient")
	}
	if IsTransient(errors.New("anything at all")) {
		t.Fatal("a plain error is never transient: text alone must not decide")
	}
	if IsTransient(plainErr{msg: "HTTP 429: rate limit exceeded"}) {
		t.Fatal("wording without the typed marker must not classify")
	}
	if !IsTransient(waitableErr{plainErr{msg: "boom"}}) {
		t.Fatal("the typed marker decides")
	}
	if !IsTransient(fmt.Errorf("wrapped: %w", waitableErr{plainErr{msg: "boom"}})) {
		t.Fatal("the marker survives wrapping")
	}
}

func TestWriteWasAttemptedKeysOnType(t *testing.T) {
	t.Parallel()
	if WriteWasAttempted(nil) || WriteWasAttempted(errors.New("merge not confirmed")) {
		t.Fatal("plain errors never claim a write")
	}
	if !WriteWasAttempted(wroteErr{plainErr{msg: "lost"}}) {
		t.Fatal("the typed marker decides")
	}
}

// TestTransientWording covers the real stderr and HTTP-status wordings the
// sources emit, on both platforms the suite holds (macOS development,
// Ubuntu production): gh and the model CLIs phrase limits and outages in
// HTTP terms, git phrases network failures in libcurl terms, and Go
// (gh itself) in net-op terms. Authentication, permission, validation and
// billing wordings must never classify, so a permanent refusal can never
// blind-wait.
func TestTransientWording(t *testing.T) {
	t.Parallel()
	cases := []struct {
		text      string
		transient bool
	}{
		// gh: primary and secondary rate limits, HTTP statuses.
		{"gh: HTTP 429: Too Many Requests (rate limit exceeded)", true},
		{"API rate limit exceeded for 93.1.2.3. (But here's the good news: Authenticated requests get a higher rate limit.)", true},
		{"You have exceeded a secondary rate limit. Please wait a few minutes before you try again.", true},
		// GitHub GraphQL's "already" phrasing (issue #1115), alone and riding
		// an HTTP 403 frame.
		{"GraphQL: API rate limit already exceeded for user ID 287653203.", true},
		{"gh: HTTP 403: GraphQL: API rate limit already exceeded for user ID 287653203.", true},
		{"HTTP 403: You have exceeded a secondary rate limit", true},
		{"gh: HTTP 502: Server Error", true},
		{"HTTP 503: Service Unavailable", true},
		{"HTTP 504: Gateway Time-out", true},
		{"server error 529 overloaded_error", true},
		{"api error: 500 Internal Server Error", true},
		// Go (gh is a Go binary) net wording; the DNS phrasing differs
		// between macOS and Linux.
		{"Get \"https://api.github.com/repos/acme/demo\": dial tcp: lookup api.github.com: no such host", true},
		{"dial tcp 140.82.112.5:443: connect: connection refused", true},
		{"dial tcp: lookup api.github.com: Temporary failure in name resolution", true},
		{"dial tcp: lookup api.github.com: nodename nor servname provided, or not known", true},
		{"read tcp 10.0.0.2:52344->140.82.112.5:443: read: connection reset by peer", true},
		{"net/http: TLS handshake timeout", true},
		{"context deadline exceeded (Client.Timeout exceeded while awaiting headers)", true},
		// git (libcurl) network wording; macOS and Linux differ in the
		// connect detail but share the stable phrases. "unable to access"
		// alone is git's frame for every remote refusal, permanent ones
		// included — only the concrete network failure behind it may wait.
		{"fatal: unable to access 'https://github.com/acme/demo.git/': Could not resolve host: github.com", true},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': Failed to connect to github.com port 443 after 2101 ms: Connection refused", true},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': Failed to connect to github.com port 443: Connection refused", true},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': OpenSSL SSL_read: Connection was reset, errno 54", true},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': The requested URL returned error: 429", true},
		// Ubuntu's production git links libcurl-gnutls; its transient TLS
		// handshake and disconnect wording rides the same "unable to
		// access" frame as every other git network failure.
		{"merge: github fetch base: fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated.", true},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS recv error (-54): Error in the pull function.", true},
		// curl's own network-failure lines: connect, SSL and empty-reply
		// errors are transient; a curl line that carries a URL-returned
		// HTTP status is judged by that status instead.
		{"curl: (7) Failed to connect to github.com port 443: Connection refused", true},
		{"curl: (28) Operation timed out after 300001 milliseconds with 0 bytes received", true},
		{"curl: (35) SSL connect error", true},
		{"curl: (52) Empty reply from server", true},
		// Outage and temporary-quota wordings that are genuinely waitable.
		{"the service is temporarily unavailable, try again later", true},
		{"gh: error connecting to api.github.com (check your internet connection or github.api configuration)", true},
		{"monthly quota reached; your quota will reset on the 1st at 00:00 UTC", true},
		// Model CLIs: rate, quota-exhaustion and outage wordings on stderr.
		{"API Error: 429 {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\"}}", true},
		{"Error: 429 resource_exhausted: Quota exceeded for streaming requests", true},
		{"stream error: RATE_LIMITED; please retry", true},
		{"Error: 503 service unavailable", true},
		{"usage limit reached. your limit will reset at 3pm", true},
		{"request timed out after 30s while awaiting response", true},
		{"ERROR: workspace routing discovery timed out", true},
		{"workspace routing discovery timed out; permission denied", false},
		// Numbers that are not HTTP statuses must never classify: issue
		// numbers, URL path numbers and process exit codes all print as
		// bare digits.
		{"gh: issue 429 comments could not be listed", false},
		{"see https://github.com/acme/demo/pull/503 for the failing run", false},
		{"the helper left exit status 502 behind", false},
		{"cloning https://github.com/acme/demo.git at 529 MB done", false},
		// git delivers deterministic remote refusals in the same
		// "unable to access" frame as its network failures.
		{"fatal: unable to access 'https://github.com/acme/demo.git/': The requested URL returned error: 403", false},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': The requested URL returned error: 401", false},
		// A dial failure that is itself a permission refusal is permanent.
		{"dial tcp 10.0.0.8:443: connect: permission denied", false},
		// A generic retryable-looking status never outranks the concrete
		// deterministic refusal named in the same text.
		{"gh: HTTP 503 while billing reports your billing quota is exhausted", false},
		// A limit or exhaustion wording never outranks the deterministic
		// refusal named in the same text: a limit seen while funds, auth or
		// permission fail is still that refusal.
		{"resource_exhausted: insufficient funds", false},
		{"HTTP 401 rate limited", false},
		{"429 rate_limit_error insufficient_quota", false},
		{"permission denied, too many requests", false},
		{"HTTP 404: /rate-limit", false},
		{"API Error: 429 invalid API key", false},
		// A deterministic refusal always wins — unconditionally, even when
		// the same text carries the remote's own explicit rate-limit
		// statement: a limit seen while authentication, permission,
		// validation, a missing repo or billing fails is still that refusal.
		{"gh: HTTP 401: rate limit exceeded (bad credentials)", false},
		{"API Error: 429 rate limit exceeded — invalid api key", false},
		{"HTTP 404: rate limit exceeded on the repos path", false},
		{"HTTP 422: rate limit exceeded while validating the payload", false},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': The requested URL returned error: 401 (secondary rate limit)", false},
		{"Error: your account has insufficient balance for this request", false},
		// The GraphQL "already" phrasing never outranks a deterministic refusal
		// named in the same text.
		{"GraphQL: API rate limit already exceeded for user ID 287653203. (HTTP 401: Bad credentials)", false},
		{"GraphQL: API rate limit already exceeded for user ID 287653203. (HTTP 404: Not Found)", false},
		{"GraphQL: API rate limit already exceeded for user ID 287653203. (HTTP 422: Validation Failed)", false},
		{"GraphQL: API rate limit already exceeded (bad credentials)", false},
		{"GraphQL: API rate limit already exceeded (billing: your plan is exhausted)", false},
		// A pure 403 waits only when the remote's own explicit limit
		// statement rides it; a bare 403 frame stays a refusal.
		{"fatal: unable to access 'https://github.com/acme/demo.git/': The requested URL returned error: 403 (API rate limit exceeded)", true},
		// Bare limit fragments never classify: a URL path named /rate_limit,
		// a URL carrying 429, a log line mentioning a rate limit, a plain
		// usage-limit note and a plain resource exhaustion never wait.
		{"see https://api.github.com/rate_limit for the current budget", false},
		// The "already exceeded" marker only matches the remote's own explicit
		// limit statement: ordinary text reusing the words never waits, and the
		// URL stays text.
		{"the usage report already exceeded the forecast for the endpoint", false},
		{"see https://api.github.com/rate_limit; the report already exceeded the budget", false},
		{"the retried endpoint https://api.acme.com/429/status kept the path", false},
		{"the run log mentions a rate limit for the models endpoint", false},
		{"the panel shows a usage limit warning", false},
		{"stream failed with resource_exhausted", false},
		// URL path numbers and bare statuses with no HTTP frame never
		// classify, whatever wordings surround them.
		{"see https://acme/error/503 for the upstream detail", false},
		{"HTTP 501: Not Implemented", false},
		{"HTTP 505: HTTP Version Not Supported", false},
		// Permanent refusals must never classify — auth, permission,
		// validation, billing and plain business text.
		{"gh: HTTP 401: Bad credentials", false},
		{"gh: HTTP 403: Forbidden", false},
		{"HTTP 403: Resource not accessible by integration", false},
		{"gh: HTTP 404: Not Found", false},
		{"HTTP 422: Validation Failed (search: validation error)", false},
		{"error: insufficient_quota: You have exceeded your billing quota, check your plan and billing details", false},
		{"API Error: 401 invalid request: no auth credentials found", false},
		{"Error: invalid api key", false},
		{"ERROR: Repository not found", false},
		{"error: permission denied (publickey)", false},
		{"Config error: unknown field models.lead in runner.json", false},
		{"fatal: not a git repository", false},
		// GnuTLS wordings that carry a deterministic refusal stay permanent:
		// an untrusted-certificate failure and an auth refusal named in the
		// same text never wait, whatever network wording surrounds them.
		{"fatal: unable to access 'https://github.com/acme/demo.git/': server certificate verification failed. CAfile: /etc/ssl/certs/ca-certificates.crt CRLfile: none", false},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS, handshake failed: The requested URL returned error: 401 (bad credentials)", false},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS recv error (-110): The TLS connection was non-properly terminated (permission denied)", false},
		// Bare GnuTLS handshake/receive prefixes must not wrap a permanent
		// TLS configuration failure: an untrusted certificate (the GnuTLS
		// handshake detail) and a libcurl certificate problem riding the
		// `ssl connect error` prefix are deterministic refusals, never waits.
		{"fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS, handshake failed: The certificate is not trusted.", false},
		{"curl: (35) SSL connect error: SSL certificate problem: unable to get local issuer certificate", false},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS recv error (-58): server certificate verification failed. CAfile: /etc/ssl/certs/ca-certificates.crt", false},
		// Other deterministic protocol/configuration handshake refusals ride
		// the same `GnuTLS, handshake failed` prefix but name no certificate
		// problem — the bare prefix would wrap them into a transient
		// classification, so only the concrete disconnect wording may wait:
		// fatal alerts, mismatched capabilities and protocol-version
		// refusals all stop immediately.
		{"fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS, handshake failed: A TLS fatal alert has been received.", false},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS, handshake failed: No supported cipher suites have been found.", false},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS, handshake failed: The peer rejected the requested TLS version (protocol error).", false},
		{"fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS, handshake failed: An unexpected TLS packet was received.", false},
		// The EPERM permission refusal (errno "Operation not permitted") is a
		// deterministic refusal, never a wait. The trap: the `timeout` command
		// prefixes its own stderr with the generic word "timeout", so the EPERM
		// cause must outrank the generic timing-out wording in the same line.
		{"open /tmp/TestResilienceRateLimitAutoWaitRecovery123/lead.lines.n: Operation not permitted", false},
		{"timeout: /tmp/TestResilienceRateLimitAutoWaitRecovery123/lead.lines.n: Operation not permitted", false},
		// Linux delivers the same refusal through the EACCES wording: an outage
		// 503 frame riding the permission wording still refuses.
		{"timeout: HTTP 503 reading /tmp/TestResilienceRateLimitAutoWaitRecovery123/lead.lines.n: permission denied", false},
		{"", false},
	}
	for _, c := range cases {
		if got := TransientWording(c.text); got != c.transient {
			t.Errorf("TransientWording(%q) = %v, want %v", c.text, got, c.transient)
		}
	}
}

func TestRefusalWording(t *testing.T) {
	t.Parallel()
	cases := []struct {
		text    string
		refusal bool
	}{
		{"gh: HTTP 401: Bad credentials", true},
		{"HTTP 404: Not Found", true},
		{"remote: Permission denied", true},
		{"gh: HTTP 403: Resource not accessible by integration", true},
		// A 403 frame with the explicit limit statement is the temporary
		// rate limit, not the refusal.
		{"gh: HTTP 403: API rate limit exceeded", false},
		{"API rate limit exceeded for 93.1.2.3.", false},
		{"HTTP 503: Service Unavailable", false},
		{"connection reset by peer", false},
		{"", false},
	}
	for _, c := range cases {
		if got := RefusalWording(c.text); got != c.refusal {
			t.Fatalf("RefusalWording(%q) = %v, want %v", c.text, got, c.refusal)
		}
	}
}
