package audit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
)

// TestTextRecognizedSensitiveShapes pins the recognized credential/path
// shapes on the stateless policy: each is redacted surgically with its safe
// context kept, while ordinary diagnostics — repo-relative references,
// Unicode text, quoted JSON, dates, quoted human replies — survive
// untouched.
func TestTextRecognizedSensitiveShapes(t *testing.T) {
	p := Privacy{}
	for _, tc := range []struct {
		name        string
		in          string
		wantText    string   // exact expected rendering; "" when wantContains drives the assert
		wantReason  string   // expected Reason(); "" when clean
		wantWithout string   // substring that must never survive
		wantWith    []string // substrings that must survive
	}{
		{
			name:        "github fine-grained pat",
			in:          "rejected github_pat_Synthetic_11Secret22",
			wantWith:    []string{"rejected [REDACTED]"},
			wantWithout: "github_pat_Synthetic",
		},
		{
			name:        "authorization header value",
			in:          "gh: comment rejected (HTTP 502): Authorization: SynthOpaqueValue",
			wantWith:    []string{"(HTTP 502): Authorization: [REDACTED]"},
			wantWithout: "SynthOpaqueValue",
		},
		{
			name:        "unterminated authorization value",
			in:          `connection refused; Authorization: "partial secret-tail`,
			wantWith:    []string{"connection refused; Authorization: [REDACTED]"},
			wantWithout: "secret-tail",
		},
		{
			name:        "basic userinfo diagnostic",
			in:          "connection refused; Authorization: Basic test-user:secret-tail",
			wantWith:    []string{"connection refused; Authorization: Basic [REDACTED]"},
			wantWithout: "secret-tail",
		},
		{
			name:        "percent encoded token suffix",
			in:          "connection refused; SERVICE_TOKEN=prefix%3Dsecret-tail",
			wantWith:    []string{"connection refused; SERVICE_TOKEN=[REDACTED]"},
			wantWithout: "secret-tail",
		},
		{
			name:        "quoted local path containing whitespace",
			in:          `could not read "/home/operator/Private Workspace/output.db"`,
			wantWith:    []string{`could not read "[REDACTED]"`},
			wantWithout: "Workspace",
		},
		{
			name:        "control whitespace between bearer and value",
			in:          "connection refused; Bearer\u0085secret-tail",
			wantWith:    []string{"connection refused; Bearer\u0085[REDACTED]"},
			wantWithout: "secret-tail",
		},
		{
			name:        "quoted token assignment keeps key",
			in:          `request {"api_token": "quoted-secret-42"} failed`,
			wantWith:    []string{"{\"api_token\": \"[REDACTED]\"} failed"},
			wantWithout: "quoted-secret-42",
		},
		{
			name:        "single-qualified assignment keeps key",
			in:          "export MY_TOKEN='single-quoted-secret' and retry",
			wantWith:    []string{"export MY_TOKEN='[REDACTED]' and retry"},
			wantWithout: "single-quoted-secret",
		},
		{
			name:        "token scheme with quoted value consumed whole",
			in:          "use token \"abc123secret\" when calling the API",
			wantWith:    []string{"use token \"[REDACTED]\" when calling"},
			wantWithout: "abc123secret",
		},
		{
			name:        "socks5h userinfo keeps scheme",
			in:          "proxy diagnostic socks5h://user:pass@proxy.example.net:1080 (HTTP 502)",
			wantWith:    []string{"proxy diagnostic socks5h://[REDACTED]@proxy.example.net:1080 (HTTP 502)"},
			wantWithout: "user:pass",
		},
		{
			name:        "unterminated quoted assignment redacts to end of line",
			in:          "Authorization: \"prefix opaqueUnterminated224 tail",
			wantWith:    []string{"Authorization: [REDACTED]"},
			wantWithout: "opaqueUnterminated224",
		},
		{
			name:        "url-escaped and userinfo-colon values consumed",
			in:          "Authorization: Basic synthetic-user:opaqueBasicSuffix224 then SERVICE_TOKEN=prefix%3DopaqueAssignedSuffix224",
			wantWith:    []string{"Authorization: Basic [REDACTED] then SERVICE_TOKEN=[REDACTED]"},
			wantWithout: "opaqueAssignedSuffix224",
		},
		{
			name:        "standalone basic value consumed",
			in:          "egress Basic opaqueStandaloneBasic224",
			wantWith:    []string{"egress Basic [REDACTED]"},
			wantWithout: "opaqueStandaloneBasic224",
		},
		{
			name:        "standalone unicode basic value consumed",
			in:          "egress Basic 秘密値",
			wantWith:    []string{"egress Basic [REDACTED]"},
			wantWithout: "秘密値",
		},
		{
			name:        "punctuated token assignment value",
			in:          "token=LOCAL!TAIL",
			wantText:    "token=[REDACTED]",
			wantWithout: "TAIL",
		},
		{
			name:        "unicode token assignment value",
			in:          "access_token=秘密値",
			wantText:    "access_token=[REDACTED]",
			wantWithout: "秘密値",
		},
		{
			name:        "empty chained headers across lines",
			in:          "POST failed: Authorization:\nAuthorization: opaqueSecondValue",
			wantWith:    []string{"Authorization:\nAuthorization: [REDACTED]"},
			wantWithout: "opaqueSecondValue",
		},
		{
			name:        "inline adjacent chained headers",
			in:          "Authorization:Authorization: inlineAdjacent224",
			wantText:    "Authorization:Authorization: [REDACTED]",
			wantWithout: "inlineAdjacent224",
		},
		{
			name:        "mixed-case chained headers",
			in:          "AUTHORIZATION:authorization: mixedCaseChain224",
			wantText:    "AUTHORIZATION:authorization: [REDACTED]",
			wantWithout: "mixedCaseChain224",
		},
		{
			name:        "empty chained token assignments",
			in:          "token= token= chainedTail224",
			wantText:    "token= token= [REDACTED]",
			wantWithout: "chainedTail224",
		},
		{
			name:        "quoted qualified key chains at candidate boundary",
			in:          `token="api_token": qualifiedChain224`,
			wantText:    `token="api_token": [REDACTED]`,
			wantWithout: "qualifiedChain224",
		},
		{
			name:        "chained standalone scheme words",
			in:          "Bearer Bearer bearerChain224",
			wantText:    "Bearer Bearer [REDACTED]",
			wantWithout: "bearerChain224",
		},
		{
			name:        "quoted value with key-shaped prefix consumed whole",
			in:          `Authorization: "token: real secret" tail`,
			wantWith:    []string{`Authorization: "[REDACTED]" tail`},
			wantWithout: "real secret",
		},
		{
			name:        "unclosed quoted assignment fails closed to end",
			in:          `api_token="unclosed quotedChainTail`,
			wantText:    "api_token=[REDACTED]",
			wantWithout: "quotedChainTail",
		},
		{
			name:        "underscore-prefixed token assignment",
			in:          "_token=VALUE@opaqueUnderScore",
			wantText:    "_token=[REDACTED]",
			wantWithout: "opaqueUnderScore",
		},
		{
			name:        "number-prefixed quoted assignment",
			in:          `export 1_token="opaqueNumberPrefix224" now`,
			wantWith:    []string{`1_token="[REDACTED]" now`},
			wantWithout: "opaqueNumberPrefix224",
		},
		{
			name:        "bracketed explicit assignment value",
			in:          "SERVICE_TOKEN=[opaqueBracket224] done",
			wantText:    "SERVICE_TOKEN=[REDACTED] done",
			wantWithout: "opaqueBracket224",
		},
		{
			name:        "angle explicit assignment value",
			in:          "Authorization: <opaqueAngle224> tail",
			wantWith:    []string{"Authorization: [REDACTED] tail"},
			wantWithout: "opaqueAngle224",
		},
		{
			name:        "unclosed bracketed assignment fails closed",
			in:          "token={opaqueUnclosedBrace224 tail",
			wantText:    "token=[REDACTED]",
			wantWithout: "opaqueUnclosedBrace224",
		},
		{
			name:        "plain value consumes through closing paren",
			in:          "token=prefix(opaqueParenTail) tail",
			wantText:    "token=[REDACTED] tail",
			wantWithout: "opaqueParenTail",
		},
		{
			name:        "attached bracket group keeps interior spaces",
			in:          "token=prefix(leading opaque tail) tail",
			wantText:    "token=[REDACTED] tail",
			wantWithout: "opaque",
		},
		{
			name:        "unterminated attached bracket group fails closed",
			in:          "token=prefix(opaque before an unmatched closer",
			wantText:    "token=[REDACTED]",
			wantWithout: "opaque",
		},
		{
			name:        "bracketed value with quoted and nested closers",
			in:          `Authorization: ["opaque]first", ["opaqueSecond"], "opaqueThird"] retry later`,
			wantWith:    []string{"Authorization: [REDACTED] retry later"},
			wantWithout: "opaque",
		},
		{
			name:        "mismatched bracketed assignment fails closed",
			in:          "token=[opaqueMismatched) tail",
			wantText:    "token=[REDACTED]",
			wantWithout: "opaqueMismatched",
		},
		{
			name:        "hyphenated quoted qualification chains",
			in:          `Bearer "svc-set-token": opaqueHyphenQual224`,
			wantWith:    []string{`"svc-set-token": [REDACTED]`},
			wantWithout: "opaqueHyphenQual224",
		},
		{
			name:        "standalone basic quoted value consumed",
			in:          `egress Basic "opaque quoted basic tail" done`,
			wantWith:    []string{`Basic "[REDACTED]" done`},
			wantWithout: "opaque quoted basic tail",
		},
		{
			name:        "basic before adjacent authorization key",
			in:          "egress Basic Authorization: adjacentBasicTail224",
			wantWith:    []string{"Basic Authorization: [REDACTED]"},
			wantWithout: "adjacentBasicTail224",
		},
		{
			name:        "empty basic before bearer scheme",
			in:          "egress Basic Bearer bearerAfterBasic224",
			wantWith:    []string{"Basic Bearer [REDACTED]"},
			wantWithout: "bearerAfterBasic224",
		},
		{
			name:        "empty chained basic words",
			in:          "egress Basic Basic chainedBasicTail224",
			wantWithout: "chainedBasicTail224",
		},
		{
			name:        "github token",
			in:          "auth failed for ghp_Abc123Def ghi_xyz",
			wantWith:    []string{"auth failed for [REDACTED] ghi_xyz"},
			wantWithout: "ghp_Abc123Def",
		},
		{
			name:        "bearer value keeps scheme",
			in:          "request rejected: Bearer syntheticBearerValue",
			wantText:    "request rejected: Bearer [REDACTED]",
			wantWithout: "syntheticBearerValue",
		},
		{
			name:        "url userinfo keeps scheme",
			in:          "clone of https://user:pass@github.com/org/repo failed",
			wantWith:    []string{"clone of https://[REDACTED]@github.com/org/repo failed"},
			wantWithout: "user:pass",
		},
		{
			name:        "kv secret keeps key",
			in:          "export GITHUB_TOKEN=abc123secret before retry",
			wantText:    "export GITHUB_TOKEN=[REDACTED] before retry",
			wantWithout: "abc123secret",
		},
		{
			name:        "quoted json secret keeps key",
			in:          `payload {"api_key": "abc123secret", "repo": "org/repo"}`,
			wantWith:    []string{`{"api_key": [REDACTED], "repo": "org/repo"}`},
			wantWithout: "abc123secret",
		},
		{
			name:        "json secret with escapes consumed whole",
			in:          `log line "password": "ab\"cd\\ef" end`,
			wantWith:    []string{`"password": [REDACTED] end`},
			wantWithout: `cd\\ef`,
		},
		{
			name:        "sensitive absolute path",
			in:          "wrote /home/agent/work/file.go and /tmp/scratch.txt",
			wantText:    "wrote [REDACTED] and [REDACTED]",
			wantWithout: "agent",
		},
		{
			name:        "nonstandard absolute path at token boundary",
			in:          "missing /var/data/store.bin, see docs/build.md",
			wantWith:    []string{"missing [REDACTED], see docs/build.md"},
			wantWithout: "store.bin",
		},
		{
			name:        "windows and tilde paths",
			in:          `check C:\Users\agent\cfg and ~/notes.md`,
			wantWith:    []string{"check [REDACTED] and [REDACTED]"},
			wantWithout: "notes.md",
		},
		{
			name:       "repo-relative reference preserved",
			in:         "edit apps/daemon/internal/store/store.go:12 and tests/board.test.ts",
			wantText:   "edit apps/daemon/internal/store/store.go:12 and tests/board.test.ts",
			wantReason: "",
		},
		{
			name:       "ordinary diagnostics preserved",
			in:         "gh exited with status 1, retry after 2026/12/04, view at https://github.com/org/repo/pull/7",
			wantText:   "gh exited with status 1, retry after 2026/12/04, view at https://github.com/org/repo/pull/7",
			wantReason: "",
		},
		{
			name:       "unicode text preserved",
			in:         "审查失败：缺少必要的标签 ✓",
			wantText:   "审查失败：缺少必要的标签 ✓",
			wantReason: "",
		},
		{
			name:       "quoted human reply preserved",
			in:         "the operator asked to hold the rollout until the checkpoint passes",
			wantText:   "the operator asked to hold the rollout until the checkpoint passes",
			wantReason: "",
		},
		{
			name:        "overlapping shapes union to one placeholder",
			in:          "password=https://user:secret@host.example",
			wantText:    "password=[REDACTED]",
			wantWithout: "user:secret",
		},
		{
			name:       "unterminated quoted secret fails closed",
			in:         `config has "password": "unterminated-value`,
			wantText:   labelBudget,
			wantReason: reasonAmbiguous,
		},
		{
			name:       "ordinary token prose with sentence punctuation",
			in:         "diagnosis: token expired! Token missing?",
			wantText:   "diagnosis: token expired! Token missing?",
			wantReason: "",
		},
		{
			name:       "empty field stays empty",
			in:         "",
			wantText:   "",
			wantReason: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := p.Text(tc.in)
			if tc.wantText != "" && got.String() != tc.wantText {
				t.Fatalf("Text(%q) = %q, want %q", tc.in, got.String(), tc.wantText)
			}
			if got.Reason() != tc.wantReason {
				t.Fatalf("Text(%q) reason = %q, want %q", tc.in, got.Reason(), tc.wantReason)
			}
			if tc.wantWithout != "" && strings.Contains(got.String(), tc.wantWithout) {
				t.Fatalf("Text(%q) = %q leaked %q", tc.in, got.String(), tc.wantWithout)
			}
			for _, want := range tc.wantWith {
				if !strings.Contains(got.String(), want) {
					t.Fatalf("Text(%q) = %q, want it to contain %q", tc.in, got.String(), want)
				}
			}
		})
	}
}

