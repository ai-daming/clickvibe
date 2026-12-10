package review

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseFindingFormats(t *testing.T) {
	const rejected = `{"decision":"CHANGES_REQUIRED","baseline":"84ea5e1ea03b39b29ae0deb362149a92799ef5b1","summary":"REQUEST CHANGES","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED",`
	// The Review Agent reported this blocking warning under both findings fields.
	const productionFindings = `"findings":[{
		"id":"F1","severity":"WARNING","blocking":true,"confidence":10,
		"location":"web/src/components/ui/badge.tsx:1",
		"contractAnchor":"Issue #34 验收标准 1：web/src/components/ui 下 shadcn 组件下线。",
		"fact":"仍保留 8 个未使用的兼容组件","inference":"遗留组件没有下线",
		"impact":"阻塞本 PR 的验收","minimalClosure":"删除遗留组件并验证",
		"nonGoal":"无需重写 antd 页面","classification":"new-diff；first-review"
	}],"structuredFindings":[{"severity":"WARNING","summary":"F1：旧组件尚未下线"}]`
	for _, tc := range []struct {
		name   string
		fields string
		want   []string
	}{
		{"strings", `"findings":["  原样保留  ","F2"]`, []string{"  原样保留  ", "F2"}},
		{"structured production verdict", productionFindings,
			[]string{"F1 · WARNING · web/src/components/ui/badge.tsx:1 · 阻塞本 PR 的验收 · 仍保留 8 个未使用的兼容组件"}},
		{"mixed", `"findings":["F1",{"id":"F2","summary":"优先使用摘要","impact":"补充影响"},{ "confidence": 10 }]`,
			[]string{"F1", "优先使用摘要", `{"confidence":10}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(rejected + tc.fields + "}")
			if err != nil {
				t.Fatal(err)
			}
			if got.Decision != ChangesRequired || !slices.Equal(got.Findings, tc.want) {
				t.Fatalf("unexpected verdict: %+v, want findings %q", got, tc.want)
			}
		})
	}
}

func TestStructuredFindingsRetainApprovalGate(t *testing.T) {
	const approval = `{"decision":"APPROVE","baseline":"head","summary":"Verified candidate","breakerState":"NORMAL","scopeAudit":"COMPLETE","findings":`
	for _, tc := range []struct{ finding, message string }{
		{`{"severity":"cRiTiCaL","summary":"Cannot proceed"}`, "critical finding"},
		{`{"severity":"WARNING","blocking":true,"summary":"Unmet acceptance criterion"}`, "blocking finding"},
	} {
		if _, err := Parse(approval + "[" + tc.finding + "]}"); err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("expected gate to reject %s: %v", tc.finding, err)
		}
	}
	if got, err := Parse(approval + `[{"severity":"WARNING","blocking":false,"summary":"Follow-up"}]}`); err != nil || got.Decision != Approve {
		t.Fatalf("non-blocking finding prevented approval: %+v, %v", got, err)
	}
}

func TestParseFindingLocationsAlignWithLegacySummaries(t *testing.T) {
	raw := `{
		"decision":"CHANGES_REQUIRED","baseline":"head","summary":"Changes required",
		"findings":[
			"Plain finding: runner.go:1",
			{"id":"F2","severity":"WARNING","location":"internal/old.go:12","fact":"Legacy detail"},
			{"summary":"Verified anchor","path":"internal/new.go","line":42,"location":"internal/old.go:12"},
			{"summary":"No anchor","location":"internal/old.go:12-15"},
			{"summary":"Verified after missing anchor","path":"dir with spaces/a.go","line":7}
		],
		"structuredFindings":[{"severity":"WARNING","summary":"Old structured finding","blocking":true}],
		"verification":["go test ./internal/review — passed","required-ci — failed"]
	}`
	got, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	wantFindings := []string{
		"Plain finding: runner.go:1",
		"F2 · WARNING · internal/old.go:12 · Legacy detail",
		"Verified anchor",
		"No anchor",
		"Verified after missing anchor",
	}
	wantLocations := []FindingLocation{
		{}, {Path: "internal/old.go", Line: 12}, {Path: "internal/new.go", Line: 42},
		{}, {Path: "dir with spaces/a.go", Line: 7},
	}
	if !slices.Equal(got.Findings, wantFindings) || !slices.Equal(got.FindingLocations, wantLocations) {
		t.Fatalf("findings = %q, locations = %+v", got.Findings, got.FindingLocations)
	}
	if len(got.StructuredFindings) != 1 || got.StructuredFindings[0].Severity != "WARNING" ||
		got.StructuredFindings[0].Summary != "Old structured finding" || !got.StructuredFindings[0].Blocking {
		t.Fatalf("structured findings = %+v", got.StructuredFindings)
	}
	if want := []string{"go test ./internal/review — passed", "required-ci — failed"}; !slices.Equal(got.Verification, want) {
		t.Fatalf("verification = %q, want %q", got.Verification, want)
	}
}

func TestParseMalformedOptionalEvidenceDoesNotRejectVerdict(t *testing.T) {
	const approval = `{"decision":"APPROVE","baseline":"head","summary":"Verified candidate","breakerState":"NORMAL","scopeAudit":"COMPLETE",`
	for _, fields := range []string{
		`"path":"internal/a.go"`,
		`"path":null,"line":2`,
		`"path":7,"line":2`,
		`"path":"internal/a.go","line":"2"`,
		`"path":"internal/a.go","line":0`,
		`"path":"internal/a.go","line":1.5`,
		`"path":"internal/a.go","line":-1`,
		`"path":"../a.go","line":2`,
		`"location":"internal/a.go:1:2"`,
		`"location":"https://example.test/a.go:2"`,
	} {
		raw := approval + `"findings":[{"summary":"Follow-up",` + fields + `}],"verification":true}`
		got, err := Parse(raw)
		if err != nil {
			t.Fatalf("optional fields %s rejected approval: %v", fields, err)
		}
		if got.Decision != Approve || !slices.Equal(got.Findings, []string{"Follow-up"}) ||
			!slices.Equal(got.FindingLocations, []FindingLocation{{}}) || len(got.Verification) != 0 {
			t.Fatalf("optional fields %s returned %+v", fields, got)
		}
	}
	got, err := Parse(approval + `"verification":[false,"",null,{},"check — passed"]}`)
	if err != nil || !slices.Equal(got.Verification, []string{"check — passed"}) {
		t.Fatalf("mixed verification = %+v, %v", got, err)
	}
}

func TestParseRejectsInvalidFindingTypes(t *testing.T) {
	const rejected = `{"decision":"CHANGES_REQUIRED","baseline":"head","summary":"Changes required","findings":`
	for _, findings := range []string{`{"summary":"no array"}`, `"no array"`, `null`, `[10]`, `[true]`, `[null]`, `[[]]`,
		`[{"blocking":"true"}]`, `[{"summary":}]`} {
		if _, err := Parse(rejected + findings + "}"); err == nil || !strings.Contains(err.Error(), "invalid review verdict") {
			t.Errorf("expected invalid review verdict for findings %s: %v", findings, err)
		}
	}
}

func TestDoesNotAcceptContradictoryOrMultipleVerdicts(t *testing.T) {
	const pass = `{"decision":"APPROVE","baseline":"head","summary":"Verified candidate","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED"}`
	const fencedPass = "```json\n" + pass + "\n```"
	const wait = `{"decision":"WAIT","baseline":"head","summary":"Review is blocked"}`
	const fencedWait = "```json\n" + wait + "\n```"
	for _, raw := range []string{
		`{"decision":"APPROVE","baseline":"head","summary":"OK","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","structuredFindings":[{"severity":"CRITICAL","summary":"Test failed"}]}`,
		`{"decision":"APPROVE","baseline":"head","summary":"OK","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","structuredFindings":[{"severity":"WARNING","blocking":true}]}`,
		`{"decision":"MAYBE","baseline":"head","summary":"Unknown verdict"}`,
		`{"decision":"wait","baseline":"head","summary":"Invalid case"}`,
		`{"passed":false,"baseline":"head","summary":"Legacy verdict"}`,
		`{"decision":"WAIT","passed":true,"baseline":"head","summary":"Conflicting verdict"}`,
		`{"decision":"APPROVE","passed":false,"baseline":"head","summary":"Conflicting verdict","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED"}`,
		pass + " " + pass,
		"```json\n" + pass,
		"已完成独立复核。\n\n" + fencedWait + "\n\n" + fencedPass,
		wait + "\n\n" + fencedPass,
		"已完成独立复核。\n\n```json\n" + pass,
		"已完成独立复核。\n\n```json\n" + pass + " " + wait + "\n```",
		"已完成独立复核。\n\n```json\n{" + "\n```",
		"已完成独立复核。\n\n" + fencedPass + "\n\n请再核对。",
		"已完成独立复核。\n\n```json\n" + `{"decision":"APPROVE","baseline":"head","summary":"OK","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","structuredFindings":[{"severity":"WARNING","blocking":true}]}` + "\n```",
		`{"decision":"CHANGES_REQUIRED","summary":`,
	} {
		if _, err := Parse(raw); err == nil {
			t.Fatalf("accepted invalid review verdict %s", raw)
		}
	}
	for _, raw := range []string{pass, fencedPass, "已完成独立复核。以下是结构化结论。\n\n" + fencedPass} {
		if got, err := Parse(raw); err != nil || got.Decision != Approve || got.Baseline != "head" {
			t.Fatalf("parse verdict: %+v %v", got, err)
		}
	}
}

func TestParseWaitDecision(t *testing.T) {
	raw := `{"decision":"WAIT","baseline":"head","breakerState":"TRIPPED","scopeAudit":"INCOMPLETE","summary":"Runner unavailable","decisionBrief":"Restore the test environment","structuredFindings":[{"severity":"WARNING","blocking":true}]}`
	got, err := Parse(raw)
	if err != nil || got.Decision != Wait || got.DecisionBrief != "Restore the test environment" {
		t.Fatalf("parse WAIT: %+v, %v", got, err)
	}
}

func TestLoadCompletePackagedSkill(t *testing.T) {
	protocol, err := LoadSkill("")
	if err != nil {
		t.Fatal(err)
	}
	for _, reference := range []string{"checklist.md", "invariant-audit.md", "report-template.md", "circuit-breaker.md"} {
		if !strings.Contains(protocol, "--- references/"+reference+" ---") {
			t.Errorf("protocol omitted %s", reference)
		}
	}
}

func TestLoadSkillOverride(t *testing.T) {
	defaultSkill, err := LoadSkill("")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if got, err := LoadSkill(root); err != nil || got != defaultSkill {
		t.Fatalf("empty override root did not fall back to the embedded protocol: %v", err)
	}
	dir := filepath.Join(root, "clickvibe-pr-analyze")
	if err := os.MkdirAll(filepath.Join(dir, "references"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(path, []byte("# Site reviewer\nRead references/local.md twice: references/local.md.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reference := filepath.Join(dir, "references", "local.md")
	if _, err := LoadSkill(root); err == nil || !strings.Contains(err.Error(), reference) {
		t.Fatalf("missing override reference lost its path: %v", err)
	}
	if err := os.WriteFile(reference, []byte("# Site rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSkill(root)
	if err != nil || !strings.Contains(got, "# Site reviewer") || strings.Count(got, "# Site rule") != 1 {
		t.Fatalf("override not loaded as a complete protocol: %v", err)
	}
	if err := os.WriteFile(path, []byte{0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{root, path, filepath.Join(root, "missing")} {
		if _, err := LoadSkill(invalid); err == nil || !strings.Contains(err.Error(), invalid) {
			t.Errorf("invalid override %s did not report its cause: %v", invalid, err)
		}
	}
}
