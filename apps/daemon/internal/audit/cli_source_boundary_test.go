package audit

// Permanent regression coverage for the CLI diagnostic producer/consumer
// contract (issue #224, F13). The GitHub CLI adapter irreversibly masks
// credentials in its Error() string before the audit boundary renders the
// field, which destroys transcript match evidence; the typed failure now
// privately retains the complete unredacted stderr so sanitizeCause composes
// over the unmodified text at the output boundary. Pinned here: the real-CLI
// source-redaction flow (no stranded reply tail in a public POST), the
// evidence completeness rule (clipped stderr retains nothing and fails
// closed exactly as before), and the string-only suspect rule (persisted
// source-redacted causes collapse to the source/status/context diagnosis,
// while intact non-clipped CLI reasons and non-CLI [REDACTED] idempotence
// keep their useful text). It also pins the source proxy-URL contract: typed
// evidence bypasses Proxy.RedactURLCredentials, so the egress URL userinfo
// rule must cover every form internal/config's proxy rule masks —
// socks5[h] schemes and credential-only (token-only) userinfo included —
// while safe URL suffixes and repo refs stay intact.

import (
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	f13Reply  = "rotate bearer synthValueForLocalTest and keep the synthetic tail"
	f13Banned = "keep the synthetic tail"

	// proxyEchoToken and proxyEchoHost build the configured local fake-proxy
	// URL the fake gh quotes into its stderr: credential-only (token-only)
	// userinfo on a socks5h scheme — a form only the producer's proxy rule
	// masks on the string path, so the egress sweep must cover it itself.
	proxyEchoToken = "synthProxyTokenLocal7"
	proxyEchoHost  = "proxy.example.net:1080"
)

// TestReconcileComposesCLIEvidenceOverSourceRedaction walks the real adapter:
// the CLI masks the bearer before audit renders the cause, so only the typed
// failure's retained original evidence lets the composed transcript sweep
// cover the whole reply. The public body keeps the fixed status shape and the
// redaction, never the private reply.
func TestReconcileComposesCLIEvidenceOverSourceRedaction(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error { task.ReplyText = f13Reply; return nil })
	fakeAuditGH(t, "printf 'gh: received: %s\\n' \"$F13_REPLY_STDERR\" >&2\nexit 1\n")
	t.Setenv("F13_REPLY_STDERR", f13Reply)
	_, cause := github.New(nil).GetPR(ctx, testRepoConfig(false), 7)
	if cause == nil || strings.Contains(cause.Error(), cliClipIndicator) {
		t.Fatalf("unclipped fixture must keep the producer's local contract: %v", cause)
	}
	if !strings.Contains(cause.Error(), "[REDACTED]") || strings.Contains(cause.Error(), "synthValueForLocalTest") {
		t.Fatalf("local error lost the source mask contract: %q", cause.Error())
	}
	paused := openReconcileAttention(t, db, ctx, task, "review paused")
	host := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: host}
	p.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "review", cause)
	if host.tries() != 1 || host.posts() != 1 {
		t.Fatalf("attempts=%d posts=%d", host.tries(), host.posts())
	}
	body := host.bodies[0]
	if strings.Contains(body, f13Banned) || strings.Contains(body, "synthValueForLocalTest") {
		t.Fatalf("public POST stranded the private tail past the source mask:\n%s", body)
	}
	if !strings.Contains(body, "GitHub CLI exited with status 1: gh: received: [REDACTED]") {
		t.Fatalf("composed cause lost the fixed shape and source mask:\n%s", body)
	}
}

