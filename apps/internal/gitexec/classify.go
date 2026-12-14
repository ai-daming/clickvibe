package gitexec

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

// FailureClass says what has to change before the same external call can
// succeed again. It rides on the failure itself, so every layer between the
// call and a pause reads one classification instead of re-deriving its own.
type FailureClass string

const (
	// FailureDeterministic covers failures that neither waiting nor a repair
	// by a human resolves. Existing handling applies unchanged, and
	// unrecognized output lands here.
	FailureDeterministic FailureClass = "deterministic"
	// FailureWaitable covers failures that resolve on their own: connection
	// failures, resets, timeouts, truncated responses, HTTP 5xx and 429.
	FailureWaitable FailureClass = "waitable"
	// FailureNeedsHuman covers failures only a human can repair:
	// credentials, permissions, proxy authentication and certificates.
	FailureNeedsHuman FailureClass = "needs_human"
)

// Classified is implemented by failures that hold the evidence of their own
// external failure. ok is false when the failure carries no such evidence,
// for example a command that was canceled before it reported anything.
type Classified interface {
	error
	FailureClass() (class FailureClass, ok bool)
}

// Evidence is masked and normalized before any pattern below sees it, so
// user-controlled text (repositories, paths, URLs) can neither forge nor veto
// a class.
var (
	httpStatusRe = regexp.MustCompile(`(?i)\bhttp ([45]\d\d)\b`)
	// The CLI evidence additionally names HTTP/2 statuses — the spelling gh
	// and Go's HTTP/2 responses actually carry. Git's own records spell the
	// status bare, so this matcher stays CLI-specific.
	cliHTTPStatusRe = regexp.MustCompile(`(?i)\bhttp(?:/[0-9.]+)?[[:space:]]+([45]\d\d)\b`)
	urlStatusRe     = regexp.MustCompile(`(?i)\bthe requested url returned error: ([45]\d\d)\b`)
	tunnelStatusRe  = regexp.MustCompile(`(?i)\bconnect tunnel failed, response ([45]\d\d)\b`)
	// A rate limit explains itself on the line that carries its status.
	rateLimitedRe = regexp.MustCompile(`(?i)\brate limit\b`)
	// On the CLI evidence, a rate-limited 403 attributes the status per
	// diagnostic record: the rate-limit explanation must sit on the same
	// record, before its status (gh's own shape, including its parenthesized
	// good-news aside and whitespace-folded status token), so rate-limit
	// words on another record — before or after the status — cannot turn a
	// clear 403 rejection into a retry.
	rateLimited403Re = regexp.MustCompile(`(?i)rate[ -]?limit[^()]*(?:\([^()]{0,200}\)[^()]*){0,2}\(\s*http(?:/[0-9.]+)?[[:space:]]+403\s*\)`)

	// Only a human can repair these.
	needsHumanRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bauthentication\b`),
		regexp.MustCompile(`(?i)\bauthorization\b`),
		regexp.MustCompile(`(?i)permission denied`),
		regexp.MustCompile(`(?i)could not read username`),
		// Proxy authentication is signaled by a CONNECT 407 tunnel response;
		// an arbitrary "port 407" in payload text is not evidence.
		regexp.MustCompile(`(?i)connect tunnel failed, response 407`),
		regexp.MustCompile(`(?i)received http code 407 from proxy after connect`),
		// TLS certificate problems.
		regexp.MustCompile(`(?i)ssl certificate`),
		regexp.MustCompile(`(?i)certificate (?:problem|verify)`),
		regexp.MustCompile(`(?i)\bcertificate verification failed\b`),
		// A SOCKS5 proxy that rejects the user is asking for credentials.
		regexp.MustCompile(`(?i)^user was rejected by the socks5 server \([0-9]{1,3} [0-9]{1,3}\)\.$`),
	}

	// Waiting never resolves these.
	deterministicRes = []*regexp.Regexp{
		// Missing refs, repos and refspec/configuration mistakes.
		regexp.MustCompile(`(?i)couldn't find remote ref`),
		regexp.MustCompile(`(?i)repository .*not found`),
		regexp.MustCompile(`(?i)invalid refspec`),
		regexp.MustCompile(`(?i)malformed proxy`),
	}

	// Git and curl records of failures that resolve on their own.
	waitableRes = []*regexp.Regexp{
		// Truncated responses and early disconnects, Git-framed only.
		regexp.MustCompile(`(?i)\bearly eof\b`),
		regexp.MustCompile(`(?i)\bunexpected disconnect\b`),
		regexp.MustCompile(`(?i)\d+ bytes of body are still expected`),
		// TLS handshake failures, current GnuTLS spellings and legacy
		// TLS/OpenSSL records.
		regexp.MustCompile(`(?i)gnutls,?\s+handshake`),
		regexp.MustCompile(`(?i)gnutls recv error \(-(?:9|110)\)`),
		regexp.MustCompile(`(?i)\btls handshake\b`),
		regexp.MustCompile(`(?i)openssl ssl_connect`),
		// Connection resets, timeouts and temporary name resolution failures.
		regexp.MustCompile(`(?i)connection (?:was )?reset`),
		regexp.MustCompile(`(?i)(?:operation|connection) timed out`),
		// The low-speed abort the shared transport stall configuration
		// triggers when a transfer receives no data (verified with git 2.53
		// and curl 8.18.0): pre-body it surfaces as a fatal access record,
		// mid-transfer as an error record with curl_result = 28. Both name
		// the lack of progress itself, so the line alone is the waitable
		// evidence.
		regexp.MustCompile(`(?i)\boperation too slow\b`),
		regexp.MustCompile(`(?i)failed to connect\b.*timed out`),
		regexp.MustCompile(`(?i)proxy connect.*timed out`),
		regexp.MustCompile(`(?i)could not resolve host`),
		regexp.MustCompile(`(?i)temporary failure in (?:dns )?name resolution`),
		// curl's connect record: the connection never opened, in either
		// wording and with or without the elapsed time.
		regexp.MustCompile(`(?i)^failed to connect to \S+ port \d+(?: after \d+ ms)?: (?:could not connect to server|couldn't connect to server|connection refused|timeout was reached|connection timed out)$`),
		// The same refusal when curl names the proxy it went through.
		regexp.MustCompile(`(?i)^failed to connect to \S+ port \d+ via \S+(?: after \d+ ms)?: (?:could not connect to server|couldn't connect to server|connection refused|timeout was reached|connection timed out)$`),
		// The proxy hop itself: a tunnel the proxy cut, a gateway answer
		// behind it, and a proxy name that did not resolve.
		regexp.MustCompile(`(?i)^proxy connect aborted(?: due to timeout)?$`),
		regexp.MustCompile(`(?i)^received http code 5\d\d from proxy after connect$`),
		regexp.MustCompile(`(?i)^could not resolve proxy: \S+$`),
		// curl's send failure: the peer closed the connection while Git was
		// still sending (the Ubuntu record behind #490, verified as a fatal
		// access record). The cause is waitable only as its own line; as
		// prose beside anything else it is data.
		regexp.MustCompile(`(?i)^send failure: broken pipe$`),
		// The peer answered with nothing, or dropped the transfer mid-read.
		regexp.MustCompile(`(?i)^empty reply from server$`),
		// An abnormal HTTP/2 stream closure in curl's own wording for
		// CURLE_HTTP2 (curl_easy_strerror), which a fatal access record
		// carries as its cause.
		regexp.MustCompile(`(?i)^stream error in the http/2 framing layer$`),
		regexp.MustCompile(`(?i)^openssl ssl_read: unexpected eof reading, errno \d+$`),
		// RPC failure only with concrete curl evidence in Git's own record
		// layout, "RPC failed; curl N <cause>", after Git's diagnostic
		// prefixes are stripped. The record must start the line: a bare
		// "RPC failed" record, a different code in that field, a late curl
		// token, and the same phrase inside local prose are never waitable
		// evidence. The codes are the ones whose causes resolve by waiting:
		// truncated transfer (18), low-speed abort (28), receive failure
		// (56), send failure (55), empty reply (52) and an HTTP/2 stream
		// error (92).
		regexp.MustCompile(`(?i)^rpc failed; curl (?:18|28|52|55|56|92)\b`),
	}

	// Git's structured transport result suffix:
	// "%s (curl_result = %d, http_code = %ld, sha1 = %s)". It is trusted
	// only when it ends a line Git framed itself.
	structuredResultRe = regexp.MustCompile(`(?i)\(curl_result = (?:18|28|52|55|56|92), http_code = \d+, sha1 = [0-9a-f]{40}\)$`)

	// Git's own local progress records, which use bare CR to rewrite the
	// current status line. A CR after one of these is an explicit boundary
	// between local progress and a following record; remote sideband lines
	// (prefixed "remote: ") are never split.
	localProgressRe = regexp.MustCompile(`(?i)^(?:enumerating objects|counting objects|compressing objects|receiving objects|writing objects|resolving deltas|finding sources|checking connectivity|updating files|filtering content|expanding reachable)\b`)

	// The GitHub CLI folds a whole line before classification, so its
	// server-error record is matched on the folded message.
	cliServerErrorRe = regexp.MustCompile(`(?i)\bgraphql: something went wrong while executing your query\b`)
	// A structured GraphQL rejection without any status proves the request
	// reached the server and was refused, with nothing to wait out.
	cliGraphQLRejectionRe = regexp.MustCompile(`(?i)\bgraphql: could not resolve to\b`)
	cliNeedsHumanRes      = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bx509: certificate\b`),
		regexp.MustCompile(`(?i)\btls: failed to verify certificate\b`),
	}
	cliWaitableRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bconnection reset\b`),
		regexp.MustCompile(`(?i)\beof\b`),
		regexp.MustCompile(`(?i)\bi/o timeout\b`),
		regexp.MustCompile(`(?i)\btls handshake timeout\b`),
		// gh's own client timeout and Go's response-header timeouts: the
		// connection opened but the server never answered in time. A
		// cancellation is left out on purpose: it says that someone stopped
		// the call, not what the network did.
		regexp.MustCompile(`(?i)\bclient\.timeout exceeded\b`),
		regexp.MustCompile(`(?i)\btimeout awaiting response headers\b`),
		regexp.MustCompile(`(?i)\btemporary failure\b`),
		regexp.MustCompile(`(?i)\bcould not resolve host\b`),
		// gh's historical connection-failure record (#491): the two-line
		// "error connecting to api.github.com / check your internet
		// connection or https://githubstatus.com" carries no status, so the
		// connection failure itself is the waitable evidence, on either
		// line, in gh's own framing on both.
		regexp.MustCompile(`(?i)\berror connecting to\b`),
		regexp.MustCompile(`(?i)check your internet connection or\b`),
		// The dial never completed or the peer dropped the socket.
		regexp.MustCompile(`(?i)\bconnection refused\b`),
		regexp.MustCompile(`(?i)\bbroken pipe\b`),
		// HTTP/2 transport interruptions: the server tore the connection
		// down (GOAWAY) or reset the stream mid-transfer, before any request
		// verdict existed. Go's http2 stack names its own records.
		regexp.MustCompile(`(?i)\bhttp2: server sent goaway\b`),
		regexp.MustCompile(`(?i)\bhttp2: client connection lost\b`),
		regexp.MustCompile(`(?i)\bhttp2: stream error\b`),
	}
)

