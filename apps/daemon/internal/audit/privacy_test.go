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
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// stubSource is a ReplySource stub for envelope provenance tests.
type stubSource struct {
	replies []string
	err     error
}

func (s stubSource) ResolvedReplies(_ context.Context, _ string, limit int) ([]string, error) {
	if s.err != nil {
		return nil, s.err
	}
	if limit <= 0 {
		return nil, nil
	}
	if len(s.replies) > limit {
		return s.replies[:limit], nil
	}
	return s.replies, nil
}

func taskFixture(reply string, steering []string) store.Task {
	return store.Task{ID: "t-1", Repo: "test/org", ReplyText: reply, Steering: steering}
}

// healthyEnvelope is an envelope with one live reply, one steering entry and
// two historical replies.
func healthyEnvelope(t *testing.T) *Privacy {
	t.Helper()
	p, err := LoadPrivacy(context.Background(), stubSource{replies: []string{
		"newer historical reply", "older historical reply",
	}}, taskFixture("the live private reply", []string{"steer the review scope please"}))
	if err != nil {
		t.Fatalf("healthy load failed: %v", err)
	}
	return p
}

// TestTextRecognizedSensitiveShapes pins the recognized credential/path
// shapes on healthy envelopes: each is redacted surgically with its safe
// context kept, while ordinary diagnostics — repo-relative references,
// Unicode text, quoted JSON, dates — survive untouched.
func TestTextRecognizedSensitiveShapes(t *testing.T) {
	p := healthyEnvelope(t)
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
			name:        "private transcript withheld wholesale even with a token present",
			in:          "reviewer said steer the review scope please with token ghp_LeakMe123",
			wantText:    labelPrivate,
			wantReason:  reasonPrivate,
			wantWithout: "ghp_LeakMe123",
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

// TestTextCurrentAndHistoricalOverlappingReplies pins transcript detection
// across all three envelope sources, including entries that overlap each
// other and quotes reformatted across whitespace or newlines.
func TestTextCurrentAndHistoricalOverlappingReplies(t *testing.T) {
	p := healthyEnvelope(t)
	for _, tc := range []struct {
		name   string
		in     string
		reason string
	}{
		{"live reply quoted", "the reviewer insists: the live private reply must ship", reasonPrivate},
		{"steering entry quoted", "plan: steer the review scope please", reasonPrivate},
		{"newest history quoted", "quoting newer historical reply back", reasonPrivate},
		{"oldest history quoted", "older historical reply was superseded", reasonPrivate},
		// Overlapping entries: a history reply that extends another is
		// detected in both directions, and quoting the shared core too.
		{"overlap subset of live reply", "the live private reply", reasonPrivate},
		// Whitespace-reformatted quotes still match (separator class).
		{"reformatted across newline", "steer\nthe  review\t scope please", reasonPrivate},
		{"reformatted across unicode space", "steer\u00a0the review scope\u2003please", reasonPrivate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := p.Text(tc.in)
			if got.Reason() != tc.reason || got.String() != labelPrivate {
				t.Fatalf("Text(%q) = %q reason %q, want %q/%q", tc.in, got.String(), got.Reason(), labelPrivate, tc.reason)
			}
		})
	}
	// Overlapping history entries: one reply extends another; both are
	// detected and neither masks the other.
	over, err := LoadPrivacy(context.Background(), stubSource{replies: []string{
		"unique reply one and more context", "unique reply one",
	}}, taskFixture("", nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, quote := range []string{"merged: unique reply one", "full: unique reply one and more context"} {
		if got := over.Text(quote); got.Reason() != reasonPrivate {
			t.Fatalf("Text(%q) reason = %q, want %q", quote, got.Reason(), reasonPrivate)
		}
	}
	// The same private sentence appearing twice (dedup) stays detected.
	if got := over.Text("unique reply one and unique reply one"); got.Reason() != reasonPrivate {
		t.Fatalf("self-overlapping quote reason = %q, want %q", got.Reason(), reasonPrivate)
	}
	// Clean neighbor text is unaffected.
	if got := over.Text("unrelated clean finding about the build"); got.Reason() != "" {
		t.Fatalf("clean field withheld: %q / %q", got.String(), got.Reason())
	}
}

// TestLoadPrivacyProvenanceCaps pins the bounded, fail-closed envelope load:
// unreadable or cancelled history, history over the probe cap, and
// oversized entries each fail the envelope closed with a distinct provenance
// reason, while a healthy load stays clean.
func TestLoadPrivacyProvenanceCaps(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		p, err := LoadPrivacy(context.Background(), stubSource{replies: []string{"kept reply"}},
			taskFixture("live", nil))
		if err != nil {
			t.Fatalf("healthy load errored: %v", err)
		}
		if got := p.Text("clean finding"); got.Reason() != "" || got.String() != "clean finding" {
			t.Fatalf("healthy Text = %q/%q, want clean passthrough", got.String(), got.Reason())
		}
		if got := p.Text("kept reply quoted"); got.Reason() != reasonPrivate {
			t.Fatalf("history quote reason = %q, want %q", got.Reason(), reasonPrivate)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		p, err := LoadPrivacy(context.Background(), stubSource{err: errors.New("disk error")},
			taskFixture("", nil))
		if err == nil || !strings.Contains(err.Error(), "disk error") {
			t.Fatalf("load err = %v, want the underlying cause preserved", err)
		}
		if got := p.Text("anything dynamic"); got.String() != labelSuspect || got.Reason() != reasonUnreadable {
			t.Fatalf("Text = %q/%q, want %q/%q", got.String(), got.Reason(), labelSuspect, reasonUnreadable)
		}
	})
	t.Run("cancelled context fails closed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		p, err := LoadPrivacy(ctx, stubSource{replies: []string{"never read"}},
			taskFixture("live", []string{"steer"}))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("load err = %v, want context.Canceled identity", err)
		}
		if got := p.Text("live"); got.Reason() != reasonUnreadable {
			t.Fatalf("shutdown Text reason = %q, want %q", got.Reason(), reasonUnreadable)
		}
		// The cancelled load's own error renders as a typed safe cause.
		if got := p.Diagnostic(err); got.String() != "interrupted: canceled" {
			t.Fatalf("Diagnostic = %q, want the typed cancel reason", got.String())
		}
	})
	t.Run("over cap", func(t *testing.T) {
		replies := make([]string, maxHistoryReplies+1)
		for i := range replies {
			replies[i] = fmt.Sprintf("bulk history reply %d", i)
		}
		p, err := LoadPrivacy(context.Background(), stubSource{replies: replies}, taskFixture("", nil))
		if err == nil || !strings.Contains(err.Error(), "over cap") {
			t.Fatalf("load err = %v, want over-cap cause", err)
		}
		if got := p.Text("dynamic field"); got.Reason() != reasonOverCap {
			t.Fatalf("Text reason = %q, want %q", got.Reason(), reasonOverCap)
		}
	})
	t.Run("oversized entry", func(t *testing.T) {
		p, err := LoadPrivacy(context.Background(), stubSource{replies: []string{
			strings.Repeat("x", maxTranscriptRunes+1), "normal reply",
		}}, taskFixture("", nil))
		if err == nil || !strings.Contains(err.Error(), "budget") {
			t.Fatalf("load err = %v, want oversized-cause", err)
		}
		// The patterned entry still classifies precisely…
		if got := p.Text("normal reply quoted"); got.Reason() != reasonPrivate {
			t.Fatalf("Text reason = %q, want %q", got.Reason(), reasonPrivate)
		}
		// …but everything unpatternable fails closed with the provenance reason.
		if got := p.Text("an unrelated dynamic field"); got.String() != labelSuspect || got.Reason() != reasonOversize {
			t.Fatalf("Text = %q/%q, want %q/%q", got.String(), got.Reason(), labelSuspect, reasonOversize)
		}
	})
	t.Run("field bounded after redaction", func(t *testing.T) {
		p := healthyEnvelope(t)
		got := p.Text(strings.Repeat("clean ", maxFieldRunes))
		if runes := len([]rune(got.String())); runes > maxFieldRunes+3 {
			t.Fatalf("field bound exceeded: %d runes", runes)
		}
	})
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
			if strings.Contains(posted, "could not resolve host") || strings.Contains(posted, labelPrivate) {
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
	if strings.Contains(body, publisherReply) || !strings.Contains(body, labelPrivate) {
		t.Fatalf("review did not withhold the quoted transcript: %q", body)
	}

	err := diagnosticFixture(t, `printf 'gh: could not resolve host (HTTP 502): fixture\302\237Authorization: opaqueBoundary\r\nAuthoriz\001ation: opaqueSplit; could not read /ho\000me/fixture/privatePath\n' >&2
exit 1
`, config.Proxy{})
	wantSafe("CLI summary", err.Error(), 2, false)
	wantSafe("audit diagnostic", healthyEnvelope(t).Diagnostic(err).String(), 3, true)
}

