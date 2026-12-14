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
		want time.Time
	}{
		{
			name: "anchored envelope has no explicit timing",
			raw:  map[string]any{"type": "result", "is_error": true, "result": envelope},
		},
		{
			name: "retry_after seconds",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after": 90,
			},
			want: now.Add(90 * time.Second),
		},
		{
			name: "retry_after_seconds string",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after_seconds": "45",
			},
			want: now.Add(45 * time.Second),
		},
		{
			name: "retry_after_ms",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after_ms": 2500,
			},
			want: now.Add(2500 * time.Millisecond),
		},
		{
			name: "resets_at RFC3339",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(2 * time.Minute).Format(time.RFC3339),
			},
			want: now.Add(2 * time.Minute),
		},
		{
			name: "resets_at unix seconds",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(3 * time.Minute).Unix(),
			},
			want: now.Add(3 * time.Minute),
		},
		{
			name: "reset_at unix milliseconds",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"reset_at": now.Add(4 * time.Minute).UnixMilli(),
			},
			want: now.Add(4 * time.Minute),
		},
		{
			name: "reset RFC3339",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"reset": now.Add(5 * time.Minute).Format(time.RFC3339),
			},
			want: now.Add(5 * time.Minute),
		},
		{
			name: "conflicting hints keep the later reset",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"retry_after": 30,
				"resets_at":   now.Add(5 * time.Minute).Format(time.RFC3339),
			},
			want: now.Add(5 * time.Minute),
		},
		{
			name: "nested provider error timing",
			raw: map[string]any{
				"type": "result", "is_error": true,
				"error": map[string]any{"status": 429, "code": 1302, "retry_after_seconds": 12},
			},
			want: now.Add(12 * time.Second),
		},
		{
			name: "long window reset is preserved verbatim",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(5 * time.Hour).Format(time.RFC3339),
			},
			want: now.Add(5 * time.Hour),
		},
		{
			name: "over window reset is preserved for lifecycle to reject",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(8 * 24 * time.Hour).Format(time.RFC3339),
			},
			want: now.Add(8 * 24 * time.Hour),
		},
		{
			name: "expired reset leaves no hint",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at": now.Add(-time.Minute).Format(time.RFC3339),
			},
		},
		{
			name: "long relative delay is preserved verbatim",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"retry_after_seconds": 8 * 24 * 3600,
			},
			want: now.Add(8 * 24 * time.Hour),
		},
		{
			name: "longer relative delay wins over sooner absolute reset",
			raw: map[string]any{
				"type": "result", "is_error": true, "status": 429, "code": 1302,
				"resets_at":           now.Add(2 * time.Minute).Format(time.RFC3339),
				"retry_after_seconds": 8 * 24 * 3600,
			},
			want: now.Add(8 * 24 * time.Hour),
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
			if got := signal.ReviewerRetryNotBefore(); !got.Equal(tc.want) {
				t.Fatalf("retry hint = %v, want %v", got, tc.want)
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
			name: "bare 429 without business code",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429},
		},
		{
			name: "bare 1302 without status",
			raw:  map[string]any{"type": "result", "is_error": true, "code": 1302},
		},
		{
			name: "ambiguous rate-limit enum alone",
			raw:  map[string]any{"type": "result", "is_error": true, "error": "rate_limit_error"},
		},
		{
			name: "ambiguous rate-limit enum beside bare 429",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429, "error_type": "rate_limit_error"},
		},
		{
			name: "wrong business code",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1308},
		},
		{
			name: "wrong status beside correct code",
			raw:  map[string]any{"type": "result", "is_error": true, "status": 401, "code": 1302},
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
			name:    "malformed hint falls back to the human path",
			raw:     map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after": "soon"},
			wantErr: false,
		},
		{
			name:    "negative hint falls back to the human path",
			raw:     map[string]any{"type": "result", "is_error": true, "status": 429, "code": 1302, "retry_after": -5},
			wantErr: false,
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
