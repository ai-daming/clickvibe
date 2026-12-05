package runner

import (
	"encoding/json"
	"fmt"
	"net/http"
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
		// Issue #251 design reset: unquoted colon headers are ambiguous, so
		// the opaque value spans to end of line even with a diagnostic prefix
		// or a leading quote or bracket, while an empty header leaves the next
		// independent diagnostic intact.
		{"prefixed raw header", "401 upstream X-Api-Key: synthetic-head] synthetic-tail\nretry later",
			"401 upstream X-Api-Key: " + mask + " retry later"},
		{"prefixed raw header with quoted opaque tail", `401 upstream X-Api-Key: "quoted-head" opaque tail`,
			"401 upstream X-Api-Key: " + mask},
		{"prefixed raw header with leading bracket", "401 upstream X-Api-Key: [bracket-head tail",
			"401 upstream X-Api-Key: " + mask},
		{"prefixed empty header line before independent 429", "401 upstream X-Api-Key:\n429 Too Many Requests",
			"401 upstream X-Api-Key: 429 Too Many Requests"},
		{"empty header with trailing spaces", "upstream failure\nX-Api-Key:  \n429 Too Many Requests",
			"upstream failure X-Api-Key: 429 Too Many Requests"},
		// Go fmt map spellings share the same ambiguous colon-header scope.
		{"ambiguous map quote value", fmt.Sprintf("401 upstream: %v", http.Header{"X-Api-Key": {`"head] tail`}}),
			"401 upstream: map[X-Api-Key:" + mask},
		{"ambiguous map second value", fmt.Sprintf("401 upstream: %v", http.Header{"X-Api-Key": {"head]", "second"}}) + "\n429 Too Many Requests",
			"401 upstream: map[X-Api-Key:" + mask + " 429 Too Many Requests"},
		// Quoted keys and values keep their grammar boundaries, including the
		// authorization scheme that would mask to end of line unquoted.
		{"quoted key keeps grammar outside", `{"Authorization":"Bearer abc","ttl":5}`,
			`{"Authorization":"` + mask + `","ttl":5}`},
		{"quoted key bare colon value", `"token": abc,def tail`, `"token": ` + mask + `,def tail`},
		{"quoted assignment value", `retry 'api_key'='plain value' view=wide`, `retry 'api_key'='` + mask + `' view=wide`},
		{"quoted key bare auth assignment", `'Authorization'=Basic abc def`, `'Authorization'=` + mask},
		{"quoted key bare auth colon", `"Authorization": Basic abc, done`, `"Authorization": ` + mask},
		{"quoted auth assignment value", `Authorization="Bearer abc def"; retry`, `Authorization="` + mask + `"; retry`},
		// Non-query unquoted Authorization and Proxy-Authorization assignments
		// are compound values that span to end of line for every scheme; other
		// assignment keys keep the plain grammar.
		{"authorization assignment basic", "401 upstream Authorization=Basic synthetic-user:synthetic-password\nretry later",
			"401 upstream Authorization=" + mask + " retry later"},
		{"authorization assignment digest", `Authorization=Digest username="a b", uri=/x, response=hex`,
			"Authorization=" + mask},
		{"authorization assignment token", "deployment refused: 401\nAuthorization=Token beadfeedcafeexample extra",
			"deployment refused: 401 Authorization=" + mask},
		{"authorization assignment bearer", "Authorization=Bearer sk-abc def; retry", "Authorization=" + mask},
		{"proxy authorization assignment", "Proxy-Authorization=Basic cHJveHk6c2VjcmV0 extra", "Proxy-Authorization=" + mask},
		{"auth token assignment keeps grammar", "status auth_token=abc def view=wide", "status auth_token=" + mask + " def view=wide"},
		// URL query grammar preserves delimiters and neighbors: a query
		// authorization parameter never gains the opaque end-of-line rule,
		// apostrophes stay value data, and a double quote still delimits.
		{"query authorization keeps neighbors", "https://host/path?authorization=opaque&view=wide&mode=read",
			"https://host/path?authorization=" + mask + "&view=wide&mode=read"},
		{"query proxy authorization keeps neighbors", "https://host/?proxy-authorization=opaque&view=wide",
			"https://host/?proxy-authorization=" + mask + "&view=wide"},
		{"query auth apostrophe is data", `https://host/?authorization=it's&view=wide`,
			`https://host/?authorization=` + mask + `&view=wide`},
		{"query double quote delimits url", `https://host/?token=ab"cd&view=wide`,
			`https://host/?token=` + mask + `"cd&view=wide`},
		{"query neighbors preserved", "https://h/?a=1&api_key=secret&b=2", "https://h/?a=1&api_key=" + mask + "&b=2"},
		// Fallback spans union with the field spans in original coordinates.
		{"authorization assignment over github token", "401 Authorization=Basic ghp_fixture123 tail",
			"401 Authorization=" + mask},
		{"bearer fallback and prefixed header", "Bearer ghp_fixture1\n401 upstream X-Api-Key: opaque tail",
			"Bearer " + mask + " 401 upstream X-Api-Key: " + mask},
		{"url fallback overlaps query authorization", "https://user:ghs_fixture7@host/?authorization=ghs_fixture8&view=wide",
			"https://" + mask + "@host/?authorization=" + mask + "&view=wide"},
		// Unicode values redact on rune boundaries within either scope.
		{"unicode prefixed header value", "401 upstream X-Api-Key: 界界] tail", "401 upstream X-Api-Key: " + mask},
		{"unicode query value", "https://host/?token=界界&view=wide", "https://host/?token=" + mask + "&view=wide"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := failureSummary(tc.diagnostic); got != tc.want {
				t.Errorf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFailureSummaryStructuredCredentials(t *testing.T) {
	for _, tc := range []struct{ name, diagnostic, want string }{
		{"array followed by JSON field", `{"api_key":["one,two","three"],"code":429}`,
			`{"api_key":"[REDACTED]","code":429}`},
		{"escaped delimiters", `{"api_key":["a\"] {[ b\\","] c"],"code":429}`,
			`{"api_key":"[REDACTED]","code":429}`},
		{"empty authorization array", `{"Authorization":[],"code":401} retry`,
			`{"Authorization":"[REDACTED]","code":401} retry`},
		{"nested object and array", `{"client_secret":{"inner":[{"key":"} ]"}]},"code":401} retry`,
			`{"client_secret":"[REDACTED]","code":401} retry`},
		{"multiline array and separate diagnostic", "upstream {\"api_key\"\r\n:\n\t[\n" +
			`"one,two", {"key":"secret ]"}, "four"` + "\n],\n\"code\":429}\nretry later",
			`upstream {"api_key" : "[REDACTED]", "code":429} retry later`},
		{"multiline scalar", "upstream {\"api_key\":\n  \"secret\",\n\"code\":429}\nretry later",
			`upstream {"api_key": "[REDACTED]", "code":429} retry later`},
		{"unterminated array", "upstream {\"api_key\":[\"one\",\n\"two,two-suffix\"",
			`upstream {"api_key":"[REDACTED]"`},
		{"unterminated array element with escaped quote", `{"api_key":["one","two\"] two-suffix`,
			`{"api_key":"[REDACTED]"`},
		{"unmatched nested delimiter", `{"api_key":[{"key":"one"],"two-suffix"]}`,
			`{"api_key":"[REDACTED]"`},
		{"fallback inside and outside the array", `{"api_key":["Bearer ghp_inside","two"],"code":429} Bearer outside`,
			`{"api_key":"[REDACTED]","code":429} Bearer [REDACTED]`},
		{"unterminated scalar stops at hard LF", "{\"api_key\":\"secret\n{\"code\":429}",
			`{"api_key":"[REDACTED] {"code":429}`},
		{"raw LF after backslash preserves next line", "{\"api_key\":\"synthetic\\\n429 retry later",
			`{"api_key":"[REDACTED] 429 retry later`},
		{"non-line C0 keeps closing quote and code", "{\"api_key\":\"a\x00b\",\"code\":429}",
			`{"api_key":"[REDACTED]","code":429}`},
		{"non-line C0 after backslash keeps closing quote", "{\"api_key\":\"a\\\x00\",\"code\":429}",
			`{"api_key":"[REDACTED]","code":429}`},
		{"empty quoted scalar", `{"api_key":"","code":429}`, `{"api_key":"","code":429}`},
		{"literal U+0085 inside container string", "{\"api_key\":[\"pre\u0085tail\"],\"code\":429}",
			`{"api_key":"[REDACTED]","code":429}`},
		{"literal U+2028 scalar bypasses line scan", "{\"api_key\":\"pre\u2028tail\",\"code\":429}",
			`{"api_key":"[REDACTED]","code":429}`},
		{"literal U+2029 scalar bypasses line scan", "{\"api_key\":\"pre\u2029tail\",\"code\":429}",
			`{"api_key":"[REDACTED]","code":429}`},
		{"long structured secret is redacted before truncation", `{"token":["` + strings.Repeat("界", 300) + `","tail"],"code":429}`,
			`{"token":"[REDACTED]","code":429}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := failureSummary(tc.diagnostic); got != tc.want {
				t.Errorf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFailureSummaryJSONScalarUnicode(t *testing.T) {
	// Marshal emits U+0085 literally and escapes U+2028 and U+2029.
	payload, err := json.Marshal(map[string]string{"api_key": "synthetic-prefix\u0085synthetic-tail", "code": "429"})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"api_key":"[REDACTED]","code":"429"}`
	if got := failureSummary(string(payload)); got != want {
		t.Errorf("summary = %q, want %q", got, want)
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

// TestFailureSummaryPrefixedHeaderTruncation pins that a prefixed opaque
// header value is redacted before normalization and that truncation then
// cuts on rune boundaries without ever exposing the masked value.
func TestFailureSummaryPrefixedHeaderTruncation(t *testing.T) {
	prefix := strings.Repeat("界", 210)
	diagnostic := prefix + "\n401 upstream X-Api-Key: " + strings.Repeat("opaque", 100) + "\nretry now"
	want := prefix + " 401 upstream X-Api-Key: [REDA..."
	got := failureSummary(diagnostic)
	if got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if strings.Contains(got, "opaque") {
		t.Errorf("summary leaked the masked value past the truncation point: %q", got)
	}
	if utf8.RuneCountInString(got) != 243 || !utf8.ValidString(got) {
		t.Errorf("summary exceeded the bound or broke a rune: %d runes", utf8.RuneCountInString(got))
	}
}
