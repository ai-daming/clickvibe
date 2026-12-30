package protocol

import (
	"errors"
	"regexp"
	"strings"
)

// The external-wait classification contract. A source that observes an
// external failure — the GitHub host reading gh and git stderr and HTTP
// statuses, the Runner reading a model CLI's stderr — attaches a typed
// marker at that source. Decision points (the Server's delivery chain, the
// team's member rounds) then key on the type alone: wording found in
// arbitrary model output, project code or tests never classifies anything.
//
//   - Transient marks a failure a bounded automatic backoff may clear: rate
//     limits, temporary quota exhaustion or unavailability, short network
//     errors. Authentication, permission, validation and billing refusals
//     never carry it, so they surface immediately with their redacted cause.
//   - WriteAttempted marks an error raised after the external write command
//     was already issued: the outcome is unknown even when the cause is
//     transient, so the caller reconciles by reading back instead of
//     re-driving the step.
type Transient interface{ Transient() bool }

type WriteAttempted interface{ WriteAttempted() bool }

// IsTransient reports whether err (or anything it wraps) carries the typed
// transient marker.
func IsTransient(err error) bool {
	var t Transient
	return errors.As(err, &t) && t.Transient()
}

// WriteWasAttempted reports whether err proves the external write command
// was already issued.
func WriteWasAttempted(err error) bool {
	var w WriteAttempted
	return errors.As(err, &w) && w.WriteAttempted()
}

// The wording tables below are the single authoritative list of what the
// external tools actually print, matching the production host's (Ubuntu)
// and the development host's (macOS) phrasings. They classify a command's
// own stderr and HTTP-status line only — never stdout, never issue bodies,
// never logs the models wrote.
//
// One combined text is judged once, in a fixed order:
//
//  1. permanentPatterns: deterministic refusals — authentication,
//     permission, validation, missing resources and billing — win
//     unconditionally, whatever else the same text says: a 503 seen while
//     billing fails is still a billing stop, and an explicit "rate limit
//     exceeded" riding a 401, a 404, a 422 or an invalid key is still
//     that refusal.
//  2. a 403 frame (gh's "HTTP 403" and git's "returned error: 403"):
//     GitHub delivers its real rate-limit statements as 403s, so exactly
//     this frame waits only when the explicit limit statement sits in the
//     same text; every other 403 is the refusal.
//  3. explicitLimitMarkers: the remote's own statement of the temporary
//     limit — "rate limit exceeded", "rate limit already exceeded"
//     (GitHub GraphQL), "secondary rate limit". No broader
//     limit fragment does: a URL path named /rate_limit, a URL carrying
//     429 or a log line mentioning a rate limit never waits.
//  4. the remaining conservative matchers: the plain "rate_limited"/
//     "too many requests" CLI wordings and transientPatterns — statuses
//     with their HTTP frame, outage wordings and network failures. Bare
//     status digits are never matched — issue numbers, URL path numbers
//     and process exit codes print as bare digits too — a status counts
//     only with its HTTP frame or an error prefix, and only the outage
//     statuses (500, 502, 503, 504, 529) count as 5xx: 501 and 505 are
//     permanent protocol refusals.

const transientRateSummary = "触发 API 速率限制，等待限制窗口重置。"

var explicitLimitMarkers = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`rate limit already exceeded`, `rate limit exceeded`, `secondary rate limit`,
}, "|"))

// refusedStatus403 frames the one status that is not a plain refusal:
// the remote delivers its real rate-limit statements as 403s, so a 403
// frame is judged against the explicit limit markers before it refuses.
var refusedStatus403 = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`http 403\b`, `error[:, ]\s*403\b`,
}, "|"))

var permanentPatterns = regexp.MustCompile(`(?i)` + strings.Join([]string{
	// Deterministic HTTP refusals, as gh and the model CLIs print them:
	// 401 authentication, 404 missing resource, 422 validation. The 403
	// frame is judged separately, above this table.
	`http (401|404|422)\b`, `error[:, ]\s*(401|404|422)\b`,
	`bad credentials`, `unauthorized`, `resource not accessible`,
	// Permission and identity refusals, from git, ssh and the model CLIs.
	// "operation not permitted" is the errno EPERM wording both hosts
	// print; the `timeout` command may prefix it, but the refusal wins
	// over the generic timing-out wording it rides on.
	`permission denied`, `access denied`, `operation not permitted`,
	`invalid (api )?key`, `invalid credentials`, `invalid token`,
	// Missing resources: the repo or target does not resolve. GraphQL
	// phrases it as "Could not resolve to a Repository" — distinct from
	// the DNS wording "could not resolve host".
	`(repository|repo|project) not found`, `not a git repository`,
	`could not resolve to a`,
	// TLS and certificate configuration refusals: an untrusted,
	// unverifiable or self-signed certificate never waits, so the bare
	// `GnuTLS, handshake failed` / `ssl connect error` prefixes can never
	// wrap them into a transient classification.
	`certificate verification failed`, `certificate is not trusted`,
	`certificate (cannot|could not) be authenticated`,
	`ssl certificate problem`,
	// Billing and permanent quota: a paid plan cannot be waited back.
	`billing`, `insufficient funds`, `insufficient balance`,
	`insufficient_quota`, `payment required`,
}, "|"))

var limitMarkers = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`too many requests`, `rate_limited`,
}, "|"))

