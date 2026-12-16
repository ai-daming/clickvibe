package review

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestSubmitReviewCommand(t *testing.T) {
	for _, decision := range []string{"approve", "changes", "wait"} {
		t.Run(decision, func(t *testing.T) {
			t.Chdir(t.TempDir())
			out, err := os.CreateTemp(".", ".cv-review-decision-*.json")
			if err != nil {
				t.Fatal(err)
			}
			out.Close()
			name := filepath.Base(out.Name())
			const report = "核对了验收条件。示例中的 JSON 不影响正式结论。\n" + `{"decision":"WAIT"}`
			if err := os.WriteFile("report.md", []byte(report), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{decision, "--to", name, "--head", "abc", "--message-file", "report.md", "--brief", "结论", "--breaker", "NORMAL", "--scope-audit", "COMPLETE", "--verify", "go test 通过", "--finding", "检查边界", "--path", "app.go", "--line", "15", "--evidence", "browser", "--command", "pnpm smoke", "--result", "pass", "--url", "https://ci.example/result"}
			if decision == "changes" {
				args = append(args, "--blocking", "边界不正确")
			}
			if err := Submit(args, io.Discard); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			v, err := Parse(string(data))
			if err != nil {
				t.Fatal(err)
			}
			expected := map[string]string{"approve": Approve, "changes": ChangesRequired, "wait": Wait}
			if v.Decision != expected[decision] || v.Baseline != "abc" || v.Summary != report || v.DecisionBrief != "结论" || len(v.Verification) != 1 || len(v.ManualEvidence) != 1 || v.ManualEvidence[0].CandidateSHA != "abc" || len(v.Findings) < 1 || v.FindingLocations[0] != (FindingLocation{"app.go", 15}) {
				t.Fatalf("lost review evidence: %+v", v)
			}
			if err := Submit(args, io.Discard); err == nil {
				t.Fatal("accepted repeated submission")
			}
		})
	}
}

func TestSubmitReviewRejectsInvalidDecision(t *testing.T) {
	t.Chdir(t.TempDir())
	const name = ".cv-review-decision-123.json"
	for file, text := range map[string]string{name: "", "body.md": "report"} {
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"approve", "--message-file", "body.md", "--head", "abc", "--to", name}
	for _, extra := range [][]string{nil, {"--breaker", "NORMAL", "--scope-audit", "COMPLETE", "--critical", "未处理问题"}, {"--breaker", "NORMAL", "--scope-audit", "COMPLETE", "--blocking", "回归"}, {"--to", "../other"}, {"--path", "app.go"}, {"--message-file", "missing"}} {
		if err := Submit(append(args, extra...), io.Discard); err == nil {
			t.Fatalf("accepted invalid review: %v", extra)
		}
		if data, err := os.ReadFile(name); err != nil || len(data) != 0 {
			t.Fatalf("wrote invalid review result: %s %v", data, err)
		}
	}
}

func TestReviewApproveWithNoFindings(t *testing.T) {
	t.Chdir(t.TempDir())
	const receipt = ".cv-review-decision-456.json"
	for name, text := range map[string]string{receipt: "", "report.md": "未发现问题"} {
		if err := os.WriteFile(name, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Submit([]string{"approve", "--head", "candidate", "--message-file", "report.md", "--to", receipt, "--scope-audit", "COMPLETE", "--breaker", "NORMAL"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	v, err := Parse(string(body))
	if err != nil || v.Decision != Approve || len(v.Findings) != 0 {
		t.Fatalf("unexpected decision: %+v %v", v, err)
	}
}
