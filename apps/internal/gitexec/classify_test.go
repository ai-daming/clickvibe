package gitexec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// productionConnectFailures are the exact Git records seen in production that
// v1.11.1 did not recognize (#453): the bounded read retry never fired for
// any of them. Every record is the full stderr line, not a trimmed excerpt.
var productionConnectFailures = map[string]string{
	"could not connect":             "fatal: unable to access 'https://github.com': Failed to connect to github.com port 443 after 134567 ms: Could not connect to server\n",
	"could not connect, older curl": "fatal: unable to access 'https://github.com': Failed to connect to github.com port 443 after 133927 ms: Couldn't connect to server\n",
	"connection refused":            "fatal: unable to access 'https://github.com': Failed to connect to github.com port 443 after 21 ms: Connection refused\n",
	"empty reply":                   "fatal: unable to access 'https://github.com': Empty reply from server\n",
	"openssl eof":                   "fatal: unable to access 'https://github.com': OpenSSL SSL_read: Unexpected EOF reading, errno 0\n",
}

func TestIsTransientReadFailureRecognizesProductionConnectFailures(t *testing.T) {
	for name, stderr := range productionConnectFailures {
		t.Run(name, func(t *testing.T) {
			if !IsTransientReadFailure(stderr) {
				t.Fatalf("IsTransientReadFailure(%q) = false, want true: the bounded read retry would never fire", stderr)
			}
		})
	}
}

// The exact record seen on the Ubuntu production host behind #490: curl's
// send-failure cause as a fatal access record, and the same record with a
// CRLF line ending.
var incidentSendFailureRecords = map[string]string{
	"fatal send failure":    "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Send failure: Broken pipe\n",
	"fatal send failure CR": "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Send failure: Broken pipe\r\n",
}

// Synthetic fixtures. The RPC lines follow Git's source format
// ("RPC failed; %s" with "curl %d %s") and curl's own cause wording. The
// structured lines follow Git's source suffix format
// ("%s (curl_result = %d, http_code = %ld, sha1 = %s)") with a fixture hash.
// None of these were observed in production; the only production-observed
// record is the #490 incident above.
var syntheticRpcRecords = map[string]string{
	"rpc curl 55":        "error: RPC failed; curl 55 Send failure: Broken pipe\n",
	"rpc curl 52":        "error: RPC failed; curl 52 Empty reply from server\n",
	"rpc curl 92":        "error: RPC failed; curl 92 Stream error in the HTTP/2 framing layer\n",
	"structured curl 55": "error: Send failure: Broken pipe (curl_result = 55, http_code = 200, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n",
	"structured curl 52": "error: Empty reply from server (curl_result = 52, http_code = 0, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n",
	"structured curl 92": "error: Stream error in the HTTP/2 framing layer (curl_result = 92, http_code = 0, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n",
	"structured curl 28": "error: Operation too slow. Less than 1 bytes/sec transferred the last 90 seconds (curl_result = 28, http_code = 0, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n",
	"structured curl 18": "error: transfer closed with outstanding read data remaining (curl_result = 18, http_code = 200, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n",
	"structured curl 56": "error: Recv failure: Connection reset by peer (curl_result = 56, http_code = 0, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n",
}

// Records another task's regression expects to be waitable: the RPC record
// nested inside Git's fatal access framing, with curl's cause after the code.
func TestClassifyEvidenceNestedFatalRpcRecords(t *testing.T) {
	for name, stderr := range map[string]string{
		"nested curl 55": "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': error: RPC failed; curl 55 Send failure: Broken pipe\n",
		"nested curl 52": "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': error: RPC failed; curl 52 Empty reply from server\n",
		"nested curl 92": "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': error: RPC failed; curl 92 HTTP/2 stream 7 was not closed cleanly: CANCEL (err 8)\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got := ClassifyEvidence(stderr); got != FailureWaitable {
				t.Fatalf("ClassifyEvidence(%q) = %q, want %q", stderr, got, FailureWaitable)
			}
			if !IsTransientReadFailure(stderr) {
				t.Fatalf("IsTransientReadFailure(%q) = false, want true", stderr)
			}
		})
	}
}

