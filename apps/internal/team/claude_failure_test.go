package team

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestClaudeFailureFromLine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		line     string
		wantOK   bool
		wantSrc  claudeFailureSource
		wantText string
	}{
		{
			name:     "error result with errors list keeps list text",
			line:     `{"type":"result","is_error":true,"errors":["API error: 429"]}`,
			wantOK:   true,
			wantSrc:  claudeFailureResult,
			wantText: "API error: 429",
		},
		{
			name:     "error result falls back to result text",
			line:     `{"type":"result","is_error":true,"result":"usage limit reached"}`,
			wantOK:   true,
			wantSrc:  claudeFailureResult,
			wantText: "usage limit reached",
		},
		{
			name:     "error result without text keeps a bounded placeholder",
			line:     `{"type":"result","is_error":true}`,
			wantOK:   true,
			wantSrc:  claudeFailureResult,
			wantText: "result reported failure",
		},
		{
			name:     "successful result is never evidence even when it mentions 429",
			line:     `{"type":"result","is_error":false,"result":"checked 429 issues"}`,
			wantOK:   false,
			wantText: "",
		},
		{
			name:     "assistant text mentioning 429 is never evidence",
			line:     `{"type":"assistant","message":{"content":[{"type":"text","text":"we saw a 429 earlier"}]}}`,
			wantOK:   false,
			wantText: "",
		},
		{
			name:     "tool_result user line mentioning 429 is never evidence",
			line:     `{"type":"user","message":{"content":[{"type":"tool_result","content":"HTTP 429"}]}}`,
			wantOK:   false,
			wantText: "",
		},
		{
			name:     "top-level error event keeps error.message",
			line:     `{"type":"error","error":{"type":"rate_limit_error","message":"429 rate limited, code 1308"}}`,
			wantOK:   true,
			wantSrc:  claudeFailureErrorEvent,
			wantText: "429 rate limited, code 1308",
		},
		{
			name:     "top-level error event without a message yields no evidence",
			line:     `{"type":"error","error":{"type":"api_error"}}`,
			wantOK:   false,
			wantText: "",
		},
		{
			name:     "non-JSON line yields no evidence",
			line:     "bwrap: exit status 1",
			wantOK:   false,
			wantText: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok := claudeFailureFromLine([]byte(tc.line))
			if ok != tc.wantOK || ev.Source != tc.wantSrc || ev.Text != tc.wantText {
				t.Fatalf("claudeFailureFromLine(%s) = (%+v, %v), want (src %q text %q, %v)", tc.line, ev, ok, tc.wantSrc, tc.wantText, tc.wantOK)
			}
		})
	}
}

