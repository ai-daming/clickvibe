package runner

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestClaudeResultModelLimitTimingEvidence(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	const envelope = `Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]`
	cases := []struct {
		name string
		raw  map[string]any
		want time.Duration
	}{
		{
			name: "anchored envelope has no explicit timing",
			raw:  map[string]any{"type": "result", "is_error": true, "result": envelope},
		},
		{
			name: "arbitrary 429 has no short retry hint",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429},
		},
		{
			name: "retry_after seconds",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after": 90},
			want: 90 * time.Second,
		},
		{
			name: "retry_after_seconds string",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after_seconds": "45"},
			want: 45 * time.Second,
		},
		{
			name: "retry_after_ms",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after_ms": 2500},
			want: 2500 * time.Millisecond,
		},
		{
			name: "resets_at RFC3339",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(2 * time.Minute).Format(time.RFC3339),
			},
			want: 2 * time.Minute,
		},
		{
			name: "resets_at unix seconds",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(3 * time.Minute).Unix(),
			},
			want: 3 * time.Minute,
		},
		{
			name: "reset_at unix milliseconds",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"reset_at": now.Add(4 * time.Minute).UnixMilli(),
			},
			want: 4 * time.Minute,
		},
		{
			name: "reset RFC3339",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"reset": now.Add(5 * time.Minute).Format(time.RFC3339),
			},
			want: 5 * time.Minute,
		},
		{
			name: "conflicting hints keep the later reset",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"retry_after": 30,
				"resets_at":   now.Add(5 * time.Minute).Format(time.RFC3339),
			},
			want: 5 * time.Minute,
		},
		{
			name: "nested provider error timing",
			raw: map[string]any{
				"type": "result", "is_error": true,
				"error": map[string]any{"status": 429, "code": 1302, "retry_after_seconds": 12},
			},
			want: 12 * time.Second,
		},
		{
			name: "malformed retry_after",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after": "soon"},
		},
		{
			name: "negative retry_after",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after": -5},
		},
		{
			name: "past reset is ignored",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(-time.Minute).Format(time.RFC3339),
			},
		},
		{
			name: "long window reset is preserved",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(5 * time.Hour).Format(time.RFC3339),
			},
			want: 5 * time.Hour,
		},
		{
			name: "over window reset is ignored",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(8 * 24 * time.Hour).Format(time.RFC3339),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			limit := claudeResultModelLimitError(raw, now)
			if limit == nil {
				t.Fatal("expected typed Claude model-limit error")
			}
			var signal interface {
				error
				ReviewerRetryNotBefore() time.Time
			}
			if !errors.As(limit, &signal) {
				t.Fatalf("error %T does not implement the reviewer retry signal", limit)
			}
			got := signal.ReviewerRetryNotBefore()
			want := time.Time{}
			if tc.want != 0 {
				want = now.Add(tc.want)
			}
			if !got.Equal(want) {
				t.Fatalf("retry hint = %v, want %v", got, want)
			}
		})
	}
}

func TestClaudeResultModelLimitRequiresNativeTerminalEvidence(t *testing.T) {
	const envelope = `Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]`
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name    string
		raw     any
		wantErr bool
	}{
		{
			name: "assistant spoof",
			raw:  map[string]any{"type": "assistant", "is_error": true, "result": envelope},
		},
		{
			name: "successful result",
			raw:  map[string]any{"type": "result", "is_error": false, "result": envelope},
		},
		{
			name: "native error frame without terminal result",
			raw:  map[string]any{"type": "error", "is_error": true, "result": envelope},
		},
		{
			name: "missing type",
			raw:  map[string]any{"is_error": true, "result": envelope},
		},
		{
			name: "result without provider fields",
			raw:  map[string]any{"type": "result", "is_error": true, "result": "provider exploded"},
		},
		{
			name: "wrong business code",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1308},
		},
		{
			name: "conflicting non-rate type",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429, "error_type": "authentication_error"},
		},
		{
			name:    "malformed json",
			raw:     json.RawMessage(`{"type":"result"`),
			wantErr: false,
		},
		{
			name:    "structured rate type",
			raw:     map[string]any{"type": "result", "is_error": true, "error": "rate_limit_error"},
			wantErr: true,
		},
		{
			name:    "over-window timing still typed without hint",
			raw:     map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after_seconds": 8 * 24 * 3600},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw json.RawMessage
			switch value := tc.raw.(type) {
			case json.RawMessage:
				raw = value
			default:
				encoded, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				raw = encoded
			}
			limit := claudeResultModelLimitError(raw, now)
			if (limit != nil) != tc.wantErr {
				t.Fatalf("typed error = %v, want typed=%t", limit, tc.wantErr)
			}
		})
	}
}