// transientGroups is the single source of the conservative transient
// wordings: each recognized failure class carries both its matcher and the
// short Chinese sentence a user reads while the system retries on its own.
// TransientWording judges the union of every group while TransientSummary
// renders the matched group, so classification and summaries can never
// drift apart. The patterns keep the exact wordings and precedence of the
// classifier below.
var transientGroups = []struct {
	pattern *regexp.Regexp
	summary string
}{
	{
		// HTTP 429 with its frame: gh prints "HTTP 429:"; a CLI error line
		// names the status ("api error: 429"). The separator is one the
		// CLIs print — a colon or a space — never a URL slash, so
		// "https://acme/error/429" stays text. The remote's explicit limit
		// statements (explicitLimitMarkers) and the plain limit wordings
		// (limitMarkers) are judged in transientSummary before this table
		// is reached — but always after the permanent and 403 rules — and
		// share this summary text.
		pattern: regexp.MustCompile(`(?i)` + strings.Join([]string{
			`http 429\b`,
			`error[:, ]\s*429\b`,
		}, "|")),
		summary: transientRateSummary,
	},
	{
		// Outage statuses only: 501 and 505 are permanent refusals that
		// never arm a wait. Temporary unavailability by name is the same
		// service-side outage class.
		pattern: regexp.MustCompile(`(?i)` + strings.Join([]string{
			`http (500|502|503|504|529)\b`,
			`error[:, ]\s*(500|502|503|504|529)\b`,
			`internal server error`, `bad gateway`, `service unavailable`,
			`temporar(y|ily) unavailable`,
		}, "|")),
		summary: "外部服务暂时不可用（服务端故障），正在等待恢复。",
	},
	{
		// The workspace routing discovery timeout of a model CLI call keeps
		// its failing stage and concrete cause ahead of the generic timeout
		// summary, so the automatic wait and the exhausted pause both tell
		// the user which stage failed instead of only "network timeout".
		pattern: regexp.MustCompile(`(?i)workspace routing discovery timed out`),
		summary: "模型调用阶段，工作区路由发现超时。",
	},
	{
		// Timing out by name, including the hyphenated "Gateway Time-out"
		// and Go's timeout wording.
		pattern: regexp.MustCompile(`(?i)` + strings.Join([]string{
			`gateway tim`, `timed? ?out`, `i/o timeout`,
			`tls handshake timeout`, `context deadline exceeded`,
		}, "|")),
		summary: "网络请求超时，正在重试。",
	},
	{
		// Go net-op wording (gh is a Go binary), git (libcurl) and curl
		// network wording, with the macOS and Linux DNS phrasings, plus
		// git (libcurl-gnutls) transient TLS disconnects as Ubuntu's
		// production git prints them: the receive-side failure and the
		// handshake ended by a non-proper connection termination. The bare
		// `GnuTLS, handshake failed` prefix itself never waits — a
		// handshake can also fail deterministically for protocol or
		// configuration reasons (fatal alert, no shared cipher suite,
		// protocol version refusal, untrusted certificate), and only the
		// concrete disconnect wording proves the connection was cut
		// mid-flight.
		pattern: regexp.MustCompile(`(?i)` + strings.Join([]string{
			`error connecting to`,
			`no such host`, `temporary failure`, `nodename nor servname`,
			`connection refused`, `connection reset`, `connection was reset`,
			`network is unreachable`, `network is down`,
			`could not resolve host`, `failed to connect`,
			`ssl connect error`, `empty reply from server`,
			`gnutls recv error`,
			`tls connection was non-properly terminated`,
		}, "|")),
		summary: "网络连接暂时失败，正在重试。",
	},
	{
		// Temporary quota/usage windows that reset — the reset statement is
		// what makes the limit temporary; a billing quota is permanent and
		// matched above.
		pattern: regexp.MustCompile(`(?i)(quota|limit).{0,40}reset`),
		summary: "配额暂时用尽，等待使用窗口重置。",
	},
}

// transientSummary judges one failure cause once, in the fixed order
// documented above: the deterministic refusal first, then the 403
// exception, then the explicit statement, then the conservative match —
// never a priority list where one tier silences the others. It returns the
// short Chinese summary of the matched transient class, or "" when the
// cause is not transient. TransientWording and TransientSummary both read
// this one judgment so classification and rendering keep exact precedence.
func transientSummary(text string) string {
	if permanentPatterns.MatchString(text) {
		// A deterministic refusal never waits, whatever else the same
		// stderr mentions — not even the remote's own explicit rate-limit
		// statement.
		return ""
	}
	if refusedStatus403.MatchString(text) {
		// A 403 waits only when the explicit limit statement sits in the
		// same text; a bare 403 is the refusal.
		if explicitLimitMarkers.MatchString(text) {
			return transientRateSummary
		}
		return ""
	}
	if explicitLimitMarkers.MatchString(text) || limitMarkers.MatchString(text) {
		return transientRateSummary
	}
	for _, g := range transientGroups {
		if g.pattern.MatchString(text) {
			return g.summary
		}
	}
	return ""
}

// RefusalWording reports whether one bounded failure cause carries a
// deterministic refusal — a permanent pattern, or a 403 frame without the
// explicit limit statement. It is the refusal tier of transientSummary
// alone: a host that observes its command canceled mid-flight uses it to
// keep the refusal the remote actually issued ahead of the cancellation —
// the two can race, and the refusal is the real verdict, never wrapped as
// a mere transport interruption.
func RefusalWording(text string) bool {
	if permanentPatterns.MatchString(text) {
		return true
	}
	return refusedStatus403.MatchString(text) && !explicitLimitMarkers.MatchString(text)
}

// TransientWording reports whether one bounded failure cause matches the
// known transient-failure wordings of the external tools. It is the
// classifier the sources call while building their typed errors; nothing
// else may classify from text. The whole text is judged once, in the fixed
// order documented above: the deterministic refusal first, then the 403
// exception, then the explicit statement, then the conservative match —
// never a priority list where one tier silences the others.
func TransientWording(text string) bool {
	return transientSummary(text) != ""
}