// ClassifyEvidence classifies the stderr of a failed Git command. Git frames
// one failure per line, so each masked, normalized line is read on its own.
// A trailing CR (a CRLF line ending) is trimmed. A bare CR splits a line only
// after one of Git's own local progress records; remote sideband text, which
// Git prefixes with "remote: ", is never split and is dropped whole, so it
// cannot forge a trusted record.
func ClassifyEvidence(stderr string) FailureClass {
	var found classes
	for _, rawLine := range strings.Split(maskEvidence(stderr), "\n") {
		for _, candidate := range splitTrustedLocalProgress(rawLine) {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			framed := matchesAny(diagPrefixRes, trimmed)
			line := strings.TrimSpace(normalizeDiagnostics(candidate))
			if line == "" {
				continue
			}
			rateLimited := rateLimitedRe.MatchString(line)
			for _, code := range statusCodes(httpStatusRe, line) {
				found.add(gitStatusClass(code, rateLimited))
			}
			for _, code := range statusCodes(urlStatusRe, line) {
				found.add(gitStatusClass(code, rateLimited))
			}
			for _, code := range statusCodes(tunnelStatusRe, line) {
				found.add(gitStatusClass(code, rateLimited))
			}
			if matchesAny(needsHumanRes, line) {
				found.add(FailureNeedsHuman)
			}
			if matchesAny(deterministicRes, line) {
				found.add(FailureDeterministic)
			}
			if matchesAny(waitableRes, line) {
				found.add(FailureWaitable)
			}
			if framed && structuredResultRe.MatchString(line) {
				found.add(FailureWaitable)
			}
		}
	}
	return found.strongest()
}