// TestTextBoundsField pins the migrated bound assertion: one rendered field
// stays within its rune budget (post-redaction, ellipsis included).
func TestTextBoundsField(t *testing.T) {
	got := (Privacy{}).Text(strings.Repeat("clean ", maxFieldRunes))
	if runes := len([]rune(got.String())); runes > maxFieldRunes+3 {
		t.Fatalf("field bound exceeded: %d runes", runes)
	}
}

// fakeGH installs a fake gh executable that runs the given shell body.
func fakeGH(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// diagnosticFixture runs one gh invocation through the real typed client and
// returns the error it produced.
func diagnosticFixture(t *testing.T, script string, proxy config.Proxy) error {
	t.Helper()
	fakeGH(t, script)
	client := github.New(nil)
	client.Proxy = proxy
	_, err := client.Command(context.Background(), config.Repo{Repo: "testorg/project"}, "gh")
	if err == nil {
		t.Fatal("fixture invocation unexpectedly succeeded")
	}
	return err
}

func TestControlSeparatedCredentialsInReviewAndDiagnostic(t *testing.T) {
	const source = "gh: could not resolve host (HTTP 502): fixture\u009fAuthorization: opaqueBoundary\r\n" +
		"Authoriz\x01ation: opaqueSplit; could not read /ho\x00me/fixture/privatePath"
	wantSafe := func(surface, text string, minimumMasks int, checkPath bool) {
		t.Helper()
		if strings.Contains(text, "opaqueBoundary") || strings.Contains(text, "opaqueSplit") ||
			(checkPath && strings.Contains(text, "privatePath")) {
			t.Errorf("%s leaked a protected fragment: %q", surface, text)
		}
		if !strings.Contains(text, "could not resolve host (HTTP 502)") ||
			strings.Count(text, "[REDACTED]") < minimumMasks {
			t.Errorf("%s lost actionable context or a redaction marker: %q", surface, text)
		}
	}

	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	var body string
	publisher := NewPublisher(db, reviewEndpoint{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, posted string) (github.Comment, error) {
			if strings.Contains(posted, "could not resolve host") {
				t.Errorf("Issue status carried review evidence: %q", posted)
			}
			return github.Comment{ID: 1}, nil
		},
		review: func(_ context.Context, _ config.Repo, _ int, request github.PRReviewRequest) (github.PRReviewResult, error) {
			body = request.Body
			for _, finding := range request.Findings {
				body += "\n" + finding.Body
			}
			return github.PRReviewResult{ID: 1}, nil
		},
	}, nil, nil)
	requirePublisherOK(t, publisher.EnqueueReview(t.Context(), task, 17, 1, 7, publisherHead, review.Verdict{
		Decision: review.Wait,
		Summary:  source,
		Findings: []string{"Quoted private reply from the\x00 operator"},
	}))
	if !publisher.dispatchNext(t.Context()) {
		t.Fatal("review milestone was not dispatched")
	}
	wantSafe("review milestone", body, 3, true)
	// Issue #406: the finding quoting ordinary prose renders instead of a
	// wholesale withhold; only the control character disappears.
	if !strings.Contains(body, "Quoted private reply from the operator") {
		t.Fatalf("review withheld an ordinary quoted field: %q", body)
	}

	err := diagnosticFixture(t, `printf 'gh: could not resolve host (HTTP 502): fixture\302\237Authorization: opaqueBoundary\r\nAuthoriz\001ation: opaqueSplit; could not read /ho\000me/fixture/privatePath\n' >&2
exit 1
`, config.Proxy{})
	wantSafe("CLI summary", err.Error(), 2, false)
	wantSafe("audit diagnostic", (Privacy{}).Diagnostic(err).String(), 3, true)
}