// TestClippedCLIEvidenceStillFailsClosed pins the evidence completeness rule:
// stderr past the summary bound retains no original evidence, so the clip
// path withholds exactly as before the contract existed.
func TestClippedCLIEvidenceStillFailsClosed(t *testing.T) {
	const fragment = "confidential clipped fragment"
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = fragment + " " + strings.Repeat("private padding ", 30)
		return nil
	})
	fakeAuditGH(t, "printf 'gh: boom: %s\\n' \"$F13_LONG_STDERR\" >&2\nexit 1\n")
	t.Setenv("F13_LONG_STDERR", task.ReplyText+" tail beyond the bound")
	_, cause := github.New(nil).GetPR(ctx, testRepoConfig(false), 7)
	if cause == nil || !strings.Contains(cause.Error(), cliClipIndicator) {
		t.Fatal("fixture must traverse the producer clip")
	}
	paused := openReconcileAttention(t, db, ctx, task, "review failed")
	host := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: host}
	p.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "review", cause)
	if host.posts() != 1 {
		t.Fatalf("posts = %d, want 1", host.posts())
	}
	body := host.bodies[0]
	if strings.Contains(body, fragment) {
		t.Fatalf("clipped stderr fragment leaked without evidence:\n%s", body)
	}
	if !strings.Contains(body, "GitHub CLI exited with status 1:") || !strings.Contains(body, withholdMarker) {
		t.Fatalf("clipped cause lost the safe diagnosis:\n%s", body)
	}
}

// TestSourceRedactedCLICauseStringFailsClosed covers string-only copies — a
// persisted source-redacted CLI cause re-quoted at any boundary — which carry
// no typed evidence and must collapse to the source/status/context
// diagnosis; intact non-clipped CLI reasons keep their detail and non-CLI
// [REDACTED] idempotence is untouched.
func TestSourceRedactedCLICauseStringFailsClosed(t *testing.T) {
	const reply = "unrelated private reply"
	masked := "GitHub CLI exited with status 1: gh: received rotate bearer [REDACTED] and " + f13Banned
	got := sanitizeCause(newRedactor(reply, nil), errors.New(masked))
	if strings.Contains(got, f13Banned) {
		t.Fatalf("source-redacted string kept the unprovable remainder: %q", got)
	}
	if !strings.Contains(got, "GitHub CLI exited with status 1:") || !strings.Contains(got, sourceWithholdMarker) {
		t.Fatalf("suspect cause lost the source/status diagnosis: %q", got)
	}
	prompt := SanitizePrompt("merge failed: "+masked, reply, nil)
	if strings.Contains(prompt, f13Banned) {
		t.Fatalf("persisted source-redacted prompt leaked a fragment: %q", prompt)
	}
	if !strings.Contains(prompt, "GitHub CLI exited with status 1:") || !strings.Contains(prompt, sourceWithholdMarker) {
		t.Fatalf("persisted suspect prompt lost the safe diagnosis: %q", prompt)
	}
	const intact = "GitHub CLI exited with status 1: gh: Not Found (HTTP 404)"
	if got := sanitizeCause(newRedactor(reply, nil), errors.New(intact)); got != intact {
		t.Fatalf("intact non-clipped CLI reason mangled: %q", got)
	}
	if got := SanitizePrompt("cause: token=[REDACTED] fine", reply, nil); got != "cause: token=[REDACTED] fine" {
		t.Fatalf("non-CLI placeholder idempotence broken: %q", got)
	}
}

