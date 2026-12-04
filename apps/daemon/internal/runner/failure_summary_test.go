package runner

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFailureSummaryBoundaries(t *testing.T) {
	const mask = "[REDACTED]"
	for _, tc := range []struct{ name, diagnostic, want string }{
		{"429", `429: {"code":"1302","message":"Rate limit reached for requests"}`,
			`429: {"code":"1302","message":"Rate limit reached for requests"}`},
		{"raw opaque values", "401\n X-Api-Key: \"fixture]\" tail,&more=?#\nAuthorization: Token alpha beta\nreason",
			"401 X-Api-Key: " + mask + " Authorization: " + mask + " reason"},
		{"map ordinary values", "upstream: map[Accept:[plain] X-Api-Key:[fixture-one fixture-two]]\nlater cause",
			"upstream: map[Accept:[plain] X-Api-Key:" + mask + " later cause"},
		{"map ambiguous values", "upstream: map[X-Api-Key:[one] [two]]tail three] suffix\nnext cause",
			"upstream: map[X-Api-Key:" + mask + " next cause"},
		{"empty map list", "upstream: map[X-Api-Key:[]]\nnext cause",
			"upstream: map[X-Api-Key:" + mask + " next cause"},
		{"quoted and assigned fields", `{"api_key":"abc\" token=\"inner;]","status":401} 'password'='it\'s a secret' view=wide`,
			`{"api_key":"[REDACTED]","status":401} 'password'='[REDACTED]' view=wide`},
		{"escaped bare assignment", `retry api_key=one\ two view=wide`, `retry api_key=[REDACTED] view=wide`},
		{"unterminated quoted field", `401 {"api_key":"opaque\`, `401 {"api_key":"[REDACTED]`},
		{"query separators", `https://host/path?token=opaque]?part&view=wide&api_key=&mode=read#anchor`,
			`https://host/path?token=[REDACTED]&view=wide&api_key=&mode=read#anchor`},
		{"opaque URL punctuation", `https://user:p'ass@host/?token='part'opaque-tail&view=wide`,
			`https://[REDACTED]@host/?token=[REDACTED]&view=wide`},
		{"non-query assignment", `status api_key=value?view=wide`, `status api_key=[REDACTED]?view=wide`},
		{"fallback overlaps", `429: Bearer ghp_fixture; https://user:ghs_fixture@host/?token=ghs_other&view=wide`,
			`429: Bearer [REDACTED]; https://[REDACTED]@host/?token=[REDACTED]&view=wide`},
		{"named span larger than fallback", `error password=https://user:ghp_fixture@host/path?view=wide`,
			`error password=[REDACTED]?view=wide`},
		{"expiry prose", "401 Unauthorized: access token expired", "401 Unauthorized: access token expired"},
		{"inline authorization", "401 upstream: Proxy-Authorization: Digest username=abc, response=def\nretry later",
			"401 upstream: Proxy-Authorization: " + mask + " retry later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := failureSummary(tc.diagnostic); got != tc.want {
				t.Errorf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFailureSummaryLogicalLines(t *testing.T) {
	for _, sep := range []string{"\r", "\n", "\r\n", "\v", "\f", "\x1c", "\x1d", "\x1e", "\u0085", "\u2028", "\u2029"} {
		diagnostic := strings.Join([]string{"upstream", "X-Api-Key:\t", "429 Too Many Requests",
			"X-Api-Key: opaque ] suffix", "retry later", "Bearer", "ordinary diagnostic"}, sep)
		want := "upstream X-Api-Key: 429 Too Many Requests X-Api-Key: [REDACTED] retry later Bearer ordinary diagnostic"
		if got := failureSummary(diagnostic); got != want {
			t.Errorf("separator %q: summary = %q, want %q", sep, got, want)
		}
	}
}

func TestFailureSummaryRedactsBeforeRuneBound(t *testing.T) {
	prefix := strings.Repeat("界", 218)
	diagnostic := prefix + "\nX-Api-Key: " + strings.Repeat("synthetic", 100) + "\nretry now"
	want := prefix + " X-Api-Key: [REDACTED]..."
	if got := failureSummary(diagnostic); got != want || utf8.RuneCountInString(got) != 243 || !utf8.ValidString(got) {
		t.Errorf("summary = %q, want %q", got, want)
	}
}