// TestDiagnosticAppliesSharedCLICredentialClasses pins the frozen contract
// that the audit pipeline redacts exactly the CLI credential classes shared
// from github/diagnostic.go: an Authorization header value quoted by a real
// gh failure is redacted in the rendered cause while the actionable status
// and diagnosis survive — including when a quoted human reply rides the
// same complete stderr.
func TestDiagnosticAppliesSharedCLICredentialClasses(t *testing.T) {
	p := Privacy{}

	t.Run("authorization value redacted, diagnosis kept", func(t *testing.T) {
		err := diagnosticFixture(t, `printf 'gh: comment rejected (HTTP 502): Authorization: SynthOpaqueValue\n' >&2
exit 1
`, config.Proxy{})
		got := p.Diagnostic(err)
		for _, want := range []string{"HTTP 502", "Authorization: [REDACTED]"} {
			if !strings.Contains(got.String(), want) {
				t.Fatalf("Diagnostic = %q, want it to contain %q", got.String(), want)
			}
		}
		if strings.Contains(got.String(), "SynthOpaqueValue") || got.Reason() != "" {
			t.Fatalf("Diagnostic leaked the credential or withheld: %q reason=%q", got.String(), got.Reason())
		}
	})
	t.Run("chained headers and opaque assignment values redacted", func(t *testing.T) {
		// The typed gh stub emits the issue #224 follow-up shapes through the
		// real client; the complete stderr is judged before folding, so the
		// chained empty header cannot hide the second header's value.
		err := diagnosticFixture(t, `printf 'token=LOCAL!TAIL access_token=秘密値\nAuthorization:\nAuthorization: opaqueSecondValue\n' >&2
exit 1
`, config.Proxy{})
		got := p.Diagnostic(err)
		for _, want := range []string{
			"stderr=complete",
			"token=[REDACTED] access_token=[REDACTED]",
			"Authorization: Authorization: [REDACTED]",
		} {
			if !strings.Contains(got.String(), want) {
				t.Fatalf("Diagnostic = %q, want it to contain %q", got.String(), want)
			}
		}
		for _, secret := range []string{"TAIL", "秘密値", "opaqueSecondValue"} {
			if strings.Contains(got.String(), secret) {
				t.Fatalf("Diagnostic leaked %q: %q", secret, got.String())
			}
		}
		if got.Reason() != "" {
			t.Fatalf("reason = %q, want clean typed evidence", got.Reason())
		}
	})
	t.Run("quoted human reply rides the complete stderr", func(t *testing.T) {
		// Issue #406: a gh failure that quotes a human reply renders it like
		// any other prose; nothing is withheld wholesale.
		const humanReply = "the live human reply"
		t.Setenv("CV_224_PRIVATE_REPLY", humanReply)
		err := diagnosticFixture(t, `printf 'gh: comment rejected (HTTP 502): %s\n' "$CV_224_PRIVATE_REPLY" >&2
exit 1
`, config.Proxy{})
		got := p.Diagnostic(err)
		if got.Reason() != "" || !strings.Contains(got.String(), "HTTP 502") ||
			!strings.Contains(got.String(), humanReply) {
			t.Fatalf("Diagnostic = %q reason=%q, want the quoted reply with its status", got.String(), got.Reason())
		}
	})
	t.Run("configured proxy echo stays complete and is redacted by the shared sweep", func(t *testing.T) {
		proxy := config.Proxy{URL: "http://proxy-user:proxy-secret@proxy.example:7890"}
		err := diagnosticFixture(t, `printf 'via %s\n' "$HTTPS_PROXY" >&2
exit 1
`, proxy)
		got := p.Diagnostic(err)
		if !strings.Contains(got.String(), "stderr=complete") {
			t.Fatalf("Diagnostic = %q, want the intact capture to hand off as complete", got.String())
		}
		if !strings.Contains(got.String(), "via http://[REDACTED]@proxy.example:7890") {
			t.Fatalf("Diagnostic = %q, want the retained proxy diagnosis with the shared union sweep", got.String())
		}
		if strings.Contains(got.String(), "proxy-secret") || strings.Contains(got.String(), "proxy-user") {
			t.Fatalf("Diagnostic leaked proxy credentials: %q", got.String())
		}
		if got.Reason() != "" {
			t.Fatalf("reason = %q, want clean typed evidence", got.Reason())
		}
	})
	// The framed HTTP fallback is the gh CLI's own header shape: a Git-
	// attributed diagnostic whose stderr merely echoes such a line never
	// earns the frame, even when its detail is withheld wholesale.
	t.Run("framed status stays gh-attributed", func(t *testing.T) {
		err := stubGitDiagnostic{stderr: `gh: denied (HTTP 502): config "password": "unterminated-value`}
		got := p.Diagnostic(err)
		if got.Reason() != reasonAmbiguous || strings.Contains(got.String(), "HTTP 502") {
			t.Fatalf("git diagnostic earned a gh frame: %q reason=%q", got.String(), got.Reason())
		}
	})
	t.Run("wrapped diagnostic keeps its typed cause", func(t *testing.T) {
		err := diagnosticFixture(t, `printf 'boom\n' >&2
exit 7
`, config.Proxy{})
		wrapped := fmt.Errorf("post milestone comment: %w", err)
		got := p.Diagnostic(wrapped)
		if !strings.Contains(got.String(), "exit=7") {
			t.Fatalf("Diagnostic = %q, want the wrapped diagnostic's metadata", got.String())
		}
	})
}