// TestTypedCLIEvidenceCoversConfiguredProxyUserinfo walks the real adapter
// with a configured socks5h proxy: the producer masks token-only userinfo on
// its string path via Proxy.RedactURLCredentials, but the typed failure
// privately retains the UNMODIFIED stderr and intentionally bypasses that
// masking, so the audit boundary's composed sweep must itself cover the
// credential-only socks5h userinfo. The public POST keeps the fixed status
// shape, the masked scheme, and the safe host:port suffix — never the proxy
// credential or the private reply.
func TestTypedCLIEvidenceCoversConfiguredProxyUserinfo(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error { task.ReplyText = f13Reply; return nil })
	fakeAuditGH(t, "printf 'gh: dial socks5h://%s@%s: %s\\n' \"$PROXY_TOKEN_STDERR\" \"$PROXY_HOST_STDERR\" \"$F13_REPLY_STDERR\" >&2\nexit 1\n")
	t.Setenv("PROXY_TOKEN_STDERR", proxyEchoToken)
	t.Setenv("PROXY_HOST_STDERR", proxyEchoHost)
	t.Setenv("F13_REPLY_STDERR", f13Reply)
	gh := github.New(nil)
	gh.Proxy = config.Proxy{URL: "socks5h://" + proxyEchoToken + "@" + proxyEchoHost}
	_, cause := gh.GetPR(ctx, testRepoConfig(false), 7)
	if cause == nil || strings.Contains(cause.Error(), cliClipIndicator) {
		t.Fatalf("unclipped fixture must keep the producer's local contract: %v", cause)
	}
	// The producer's string path masks the token-only userinfo; the typed
	// evidence retains the unmasked original, which only the egress sweep
	// can still cover.
	if !strings.Contains(cause.Error(), "socks5h://[REDACTED]@"+proxyEchoHost) || strings.Contains(cause.Error(), proxyEchoToken) {
		t.Fatalf("local error lost the producer's proxy mask contract: %q", cause.Error())
	}
	paused := openReconcileAttention(t, db, ctx, task, "review paused")
	host := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: host}
	p.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "review", cause)
	if host.tries() != 1 || host.posts() != 1 {
		t.Fatalf("attempts=%d posts=%d", host.tries(), host.posts())
	}
	body := host.bodies[0]
	if strings.Contains(body, proxyEchoToken) || strings.Contains(body, f13Banned) || strings.Contains(body, "synthValueForLocalTest") {
		t.Fatalf("public POST escaped the configured proxy credential or private reply:\n%s", body)
	}
	if !strings.Contains(body, "GitHub CLI exited with status 1: gh: dial socks5h://[REDACTED]&#64;"+proxyEchoHost) {
		t.Fatalf("composed cause lost the status shape and safe URL suffix:\n%s", body)
	}
}

// TestEgressURLCredentialMatcherMirrorsSourceForms pins the egress URL
// userinfo rule against the producer's source-masking contract on both entry
// points (the sequential redactSecrets rule and the composed secretEdits
// sweep the typed evidence path uses): every userinfo form internal/config's
// proxy rule masks — http/https/socks5/socks5h, user:password and
// credential-only — is redacted while the text after the @ survives, and
// plain repo URLs, scp-style refs, and paths/queries before the @ are left
// untouched (ssh://git@ is conservatively masked like any credential-only
// userinfo; the repo ref suffix survives).
func TestEgressURLCredentialMatcherMirrorsSourceForms(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		banned string
		want   string
		exact  bool
	}{
		{"socks5 user:password", "socks5://user:pw@proxy.example.net:1080", "user:pw@", "socks5://[REDACTED]@proxy.example.net:1080", false},
		{"socks5h token-only", "socks5h://" + proxyEchoToken + "@" + proxyEchoHost, proxyEchoToken + "@", "socks5h://[REDACTED]@" + proxyEchoHost, false},
		{"https token-only", "https://" + proxyEchoToken + "@proxy.example.net", proxyEchoToken + "@", "https://[REDACTED]@proxy.example.net", false},
		{"http token-only", "http://deploy@internal.example", "deploy@", "http://[REDACTED]@internal.example", false},
		{"ssh token-only", "ssh://git@github.com/owner/repo.git", "git@", "ssh://[REDACTED]@github.com/owner/repo.git", false},
		{"legacy user:password kept", "clone https://user:pw@github.example/x.git", "user:pw@", "https://[REDACTED]@github.example/x.git", false},
		{"repo url preserved", "see https://github.com/example/project/pull/7 fixed", "", "", true},
		{"scp-style ref preserved", "clone git@github.com:example/project.git now", "", "", true},
		{"path before at preserved", "https://github.com/example/at@sign issues", "", "", true},
		{"query before at preserved", "https://search.example?q=user@example.com docs", "", "", true},
	}
	for _, tc := range cases {
		for _, got := range []string{redactSecrets(tc.in), newRedactor("", nil).compose(tc.in, nil)} {
			if tc.exact {
				if got != tc.in {
					t.Fatalf("%s: safe form rewritten: %q -> %q", tc.name, tc.in, got)
				}
				continue
			}
			if strings.Contains(got, tc.banned) {
				t.Fatalf("%s: %q leaked %q", tc.name, got, tc.banned)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("%s: %q lost the masked form %q", tc.name, got, tc.want)
			}
		}
	}
}