// TestDiagnosticAppliesSharedCLICredentialClasses pins the frozen contract
// that the audit pipeline redacts exactly the CLI credential classes shared
// from github/diagnostic.go: an Authorization header value quoted by a real
// gh failure is redacted in the rendered cause while the actionable status
// and diagnosis survive — including when a private transcript forces the
// wholesale withhold and only the framed status may survive.
func TestDiagnosticAppliesSharedCLICredentialClasses(t *testing.T) {
	p := healthyEnvelope(t)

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
	t.Run("private reply quoted by the failure keeps framed status", func(t *testing.T) {
		t.Setenv("CV_224_PRIVATE_REPLY", "the live private reply")
		err := diagnosticFixture(t, `printf 'gh: comment rejected (HTTP 502): %s\n' "$CV_224_PRIVATE_REPLY" >&2
exit 1
`, config.Proxy{})
		live, loadErr := LoadPrivacy(context.Background(), stubSource{replies: []string{"newer historical reply"}},
			taskFixture("the live private reply", nil))
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		got := live.Diagnostic(err)
		if !strings.Contains(got.String(), "HTTP 502") || got.Reason() != reasonPrivate {
			t.Fatalf("Diagnostic = %q reason=%q, want framed status with %q", got.String(), got.Reason(), reasonPrivate)
		}
		if strings.Contains(got.String(), "live private reply") {
			t.Fatalf("Diagnostic leaked the private reply: %q", got.String())
		}
	})
	t.Run("multi-line complete stderr frames on the normalized original", func(t *testing.T) {
		// The complete typed stderr is matched BEFORE folding: the private
		// reply quoted on a later line withholds the field wholesale, while
		// the framed status keeps its attribution from indices on the
		// normalized original first line.
		t.Setenv("CV_224_PRIVATE_REPLY", "the live private reply")
		err := diagnosticFixture(t, `printf 'gh: comment rejected (HTTP 502): ok\n%s\n' "$CV_224_PRIVATE_REPLY" >&2
exit 1
`, config.Proxy{})
		live, loadErr := LoadPrivacy(context.Background(), stubSource{replies: []string{"newer historical reply"}},
			taskFixture("the live private reply", nil))
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		got := live.Diagnostic(err)
		if !strings.Contains(got.String(), "HTTP 502") || got.Reason() != reasonPrivate {
			t.Fatalf("Diagnostic = %q reason=%q, want framed status with %q", got.String(), got.Reason(), reasonPrivate)
		}
		if strings.Contains(got.String(), "live private reply") {
			t.Fatalf("Diagnostic leaked the private reply: %q", got.String())
		}
	})
	t.Run("quoted transcript spanning a fold boundary still matches", func(t *testing.T) {
		// A transcript entry quoted back with a line break inside it matches
		// the complete stderr before folding, so the newline cannot hide it.
		t.Setenv("CV_224_PRIVATE_REPLY", "steer the review scope")
		err := diagnosticFixture(t, `printf 'gh: denied (HTTP 503): steer the\nreview scope please\n' >&2
exit 1
`, config.Proxy{})
		got := healthyEnvelope(t).Diagnostic(err)
		if got.Reason() != reasonPrivate || strings.Contains(got.String(), "steer the") {
			t.Fatalf("Diagnostic = %q reason=%q, want pre-fold transcript match", got.String(), got.Reason())
		}
	})
}