func TestClassifyEvidenceWaitableForProductionSendFailures(t *testing.T) {
	for name, stderr := range incidentSendFailureRecords {
		t.Run(name, func(t *testing.T) {
			if got := ClassifyEvidence(stderr); got != FailureWaitable {
				t.Fatalf("ClassifyEvidence(%q) = %q, want %q", stderr, got, FailureWaitable)
			}
		})
	}
	for name, stderr := range syntheticRpcRecords {
		t.Run(name, func(t *testing.T) {
			if got := ClassifyEvidence(stderr); got != FailureWaitable {
				t.Fatalf("ClassifyEvidence(%q) = %q, want %q", stderr, got, FailureWaitable)
			}
		})
	}
}

// The bounded read retry must fire on the same evidence it classifies as
// waitable.
func TestIsTransientReadFailureRecognizesProductionSendFailures(t *testing.T) {
	for name, stderr := range incidentSendFailureRecords {
		t.Run(name, func(t *testing.T) {
			if !IsTransientReadFailure(stderr) {
				t.Fatalf("IsTransientReadFailure(%q) = false, want true: the bounded read retry would never fire", stderr)
			}
		})
	}
	for name, stderr := range syntheticRpcRecords {
		t.Run(name, func(t *testing.T) {
			if !IsTransientReadFailure(stderr) {
				t.Fatalf("IsTransientReadFailure(%q) = false, want true: the bounded read retry would never fire", stderr)
			}
		})
	}
}

// Git's own progress output is separated by bare CR. A record following such
// progress is still read: the RPC record carries Git's framing inside the
// glued line, and a fatal access record ends the line. Bytes that arrive
// over the remote sideband are another matter: Git prefixes every sideband
// line with "remote: ", so arbitrary remote text, bare CR included, stays
// inside a dropped remote line and cannot forge a trusted record.
func TestClassifyEvidenceProgressAndRemoteBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		want         FailureClass
	}{
		{
			"rpc record after local CR progress",
			"Receiving objects:  50% (12/24)\rerror: RPC failed; curl 55 Send failure: Broken pipe\n",
			FailureWaitable,
		},
		{
			"remote sideband cannot smuggle a send failure over CR",
			"remote: hello\rSend failure: Broken pipe\n",
			FailureDeterministic,
		},
		{
			"remote sideband cannot smuggle an RPC record over CR",
			"remote: hello\rRPC failed; curl 55 Send failure: Broken pipe\n",
			FailureDeterministic,
		},
		{
			"bare CR in local prose is not a trusted boundary",
			"error: reflog text\rRPC failed; curl 55 Send failure: Broken pipe\n",
			FailureDeterministic,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyEvidence(tc.stderr); got != tc.want {
				t.Fatalf("ClassifyEvidence(%q) = %q, want %q", tc.stderr, got, tc.want)
			}
		})
	}
}

