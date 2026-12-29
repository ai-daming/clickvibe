package protocol

import (
	"testing"
	"time"
)

func TestDetectProvider(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"claude with glm model is zhipu", []string{"claude", "-p", "--model", "glm-5.3"}, "zhipu"},
		{"claude with glm= model is zhipu", []string{"/usr/local/bin/claude", "--model=GLM-4.7"}, "zhipu"},
		{"provider zai", []string{"custom", "--provider", "zai"}, "zhipu"},
		{"provider zhipu", []string{"custom", "--provider=zhipu-ai"}, "zhipu"},
		{"provider bigmodel", []string{"custom", "--provider", "bigmodel"}, "zhipu"},
		{"codex binary is openai", []string{"/opt/bin/codex", "exec"}, "openai"},
		{"provider openai", []string{"custom", "--provider", "openai"}, "openai"},
		{"claude binary is anthropic", []string{"/usr/bin/claude", "-p", "--model", "claude-sonnet-4"}, "anthropic"},
		{"provider anthropic", []string{"custom", "--provider=anthropic"}, "anthropic"},
		{"unknown binary is generic", []string{"my-wrapper", "--foo", "bar"}, "generic"},
		{"empty argv is generic", nil, "generic"},
		{"flags after double dash ignored", []string{"claude", "--", "--model", "glm-5.3"}, "anthropic"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := DetectProvider(tc.argv); got != tc.want {
				t.Fatalf("DetectProvider(%v) = %q, want %q", tc.argv, got, tc.want)
			}
		})
	}
}

func TestModelFailureMethods(t *testing.T) {
	t.Parallel()
	cases := []struct {
		kind     ModelFailureKind
		failover bool
		waitable bool
	}{
		{ModelFailureNone, false, false},
		{ModelFailureRateLimit, true, true},
		{ModelFailureQuotaWindow, true, true},
		{ModelFailureBilling, true, false},
		{ModelFailureTransient, true, true},
		{ModelFailurePermanent, false, false},
	}
	for _, tc := range cases {
		f := ModelFailure{Kind: tc.kind}
		if f.ShouldFailover() != tc.failover {
			t.Fatalf("%q: ShouldFailover() = %v, want %v", tc.kind, f.ShouldFailover(), tc.failover)
		}
		if f.Waitable() != tc.waitable {
			t.Fatalf("%q: Waitable() = %v, want %v", tc.kind, f.Waitable(), tc.waitable)
		}
	}
}

