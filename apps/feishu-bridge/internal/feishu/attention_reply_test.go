package feishu

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAttentionReplyClassification(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body, reset string
		truncated   bool
		delay       time.Duration
		cardRefused bool
	}{
		{name: "operation throttle", status: 400, body: `{"code":230020}`, delay: 2 * time.Second},
		{name: "gateway throttle", status: 429, body: `{"code":99991400,"msg":"private"}`, reset: "52", delay: 52 * time.Second},
		{name: "legacy gateway throttle", status: 400, body: `{"code":99991400}`, reset: "3", delay: 3 * time.Second},
		{name: "zero reset", status: 429, body: `{"code":99991400}`, reset: "0", delay: 2 * time.Second},
		{name: "invalid reset", status: 429, body: `{"code":99991400}`, reset: "private", delay: 2 * time.Second},
		{name: "huge reset", status: 429, body: `{"code":99991400}`, reset: "18446744073709551616", delay: time.Duration(1<<63 - 1)},
		{name: "being sent", status: 400, body: `{"code":230049}`},
		{name: "bare 429", status: 429, body: `{"msg":"private"}`, reset: "52"},
		{name: "wrong throttle status", status: 429, body: `{"code":230020}`},
		{name: "status 200 with throttle code", status: 200, body: `{"code":99991400}`},
		{name: "server error with throttle code", status: 502, body: `{"code":99991400}`, reset: "52"},
		{name: "timeout status with throttle code", status: 408, body: `{"code":230020}`, reset: "52"},
		{name: "server error with card code", status: 503, body: `{"code":230099}`},
		{name: "malformed", status: 400, body: `{"code":230020,"msg":"private"`},
		{name: "truncated", status: 429, body: `{"code":99991400}`, truncated: true},
		{name: "conflicting code", status: 400, body: `{"code":230049,"code":230020}`},
		{name: "wrong case code", status: 400, body: `{"Code":230020}`},
		{name: "string code", status: 400, body: `{"code":"230099"}`},
		{name: "unknown bad request", status: 400, body: `{"code":123,"msg":"private"}`},
		{name: "scope denied", status: 403, body: `{"code":99991672}`},
		{name: "unexpected refusal status", status: 404, body: `{"code":230099}`},
		{name: "invalid request", status: 400, body: `{"code":230001}`, cardRefused: true},
		{name: "content length", status: 400, body: `{"code":230025}`, cardRefused: true},
		{name: "card content", status: 400, body: `{"code":230099,"msg":"private"}`, cardRefused: true},
		{name: "semantic card refusal", status: 200, body: `{"code":230099}`, cardRefused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, card := range []bool{true, false} {
				client := new(Client)
				receipt, err := client.attentionReplyAck("attention test", exchangeResult{
					status: tc.status, body: []byte(tc.body), truncated: tc.truncated, rateLimitReset: tc.reset,
				}, card)
				var throttled *AttentionReplyThrottled
				if err == nil || receipt != (SentMessage{}) || errors.As(err, &throttled) != (tc.delay > 0) ||
					(throttled != nil && throttled.Delay != tc.delay) ||
					errors.Is(err, ErrAttentionCardRefused) != (card && tc.cardRefused) {
					t.Fatalf("card=%t receipt=%+v err=%v throttle=%+v", card, receipt, err, throttled)
				}
				if strings.Contains(err.Error(), "private") || strings.ContainsAny(err.Error(), "\r\n") {
					t.Fatalf("unredacted error: %q", err)
				}
			}
		})
	}
}