// A bare "RPC failed" record and unlisted curl codes carry no concrete
// cause: neither is waitable evidence on its own. The trusted forms need
// Git's own field layout, so arbitrary prose, an RPC failure naming a
// different code, and a curl_result number without the full parenthesized
// result/status/SHA record are all data. Misleading operands are masked
// before any pattern sees them, so quoted text cannot forge the framing
// either. A concrete transport cause beside a stronger veto keeps the veto.
func TestClassifyEvidenceSendFailureNakedAndMisleading(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		want         FailureClass
	}{
		{"naked rpc failed", "error: RPC failed\n", FailureDeterministic},
		{"unlisted curl code", "error: RPC failed; curl 35 SSL connect error\n", FailureDeterministic},
		{"different code before a waitable one", "error: RPC failed; curl 35 SSL connect error, later curl 55\n", FailureDeterministic},
		{"send failure only part of the line", "error: Send failure: Broken pipe was recorded for this ref\n", FailureDeterministic},
		{"prose naming curl_result", "error: the reflog entry mentions curl_result = 55, from an earlier run\n", FailureDeterministic},
		{"prose naming an incomplete record", "error: summary (curl_result = 92, http_code = 0) but no SHA1 and no RPC framing\n", FailureDeterministic},
		{"prose with a late curl token", "error: RPC failed was logged; a bare curl 55 token follows here\n", FailureDeterministic},
		{"rpc phrase inside local prose", "error: reflog text says RPC failed; curl 55 Send failure: Broken pipe\n", FailureDeterministic},
		{"full structured record embedded in prose with trailing payload", "error: unrelated prose says Send failure: Broken pipe (curl_result = 55, http_code = 200, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825) and then more text\n", FailureDeterministic},
		{"structured suffix without Git framing", "Send failure: Broken pipe (curl_result = 55, http_code = 200, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n", FailureDeterministic},
		{"framing in a quoted operand", "error: refname 'RPC failed (curl_result = 55, http_code = 200, sha1 = abc)' is ambiguous\n", FailureDeterministic},
		{"send failure in a quoted URL", "fatal: unable to access 'https://github.com/Send-failure-Broken-pipe': The requested URL returned error: 404\n", FailureDeterministic},
		{"curl code in a quoted URL", "fatal: unable to access 'https://github.com/RPC-failed-curl-55': The requested URL returned error: 404\n", FailureDeterministic},
		{"http_code alone is not evidence", "error: RPC failed (http_code = 200, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n", FailureDeterministic},
		{"unlisted result code in a record", "error: RPC failed (curl_result = 35, http_code = 0, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n", FailureDeterministic},
		{"needs human beats send failure", "fatal: Authentication failed for 'https://github.com/ai-daming/clickvibe.git/'\nfatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Send failure: Broken pipe\n", FailureNeedsHuman},
		{"certificate beats rpc send failure", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': server certificate verification failed. CAfile: /etc/ssl/certs/ca-certificates.crt CRLfile: none\nerror: RPC failed; curl 55 Send failure: Broken pipe\n", FailureNeedsHuman},
		{"deterministic beats send failure", "fatal: couldn't find remote ref refs/heads/missing\nfatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Send failure: Broken pipe\n", FailureDeterministic},
		{"deterministic config beats structured record", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': malformed proxy\nerror: RPC failed (curl_result = 55, http_code = 200, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n", FailureDeterministic},
		{"arbitrary remote line ignored", "remote: warning: Send failure: Broken pipe\nfatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': The requested URL returned error: 404\n", FailureDeterministic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyEvidence(tc.stderr); got != tc.want {
				t.Fatalf("ClassifyEvidence(%q) = %q, want %q", tc.stderr, got, tc.want)
			}
		})
	}
}
func TestClassifyEvidenceWaitableForProductionConnectFailures(t *testing.T) {
	for name, stderr := range productionConnectFailures {
		t.Run(name, func(t *testing.T) {
			if got := ClassifyEvidence(stderr); got != FailureWaitable {
				t.Fatalf("ClassifyEvidence(%q) = %q, want %q", stderr, got, FailureWaitable)
			}
		})
	}
}