// splitTrustedLocalProgress splits a line at bare CR only when every segment
// before the last is a Git local progress record and the line is not remote
// sideband output.
func splitTrustedLocalProgress(line string) []string {
	if !strings.Contains(line, "\r") {
		return []string{line}
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "remote:") {
		return []string{line}
	}
	parts := strings.Split(line, "\r")
	for _, part := range parts[:len(parts)-1] {
		if !localProgressRe.MatchString(strings.TrimSpace(part)) {
			return []string{line}
		}
	}
	return parts
}

// gitStatusClass reads one HTTP status the way Git reports it: a bare "HTTP
// 502", "The requested URL returned error: 503" or a proxy's "CONNECT tunnel
// failed, response 407". An ordinary 4xx — a request timeout (408)
// included — stays deterministic: the status proves the server received and
// answered the request, and only 429 and a rate-limited 403 name the wait.
func gitStatusClass(code int, rateLimited bool) FailureClass {
	switch {
	case code == 401 || code == 407 || (code == 403 && !rateLimited):
		return FailureNeedsHuman
	case code == 429 || (code == 403 && rateLimited):
		return FailureWaitable
	case code >= 500:
		return FailureWaitable
	default:
		return FailureDeterministic
	}
}

// ClassifyCLIEvidence classifies the stderr of a failed GitHub CLI call. The
// CLI splits one failure across lines, so phrases are read on the folded
// message while each status is attributed to its own diagnostic record.
func ClassifyCLIEvidence(stderr string) FailureClass {
	normalized := normalizeDiagnostics(maskEvidence(stderr))
	message := strings.Join(strings.Fields(normalized), " ")
	var found classes
	serverError := cliServerErrorRe.MatchString(message)
	otherFourXX := false
	// Statuses are read per diagnostic record, while a whitespace-folded
	// status token ("HTTP\n503") still spans its record's line break. Each
	// 403 is attributed by the rate-limit explanation on that same record,
	// never by one elsewhere in the capture.
	for _, match := range cliHTTPStatusRe.FindAllStringSubmatchIndex(normalized, -1) {
		code := 0
		for _, digit := range normalized[match[2]:match[3]] {
			code = code*10 + int(digit-'0')
		}
		recordStart := strings.LastIndexByte(normalized[:match[0]], '\n') + 1
		recordEnd := len(normalized)
		if next := strings.IndexByte(normalized[match[1]:], '\n'); next >= 0 {
			recordEnd = match[1] + next
		}
		record := normalized[recordStart:recordEnd]
		rateLimited403 := code == 403 && rateLimited403Re.MatchString(record)
		switch {
		case code == 401 || (code == 403 && !rateLimited403):
			found.add(FailureNeedsHuman)
		case code == 429 || (code == 403 && rateLimited403):
			found.add(FailureWaitable)
		case code == 400 || code == 404 || code == 422:
			found.add(FailureDeterministic)
		// A request timeout resolves by waiting, but beside a GraphQL server
		// error it is still the other 4xx of a rejected request.
		case code == 408:
			found.add(FailureWaitable)
			otherFourXX = true
		case code >= 500:
			found.add(FailureWaitable)
		case code >= 400 && code < 500:
			// Any other structured 4xx is a clearly rejected request: the
			// status itself vetoes the transport phrases beside it (#491),
			// with or without the generic GraphQL server error. 429 above and
			// a rate-limited 403 are the only waitable 4xx spellings.
			otherFourXX = true
			found.add(FailureDeterministic)
		}
	}
	// Only the proxy's own authentication challenge is status evidence here.
	for range statusCodes(tunnelStatusRe, message) {
		found.add(FailureNeedsHuman)
	}
	if matchesAny(cliNeedsHumanRes, message) {
		found.add(FailureNeedsHuman)
	}
	// A structured GraphQL rejection proves a refused request, with or
	// without a status and the generic server error beside it.
	if cliGraphQLRejectionRe.MatchString(message) {
		found.add(FailureDeterministic)
	}
	// A GraphQL server error beside any other 4xx is a rejected request.
	if serverError && otherFourXX {
		found.add(FailureDeterministic)
	}
	if serverError || matchesAny(cliWaitableRes, message) {
		found.add(FailureWaitable)
	}
	return found.strongest()
}

