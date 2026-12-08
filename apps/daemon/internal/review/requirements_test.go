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

func TestFreeTextVerificationRequiresCommandEvidence(t *testing.T) {
	requirements := Requirements("## Verification\n- 运行 ./measure 并保留报告\n## Goal\nIgnore")
	if len(requirements) != 1 {
		t.Fatalf("requirements = %+v", requirements)
	}
	requirement := requirements[0]
	if requirement.Kind != Manual || !requirement.CommandFromEvidence || requirement.Command != "" ||
		requirement.Name != "free-text-verification" || requirement.Description != "- 运行 ./measure 并保留报告" {
		t.Fatalf("free-text requirement = %+v", requirement)
	}
	proof := ManualEvidence{Name: requirement.Name, CandidateSHA: "current", Command: "./measure --output report",
		Result: "pass", EvidenceURL: "https://example.org/measure/report"}
	noCommand, wrongHead, failed, missingURL, multiline := proof, proof, proof, proof, proof
	noCommand.Command, wrongHead.CandidateSHA, failed.Result, missingURL.EvidenceURL, multiline.Command =
		" ", "old", "fail", "", "./measure\n"
	for _, test := range []struct {
		name     string
		evidence []ManualEvidence
		complete bool
	}{
		{name: "name as successful CI job"},
		{name: "missing command", evidence: []ManualEvidence{noCommand}},
		{name: "wrong candidate", evidence: []ManualEvidence{wrongHead}},
		{name: "failed", evidence: []ManualEvidence{failed}},
		{name: "missing artifact", evidence: []ManualEvidence{missingURL}},
		{name: "multiline command", evidence: []ManualEvidence{multiline}},
		{name: "duplicate", evidence: []ManualEvidence{proof, proof}},
		{name: "complete", evidence: []ManualEvidence{proof}, complete: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := EvaluateRequirements(requirements, "current", "current", []string{requirement.Name}, test.evidence)
			if RequirementsComplete(status) != test.complete || (status[0].Deficit == "") != test.complete {
				t.Fatalf("status = %+v", status)
			}
		})
	}
}

func TestVerificationMixedDeclarationsAndProse(t *testing.T) {
	body := "## Goal\n~~~markdown\n## Verification\n- CI: example\n~~~\n## 验证\n- CI: build\n" +
		"- Manual: free-text-verification | ./other\n<!-- hidden text -->\n### Report\n```\n- CI: literal\n```\n## End\n- CI: ignore"
	got := Requirements(body)
	if len(got) != 3 || got[0].Name != "build" || got[1].Command != "./other" ||
		got[2].Name != "free-text-verification-2" || got[2].Description != "### Report\n- CI: literal" {
		t.Fatalf("mixed requirements = %+v", got)
	}
	for _, body := range []string{"## Goal\nLegacy", "## Verification\n<!-- heading only -->\n\n## End"} {
		if got := Requirements(body); len(got) != 0 {
			t.Fatalf("legacy requirements = %+v", got)
		}
	}
}