func TestClaudeStreamExtractorFailureEvidence(t *testing.T) {
	t.Parallel()

	t.Run("error result after a successful assistant turn is evidence", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		ex.Write([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"working"}]}}` + "\n"))
		ex.Write([]byte(`{"type":"result","is_error":true,"errors":["API error: 429, code 1308, reset 2026-01-02 03:04:05"]}` + "\n"))
		ev, ok := ex.failureEvidence()
		if !ok || ev.Source != claudeFailureResult || !strings.Contains(ev.Text, "1308") {
			t.Fatalf("failureEvidence() = (%+v, %v), want result evidence carrying 1308", ev, ok)
		}
	})

	t.Run("first error wins over a later one", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		ex.Write([]byte(`{"type":"result","is_error":true,"errors":["first failure"]}` + "\n"))
		ex.Write([]byte(`{"type":"result","is_error":true,"errors":["second failure"]}` + "\n"))
		ev, ok := ex.failureEvidence()
		if !ok || ev.Text != "first failure" {
			t.Fatalf("failureEvidence() = (%+v, %v), want first failure kept", ev, ok)
		}
	})

	t.Run("trailing partial last line without newline still counts", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		ex.Write([]byte(`{"type":"result","is_error":true,"errors":["tail cut failure"]}`))
		ev, ok := ex.failureEvidence()
		if !ok || ev.Text != "tail cut failure" {
			t.Fatalf("failureEvidence() = (%+v, %v), want trailing line recognised", ev, ok)
		}
	})

	t.Run("ordinary output never yields evidence", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		ex.Write([]byte(`{"type":"result","is_error":false,"result":"mentioned 429 in prose"}` + "\n"))
		if _, ok := ex.failureEvidence(); ok {
			t.Fatal("failureEvidence() reported evidence for a normal result")
		}
	})

	t.Run("text extraction unchanged alongside evidence", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		ex.Write([]byte(`{"type":"result","is_error":true,"result":"quota text"}` + "\n"))
		if got := ex.Text(); got != "quota text" {
			t.Fatalf("Text() = %q, want result text unchanged", got)
		}
	})
}

func TestClassifyClaudeStreamFailure(t *testing.T) {
	t.Run("stdout quota error with reset delay drives failover and retry time", func(t *testing.T) {
		now := time.Now()
		err := classifyCommandFailureWithEvidence([]string{"claude", "-p"}, []string{"claude", "-p"},
			errors.New("exit status 1"), nil,
			claudeFailureEvidence{Source: claudeFailureResult,
				Text: "API error: 429 usage limit, try again in 30m 0s"}, true, "")
		me, ok := err.(*modelCommandError)
		if !ok {
			t.Fatalf("got %T (%v), want modelCommandError", err, err)
		}
		if !me.failure.ShouldFailover() || !me.failure.Waitable() {
			t.Fatalf("failure %+v should fail over and be waitable", me.failure)
		}
		if me.failure.Kind != protocol.ModelFailureQuotaWindow || me.failure.RetryAt.Sub(now) <= 0 {
			t.Fatalf("failure %+v, want quota window with a future RetryAt", me.failure)
		}
	})

	t.Run("explicit refusal wording in the evidence keeps permanent priority", func(t *testing.T) {
		err := classifyCommandFailureWithEvidence([]string{"claude", "-p"}, []string{"claude", "-p"},
			errors.New("exit status 1"), nil,
			claudeFailureEvidence{Source: claudeFailureResult,
				Text: "error: 429 after invalid api key sk-abc123456"}, true, "")
		if _, ok := err.(*modelCommandError); ok {
			t.Fatalf("got modelCommandError (%v), want plain error for permanent refusal", err)
		}
		if !strings.Contains(err.Error(), "[redacted]") {
			t.Fatalf("cause %q leaked a credential-shaped value", err.Error())
		}
		if strings.Contains(err.Error(), "\n") || len(err.Error()) > 10*1024 {
			t.Fatalf("cause %q is not a bounded single line", err.Error())
		}
	})

	t.Run("configured CV_ secret value never survives into the cause", func(t *testing.T) {
		secret := "cv-token-value-7fa39b"
		t.Setenv("CV_REVIEW_TOKEN", secret)
		err := classifyCommandFailureWithEvidence([]string{"claude", "-p"}, []string{"claude", "-p"},
			errors.New("exit status 1"), nil,
			claudeFailureEvidence{Source: claudeFailureErrorEvent,
				Text: "upstream rejected token " + secret}, true, "")
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("cause %q leaked the configured CV_ token", err.Error())
		}
	})
}

func TestClaudeDisplayTextKeepsCredentialLabel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, sep string }{
		{"literal backslash n", "\\n"},
		{"literal backslash t", "\\t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := "API Error: 429 1308 Authorization: Bearer" + tc.sep + " SYNTHETIC123456"
			got := claudeDisplayText(reason)
			if strings.Contains(got, "SYNTHETIC123456") {
				t.Fatalf("claudeDisplayText(%q) = %q, leaked the credential value", reason, got)
			}
			if !strings.Contains(got, "Bearer") {
				t.Fatalf("claudeDisplayText(%q) = %q, lost the credential label", reason, got)
			}
			if !strings.Contains(got, "429 1308") {
				t.Fatalf("claudeDisplayText(%q) = %q, lost the failure facts", reason, got)
			}
		})
	}
}
