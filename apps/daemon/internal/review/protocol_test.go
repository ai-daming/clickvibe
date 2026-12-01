package review

import (
	"strings"
	"testing"
)

func TestDoesNotAcceptContradictoryOrMultipleVerdicts(t *testing.T) {
	const pass = `{"passed":true,"baseline":"head","summary":"Verified candidate","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED"}`
	for _, raw := range []string{
		`{"passed":true,"baseline":"head","summary":"OK","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","structuredFindings":[{"severity":"CRITICAL","summary":"Test failed"}]}`,
		pass + " " + pass,
	} {
		if _, err := Parse(raw); err == nil {
			t.Fatalf("accepted invalid review verdict %s", raw)
		}
	}
	raw := "```json\n" + pass + "\n```"
	if got, err := Parse(raw); err != nil || !*got.Passed {
		t.Fatalf("parse fenced verdict: %+v %v", got, err)
	}
}

func TestLoadCompletePackagedSkill(t *testing.T) {
	protocol, err := LoadSkill("../../../../skills")
	if err != nil {
		t.Fatal(err)
	}
	for _, reference := range []string{"checklist.md", "invariant-audit.md", "report-template.md", "circuit-breaker.md"} {
		if !strings.Contains(protocol, "--- references/"+reference+" ---") {
			t.Errorf("protocol omitted %s", reference)
		}
	}
}