// TestDiagnosticCompleteTypedCLI pins the fresh typed path: a complete
// captured stderr is evaluated through the same field policy, an incomplete
// capture is never evaluated and falls back to fixed metadata, and a
// stderr the sweep cannot prove safe keeps only the metadata plus the
// classification. All of it must hold on the stateless policy.
func TestDiagnosticCompleteTypedCLI(t *testing.T) {
	p := Privacy{}

	t.Run("complete stderr redacted, metadata kept", func(t *testing.T) {
		err := diagnosticFixture(t, `printf 'lookup failed: token ghp_SyntheticSecret\n' >&2
exit 1
`, config.Proxy{})
		got := p.Diagnostic(err)
		if !strings.Contains(got.String(), "stderr=complete") || !strings.Contains(got.String(), "exit=1") {
			t.Fatalf("Diagnostic = %q, want fixed metadata with exit and integrity", got.String())
		}
		if !strings.Contains(got.String(), "lookup failed: token [REDACTED]") {
			t.Fatalf("Diagnostic = %q, want the redacted complete stderr evidence", got.String())
		}
		if strings.Contains(got.String(), "ghp_SyntheticSecret") {
			t.Fatalf("Diagnostic leaked the raw token: %q", got.String())
		}
		if got.Reason() != "" {
			t.Fatalf("reason = %q, want clean typed evidence", got.Reason())
		}
	})
	t.Run("unprovable stderr keeps metadata only", func(t *testing.T) {
		err := diagnosticFixture(t, `printf 'config "password": "unterminated-secret-tail\n' >&2
exit 1
`, config.Proxy{})
		got := p.Diagnostic(err)
		if !strings.Contains(got.String(), "stderr=complete") {
			t.Fatalf("Diagnostic = %q, want fixed metadata", got.String())
		}
		if strings.Contains(got.String(), "unterminated-secret-tail") {
			t.Fatalf("Diagnostic leaked the unprovable stderr: %q", got.String())
		}
		if got.Reason() != reasonAmbiguous {
			t.Fatalf("reason = %q, want %q", got.Reason(), reasonAmbiguous)
		}
	})
	t.Run("unavailable stderr is metadata only", func(t *testing.T) {
		err := diagnosticFixture(t, "exit 1\n", config.Proxy{})
		got := p.Diagnostic(err)
		if got.String() == "" || !strings.Contains(got.String(), "stderr=unavailable") {
			t.Fatalf("Diagnostic = %q, want the fixed metadata label", got.String())
		}
		if got.Reason() != "" {
			t.Fatalf("reason = %q, want empty (metadata is complete information)", got.Reason())
		}
	})
	t.Run("truncated stderr never evaluated", func(t *testing.T) {
		err := diagnosticFixture(t, `printf 'oversized-marker-secret %09999d\n' 0 >&2
exit 1
`, config.Proxy{})
		got := p.Diagnostic(err)
		if !strings.Contains(got.String(), "stderr=truncated") {
			t.Fatalf("Diagnostic = %q, want truncated integrity label", got.String())
		}
		if strings.Contains(got.String(), "oversized-marker-secret") {
			t.Fatalf("Diagnostic evaluated a truncated capture: %q", got.String())
		}
	})
	// The framed HTTP fallback is the gh CLI's own header shape: a Git-
	// attributed diagnostic whose stderr merely echoes such a line never
	// earns the frame, even when its detail is withheld wholesale.

	// TestDiagnosticFramedStatusAttribution covers the attribution rules on
	// the stateless policy.
}

// TestDiagnosticShutdownCancelAndLegacyContext pins the cancellation
// composition and the legacy persisted-string policy: typed cancel reasons
// always render, incomplete captures stay metadata-only, and stored
// free-form failure strings are withheld with only their identifiable
// status kept.
func TestDiagnosticShutdownCancelAndLegacyContext(t *testing.T) {
	p := Privacy{}

	t.Run("cancelled typed diagnostic", func(t *testing.T) {
		fakeGH(t, "sleep 5\n")
		client := github.New(nil)
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		_, err := client.Command(ctx, config.Repo{Repo: "testorg/project"}, "gh")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("fixture err = %v, want deadline identity", err)
		}
		got := p.Diagnostic(err)
		if !strings.Contains(got.String(), "cancel=deadline") || !strings.Contains(got.String(), "exit=none") {
			t.Fatalf("Diagnostic = %q, want typed cancellation metadata", got.String())
		}
		if strings.Contains(got.String(), "sleep 5") {
			t.Fatalf("Diagnostic leaked invocation detail: %q", got.String())
		}
	})
	t.Run("plain context reasons", func(t *testing.T) {
		if got := p.Diagnostic(context.Canceled); got.String() != "interrupted: canceled" {
			t.Fatalf("Diagnostic = %q, want typed cancel", got.String())
		}
		if got := p.Diagnostic(fmt.Errorf("delivery loop: %w", context.DeadlineExceeded)); got.String() != "interrupted: deadline exceeded" {
			t.Fatalf("Diagnostic = %q, want typed deadline", got.String())
		}
	})
	t.Run("legacy persisted strings withheld with safe status", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			in         error
			want       string
			wantReason string
		}{
			{"exit only", errors.New("GitHub CLI exited with status 128: gh: pre-redacted detail"),
				labelPersisted + " (exit=128)", reasonPersisted},
			{"http status", errors.New("GitHub CLI exited with status 1: gh: (HTTP 403) leaked-path /home/agent"),
				labelPersisted + " (http=403)", reasonPersisted},
			{"no recognizable status", errors.New("some opaque stored failure"),
				labelPersisted, reasonPersisted},
			{"legacy interrupted shape", errors.New("gh read attempt 1 interrupted: context canceled"),
				"interrupted: canceled", ""},
		} {
			got := p.Diagnostic(tc.in)
			if got.String() != tc.want || got.Reason() != tc.wantReason {
				t.Fatalf("%s: Diagnostic(%v) = %q/%q, want %q/%q",
					tc.name, tc.in, got.String(), got.Reason(), tc.want, tc.wantReason)
			}
		}
		// Pre-redacted legacy detail must never survive the rendering.
		legacy := errors.New("GitHub CLI exited with status 1: gh: Bearer storedCredential /home/agent/secret")
		if got := p.Diagnostic(legacy); strings.Contains(got.String(), "storedCredential") ||
			strings.Contains(got.String(), "secret") {
			t.Fatalf("legacy detail survived: %q", got.String())
		}
	})
	t.Run("nil error", func(t *testing.T) {
		if got := p.Diagnostic(nil); got.String() != "" || got.Reason() != "" {
			t.Fatalf("Diagnostic(nil) = %q/%q, want empty", got.String(), got.Reason())
		}
	})
}