func TestClassifyEvidenceThreeClasses(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		want         FailureClass
	}{
		// Waiting resolves these on their own.
		{"http 5xx", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': The requested URL returned error: 502\n", FailureWaitable},
		{"http 429", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': The requested URL returned error: 429\n", FailureWaitable},
		{"proxy gateway 5xx", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': CONNECT tunnel failed, response 504\n", FailureWaitable},
		{"name resolution", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Could not resolve host: github.com\n", FailureWaitable},
		{"mid-transfer disconnect", "fetch-pack: unexpected disconnect while reading sideband packet\n", FailureWaitable},
		{"gnutls truncation", "error: RPC failed; curl 56 GnuTLS recv error (-9): Error decoding a received TLS packet.\n", FailureWaitable},
		// The transport stall's own record, in the two framings git 2.53 and
		// curl 8.18.0 actually print (verified against a stalling dumb-HTTP
		// object GET and a stalling smart-HTTP service request): pre-body the
		// fatal access record, mid-transfer the error record with the curl
		// result. The lack of progress itself is the waitable evidence.
		{"stall before body", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Operation too slow. Less than 1 bytes/sec transferred the last 90 seconds\n", FailureWaitable},
		{"stall mid-transfer", "error: Operation too slow. Less than 1 bytes/sec transferred the last 90 seconds (curl_result = 28, http_code = 0, sha1 = 8efb43f939fd54c106910c5a861c8b01d6eec825)\n", FailureWaitable},
		// The port number in a refused connection is not proxy authentication
		// evidence.
		{"connect refused on port 407", "Failed to connect to proxy.invalid port 407 after 10 ms: Connection refused\n", FailureWaitable},
		{"connect timed out", "Failed to connect to proxy.invalid port 8080 after 30001 ms: Connection timed out\n", FailureWaitable},
		// The proxy hop itself: a refusal seen through the proxy, a tunnel the
		// proxy cut, a gateway answer behind it, and a proxy name that did
		// not resolve.
		{"connect refused via proxy", "Failed to connect to github.com port 443 via proxy.invalid after 3 ms: Could not connect to server\n", FailureWaitable},
		{"proxy tunnel cut", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Proxy CONNECT aborted due to timeout\n", FailureWaitable},
		{"proxy gateway code", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Received HTTP code 502 from proxy after CONNECT\n", FailureWaitable},
		{"proxy name resolution", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Could not resolve proxy: proxy.invalid\n", FailureWaitable},

		// Only a human can repair these.
		{"missing credentials", "fatal: could not read Username for 'https://github.com': terminal prompts disabled\n", FailureNeedsHuman},
		{"rejected credentials", "fatal: Authentication failed for 'https://github.com/ai-daming/clickvibe.git/'\n", FailureNeedsHuman},
		{"http 401", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': The requested URL returned error: 401\n", FailureNeedsHuman},
		{"http 403", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': The requested URL returned error: 403\n", FailureNeedsHuman},
		{"ssh permission", "git@github.com: Permission denied (publickey).\n", FailureNeedsHuman},
		{"proxy authentication", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': CONNECT tunnel failed, response 407\n", FailureNeedsHuman},
		{"proxy authentication code", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Received HTTP code 407 from proxy after CONNECT\n", FailureNeedsHuman},
		{"socks rejection", "User was rejected by the SOCKS5 server (0 5).\n", FailureNeedsHuman},
		{"certificate", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': server certificate verification failed. CAfile: /etc/ssl/certs/ca-certificates.crt CRLfile: none\n", FailureNeedsHuman},

		// Everything else keeps its existing handling.
		{"missing ref", "fatal: couldn't find remote ref refs/heads/missing\n", FailureDeterministic},
		{"missing repository", "fatal: repository ai-daming/missing/ not found\n", FailureDeterministic},
		{"http 404", "fatal: unable to access 'https://github.com/ai-daming/missing.git/': The requested URL returned error: 404\n", FailureDeterministic},
		// HTTP/2 status spelling is CLI evidence only: Git's own records
		// spell the status bare, so this stays unrecognized on the Git path.
		{"git path does not read http/2 spelling", "HTTP/2 503\n", FailureDeterministic},
		// An answered request is deterministic even when it timed out (#491
		// scope stays with the GitHub CLI evidence): Git's 408 names no
		// transient transport evidence.
		{"http 408", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': The requested URL returned error: 408\n", FailureDeterministic},
		{"invalid refspec", "error: invalid refspec 'refs/heads/a:b:c'\n", FailureDeterministic},
		{"unrecognized output", "error: pathspec 'nope' did not match any file(s) known to git\n", FailureDeterministic},
		{"empty output", "", FailureDeterministic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyEvidence(tc.stderr); got != tc.want {
				t.Fatalf("ClassifyEvidence(%q) = %q, want %q", tc.stderr, got, tc.want)
			}
		})
	}
}

// One output carrying several kinds of evidence resolves to the class that
// needs the most specific handling: a human, then a deterministic failure,
// and only then waiting.
func TestClassifyEvidenceStrongerEvidenceWins(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		want         FailureClass
	}{
		{
			"deterministic beats waitable",
			"fatal: couldn't find remote ref refs/heads/missing\nfatal: early EOF\n",
			FailureDeterministic,
		},
		{
			"needs human beats waitable",
			"fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': The requested URL returned error: 403\nfatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Empty reply from server\n",
			FailureNeedsHuman,
		},
		{
			"needs human beats deterministic",
			"fatal: couldn't find remote ref refs/heads/missing\nfatal: could not read Username for 'https://github.com': terminal prompts disabled\n",
			FailureNeedsHuman,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyEvidence(tc.stderr); got != tc.want {
				t.Fatalf("ClassifyEvidence(%q) = %q, want %q", tc.stderr, got, tc.want)
			}
		})
	}
}

// Hint wording inside a payload (a URL, a quoted operand, or trailing prose)
// is data, not evidence: it must never make an output waitable.
func TestClassifyEvidenceIgnoresHintWordingInPayloads(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
	}{
		{
			"hint wording in a quoted URL",
			"fatal: unable to access 'https://github.com/Empty-reply-from-server-OpenSSL-SSL_read-Unexpected-EOF': The requested URL returned error: 404\n",
		},
		{
			"curl sentence in a quoted operand",
			"error: refname 'Failed to connect to github.com port 443 after 21 ms: Connection refused' is ambiguous\n",
		},
		{
			"hint wording inside an unquoted URL token",
			"fatal: unable to access https://github.com/Empty-reply-from-server: The requested URL returned error: 404\n",
		},
		{
			"connect sentence is only part of the line",
			"error: refspec Failed to connect to github.com port 443 after 21 ms: Connection refused is not valid\n",
		},
		{
			"empty reply is only part of the line",
			"error: Empty reply from server was recorded for this ref\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyEvidence(tc.stderr); got != FailureDeterministic {
				t.Fatalf("ClassifyEvidence(%q) = %q, want deterministic: payload wording must neither forge waitable evidence nor change the record's own class", tc.stderr, got)
			}
		})
	}
}

func TestWithFailureClassKeepsMessageAndChain(t *testing.T) {
	sentinel := errors.New("fetch: exit status 128")
	err := WithFailureClass(fmt.Errorf("mergequeue: %w", sentinel), FailureWaitable)

	if err.Error() != "mergequeue: fetch: exit status 128" {
		t.Fatalf("message changed: %q", err.Error())
	}
	if !errors.Is(err, sentinel) {
		t.Fatal("the wrapped cause is no longer reachable")
	}
	wrapped := fmt.Errorf("runner: %w", err)
	class, ok := FailureClassOf(wrapped)
	if !ok || class != FailureWaitable {
		t.Fatalf("FailureClassOf() = %q, %t; want %q, true through any wrapping", class, ok, FailureWaitable)
	}
	if WithFailureClass(nil, FailureWaitable) != nil {
		t.Fatal("a nil error must stay nil")
	}
}

func TestClassifyFailureAttachesTheEvidenceClass(t *testing.T) {
	for name, stderr := range productionConnectFailures {
		err := ClassifyFailure(errors.New("x"), stderr)
		if class, _ := FailureClassOf(err); class != FailureWaitable {
			t.Fatalf("%s: class = %q, want %q", name, class, FailureWaitable)
		}
	}
	err := ClassifyFailure(errors.New("x"), "fatal: could not read Username for 'https://github.com': terminal prompts disabled\n")
	if class, ok := FailureClassOf(err); !ok || class != FailureNeedsHuman {
		t.Fatalf("class = %q, %t; want %q, true", class, ok, FailureNeedsHuman)
	}
	err = ClassifyFailure(errors.New("x"), "error: pathspec 'nope' did not match any file(s) known to git\n")
	if class, ok := FailureClassOf(err); !ok || class != FailureDeterministic {
		t.Fatalf("class = %q, %t; want %q, true: unrecognized output is a deterministic failure", class, ok, FailureDeterministic)
	}
	if ClassifyFailure(nil, "fatal: early EOF") != nil {
		t.Fatal("a nil error must stay nil")
	}
}

func TestFailureClassOfUnclassifiedError(t *testing.T) {
	class, ok := FailureClassOf(errors.New("context deadline exceeded"))
	if ok || class != FailureDeterministic {
		t.Fatalf("FailureClassOf() = %q, %t; want %q, false for an unclassified error", class, ok, FailureDeterministic)
	}
}

// A deadline that fires while a remote read is in flight is a network
// timeout: it must carry the waitable class instead of surfacing as a bare
// context error. Cancellation is not a failure class.
func TestRetryReadDeadlineDuringReadIsWaitable(t *testing.T) {
	t.Run("attempt deadline exhausts the budget", func(t *testing.T) {
		err := RetryReadWithAttemptTimeout(t.Context(), 30*time.Millisecond, nil, func(attemptCtx context.Context, _ int) (bool, error) {
			<-attemptCtx.Done()
			return false, attemptCtx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want a deadline", err)
		}
		if class, ok := FailureClassOf(err); !ok || class != FailureWaitable {
			t.Fatalf("class = %q, %t; want %q, true for a read that timed out", class, ok, FailureWaitable)
		}
	})

	t.Run("parent deadline arrives during the attempt", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		err := RetryRead(ctx, nil, func(int) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want a deadline", err)
		}
		if class, ok := FailureClassOf(err); !ok || class != FailureWaitable {
			t.Fatalf("class = %q, %t; want %q, true for a read that timed out", class, ok, FailureWaitable)
		}
	})

	t.Run("cancellation stays unclassified", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := RetryRead(ctx, nil, func(int) (bool, error) { return false, nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want cancellation", err)
		}
		if _, ok := FailureClassOf(err); ok {
			t.Fatalf("a cancellation must not carry a failure class: %v", err)
		}
	})
}

// A failure that reached its read budget through retryable evidence keeps
// the diagnostic single-line, like before.
func TestRetryReadExhaustionStaysSingleLine(t *testing.T) {
	stderr := productionConnectFailures["could not connect"]
	err := ClassifyFailure(errors.New("git fetch: "+strings.TrimSpace(stderr)), stderr)
	if strings.ContainsAny(err.Error(), "\n\r") {
		t.Fatalf("diagnostic is not a single line: %q", err.Error())
	}
}

func TestClassifyCLIEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		want         FailureClass
	}{
		// Waiting resolves these on their own.
		{"secondary rate limit 429", "gh: You have exceeded a secondary rate limit. (HTTP 429)\n", FailureWaitable},
		{"secondary rate limit 403", "gh: You have exceeded a secondary rate limit. (HTTP 403)\n", FailureWaitable},
		{"primary rate limit 403", "gh: API rate limit exceeded for 203.0.113.7. (But here's the good news: Authenticated requests get a higher rate limit. Check out the documentation for more details.) (HTTP 403)\n", FailureWaitable},
		{"secondary rate limit 403 on http/2 spelling", "gh: You have exceeded a secondary rate limit. (HTTP/2 403)\n", FailureWaitable},
		// A whitespace-folded status token is still the same record.
		{"folded whitespace status", "gh: server error\t(HTTP\n503)\n", FailureWaitable},
		{"folded whitespace rate-limited 403", "gh: API rate limit exceeded\t(HTTP\n403)\n", FailureWaitable},
		// Attribution: rate-limit words far from the status cannot turn a
		// clear 403 rejection into a retry.
		{"clear 403 beside unrelated rate-limit words", "gh: Resource not accessible by integration (HTTP 403); endpoint history mentions rate limit\n", FailureNeedsHuman},
		// Attribution is per diagnostic record: rate-limit words on another
		// record of the same capture cannot attribute this 403 (#491).
		{"rate-limit words on another record", "rate limit reset scheduled\ngh: Resource not accessible by integration (HTTP 403)\n", FailureNeedsHuman},
		{"attributed 403 beside genuine 403", "gh: API rate limit exceeded for 203.0.113.7. (HTTP 403)\ngh: Resource not accessible by integration (HTTP 403)\n", FailureNeedsHuman},
		{"http 500", "gh: server error (HTTP 500)\n", FailureWaitable},
		{"http 502", "gh: server error (HTTP 502)\n", FailureWaitable},
		{"http 503", "gh: server error (HTTP 503)\n", FailureWaitable},
		{"http 504", "gh: server error (HTTP 504)\n", FailureWaitable},
		// The status token where the codebase actually receives it, in every
		// spelling gh and Go's HTTP/2 responses carry.
		{"http/2 503 status", "gh: server error (HTTP/2 503)\n", FailureWaitable},
		{"http/2.0 502 status", "gh: server error (HTTP/2.0 502)\n", FailureWaitable},
		{"http/2 404 status", "gh: Not Found (HTTP/2 404)\n", FailureDeterministic},
		// The rest of the 5xx range answers like any server error, in every
		// spelling gh's records carry.
		{"http 501", "gh: not implemented (HTTP 501)\n", FailureWaitable},
		{"http 520", "gh: upstream failure (HTTP 520)\n", FailureWaitable},
		{"connection reset", "dial tcp 140.82.112.3:443: connection reset by peer\n", FailureWaitable},
		{"io timeout", `Get "https://api.github.com/": i/o timeout` + "\n", FailureWaitable},
		{"tls handshake timeout", "dial tcp: TLS handshake timeout\n", FailureWaitable},
		// gh's own client timeout is a network timeout like any other; the
		// URL beside it is masked before the evidence is read.
		{"client timeout", `Post "https://api.github.com/graphql": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`, FailureWaitable},
		// The response-header phase timed out without a status: the read
		// resolves by waiting (#491).
		{"response header timeout", `Post "https://api.github.com/graphql": net/http: timeout awaiting response headers`, FailureWaitable},
		{"graphql server error", "GraphQL: Something went wrong while executing your query (request ID ABCD:1234)\n", FailureWaitable},
		// gh's historical two-line connection failure (#491): no status at
		// all, so the transport record on either line is the evidence —
		// in gh's own framing, not any similar-sounding prose.
		{"historical two-line connect failure", "error connecting to api.github.com\ncheck your internet connection or https://githubstatus.com\n", FailureWaitable},
		// Generic advice about the network is not a diagnostic: it names no
		// recognizable transport record of its own.
		{"bare internet-connection advice", "please check your internet connection and try again\n", FailureDeterministic},
		// A GOAWAY outside Go's http2 transport record is prose, not evidence.
		{"goaway prose", "the review note said: goaway, and the merge stalled\n", FailureDeterministic},
		{"connection refused", "dial tcp 140.82.112.3:443: connect: connection refused\n", FailureWaitable},
		{"broken pipe", "error posting to api.github.com/incomings/abc: write |1: broken pipe\n", FailureWaitable},
		{"http2 goaway", `http2: server sent GOAWAY and closed the connection; LastStreamID=199, ErrCode=NO_ERROR, debug=""`, FailureWaitable},
		// Go's http2 stream reset, with the transport record explicit.
		{"http2 stream error", `Post "https://api.github.com/graphql": http2: stream error: stream ID 5; PROTOCOL_ERROR`, FailureWaitable},
		{"http2 client connection lost", `Post "https://api.github.com/graphql": http2: client connection lost`, FailureWaitable},
		// Structured transient statuses independent of unknown prose.
		{"http 408", "gh: request timed out (HTTP 408)\n", FailureWaitable},

		// Only a human can repair these.
		{"bad credentials", "gh: Bad credentials (HTTP 401)\n", FailureNeedsHuman},
		{"forbidden without rate limit", "gh: Resource not accessible by integration (HTTP 403)\n", FailureNeedsHuman},
		{"proxy authentication", "CONNECT tunnel failed, response 407\n", FailureNeedsHuman},
		{"unknown authority", `gh: Post "https://api.github.com/graphql": tls: failed to verify certificate: x509: certificate signed by unknown authority` + "\n", FailureNeedsHuman},

		// Everything else keeps its existing handling.
		{"not found", "gh: Not Found (HTTP 404)\n", FailureDeterministic},
		{"validation", "gh: Unprocessable Entity (HTTP 422)\n", FailureDeterministic},
		{"graphql beside another 4xx", "(HTTP 408) EOF; GraphQL: Something went wrong while executing your query\n", FailureDeterministic},
		{"credentials win over reset", "Bad credentials (HTTP 401) after connection reset\n", FailureNeedsHuman},
		{"credentials win over client timeout", "Bad credentials (HTTP 401) after Client.Timeout exceeded while awaiting headers\n", FailureNeedsHuman},
		{"status that is not an outage", "gh: server error (HTTP 5020)\n", FailureDeterministic},
		// A cancellation is a decision, not evidence of what the network did.
		{"canceled", `Get "https://api.github.com/": context canceled`, FailureDeterministic},
		{"plain exit", "repository is not writable\n", FailureDeterministic},
		// A normal 499 stays deterministic: it names no transient transport
		// evidence, and ordinary reads must not replay it (#491).
		{"http 499", "gh: server unavailable (HTTP 499)\n", FailureDeterministic},
		{"499 request canceled", `gh: net/http: request canceled (HTTP 499)`, FailureDeterministic},
		// Explicit rejections and stronger evidence keep their class even
		// when the same capture carries misleading network words.
		{"graphql rejection with 499 beats network words", "GraphQL: Something went wrong while executing your query (HTTP 499) connection reset\n", FailureDeterministic},
		{"4xx rejection beats network words", "gh: Unprocessable Entity (HTTP 422) early eof\n", FailureDeterministic},
		// Any structured ordinary 4xx is a rejected request (#491): the
		// status vetoes the transport phrases beside it, GraphQL string or
		// not, and the veto is evidence-precedence, not prose matching.
		{"409 with connection refused", "gh: merge conflict (HTTP 409) dial tcp 140.82.112.3:443: connect: connection refused\n", FailureDeterministic},
		{"405 with reset", "gh: method not allowed (HTTP 405) connection reset by peer\n", FailureDeterministic},
		{"plain 499 with transport words", "gh: server unavailable (HTTP 499) with broken pipe and goaway\n", FailureDeterministic},
		// The generic GraphQL server error beside an ordinary 4xx stays the
		// established rejection veto.
		{"409 with graphql server error", "GraphQL: Something went wrong while executing your query (HTTP 409) connection refused\n", FailureDeterministic},
		// A structured statusless GraphQL rejection proves a refused request.
		{"graphql could-not-resolve rejection", "GraphQL: Could not resolve to a PullRequest with the number of 17.\n", FailureDeterministic},
		{"graphql rejection beats reset", "GraphQL: Could not resolve to a PullRequest with the number of 17. connection reset by peer\n", FailureDeterministic},
		{"credentials beat network words", "gh: Bad credentials (HTTP 401) after GOAWAY and broken pipe\n", FailureNeedsHuman},
		{"certificate beats network words", `gh: Post "https://api.github.com/graphql": tls: failed to verify certificate: x509: certificate signed by unknown authority (also connection refused)`, FailureNeedsHuman},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyCLIEvidence(tc.stderr); got != tc.want {
				t.Fatalf("ClassifyCLIEvidence(%q) = %q, want %q", tc.stderr, got, tc.want)
			}
		})
	}
}

// The first class met in a wrapped chain is not always the strongest: a
// deadline that ended a read must not hide a credentials failure the same
// error carries.
func TestFailureClassOfTakesTheStrongestClassInTheChain(t *testing.T) {
	err := WithFailureClass(
		ClassifyFailure(errors.New("x"), "fatal: Authentication failed for 'https://github.com/ai-daming/clickvibe.git/'\n"),
		FailureWaitable,
	)
	if class, ok := FailureClassOf(fmt.Errorf("runner: %w", err)); !ok || class != FailureNeedsHuman {
		t.Fatalf("FailureClassOf() = %q, %t; want %q, true", class, ok, FailureNeedsHuman)
	}
}

// A deadline that ends a remote command is a network timeout; the same
// deadline on a local command is not.
func TestIsRemoteVerb(t *testing.T) {
	for _, verb := range []string{"fetch", "ls-remote", "push"} {
		if !IsRemoteVerb(verb) {
			t.Errorf("IsRemoteVerb(%q) = false, want true", verb)
		}
	}
	for _, verb := range []string{"merge", "checkout", "commit", "status", "", "Fetch"} {
		if IsRemoteVerb(verb) {
			t.Errorf("IsRemoteVerb(%q) = true, want false", verb)
		}
	}
}
