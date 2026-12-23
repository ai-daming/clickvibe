package usage

import (
	"encoding/json"
	"testing"
)

// ParseReportedUsage keeps every JSON-object usage record verbatim —
// including the empty "{}" an API-error line carries — so the original
// report stays drillable; only a non-object raw drops to nil. The
// missing-vs-true-zero classification is Fact.State's job and never
// rewrites the raw (#645).
func TestParseReportedUsageKeepsObjectRawVerbatim(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string // "" means nil
	}{
		{"empty object stays verbatim", `{}`, `{}`},
		{"object with unprojected keys stays verbatim", `{"model":"m"}`, `{"model":"m"}`},
		{"reported object stays verbatim", `{"input_tokens":7}`, `{"input_tokens":7}`},
		{"no bytes at all stays nil", ``, ``},
		{"whitespace only stays nil", "  \n", ``},
		{"unparseable bytes drop to nil", `{not json`, ``},
		{"non-object literal drops to nil", `7`, ``},
		{"null literal drops to nil", `null`, ``},
	}
	for _, c := range cases {
		got := ParseReportedUsage(json.RawMessage(c.raw))
		if c.want == "" {
			if len(got) != 0 {
				t.Fatalf("%s: want nil, got %s", c.name, got)
			}
			continue
		}
		if string(got) != c.want {
			t.Fatalf("%s: raw diverges: want %s got %s", c.name, c.want, got)
		}
	}
}