// TestDiagnosticCompleteTypedCLI pins the fresh typed path: a complete
// captured stderr is evaluated through the same field policy, an incomplete
// capture is never evaluated and falls back to fixed metadata, and a quoted
// private transcript keeps only the metadata plus the classification. All of
// it must hold while the envelope is healthy and while it is suspect
// (shutdown/cancel composition).
func TestDiagnosticCompleteTypedCLI(t *testing.T) {
	p := healthyEnvelope(t)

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
	t.Run("quoted transcript keeps metadata only", func(t *testing.T) {
		err := diagnosticFixture(t, `printf 'steer the review scope please\n' >&2
exit 1
`, config.Proxy{})
		got := p.Diagnostic(err)
		if !strings.Contains(got.String(), "stderr=complete") {
			t.Fatalf("Diagnostic = %q, want fixed metadata", got.String())
		}
		if strings.Contains(got.String(), "steer the review scope") {
			t.Fatalf("Diagnostic leaked the private transcript: %q", got.String())
		}
		if got.Reason() != reasonPrivate {
			t.Fatalf("reason = %q, want %q", got.Reason(), reasonPrivate)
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
		// The sweep judges the intact ORIGINAL: a task whose private reply
		// equals the unredacted DNS line is withheld even though the union
		// sweep would have destroyed the transcript evidence on a redacted
		// input.
		live, loadErr := LoadPrivacy(context.Background(), stubSource{},
			taskFixture("via http://proxy-user:proxy-secret@proxy.example:7890", nil))
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		withheld := live.Diagnostic(err)
		if withheld.Reason() != reasonPrivate || strings.Contains(withheld.String(), "via http") ||
			strings.Contains(withheld.String(), "proxy-secret") {
			t.Fatalf("transcript-equal reply was not withheld: %q reason=%q", withheld.String(), withheld.Reason())
		}
	})
	// The framed HTTP fallback is the gh CLI's own header shape: a Git-
	// attributed diagnostic whose stderr merely echoes such a line never
	// earns the frame, even when its detail is withheld wholesale.
	t.Run("framed status stays gh-attributed", func(t *testing.T) {
		const private = "the live private reply"
		live, loadErr := LoadPrivacy(context.Background(), stubSource{}, taskFixture(private, nil))
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		err := stubGitDiagnostic{stderr: "gh: denied (HTTP 502): " + private + "\n"}
		got := live.Diagnostic(err)
		if got.Reason() != reasonPrivate || strings.Contains(got.String(), "HTTP 502") {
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

// TestDiagnosticShutdownCancelAndLegacyContext pins the shutdown/cancel
// composition and the legacy persisted-string policy: typed cancel reasons
// always render, incomplete captures stay metadata-only even mid-shutdown,
// and stored free-form failure strings are withheld with only their
// identifiable status kept.
func TestDiagnosticShutdownCancelAndLegacyContext(t *testing.T) {
	p := healthyEnvelope(t)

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
	t.Run("cancelled envelope still renders typed metadata", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		suspect, loadErr := LoadPrivacy(ctx, stubSource{replies: []string{"hidden"}}, taskFixture("", nil))
		if suspect == nil || suspect.Text("hidden").Reason() == "" {
			t.Fatalf("suspect envelope failed to withhold: %+v", suspect)
		}
		fakeGH(t, `printf 'stale token ghp_StaleLeak\n' >&2
exit 1
`)
		client := github.New(nil)
		_, err := client.Command(context.Background(), config.Repo{Repo: "testorg/project"}, "gh")
		got := suspect.Diagnostic(err)
		if !strings.Contains(got.String(), "stderr=complete") || !strings.Contains(got.String(), "exit=1") {
			t.Fatalf("Diagnostic = %q, want fixed metadata during shutdown", got.String())
		}
		if strings.Contains(got.String(), "ghp_StaleLeak") || strings.Contains(got.String(), "stale token") {
			t.Fatalf("suspect envelope evaluated fresh evidence: %q", got.String())
		}
		if got.Reason() != reasonUnreadable {
			t.Fatalf("reason = %q, want %q", got.Reason(), reasonUnreadable)
		}
		if loadErr == nil {
			t.Fatal("suspect load must report its degraded cause")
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
	got := healthyEnvelope(t).Text("finding <b>bold</b> ping @owner ```fence```")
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
	label := Safe{text: labelPrivate, reason: reasonPrivate}
	if label.Markdown() != labelPrivate || label.String() != labelPrivate {
		t.Fatalf("withheld label mutated by rendering: %q", label.Markdown())
	}
}

// TestTextShortEntryEveryOccurrence pins the short-entry boundary rule:
// every occurrence of a short private entry is examined, so an embedded
// (non-token-bounded) first occurrence cannot mask a later whole-token
// match, while a field with only embedded occurrences stays readable.
func TestTextShortEntryEveryOccurrence(t *testing.T) {
	p, err := LoadPrivacy(context.Background(), stubSource{replies: []string{"pin run"}},
		taskFixture("", []string{"hold deploy"}))
	if err != nil {
		t.Fatal(err)
	}
	// "hold deploy" (11 runes, short entry) first appears inside a longer
	// word — rejected — and later whole-token, with adjacent retained prose
	// around both occurrences. The field must be withheld.
	quoted := "xhold deployy kept the gate closed; hold deploy again"
	if got := p.Text(quoted); got.Reason() != reasonPrivate || got.String() != labelPrivate {
		t.Fatalf("Text = %q/%q, want %q/%q", got.String(), got.Reason(), labelPrivate, reasonPrivate)
	}
	// Only an embedded occurrence: no whole-token match, the field survives.
	clean := "xhold deployy kept the gate closed"
	if got := p.Text(clean); got.Reason() != "" || got.String() != clean {
		t.Fatalf("embedded-only occurrence withheld: %q/%q", got.String(), got.Reason())
	}
	// Advancing past the entire rejected match would skip the next one.
	overlap, err := LoadPrivacy(t.Context(), stubSource{}, taskFixture("qx qx", nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := overlap.Text("aqx qx qx"); got.Reason() != reasonPrivate {
		t.Fatal("embedded match hid an overlapping whole-token transcript")
	}
	if got := overlap.Text("aqx qxq"); got.Reason() != "" {
		t.Fatal("embedded-only occurrence withheld")
	}

	// A short history entry quoted whole-token mid-field is detected too.
	if got := p.Text("attempt to pin run failed"); got.Reason() != reasonPrivate {
		t.Fatalf("short history quote reason = %q, want %q", got.Reason(), reasonPrivate)
	}
}

// TestDiagnosticFramedStatusAttribution pins the original F17 composition:
// a COMPLETE typed stderr of the shape `gh: comment rejected (HTTP 502): <task
// transcript>` keeps the literal HTTP status while withholding the private
// prose. Attribution is refused when the frame overlaps the quoted
// transcript, when the envelope is suspect (unreadable or over-cap history),
// and for incomplete sources; the clean and legacy paths are unchanged.
func TestDiagnosticFramedStatusAttribution(t *testing.T) {
	const privateReply = "confidential cutover checklist"
	p, err := LoadPrivacy(context.Background(), stubSource{replies: []string{privateReply}},
		taskFixture("", nil))
	if err != nil {
		t.Fatal(err)
	}
	framedFixture := func(stderr string) error {
		return diagnosticFixture(t, fmt.Sprintf("printf '%s\\n' >&2\nexit 1\n", stderr), config.Proxy{})
	}

	t.Run("framed status kept with transcript withheld", func(t *testing.T) {
		got := p.Diagnostic(framedFixture("gh: comment rejected (HTTP 502): " + privateReply))
		if !strings.Contains(got.String(), "(HTTP 502)") || !strings.Contains(got.String(), "stderr=complete") {
			t.Fatalf("Diagnostic = %q, want fixed metadata with the attributed status", got.String())
		}
		if got.Reason() != reasonPrivate {
			t.Fatalf("reason = %q, want %q", got.Reason(), reasonPrivate)
		}
		for _, leaked := range []string{privateReply, "cutover", "comment rejected"} {
			if strings.Contains(got.String(), leaked) {
				t.Fatalf("Diagnostic leaked %q: %q", leaked, got.String())
			}
		}
	})
	t.Run("frame inside the quoted transcript is refused", func(t *testing.T) {
		over, err := LoadPrivacy(context.Background(), stubSource{replies: []string{
			"comment rejected (HTTP 503): decoy tail",
		}}, taskFixture("", nil))
		if err != nil {
			t.Fatal(err)
		}
		got := over.Diagnostic(framedFixture("gh: comment rejected (HTTP 503): decoy tail"))
		if got.Reason() != reasonPrivate {
			t.Fatalf("reason = %q, want %q", got.Reason(), reasonPrivate)
		}
		if strings.Contains(got.String(), "HTTP 503") {
			t.Fatalf("status attributed inside private evidence: %q", got.String())
		}
	})
	t.Run("unreadable history never attributes", func(t *testing.T) {
		suspect, err := LoadPrivacy(context.Background(), stubSource{err: errors.New("disk error")},
			taskFixture("", nil))
		if err == nil {
			t.Fatal("suspect load must fail closed")
		}
		got := suspect.Diagnostic(framedFixture("gh: comment rejected (HTTP 502): " + privateReply))
		if got.Reason() != reasonUnreadable || strings.Contains(got.String(), "HTTP 502") {
			t.Fatalf("Diagnostic = %q/%q, want metadata only", got.String(), got.Reason())
		}
	})
	t.Run("over-cap history never attributes", func(t *testing.T) {
		replies := make([]string, maxHistoryReplies+1)
		for i := range replies {
			replies[i] = fmt.Sprintf("bulk history reply %d", i)
		}
		capped, err := LoadPrivacy(context.Background(), stubSource{replies: replies}, taskFixture("", nil))
		if err == nil {
			t.Fatal("over-cap load must fail closed")
		}
		got := capped.Diagnostic(framedFixture("gh: comment rejected (HTTP 502): " + privateReply))
		if got.Reason() != reasonOverCap || strings.Contains(got.String(), "HTTP 502") {
			t.Fatalf("Diagnostic = %q/%q, want metadata only", got.String(), got.Reason())
		}
	})
	t.Run("truncated source never attributes", func(t *testing.T) {
		got := p.Diagnostic(framedFixture("gh: comment rejected (HTTP 502): " +
			privateReply + " " + strings.Repeat("x", 9000)))
		if !strings.Contains(got.String(), "stderr=truncated") || strings.Contains(got.String(), "HTTP 502") {
			t.Fatalf("Diagnostic = %q, want truncated metadata only", got.String())
		}
	})
	t.Run("frame may not cross a stderr line", func(t *testing.T) {
		got := p.Diagnostic(framedFixture("gh: comment rejected\n(HTTP 502): " + privateReply))
		if got.Reason() != reasonPrivate || strings.Contains(got.String(), "HTTP 502") {
			t.Fatal("status attributed from a synthesized frame")
		}
	})

	t.Run("unframed status stays metadata only", func(t *testing.T) {
		got := p.Diagnostic(framedFixture("gh: denied HTTP 503: " + privateReply))
		if got.Reason() != reasonPrivate || strings.Contains(got.String(), "HTTP 503") {
			t.Fatalf("Diagnostic = %q/%q, want metadata without a loose status", got.String(), got.Reason())
		}
	})
}

// TestLeadProbeTokenCoverageShapes mirrors the Lead regression probe for the
// issue #224 follow-up on a bare envelope (no transcript patterns, healthy
// sweep path): the shared credential grammar must cover punctuated, Unicode
// and chained-header shapes end to end, and no audit-local filter may be
// what saves them.
func TestLeadProbeTokenCoverageShapes(t *testing.T) {
	for _, fixture := range []struct{ input, forbidden string }{
		{"token=LOCAL!TAIL", "TAIL"},
		{"access_token=秘密値", "秘密値"},
		{"POST failed: Authorization:\nAuthorization: opaqueSecondValue", "opaqueSecondValue"},
	} {
		got := (&Privacy{}).Text(fixture.input)
		if strings.Contains(got.String(), fixture.forbidden) {
			t.Errorf("Text(%q) = %q, protected part %q still present", fixture.input, got.String(), fixture.forbidden)
		}
	}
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
