package review

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestVerdictJSONSchemaContract(t *testing.T) {
	var schema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type  string   `json:"type"`
			Enum  []string `json:"enum"`
			Items *struct {
				Properties map[string]struct {
					Type string `json:"type"`
				} `json:"properties"`
			} `json:"items"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(VerdictJSONSchema), &schema); err != nil {
		t.Fatalf("VerdictJSONSchema is not valid JSON: %v", err)
	}

	if len(schema.Required) != 3 {
		t.Fatalf("required = %v, want exactly decision, baseline, summary", schema.Required)
	}
	wantRequired := map[string]bool{"decision": true, "baseline": true, "summary": true}
	for _, name := range schema.Required {
		if !wantRequired[name] {
			t.Errorf("unexpected required field %q", name)
		}
		delete(wantRequired, name)
	}
	if len(wantRequired) != 0 {
		t.Errorf("missing required fields: %v", wantRequired)
	}

	decision := schema.Properties["decision"]
	if decision.Type != "string" {
		t.Errorf("decision type = %q, want string", decision.Type)
	}
	if strings.Join(decision.Enum, ",") != strings.Join([]string{Approve, ChangesRequired, Wait}, ",") {
		t.Errorf("decision enum = %v, want [%s %s %s]", decision.Enum, Approve, ChangesRequired, Wait)
	}

	for _, name := range []string{"summary", "decisionBrief"} {
		if got := schema.Properties[name].Type; got != "string" {
			t.Errorf("%s type = %q, want natural-language string", name, got)
		}
	}
	for _, name := range []string{"verification", "manual_evidence"} {
		if got := schema.Properties[name].Type; got != "array" {
			t.Errorf("%s type = %q, want optional array", name, got)
		}
	}

	manual := schema.Properties["manual_evidence"].Items
	if manual == nil {
		t.Fatal("manual_evidence items missing")
	}
	for _, field := range []string{"candidate_sha", "evidence_url"} {
		if got, ok := manual.Properties[field]; !ok || got.Type != "string" {
			t.Errorf("manual_evidence.%s = %v, want string field", field, got)
		}
	}
}

func TestStructuredVerdictParseContract(t *testing.T) {
	multiline := "## 总体结论\n\n发现两个问题：\n\n1. 缺少并发保护\n2. 测试覆盖不足"
	t.Run("wait keeps chinese multiline markdown", func(t *testing.T) {
		raw := `{"decision":"WAIT","baseline":"abc123","summary":"## 总体结论\n\n发现两个问题：\n\n1. 缺少并发保护\n2. 测试覆盖不足"}`
		verdict, err := Parse(raw)
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if verdict.Decision != Wait || verdict.Baseline != "abc123" || verdict.Summary != multiline {
			t.Errorf("verdict = %+v, want WAIT/abc123/%q", verdict, multiline)
		}
	})
	t.Run("missing summary or baseline rejected", func(t *testing.T) {
		for _, raw := range []string{
			`{"decision":"WAIT","baseline":"abc123"}`,
			`{"decision":"WAIT","summary":"text"}`,
			`{"decision":"WAIT","baseline":"  ","summary":"text"}`,
		} {
			if _, err := Parse(raw); err == nil {
				t.Errorf("Parse(%s) accepted verdict without summary/baseline", raw)
			}
		}
	})
	t.Run("approve missing audit signals rejected", func(t *testing.T) {
		raw := `{"decision":"APPROVE","baseline":"abc123","summary":"looks good"}`
		if _, err := Parse(raw); err == nil {
			t.Error("Parse accepted APPROVE without breakerState/scopeAudit")
		}
	})
}