func TestClassifyModelFailure(t *testing.T) {
	t.Parallel()
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, loc)

	t.Run("permanent auth overrides everything", func(t *testing.T) {
		t.Parallel()
		f := ClassifyModelFailure([]string{"claude", "--model", "glm-5.3"}, `HTTP 401: invalid api key {"code":"1308"}`, now)
		if f.Provider != "zhipu" || f.Kind != ModelFailurePermanent {
			t.Fatalf("got %+v, want zhipu/permanent", f)
		}
	})

	t.Run("billing classified separately from permanent", func(t *testing.T) {
		t.Parallel()
		for _, msg := range []string{
			"insufficient_quota: you exceeded your current quota",
			"billing_hard_limit_reached",
			"HTTP 402: Payment Required",
			"error: 402 insufficient balance",
			"insufficient funds",
		} {
			f := ClassifyModelFailure([]string{"codex"}, msg, now)
			if f.Kind != ModelFailureBilling {
				t.Fatalf("%q: got %+v, want billing", msg, f)
			}
			if !f.ShouldFailover() || f.Waitable() {
				t.Fatalf("%q: billing should failover and not wait", msg)
			}
		}
	})

	t.Run("zhipu 1308 quota window parses future reset", func(t *testing.T) {
		t.Parallel()
		text := `exit status 1 429: {"error":{"code":"1308","message":"已达到 5 小时的使用上限。您的限额将在 2026-12-21 12:30:00 重置。"}}`
		f := ClassifyModelFailure([]string{"claude", "-p", "--model", "glm-5.3"}, text, now)
		wantAt := time.Date(2026, 12, 21, 12, 30, 0, 0, loc)
		if f.Provider != "zhipu" || f.Kind != ModelFailureQuotaWindow || !f.RetryAt.Equal(wantAt) {
			t.Fatalf("got %+v, want zhipu/quota_window at %v", f, wantAt)
		}
	})

	t.Run("zhipu 1308 recognized under generic wrapper", func(t *testing.T) {
		t.Parallel()
		text := `{"error":{"code":"1308","message":"已达到使用上限 2026-12-21 11:00:00"}}`
		f := ClassifyModelFailure([]string{"wrapper-cli"}, text, now)
		if f.Provider != "generic" || f.Kind != ModelFailureQuotaWindow {
			t.Fatalf("got %+v, want generic/quota_window", f)
		}
		if f.RetryAt.IsZero() {
			t.Fatal("expected parsed RetryAt")
		}
	})

	t.Run("zhipu 1308 ignores past reset timestamp", func(t *testing.T) {
		t.Parallel()
		text := `{"error":{"code":"1308","message":"限额将在 2026-12-21 09:00:00 重置"}}`
		f := ClassifyModelFailure([]string{"claude", "--model", "glm-5.3"}, text, now)
		if f.Kind != ModelFailureQuotaWindow || !f.RetryAt.IsZero() {
			t.Fatalf("got %+v, want quota_window with zero RetryAt", f)
		}
	})

	t.Run("zhipu 1302 rate limit", func(t *testing.T) {
		t.Parallel()
		f := ClassifyModelFailure([]string{"wrapper"}, `{"code":"1302","message":"rate limit"}`, now)
		if f.Kind != ModelFailureRateLimit {
			t.Fatalf("got %+v, want rate_limit", f)
		}
	})

	t.Run("zhipu bare 429 from exit status", func(t *testing.T) {
		t.Parallel()
		f := ClassifyModelFailure([]string{"claude", "--model", "glm-5.3"}, "exit status 1 429: too busy", now)
		if f.Provider != "zhipu" || f.Kind != ModelFailureRateLimit {
			t.Fatalf("got %+v, want zhipu/rate_limit", f)
		}
	})

	t.Run("openai rate limit vs quota window", func(t *testing.T) {
		t.Parallel()
		short := ClassifyModelFailure([]string{"codex"}, "rate_limit_exceeded: Please try again in 30s", now)
		if short.Provider != "openai" || short.Kind != ModelFailureRateLimit || !short.RetryAt.Equal(now.Add(30*time.Second)) {
			t.Fatalf("short: got %+v", short)
		}
		long := ClassifyModelFailure([]string{"codex"}, "usage limit reached. Please try again in 1h 20m.", now)
		if long.Provider != "openai" || long.Kind != ModelFailureQuotaWindow || !long.RetryAt.Equal(now.Add(80*time.Minute)) {
			t.Fatalf("long: got %+v", long)
		}
		mins := ClassifyModelFailure([]string{"codex"}, "rate limit: try again in 2m 15s", now)
		if mins.Kind != ModelFailureRateLimit || !mins.RetryAt.Equal(now.Add(2*time.Minute+15*time.Second)) {
			t.Fatalf("mins: got %+v", mins)
		}
	})

	t.Run("anthropic rate limit and overload", func(t *testing.T) {
		t.Parallel()
		rl := ClassifyModelFailure([]string{"claude", "-p"}, `{"type":"error","error":{"type":"rate_limit_error"}}`, now)
		if rl.Provider != "anthropic" || rl.Kind != ModelFailureRateLimit {
			t.Fatalf("rl: got %+v", rl)
		}
		ov := ClassifyModelFailure([]string{"claude", "-p"}, `{"type":"error","error":{"type":"overloaded_error"}} 529`, now)
		if ov.Provider != "anthropic" || ov.Kind != ModelFailureTransient {
			t.Fatalf("ov: got %+v", ov)
		}
	})

	t.Run("generic fallback handles bare 429 and transient wording", func(t *testing.T) {
		t.Parallel()
		b := ClassifyModelFailure([]string{"custom"}, "429: slowed down", now)
		if b.Provider != "generic" || b.Kind != ModelFailureRateLimit {
			t.Fatalf("bare 429: got %+v", b)
		}
		tr := ClassifyModelFailure([]string{"custom"}, "HTTP 503: Service Unavailable", now)
		if tr.Provider != "generic" || tr.Kind != ModelFailureTransient {
			t.Fatalf("503: got %+v", tr)
		}
		// URL path containing /429 must not trigger rate limit.
		u := ClassifyModelFailure([]string{"custom"}, "see https://example.com/issues/429 for details", now)
		if u.Kind != ModelFailurePermanent {
			t.Fatalf("url 429: got %+v, want permanent", u)
		}
	})
}

func TestModelTrustEndpointRecovery(t *testing.T) {
	for msg, want := range map[string]ModelFailureKind{
		"Connection error.: self-signed certificate in certificate chain (SELF_SIGNED_CERT_IN_CHAIN)": ModelFailureTransient,
		"unable to get local issuer certificate (UNABLE_TO_GET_ISSUER_CERT_LOCALLY)":                  ModelFailureTransient,
		"HTTP 401 invalid token: self-signed certificate in certificate chain":                        ModelFailurePermanent,
		"self-signed certificate in certificate chain\nunknown fatal error":                           ModelFailurePermanent,
		"certificate has expired": ModelFailurePermanent,
	} {
		got := ClassifyModelFailure([]string{"pi", "--provider", "zai-coding-cn"}, msg, time.Now())
		if got.Kind != want {
			t.Errorf("%q got %v want %v", msg, got.Kind, want)
		}
	}
}