// TestSafeRendering pins the two renderings of a Safe value: plain text is
// verbatim, Markdown neutralizes HTML, mentions and fences, and the withheld
// labels pass through unchanged so persisted reason strings stay stable.
func TestSafeRendering(t *testing.T) {
	got := (Privacy{}).Text("finding <b>bold</b> ping @owner ```fence```")
	if got.Reason() != "" {
		t.Fatalf("reason = %q, want clean", got.Reason())
	}
	if got.String() != "finding <b>bold</b> ping @owner ```fence```" {
		t.Fatalf("plain rendering mutated the field: %q", got.String())
	}
	want := "finding &lt;b&gt;bold&lt;/b&gt; ping &#64;owner ''fence''"
	if got.Markdown() != want {
		t.Fatalf("Markdown = %q, want %q", got.Markdown(), want)
	}
	label := Safe{text: labelBudget, reason: reasonBudget}
	if label.Markdown() != labelBudget || label.String() != labelBudget {
		t.Fatalf("withheld label mutated by rendering: %q", label.Markdown())
	}
}

// TestDiagnosticFramedStatusAttribution pins the trusted framed HTTP status
// fallback: a COMPLETE typed gh stderr whose detail the sweep cannot prove
// safe keeps the literal HTTP status while withholding the prose. Attribution
// is refused for incomplete sources and for frames that would have to cross
// a stderr line; the clean and legacy paths are unchanged.
func TestDiagnosticFramedStatusAttribution(t *testing.T) {
	p := Privacy{}
	const ambiguous = `config "password": "unterminated-secret-tail`
	framedFixture := func(stderr string) error {
		return diagnosticFixture(t, fmt.Sprintf("printf '%s\\n' >&2\nexit 1\n", stderr), config.Proxy{})
	}

	t.Run("framed status kept with withheld stderr", func(t *testing.T) {
		got := p.Diagnostic(framedFixture("gh: comment rejected (HTTP 502): " + ambiguous))
		if !strings.Contains(got.String(), "(HTTP 502)") || !strings.Contains(got.String(), "stderr=complete") {
			t.Fatalf("Diagnostic = %q, want fixed metadata with the attributed status", got.String())
		}
		if got.Reason() != reasonAmbiguous {
			t.Fatalf("reason = %q, want %q", got.Reason(), reasonAmbiguous)
		}
		for _, leaked := range []string{"unterminated-secret-tail", "comment rejected"} {
			if strings.Contains(got.String(), leaked) {
				t.Fatalf("Diagnostic leaked %q: %q", leaked, got.String())
			}
		}
	})
	t.Run("truncated source never attributes", func(t *testing.T) {
		got := p.Diagnostic(framedFixture("gh: comment rejected (HTTP 502): " +
			ambiguous + " " + strings.Repeat("x", 9000)))
		if !strings.Contains(got.String(), "stderr=truncated") || strings.Contains(got.String(), "HTTP 502") {
			t.Fatalf("Diagnostic = %q, want truncated metadata only", got.String())
		}
	})
	t.Run("frame may not cross a stderr line", func(t *testing.T) {
		got := p.Diagnostic(framedFixture("gh: comment rejected\n(HTTP 502): " + ambiguous))
		if got.Reason() != reasonAmbiguous || strings.Contains(got.String(), "HTTP 502") {
			t.Fatal("status attributed from a synthesized frame")
		}
	})

	t.Run("unframed status stays metadata only", func(t *testing.T) {
		got := p.Diagnostic(framedFixture("gh: denied HTTP 503: " + ambiguous))
		if got.Reason() != reasonAmbiguous || strings.Contains(got.String(), "HTTP 503") {
			t.Fatalf("Diagnostic = %q/%q, want metadata without a loose status", got.String(), got.Reason())
		}
	})
}

// TestLeadProbeTokenCoverageShapes mirrors the Lead regression probe for the
// issue #224 follow-up on the bare stateless policy (healthy sweep path):
// the shared credential grammar must cover punctuated, Unicode and
// chained-header shapes end to end, and no audit-local filter may be what
// saves them.
func TestLeadProbeTokenCoverageShapes(t *testing.T) {
	for _, fixture := range []struct{ input, forbidden string }{
		{"token=LOCAL!TAIL", "TAIL"},
		{"access_token=秘密値", "秘密値"},
		{"POST failed: Authorization:\nAuthorization: opaqueSecondValue", "opaqueSecondValue"},
	} {
		got := (Privacy{}).Text(fixture.input)
		if strings.Contains(got.String(), fixture.forbidden) {
			t.Errorf("Text(%q) = %q, protected part %q still present", fixture.input, got.String(), fixture.forbidden)
		}
	}
}

