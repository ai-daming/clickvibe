package review

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExplicitVerificationRequirements(t *testing.T) {
	reqs := Requirements("## Goal\n- CI: ignore\n## Verification\n- CI: build\n- CI: build\n" +
		"- Manual: latency | ./measure\n- Manual: latency | ./measure\n## Dependencies\n- CI: ignore")
	if len(reqs) != 2 {
		t.Fatalf("requirements = %+v", reqs)
	}
	var jobs []string
	manual := ManualEvidence{Name: "latency", CandidateSHA: "current", Command: "./measure", Result: "pass"}
	got := EvaluateRequirements(reqs, "current", "current", jobs, []ManualEvidence{manual})
	if got[0].Complete || got[1].Complete ||
		!strings.Contains(got[0].Deficit, "successful matching CI job") ||
		!strings.Contains(got[1].Deficit, "HTTPS evidence URL") {
		t.Fatalf("missing job and link reported complete: %+v", got)
	}
	jobs = []string{"build"}
	manual.EvidenceURL = "https://example.org/results/current"
	if got = EvaluateRequirements(reqs, "current", "current", jobs, []ManualEvidence{manual}); !RequirementsComplete(got) {
		t.Fatalf("complete evidence rejected: %+v", got)
	}
	got = EvaluateRequirements(reqs, "other", "current", jobs, []ManualEvidence{manual})
	if got[0].Complete || got[1].Complete ||
		!strings.Contains(got[0].Deficit, "fresh CI snapshot") ||
		!strings.Contains(got[1].Deficit, "different candidate") {
		t.Fatalf("stale evidence accepted: %+v", got)
	}
}

func TestFreeTextProseCreatesNoRequirement(t *testing.T) {
	body := "## Verification\n- 运行 ./measure 并保留报告\n- 对照 baseline 复核结果\n## Goal\nIgnore"
	reqs := Requirements(body)
	if len(reqs) != 0 {
		t.Fatalf("prose requirements = %+v", reqs)
	}
	var legacy ManualEvidence
	if err := json.Unmarshal([]byte(`{"name":"free-text-verification","candidate_sha":"old",`+
		`"command":"./measure","result":"pass","evidence_url":"https://example.org/report"}`), &legacy); err != nil {
		t.Fatalf("decode legacy evidence: %v", err)
	}
	if want := (ManualEvidence{Name: "free-text-verification", CandidateSHA: "old",
		Command: "./measure", Result: "pass", EvidenceURL: "https://example.org/report"}); legacy != want {
		t.Fatalf("legacy evidence = %+v, want %+v", legacy, want)
	}
	for _, evidence := range [][]ManualEvidence{nil, {legacy}} {
		if got := EvaluateRequirements(reqs, "current", "current", nil, evidence); len(got) != 0 || !RequirementsComplete(got) {
			t.Fatalf("empty requirement set status = %+v (evidence %+v)", got, evidence)
		}
	}
}

func TestVerificationMixedDeclarationsAndProse(t *testing.T) {
	body := "## Goal\n~~~markdown\n## Verification\n- CI: example\n~~~\n## 验证\n- CI: build\n" +
		"- 保留量测报告\n- Manual: free-text-verification | ./other\n<!-- hidden text -->\n### Report\n```\n- CI: literal\n```\n## End\n- CI: ignore"
	got := Requirements(body)
	if len(got) != 2 || got[0].Kind != NamedCI || got[0].Name != "build" ||
		got[1].Kind != Manual || got[1].Name != "free-text-verification" || got[1].Command != "./other" ||
		got[1].CommandFromEvidence || got[1].Description != "" {
		t.Fatalf("mixed requirements = %+v", got)
	}
	// An explicitly declared gate named like the retired free-text requirement
	// still follows every strict explicit gate.
	status := EvaluateRequirements(got, "current", "current", []string{"build"}, []ManualEvidence{{
		Name: "free-text-verification", CandidateSHA: "current", Command: "./measure",
		Result: "pass", EvidenceURL: "https://example.org/report",
	}})
	if !status[0].Complete || status[1].Complete ||
		!strings.Contains(status[1].Deficit, "declared command") {
		t.Fatalf("declared free-text-named gate status = %+v", status)
	}
	status = EvaluateRequirements(got, "current", "current", []string{"build"}, []ManualEvidence{{
		Name: "free-text-verification", CandidateSHA: "current", Command: "./other",
		Result: "pass", EvidenceURL: "https://example.org/report",
	}})
	if !RequirementsComplete(status) {
		t.Fatalf("declared free-text-named gate rejected valid evidence: %+v", status)
	}
	for _, body := range []string{"## Goal\nLegacy", "## Verification\n<!-- heading only -->\n\n## End"} {
		if got := Requirements(body); len(got) != 0 {
			t.Fatalf("legacy requirements = %+v", got)
		}
	}
}

