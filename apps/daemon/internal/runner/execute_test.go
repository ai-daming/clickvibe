package runner

import (
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"testing"
)

func TestParsePlanValid(t *testing.T) {
	raw := `{"waves":[
		{"id":"b","summary":"second","files":["a/x.go"],"depends_on":["a"]},
		{"id":"a","summary":"first","files":["a/y.go"]}
	]}`
	p, err := parsePlan(raw)
	if err != nil {
		t.Fatalf("parsePlan: %v", err)
	}
	if len(p.Waves) != 2 {
		t.Fatalf("want 2 waves, got %d", len(p.Waves))
	}
	waves, err := orderWaves(p.Waves)
	if err != nil {
		t.Fatalf("orderWaves: %v", err)
	}
	if len(waves) != 2 || waves[0][0].ID != "a" || waves[1][0].ID != "b" {
		t.Fatalf("unexpected wave order: %+v", waves)
	}
}

func TestParsePlanNeedsInput(t *testing.T) {
	raw := `{"needs_input":{"question":"Which pricing model?","options":["flat","tiered"]},"waves":[]}`
	p, err := parsePlan(raw)
	if err != nil {
		t.Fatalf("parsePlan: %v", err)
	}
	if p.NeedsInput == nil || p.NeedsInput.Question == "" {
		t.Fatal("expected needs_input question")
	}
}

func TestParsePlanRejectsUnknownField(t *testing.T) {
	raw := `{"waves":[],"bogus":1}`
	if _, err := parsePlan(raw); err == nil {
		t.Fatal("expected error for unknown field")
	}
}

func TestPlanValidateTooManyFiles(t *testing.T) {
	p := &Plan{Waves: []Subtask{{ID: "a", Files: []string{"1", "2", "3"}}}}
	if err := p.validate(); err == nil {
		t.Fatal("expected file-count error")
	}
}

func TestPlanValidateCycle(t *testing.T) {
	p := &Plan{Waves: []Subtask{
		{ID: "a", Files: []string{"x"}, DependsOn: []string{"b"}},
		{ID: "b", Files: []string{"y"}, DependsOn: []string{"a"}},
	}}
	if err := p.validate(); err == nil {
		t.Fatal("expected cycle error")
	}
}

func TestOrderWavesDeterministic(t *testing.T) {
	subs := []Subtask{
		{ID: "c", Files: []string{"3"}},
		{ID: "a", Files: []string{"1"}},
		{ID: "b", Files: []string{"2"}},
	}
	waves, err := orderWaves(subs)
	if err != nil {
		t.Fatalf("orderWaves: %v", err)
	}
	if len(waves) != 1 || len(waves[0]) != 3 {
		t.Fatalf("want single wave of 3, got %+v", waves)
	}
	if waves[0][0].ID != "a" || waves[0][1].ID != "b" || waves[0][2].ID != "c" {
		t.Fatalf("non-deterministic order: %s,%s,%s", waves[0][0].ID, waves[0][1].ID, waves[0][2].ID)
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
