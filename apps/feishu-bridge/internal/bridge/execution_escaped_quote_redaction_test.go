package bridge

import (
	"strings"
	"testing"
)

// Issue #486, Lead follow-up: shell-escaped quoted values in legacy rows
// (…KEY = \"secret\" spellings — a REAL backslash before the quote) used to
// end the plain value scan at the quote itself, leaving the secret behind
// the mask. The redaction must mask the complete synthetic value with one
// scan over the literal \"…\" boundaries — never swallowing a following
// plain-quoted argument — keep the adjacent readable arguments, mask an
// unclosed (producer-clipped) value conservatively to the end of its line,
// and stay idempotent under repeated rendering (legacy replay renders the
// same text through the Bridge pass and the app render pass).

func TestRedactCredentialsShellEscapedQuotedValues(t *testing.T) {
	tests := []struct {
		in        string
		forbidden []string
		kept      []string
	}{
		{
			// The escaped closing quote is followed by the row's own plain
			// outer quote: the mask ends at the escaped delimiter and the
			// readable path after it survives.
			in:        `grep -rn "API_KEY = \"sk-live-synthetic-value-42\"" /abs/apps`,
			forbidden: []string{"sk-live-synthetic-value-42"},
			kept:      []string{"/abs/apps"},
		},
		{
			// Unicode whitespace (NBSP) after the escaped closing quote is
			// still a delimiter; the whole rune must be decoded, not one
			// UTF-8 byte.
			in:        "read password=\\\"hunter2 synthetic9\\\" apps/config.yaml keepme",
			forbidden: []string{"hunter2", "synthetic9"},
			kept:      []string{"apps/config.yaml keepme"},
		},
		{
			// A plain-quoted unrelated argument after the escaped value must
			// not be swallowed by the scan (its opening quote is not the
			// value's closing delimiter).
			in:        `read password=\"hunter2 synthetic9\" then "plain arg" keepme`,
			forbidden: []string{"hunter2", "synthetic9"},
			kept:      []string{`then "plain arg" keepme`},
		},
		{
			// Same shape with single quotes.
			in:        `read password=\"hunter2 synthetic9\" then 'plain quoted arg' keepme`,
			forbidden: []string{"hunter2", "synthetic9"},
			kept:      []string{"then 'plain quoted arg' keepme"},
		},
		{
			// Several escaped assignments in one line each mask only their
			// own value.
			in:        `compare token=\"aaa bbb\" password=\"ccc ddd\" rest`,
			forbidden: []string{"aaa bbb", "ccc ddd"},
			kept:      []string{"compare ", " rest"},
		},
		{
			// Unclosed (old producer clipped the closing quote): nothing
			// reliably identifies the end inside the line, so the rest of
			// the line is masked while the next line stays readable.
			in:        "password=\\\"hunter2 truncated-tail\napi_key = \\\"open value\\\" next line",
			forbidden: []string{"hunter2", "truncated-tail"},
			kept:      []string{"next line"},
		},
		{
			// A fold cut mid-value leaves an unclosed escaped quote on the
			// first line and a closed value on the next: each line is
			// handled by its own rule.
			in:        "api_key = \\\"foldHead-part\\napi_key = \\\"foldTail-part\\\" retained end",
			forbidden: []string{"foldHead-part"},
			kept:      []string{"retained end"},
		},
	}
	for _, tc := range tests {
		once := RedactCredentials(tc.in)
		for _, secret := range tc.forbidden {
			if strings.Contains(once, secret) {
				t.Fatalf("RedactCredentials(%q) = %q keeps %q", tc.in, once, secret)
			}
		}
		for _, want := range tc.kept {
			if !strings.Contains(once, want) {
				t.Fatalf("RedactCredentials(%q) = %q loses %q", tc.in, once, want)
			}
		}
		if twice := RedactCredentials(once); twice != once {
			t.Fatalf("repeated RedactCredentials changed %q into %q", once, twice)
		}
	}
}