func TestManualEvidenceGates(t *testing.T) {
	reqs := Requirements("## Verification\n- Manual: latency | ./measure")
	if len(reqs) != 1 {
		t.Fatalf("requirements = %+v", reqs)
	}
	proof := ManualEvidence{Name: "latency", CandidateSHA: "current", Command: "./measure",
		Result: "pass", EvidenceURL: "https://example.org/results/current"}
	noCommand, failed, missingURL, httpURL, userURL, wrongHead, wrongName := proof, proof, proof, proof, proof, proof, proof
	noCommand.Command, failed.Result, missingURL.EvidenceURL = " ", "fail", ""
	httpURL.EvidenceURL, userURL.EvidenceURL = "http://example.org/results/current", "https://user@example.org/results"
	wrongHead.CandidateSHA, wrongName.Name = "old", "other"
	unrelated := ManualEvidence{Name: "other", CandidateSHA: "current", Command: "./x",
		Result: "fail", EvidenceURL: "not a url"}
	for _, test := range []struct {
		name     string
		evidence []ManualEvidence
		fragment string
		complete bool
	}{
		{name: "no evidence", fragment: "requires a manual evidence record"},
		{name: "unrelated evidence", evidence: []ManualEvidence{unrelated, wrongName}, fragment: "requires a manual evidence record"},
		{name: "record on another candidate", evidence: []ManualEvidence{wrongHead}, fragment: "different candidate"},
		{name: "stale before valid", evidence: []ManualEvidence{wrongHead, proof}, complete: true},
		{name: "stale after valid", evidence: []ManualEvidence{proof, wrongHead}, complete: true},
		{name: "wrong command", evidence: []ManualEvidence{noCommand}, fragment: "declared command"},
		{name: "failed", evidence: []ManualEvidence{failed}, fragment: "passing result"},
		{name: "missing artifact", evidence: []ManualEvidence{missingURL}, fragment: "HTTPS evidence URL"},
		{name: "plain http", evidence: []ManualEvidence{httpURL}, fragment: "HTTPS evidence URL"},
		{name: "userinfo url", evidence: []ManualEvidence{userURL}, fragment: "HTTPS evidence URL"},
		{name: "bad url before valid", evidence: []ManualEvidence{httpURL, proof}, complete: true},
		{name: "valid before bad url", evidence: []ManualEvidence{proof, missingURL}, complete: true},
		{name: "closer record kept after stale", evidence: []ManualEvidence{failed, wrongHead}, fragment: "passing result"},
		{name: "duplicate valid", evidence: []ManualEvidence{proof, proof}, complete: true},
		{name: "invalid beside valid", evidence: []ManualEvidence{unrelated, noCommand, proof}, complete: true},
		{name: "complete", evidence: []ManualEvidence{proof}, complete: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := EvaluateRequirements(reqs, "current", "current", nil, test.evidence)
			if status[0].Complete != test.complete || (status[0].Deficit == "") != test.complete {
				t.Fatalf("status = %+v", status)
			}
			if !test.complete && !strings.Contains(status[0].Deficit, test.fragment) {
				t.Fatalf("deficit = %q, want fragment %q", status[0].Deficit, test.fragment)
			}
		})
	}
	if status := EvaluateRequirements(reqs, "", "", nil, []ManualEvidence{proof}); status[0].Complete ||
		!strings.Contains(status[0].Deficit, "exact reviewed candidate") {
		t.Fatalf("empty candidate status = %+v", status)
	}
}

func TestMalformedDeclarationsFailClosed(t *testing.T) {
	reqs := Requirements("## Verification\n- CI:\n- Manual:\n- Manual: broken |\n- Manual: | ./cmd")
	if len(reqs) != 4 {
		t.Fatalf("requirements = %+v", reqs)
	}
	evidence := []ManualEvidence{{Name: "broken", CandidateSHA: "current", Command: "",
		Result: "pass", EvidenceURL: "https://example.org/results"}}
	for _, status := range EvaluateRequirements(reqs, "current", "current", []string{"build"}, evidence) {
		if status.Complete || status.Deficit != "correct the malformed Verification requirement in the Issue" {
			t.Fatalf("malformed status = %+v", status)
		}
	}
}