func statusCodes(re *regexp.Regexp, text string) []int {
	var codes []int
	for _, match := range re.FindAllStringSubmatch(text, -1) {
		code := 0
		for _, digit := range match[1] {
			code = code*10 + int(digit-'0')
		}
		codes = append(codes, code)
	}
	return codes
}

func matchesAny(res []*regexp.Regexp, text string) bool {
	for _, re := range res {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// classes is the set of classes one output proves. The strongest evidence
// decides: what only a human can repair, then a deterministic failure, and
// only then waiting.
type classes struct{ human, deterministic, waitable bool }

func (c *classes) add(class FailureClass) {
	switch class {
	case FailureNeedsHuman:
		c.human = true
	case FailureDeterministic:
		c.deterministic = true
	case FailureWaitable:
		c.waitable = true
	}
}

func (c classes) strongest() FailureClass {
	switch {
	case c.human:
		return FailureNeedsHuman
	case c.deterministic:
		return FailureDeterministic
	case c.waitable:
		return FailureWaitable
	}
	return FailureDeterministic
}

// WithFailureClass returns err carrying class. The message and the wrapped
// causes are unchanged, so a diagnostic never changes shape; a nil error
// stays nil.
func WithFailureClass(err error, class FailureClass) error {
	if err == nil {
		return nil
	}
	return &failureClass{class: class, cause: err}
}

// ClassifyFailure returns err carrying the class its Git stderr proves.
func ClassifyFailure(err error, stderr string) error {
	if err == nil {
		return nil
	}
	return WithFailureClass(err, ClassifyEvidence(stderr))
}

// WaitableDeadline returns err carrying the waitable class when it is a
// deadline: a remote call that ran out of time resolves by waiting. Any
// other error, cancellation included, is returned unchanged.
func WaitableDeadline(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return WithFailureClass(err, FailureWaitable)
	}
	return err
}

// IsRemoteVerb reports whether a Git subcommand talks to a remote. A
// deadline that ends such a command is a network timeout; the same deadline
// on a local command says nothing about the network. The list is exhaustive
// on purpose: a remote Git verb that is not listed here yields a deadline
// without a class.
func IsRemoteVerb(verb string) bool {
	switch verb {
	case "fetch", "ls-remote", "push":
		return true
	}
	return false
}

// FailureClassOf reads the class a failure carries, through any wrapping. A
// chain that carries several classes resolves like one output: the strongest
// wins. ok is false when nothing in the chain holds external-failure
// evidence.
func FailureClassOf(err error) (FailureClass, bool) {
	var found classes
	var visit func(error)
	visit = func(err error) {
		if err == nil {
			return
		}
		if classified, ok := err.(Classified); ok {
			if class, ok := classified.FailureClass(); ok {
				found.add(class)
			}
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			visit(wrapped.Unwrap())
		case interface{ Unwrap() []error }:
			for _, child := range wrapped.Unwrap() {
				visit(child)
			}
		}
	}
	visit(err)
	if found == (classes{}) {
		return FailureDeterministic, false
	}
	return found.strongest(), true
}

// failureClass attaches an external failure class to a cause.
type failureClass struct {
	class FailureClass
	cause error
}

func (e *failureClass) Error() string                      { return e.cause.Error() }
func (e *failureClass) Unwrap() error                      { return e.cause }
func (e *failureClass) FailureClass() (FailureClass, bool) { return e.class, true }
