package runner

import (
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
)

func TestParseLeadResult(t *testing.T) {
	for _, raw := range []string{
		`{"status":"done","summary":"done"}`,
		`{"status":"needs_input","question":"Which plan?","options":["a","b"]}`,
		"```json\n" + `{"status":"done","summary":"verified"}` + "\n```",
	} {
		if _, err := parseLeadResult(raw); err != nil {
			t.Errorf("valid result rejected: %q: %v", raw, err)
		}
	}
	for _, raw := range []string{
		`{"status":"done","summary":"done"} {}`,
		`{"status":"done","summary":"done","question":"still open"}`,
		`{"status":"needs_input"}`,
		`{"status":"done"}`,
		`{"status":"unknown","summary":"done"}`,
		"```json\n" + `{"status":"done","summary":"verified"}`,
	} {
		if _, err := parseLeadResult(raw); err == nil {
			t.Errorf("invalid result accepted: %q", raw)
		}
	}
}

func TestParseReviewVerdict(t *testing.T) {
	v, err := review.Parse(`{"decision":"APPROVE","baseline":"head","breakerState":"NORMAL","scopeAudit":"COMPLETE","summary":"ok"}`)
	if err != nil || v.Decision != review.Approve {
		t.Fatalf("approve: %v %+v", err, v)
	}
	invalid := []string{
		`{"decision":"APPROVE","baseline":"head","breakerState":"NORMAL","scopeAudit":"INCOMPLETE","summary":"x"}`,
		`{"decision":"APPROVE","baseline":"head","breakerState":"NORMAL","scopeAudit":"COMPLETE","summary":"x","structuredFindings":[{"severity":"CRITICAL"}]}`,
		`{"decision":"CHANGES_REQUIRED","baseline":"head","summary":"x"} {}`,
		`{"decision":"CHANGES_REQUIRED","summary":"x"}`,
	}
	for _, raw := range invalid {
		if _, err := review.Parse(raw); err == nil {
			t.Errorf("invalid review accepted: %s", raw)
		}
	}
}
