package review

import (
	"testing"
)

func TestExplicitVerificationRequirements(t *testing.T) {
	reqs := Requirements("## Goal\n- CI: ignore\n## Verification\n- CI: build\n- Manual: latency | ./measure\n## Dependencies\n- CI: ignore")
	if len(reqs) != 2 {
		t.Fatalf("requirements = %+v", reqs)
	}
	var jobs []string
	manual := ManualEvidence{Name: "latency", CandidateSHA: "current", Command: "./measure", Result: "pass"}
	if got := EvaluateRequirements(reqs, "current", "current", jobs, []ManualEvidence{manual}); got[0].Complete || got[1].Complete {
		t.Fatalf("missing job and link reported complete: %+v", got)
	}
	jobs = []string{"build"}
	manual.EvidenceURL = "https://example.org/results/current"
	if got := EvaluateRequirements(reqs, "current", "current", jobs, []ManualEvidence{manual}); !RequirementsComplete(got) {
		t.Fatalf("complete evidence rejected: %+v", got)
	}
	if got := EvaluateRequirements(reqs, "other", "current", jobs, []ManualEvidence{manual}); got[0].Complete || got[1].Complete {
		t.Fatalf("stale evidence accepted: %+v", got)
	}
}