// TestYAMLBlockScalarCredentialBodies is the PR #409 round 1 F1 regression:
// a quoted human reply carrying a YAML block-scalar credential loses only
// its header marker to the scalar assignment detectors, leaving the body on
// the following more-indented lines in Privacy.Text and FreshCause details
// before review evidence is serialized or a pause cause is persisted. The
// outbound sweep must consume the whole value range — literal and folded
// headers with chomping, indentation indicators and comments; qualified,
// quoted and token key variants; CRLF — while safe surrounding lines
// survive and ordinary block-shaped prose is untouched. An unprovable body
// boundary and a spent span budget keep the wholesale withhold, and
// complete typed stderr keeps its metadata and framed status when failing
// closed. Synthetic credentials only.
func TestYAMLBlockScalarCredentialBodies(t *testing.T) {
	p := Privacy{}

	t.Run("literal block body removed, neighbors kept", func(t *testing.T) {
		got := p.Text("excerpt before\npassword: |\n  SYNTH_BLOCK_BODY_ONE\n  SYNTH_BLOCK_BODY_TWO\nbenign after")
		for _, leaked := range []string{"SYNTH_BLOCK_BODY_ONE", "SYNTH_BLOCK_BODY_TWO"} {
			if strings.Contains(got.String(), leaked) {
				t.Fatalf("Text leaked %q: %q", leaked, got.String())
			}
		}
		for _, want := range []string{"excerpt before", "password: [REDACTED]", "benign after"} {
			if !strings.Contains(got.String(), want) {
				t.Fatalf("Text lost %q: %q", want, got.String())
			}
		}
		if got.Reason() != "" {
			t.Fatalf("reason = %q, want a surgical sweep", got.Reason())
		}
	})

	t.Run("folded chomping and comment header forms", func(t *testing.T) {
		for _, header := range []string{"|", "|-", "|+", "|2", "|2-", "|+2", ">", ">-", ">2+", ">-2", "| # annotated", ">2-   # trailing note"} {
			src := "config excerpt\npassword: " + header + "\n  SYNTH_FORM_BODY\nbenign after"
			got := p.Text(src)
			if strings.Contains(got.String(), "SYNTH_FORM_BODY") {
				t.Errorf("header %q leaked the block body: %q", header, got.String())
			}
			if !strings.Contains(got.String(), "config excerpt") || !strings.Contains(got.String(), "benign after") {
				t.Errorf("header %q lost the safe context: %q", header, got.String())
			}
			if got.Reason() != "" {
				t.Errorf("header %q withheld: reason=%q text=%q", header, got.Reason(), got.String())
			}
		}
	})

	t.Run("qualified quoted and token key variants", func(t *testing.T) {
		for _, tc := range []struct{ src, body string }{
			{"deploy:\n  credentials: |\n    SYNTH_NESTED_BODY\nbenign after", "SYNTH_NESTED_BODY"},
			{"secrets \"password\": |\n  SYNTH_QUOTED_BODY\nbenign after", "SYNTH_QUOTED_BODY"},
			{"prod-password: |\n  SYNTH_QUALIFIED_BODY\nbenign after", "SYNTH_QUALIFIED_BODY"},
			{"api_token: |\n  SYNTH_TOKEN_BODY\nbenign after", "SYNTH_TOKEN_BODY"},
			{"SERVICE_API_KEY: |\n  SYNTH_UPPER_BODY\nbenign after", "SYNTH_UPPER_BODY"},
			{"'client_secret': |\n  SYNTH_SINGLE_BODY\nbenign after", "SYNTH_SINGLE_BODY"},
			{"authorization: |\n  SYNTH_AUTH_BODY\nbenign after", "SYNTH_AUTH_BODY"},
		} {
			got := p.Text(tc.src)
			if strings.Contains(got.String(), tc.body) {
				t.Errorf("%q leaked %q: %q", tc.src, tc.body, got.String())
			}
			if !strings.Contains(got.String(), "benign after") || !strings.Contains(got.String(), "[REDACTED]") || got.Reason() != "" {
				t.Errorf("%q lost context or withheld: %q reason=%q", tc.src, got.String(), got.Reason())
			}
		}
	})

	t.Run("tag and anchor node properties before the marker", func(t *testing.T) {
		for _, props := range []string{"!!str |", "&anchor |", "&anchor !!str |", "!!str &anchor |", "!custom |"} {
			src := "config excerpt\npassword: " + props + "\n  SYNTH_PROPS_BODY\nbenign after"
			got := p.Text(src)
			if strings.Contains(got.String(), "SYNTH_PROPS_BODY") {
				t.Errorf("props %q leaked the block body: %q", props, got.String())
			}
			if !strings.Contains(got.String(), "config excerpt") || !strings.Contains(got.String(), "benign after") || got.Reason() != "" {
				t.Errorf("props %q lost context or withheld: %q reason=%q", props, got.String(), got.Reason())
			}
		}
	})

	t.Run("next-line block indicator", func(t *testing.T) {
		for _, tc := range []struct{ src, body string }{
			{"config excerpt\npassword:\n  |\n  SYNTH_NEXTLINE_BODY\nbenign after", "SYNTH_NEXTLINE_BODY"},
			{"password:\n  !!str >\n  SYNTH_TAGGED_NEXT_BODY\nbenign after", "SYNTH_TAGGED_NEXT_BODY"},
			{"password:\n  &anchor\n  |-\n  SYNTH_ANCHOR_NEXT_BODY\nbenign after", "SYNTH_ANCHOR_NEXT_BODY"},
			{"deploy:\n  credentials:\n    |\n    SYNTH_NESTED_NEXT_BODY\nbenign after", "SYNTH_NESTED_NEXT_BODY"},
		} {
			got := p.Text(tc.src)
			if strings.Contains(got.String(), tc.body) {
				t.Errorf("%q leaked %q: %q", tc.src, tc.body, got.String())
			}
			if !strings.Contains(got.String(), "benign after") || !strings.Contains(got.String(), "[REDACTED]") || got.Reason() != "" {
				t.Errorf("%q lost context or withheld: %q reason=%q", tc.src, got.String(), got.Reason())
			}
		}
		got := p.Diagnostic(FreshCause{Detail: "hold; config\npassword:\n  |\n  SYNTH_PAUSE_NEXT_BODY\nresume after"})
		if strings.Contains(got.String(), "SYNTH_PAUSE_NEXT_BODY") {
			t.Fatalf("FreshCause leaked the next-line block body: %q", got.String())
		}
		for _, want := range []string{"hold; config", "password: [REDACTED]", "resume after"} {
			if !strings.Contains(got.String(), want) {
				t.Fatalf("FreshCause lost %q: %q", want, got.String())
			}
		}
		if got.Reason() != "" || strings.ContainsAny(got.String(), "\n\r") {
			t.Fatalf("FreshCause = %q reason=%q, want a folded clean cause", got.String(), got.Reason())
		}
	})

	t.Run("non-credential next-line shapes preserved", func(t *testing.T) {
		for _, src := range []string{
			"note:\n  |\n  public release notes",
			"the mapping puts its indicator on the next line:\n  |\n  harmless excerpt",
		} {
			got := p.Text(src)
			if got.String() != src || got.Reason() != "" {
				t.Errorf("Text(%q) = %q reason=%q, want verbatim", src, got.String(), got.Reason())
			}
		}
	})

	t.Run("CRLF block body", func(t *testing.T) {
		got := p.Text("excerpt\r\npasswd: |\r\n  SYNTH_CRLF_BODY\r\nbenign after")
		if strings.Contains(got.String(), "SYNTH_CRLF_BODY") {
			t.Fatalf("CRLF block leaked the body: %q", got.String())
		}
		if !strings.Contains(got.String(), "excerpt") || !strings.Contains(got.String(), "benign after") || got.Reason() != "" {
			t.Fatalf("CRLF block lost the safe context: %q reason=%q", got.String(), got.Reason())
		}
	})

	t.Run("PEM span unaffected", func(t *testing.T) {
		pem := "-----BEGIN PRIVATE KEY-----\nSYNTH_PEM_BODY\n-----END PRIVATE KEY-----"
		got := p.Text("quoted:\n" + pem)
		if strings.Contains(got.String(), "SYNTH_PEM_BODY") || !strings.Contains(got.String(), "[REDACTED]") {
			t.Errorf("PEM not safely redacted: %q", got.String())
		}
	})

	t.Run("ordinary block-shaped text preserved", func(t *testing.T) {
		for _, src := range []string{
			"description: |\n  public release notes\nbenign after",
			"the YAML block markers are | and > for literal and folded values",
			"folded rules: use > or | at the end of a header line",
		} {
			got := p.Text(src)
			if got.String() != src || got.Reason() != "" {
				t.Errorf("Text(%q) = %q reason=%q, want verbatim", src, got.String(), got.Reason())
			}
		}
	})

	t.Run("unprovable boundary fails closed", func(t *testing.T) {
		for _, tc := range []struct{ name, src, fragment string }{
			{"header at end of field", "pause password: |", ""},
			{"flushed body at equal indent", "password: |\nSYNTH_FLUSHED_BODY", "SYNTH_FLUSHED_BODY"},
			{"tab-indented body", "password: |\n\tSYNTH_TAB_BODY", "SYNTH_TAB_BODY"},
			{"tab-indented key line", "\tpassword: |\n  SYNTH_TABKEY_BODY", "SYNTH_TABKEY_BODY"},
			{"blank-only remainder", "password: |\n\nbenign after", ""},
			{"malformed indicator tail", "password: |+2junk\n  SYNTH_MALFORMED_BODY", "SYNTH_MALFORMED_BODY"},
			{"tagged marker with junk tail", "password: !!str | junk\n  SYNTH_TAGJUNK_BODY", "SYNTH_TAGJUNK_BODY"},
			{"anchored plain words before marker", "password: &anchor stray words |", ""},
			{"anchored value with unprovable node", "password: &anchor\n  SYNTH_ANCHOR_BODY", "SYNTH_ANCHOR_BODY"},
			{"next-line marker with junk tail", "password:\n  | junk\n  SYNTH_NLJUNK_BODY", "SYNTH_NLJUNK_BODY"},
			{"plain words before next-line marker", "password:\n  stray words\n  |\n  SYNTH_NLPLAIN_BODY", "SYNTH_NLPLAIN_BODY"},
			{"next-line marker without body", "pause password:\n  |", ""},
			{"tab-indented next-line marker", "password:\n\t|\n  SYNTH_TABNL_BODY", "SYNTH_TABNL_BODY"},
		} {
			got := p.Text(tc.src)
			if got.String() != labelBudget || got.Reason() != reasonAmbiguous {
				t.Errorf("%s: Text = %q reason=%q, want %q/%q", tc.name, got.String(), got.Reason(), labelBudget, reasonAmbiguous)
			}
			if tc.fragment != "" && strings.Contains(got.String(), tc.fragment) {
				t.Errorf("%s: leaked %q", tc.name, tc.fragment)
			}
		}
	})

	t.Run("fresh pause cause loses the block body", func(t *testing.T) {
		detail := "hold the deploy; config\npassword: |\n  SYNTH_PAUSE_BODY\nwork resumes after the fix"
		got := p.Diagnostic(FreshCause{Detail: detail})
		if strings.Contains(got.String(), "SYNTH_PAUSE_BODY") {
			t.Fatalf("FreshCause leaked the block body: %q", got.String())
		}
		for _, want := range []string{"hold the deploy; config", "password: [REDACTED]", "work resumes after the fix"} {
			if !strings.Contains(got.String(), want) {
				t.Fatalf("FreshCause lost %q: %q", want, got.String())
			}
		}
		if got.Reason() != "" || strings.ContainsAny(got.String(), "\n\r") {
			t.Fatalf("FreshCause = %q reason=%q, want a folded clean cause", got.String(), got.Reason())
		}
	})

	t.Run("complete typed stderr keeps framed status when failing closed", func(t *testing.T) {
		err := diagnosticFixture(t, `printf 'gh: comment rejected (HTTP 502): password: |\nnot-indented-secret\n' >&2
exit 1
`, config.Proxy{})
		got := p.Diagnostic(err)
		if !strings.Contains(got.String(), "stderr=complete") || !strings.Contains(got.String(), "(HTTP 502)") {
			t.Fatalf("Diagnostic = %q, want retained metadata with the framed status", got.String())
		}
		if got.Reason() != reasonAmbiguous {
			t.Fatalf("reason = %q, want %q", got.Reason(), reasonAmbiguous)
		}
		if strings.Contains(got.String(), "not-indented-secret") {
			t.Fatalf("Diagnostic leaked the flushed block body: %q", got.String())
		}
	})

	t.Run("complete typed stderr keeps diagnosis with a redacted block", func(t *testing.T) {
		err := diagnosticFixture(t, `printf 'load failed; password: |\n  SYNTH_STDERR_BLOCK\n' >&2
exit 1
`, config.Proxy{})
		got := p.Diagnostic(err)
		for _, want := range []string{"stderr=complete", "exit=1", "load failed; password: [REDACTED]"} {
			if !strings.Contains(got.String(), want) {
				t.Fatalf("Diagnostic = %q, want it to contain %q", got.String(), want)
			}
		}
		if strings.Contains(got.String(), "SYNTH_STDERR_BLOCK") || got.Reason() != "" {
			t.Fatalf("Diagnostic leaked or withheld: %q reason=%q", got.String(), got.Reason())
		}
	})

	t.Run("block span budget fails closed", func(t *testing.T) {
		src := strings.Repeat("password: |\n  SYNTH_BUDGET_BODY\nbenign between blocks\n", maxSweepSpans+1)
		got := p.Text(src)
		if got.String() != labelBudget || got.Reason() != reasonBudget {
			t.Fatalf("over-budget Text = %q reason=%q, want %q/%q", got.String(), got.Reason(), labelBudget, reasonBudget)
		}
		if strings.Contains(got.String(), "SYNTH_BUDGET_BODY") {
			t.Fatalf("over-budget Text leaked a block body")
		}
		got = p.Diagnostic(FreshCause{Detail: src})
		if got.String() != labelBudget || got.Reason() != reasonBudget {
			t.Fatalf("over-budget Diagnostic = %q reason=%q, want %q/%q", got.String(), got.Reason(), labelBudget, reasonBudget)
		}
		if strings.Contains(got.String(), "SYNTH_BUDGET_BODY") {
			t.Fatalf("over-budget Diagnostic leaked a block body")
		}
	})
}

