package runner

import (
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
)

func TestParseLeadResult(t *testing.T) {
	for _, raw := range []string{
		`{"status":"ready","summary":"done"}`,
		`{"status":"needs_input","question":"Which plan?","options":["a","b"]}`,
		"```json\n" + `{"status":"ready","summary":"verified"}` + "\n```",
	} {
		if _, err := parseLeadResult(raw); err != nil {
			t.Errorf("valid result rejected: %q: %v", raw, err)
		}
	}
	for _, raw := range []string{
		`{"status":"ready","summary":"done"} {}`,
		`{"status":"ready","summary":"done","question":"still open"}`,
		`{"status":"needs_input"}`,
		`{"status":"ready"}`,
		`{"status":"unknown","summary":"done"}`,
		"```json\n" + `{"status":"ready","summary":"verified"}`,
	} {
		if _, err := parseLeadResult(raw); err == nil {
			t.Errorf("invalid result accepted: %q", raw)
		}
	}
}

func TestParseReviewVerdict(t *testing.T) {
	v, err := review.Parse(`{"passed":true,"baseline":"head","breakerState":"NORMAL","scopeAudit":"COMPLETE","summary":"ok"}`)
	if err != nil || !*v.Passed {
		t.Fatalf("approve: %v %+v", err, v)
	}
	invalid := []string{
		`{"passed":true,"baseline":"head","breakerState":"NORMAL","scopeAudit":"INCOMPLETE","summary":"x"}`,
		`{"passed":true,"baseline":"head","breakerState":"NORMAL","scopeAudit":"COMPLETE","summary":"x","structuredFindings":[{"severity":"CRITICAL"}]}`,
		`{"passed":false,"baseline":"head","summary":"x"} {}`,
		`{"passed":false,"summary":"x"}`,
	}
	for _, raw := range invalid {
		if _, err := review.Parse(raw); err == nil {
			t.Errorf("invalid review accepted: %s", raw)
		}
	}
}