// TestYAMLSequenceEntryCredentialBodies is the PR #409 round 3 F2
// regression: a credential key whose value node is a YAML block sequence
// keeps its own entry markers, which the continuation scan previously
// treated as end-of-value (an entry at the key's depth) or ordinary
// content, leaving the body on the following lines in Privacy.Text and
// FreshCause details before review evidence serialization and pause-cause
// persistence. The sweep must consume the whole value range for an
// indentless entry sharing the key's depth and a more-indented entry, with
// node properties, nested entry chains, and closed siblings preserved as
// ordinary text. An entry-carried header that is malformed, tab-indented,
// preceded by plain words, or left without a provable body fails closed to
// the wholesale withhold, and a benign or non-credential sequence stays
// verbatim. Synthetic credentials only.
func TestYAMLSequenceEntryCredentialBodies(t *testing.T) {
	p := Privacy{}

	t.Run("entry-carried bodies removed, neighbors kept", func(t *testing.T) {
		for _, tc := range []struct{ name, src, body string }{
			{"indented literal entry", "credentials:\n  - |\n    SYNTH_SEQ_LITERAL\nnext: safe", "SYNTH_SEQ_LITERAL"},
			{"indentless folded entry", "credentials:\n- >-\n  SYNTH_SEQ_FOLDED\nnext: safe", "SYNTH_SEQ_FOLDED"},
			{"tagged indented entry", "credentials:\n  - !!str >\n    SYNTH_SEQ_TAGGED\nbenign after", "SYNTH_SEQ_TAGGED"},
			{"anchored entry with chomping", "credentials:\n  - &anchor |-\n    SYNTH_SEQ_ANCHOR\nbenign after", "SYNTH_SEQ_ANCHOR"},
			{"nested entry chain", "credentials:\n  - - |\n      SYNTH_SEQ_NESTED\nbenign after", "SYNTH_SEQ_NESTED"},
		} {
			got := p.Text(tc.src)
			if strings.Contains(got.String(), tc.body) {
				t.Errorf("%s leaked %q: %q", tc.name, tc.body, got.String())
			}
			if !strings.Contains(got.String(), "[REDACTED]") || got.Reason() != "" {
				t.Errorf("%s withheld or unredacted: %q reason=%q", tc.name, got.String(), got.Reason())
			}
			if strings.Contains(got.String(), "next: safe") != strings.Contains(tc.src, "next: safe") {
				t.Errorf("%s disturbed the following key: %q", tc.name, got.String())
			}
		}
	})

	t.Run("closed sibling entry survives the sweep", func(t *testing.T) {
		got := p.Text("credentials:\n- keep this entry\n- |\n  SYNTH_SEQ_SIBLING\nnext: safe")
		if strings.Contains(got.String(), "SYNTH_SEQ_SIBLING") {
			t.Fatalf("sibling case leaked the body: %q", got.String())
		}
		for _, want := range []string{"keep this entry", "next: safe", "[REDACTED]"} {
			if !strings.Contains(got.String(), want) {
				t.Fatalf("sibling case lost %q: %q", want, got.String())
			}
		}
		if got.Reason() != "" {
			t.Fatalf("sibling case withheld: reason=%q text=%q", got.Reason(), got.String())
		}
	})

	t.Run("every entry body in one sequence removed", func(t *testing.T) {
		for _, tc := range []struct{ name, src string }{
			{"indented entries", "credentials:\n  - |\n    SYNTH_MULTI_ONE\n  - |\n    SYNTH_MULTI_TWO\nnext: safe"},
			{"indentless entries", "credentials:\n- |\n  SYNTH_MULTI_ONE\n- >-\n  SYNTH_MULTI_TWO\nnext: safe"},
			{"bare marker then entry markers", "credentials:\n  - a:\n    |\n    SYNTH_MULTI_ONE\n  - |\n    SYNTH_MULTI_TWO\nnext: safe"},
			{"safe sibling between entries", "credentials:\n  - |\n    SYNTH_MULTI_ONE\n  - keep this sibling\n  - |\n    SYNTH_MULTI_TWO\nbenign after"},
		} {
			got := p.Text(tc.src)
			for _, leaked := range []string{"SYNTH_MULTI_ONE", "SYNTH_MULTI_TWO"} {
				if strings.Contains(got.String(), leaked) {
					t.Errorf("%s leaked %s: %q", tc.name, leaked, got.String())
				}
			}
			for _, want := range []string{"credentials:", "[REDACTED]"} {
				if !strings.Contains(got.String(), want) {
					t.Errorf("%s lost %q: %q", tc.name, want, got.String())
				}
			}
			for _, want := range []string{"next: safe", "keep this sibling", "benign after"} {
				if strings.Contains(tc.src, want) != strings.Contains(got.String(), want) {
					t.Errorf("%s disturbed %q: %q", tc.name, want, got.String())
				}
			}
			if got.Reason() != "" {
				t.Errorf("%s withheld: reason=%q text=%q", tc.name, got.Reason(), got.String())
			}
		}
	})

	t.Run("fresh pause cause loses every sequence body", func(t *testing.T) {
		detail := "hold the rotate; config\ncredentials:\n- |\n  SYNTH_MULTI_ONE\n- |\n  SYNTH_MULTI_TWO\nwork resumes after the fix"
		got := p.Diagnostic(FreshCause{Detail: detail})
		for _, leaked := range []string{"SYNTH_MULTI_ONE", "SYNTH_MULTI_TWO"} {
			if strings.Contains(got.String(), leaked) {
				t.Fatalf("FreshCause leaked %s: %q", leaked, got.String())
			}
		}
		for _, want := range []string{"hold the rotate; config", "credentials: [REDACTED]", "work resumes after the fix"} {
			if !strings.Contains(got.String(), want) {
				t.Fatalf("FreshCause lost %q: %q", want, got.String())
			}
		}
		if got.Reason() != "" || strings.ContainsAny(got.String(), "\n\r") {
			t.Fatalf("FreshCause = %q reason=%q, want a folded clean cause", got.String(), got.Reason())
		}
	})

	t.Run("open entry before a bare marker line", func(t *testing.T) {
		got := p.Text("credentials:\n  - &anchor\n    |-\n    SYNTH_SEQ_OPEN_BODY\nbenign after")
		if strings.Contains(got.String(), "SYNTH_SEQ_OPEN_BODY") {
			t.Fatalf("open-entry case leaked the body: %q", got.String())
		}
		if !strings.Contains(got.String(), "[REDACTED]") || got.Reason() != "" {
			t.Fatalf("open-entry case withheld or unredacted: %q reason=%q", got.String(), got.Reason())
		}
	})

	t.Run("fresh pause cause loses the sequence body", func(t *testing.T) {
		detail := "hold the rotate; config\ncredentials:\n  - |\n    SYNTH_SEQ_PAUSE\nwork resumes after the fix"
		got := p.Diagnostic(FreshCause{Detail: detail})
		if strings.Contains(got.String(), "SYNTH_SEQ_PAUSE") {
			t.Fatalf("FreshCause leaked the sequence body: %q", got.String())
		}
		for _, want := range []string{"hold the rotate; config", "credentials: [REDACTED]", "work resumes after the fix"} {
			if !strings.Contains(got.String(), want) {
				t.Fatalf("FreshCause lost %q: %q", want, got.String())
			}
		}
		if got.Reason() != "" || strings.ContainsAny(got.String(), "\n\r") {
			t.Fatalf("FreshCause = %q reason=%q, want a folded clean cause", got.String(), got.Reason())
		}
	})

	t.Run("unprovable entry shapes fail closed", func(t *testing.T) {
		for _, tc := range []struct{ name, src, fragment string }{
			{"malformed entry header", "credentials:\n  - | junk\n    SYNTH_SEQ_MALFORMED\nbenign after", "SYNTH_SEQ_MALFORMED"},
			{"tab-indented entry", "credentials:\n\t- |\n    SYNTH_SEQ_TAB\nbenign after", "SYNTH_SEQ_TAB"},
			{"plain words before the entry header", "credentials:\n  stray words\n  - |\n    SYNTH_SEQ_PLAINCHAIN\nbenign after", "SYNTH_SEQ_PLAINCHAIN"},
			{"entry header without body", "pause credentials:\n  - |", ""},
			{"flushed body at key depth", "credentials:\n- |\nSYNTH_SEQ_FLUSHED", "SYNTH_SEQ_FLUSHED"},
			{"second entry header without body", "credentials:\n  - |\n    SYNTH_SEQ_TAIL_ONE\n  - |", "SYNTH_SEQ_TAIL_ONE"},
			{"plain words after a proven body", "credentials:\n  - |\n    SYNTH_SEQ_CHAIN_ONE\n  stray words\n  - |\n    SYNTH_SEQ_CHAIN_TWO\nbenign after", "SYNTH_SEQ_CHAIN_ONE"},
		} {
			got := p.Text(tc.src)
			if got.String() != labelBudget || got.Reason() != reasonAmbiguous {
				t.Errorf("%s: Text = %q reason=%q, want %q/%q", tc.name, got.String(), got.Reason(), labelBudget, reasonAmbiguous)
			}
			if tc.fragment != "" && strings.Contains(got.String(), tc.fragment) {
				t.Errorf("%s: leaked %q", tc.name, tc.fragment)
			}
		}
	})

	t.Run("benign and non-credential sequences verbatim", func(t *testing.T) {
		src := "notes:\n  - |\n  public release notes\nbenign after"
		if got := p.Text(src); got.String() != src || got.Reason() != "" {
			t.Errorf("Text(%q) = %q reason=%q, want verbatim", src, got.String(), got.Reason())
		}
		// A value-bearing credential key immediately before a sequence keeps
		// the long-standing assignment detector's own surgical dash span;
		// the F2 continuation scan adds nothing and withholds nothing.
		src = "credentials:\n- rotate monthly\n- audit quarterly\nnext: safe"
		got := p.Text(src)
		for _, want := range []string{"rotate monthly", "audit quarterly", "next: safe"} {
			if !strings.Contains(got.String(), want) {
				t.Errorf("benign sequence lost %q: %q", want, got.String())
			}
		}
		if got.Reason() != "" {
			t.Errorf("benign sequence withheld: reason=%q text=%q", got.Reason(), got.String())
		}
	})
}

// stubGitDiagnostic mimics the runner's Git-attributed typed failure: a
// complete capture whose PersistLabel identifies Git, never gh.
type stubGitDiagnostic struct{ stderr string }

func (e stubGitDiagnostic) Error() string          { return "git push: exit 128: " + e.stderr }
func (e stubGitDiagnostic) Mode() string           { return github.ModeSingle }
func (e stubGitDiagnostic) Attempt() int           { return 1 }
func (e stubGitDiagnostic) ExitCode() (int, bool)  { return 128, true }
func (e stubGitDiagnostic) Cancelled() error       { return nil }
func (e stubGitDiagnostic) StderrState() string    { return github.SourceComplete }
func (e stubGitDiagnostic) Stderr() (string, bool) { return e.stderr, true }
func (e stubGitDiagnostic) PersistLabel() string {
	return "git push attempt=1 exit=128 stderr=complete"
}
func (e stubGitDiagnostic) Format(s fmt.State, verb rune) {
	fmt.Fprintf(s, fmt.FormatString(s, verb), e.Error())
}
