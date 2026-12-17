package intakeagent

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent/protocol"
)

// Artifact.Display and Request.ArtifactFeedback are shared with the
// downstream persistence and rendering layers; their JSON contract is fixed.
func TestArtifactDisplayJSONTag(t *testing.T) {
	out, err := json.Marshal(Artifact{Name: "路径.html", ContentType: "text/html", Description: "d", Content: "c", Display: "both"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"display":"both"`) {
		t.Fatalf("display must round-trip: %s", out)
	}
	var back Artifact
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if back.Display != "both" {
		t.Fatalf("display lost: %+v", back)
	}
	quiet, err := json.Marshal(Artifact{Name: "n", ContentType: "t", Description: "d", Content: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(quiet), "display") {
		t.Fatalf("empty display must be omitted: %s", quiet)
	}
}

func TestArtifactFeedbackRoundLimitsTools(t *testing.T) {
	req := leadTestRequest()
	req.ArtifactFeedback = "预览里缺少登录入口的标注，请补上红框。"
	req.LoadOpenIssues = func(context.Context) ([]IssueRef, error) { return nil, nil }
	req.MaterialDirectory = []string{"mat_1"}
	// leadTestRequest authorizes direct/confirm: without the feedback gate,
	// create_issue would go through. Every state-changing tool must fail at
	// the definition gate before any downstream effect.
	for _, test := range []struct{ name, args string }{
		{"create_issue", draftWithNoDuplicate(sampleDraft)},
		{"cancel", "{}"},
		{"resume", "{}"},
		{"pause", "{}"},
		{"propose_scope", `{"scope":"登录超时修复"}`},
		{"already_satisfied", `{"evidence":[{"path":"a","fact":"b"}]}`},
	} {
		if _, err := runNative(req, test.name, test.args, "已修正成品。"); err == nil {
			t.Fatalf("feedback round must refuse %s", test.name)
		}
	}
	// The ordinary read-only helpers stay available under their usual
	// conditions, next to attach_artifact; nothing else joins them.
	names := toolNames(intakeTools(req))
	if !slices.Equal(names, []string{"attach_artifact", "inspect_repo", "read_materials", "search_issues"}) {
		t.Fatalf("feedback round tool set = %v, want reads plus attach_artifact", names)
	}
	// Reads stay callable; only the final result must not be a read request,
	// which the feedback validation owns.
	ctx, turn := withTools(context.Background(), intakeTools(req))
	for _, test := range []struct{ name, args string }{
		{"inspect_repo", "{}"},
		{"search_issues", "{}"},
		{"read_materials", `{"material_ids":["mat_1"]}`},
		{"attach_artifact", `{"name":"标注.png","content_type":"image/png","description":"补上红框","content":"{\"boxes\":[]}"}`},
	} {
		if err := recordTool(ctx, test.name, json.RawMessage(test.args)); err != nil {
			t.Fatalf("feedback round refused %s: %v", test.name, err)
		}
	}
	if _, err := turn.result(); err != nil {
		t.Fatalf("feedback round calls lost: %v", err)
	}
	// Availability follows the ordinary conditions: without their triggers
	// the reads disappear from the correction round too.
	bare := leadTestRequest()
	bare.ArtifactFeedback = req.ArtifactFeedback
	if names := toolNames(intakeTools(bare)); !slices.Equal(names, []string{"attach_artifact", "inspect_repo"}) {
		t.Fatalf("bare feedback round tool set = %v", names)
	}
	bare.checkRepo = true
	bare.LoadOpenIssues = req.LoadOpenIssues
	if names := toolNames(intakeTools(bare)); !slices.Equal(names, []string{"attach_artifact", "search_issues"}) {
		t.Fatalf("checkRepo feedback round tool set = %v", names)
	}
}

func toolNames(defs []toolDefinition) []string {
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	slices.Sort(names)
	return names
}

func TestArtifactFeedbackValidationAcceptsOnlyCorrectionOrReply(t *testing.T) {
	req := leadTestRequest()
	req.ArtifactFeedback = "预览里缺少登录入口的标注。"
	artifact := Artifact{Name: "标注.png", ContentType: "image/png", Description: "补上登录入口红框", Content: `{"boxes":[]}`}
	for _, res := range []Result{
		{Reply: "已重新提交修正后的标注。"},
		{Artifacts: []Artifact{artifact}},
		{Reply: "说明现状。", Artifacts: []Artifact{artifact}},
	} {
		if err := validatePhaseResult(res, req); err != nil {
			t.Fatalf("feedback round rejected: %+v %v", res, err)
		}
	}
	for _, res := range []Result{
		{Intent: IntentCancel, Reply: "好的", DecisionMessageID: "m1", DecisionSenderOpenID: "u1"},
		{Intent: IntentSupplement, Reply: "改范围", ScopeRestatement: "新范围"},
		{Intent: IntentComplete, Reply: "建吧", Draft: &Draft{Title: "t", Goal: "g", AcceptanceCriteria: "a"}},
		{ScopeUnchanged: true, Reply: "说明"},
		{MaterialIDs: []string{"mat_1"}},
		{Investigate: true, Reply: "需要查"},
		{SearchIssues: true, Reply: "查一下"},
		{Draft: &Draft{Labels: []string{"clickvibe:ignore"}}, Reply: "只建单"},
		{Design: &SpecResult{}, Reply: "出方案"},
		{PreflightEvidence: []PreflightEvidence{{Path: "a", Fact: "b"}}, Reply: "r"},
	} {
		if err := validatePhaseResult(res, req); err == nil {
			t.Fatalf("feedback round must refuse: %+v", res)
		}
	}
	if err := validatePhaseResult(Result{}, req); err == nil {
		t.Fatal("an empty feedback round must fail")
	}
}

func TestArtifactFeedbackIsASystemNoteInThePrompt(t *testing.T) {
	req := leadTestRequest()
	req.ArtifactFeedback = "预览里缺少登录入口的标注。"
	req.PendingPreflight = true
	prompt := buildIntakePrompt(req, nil, protocol.Intake{})
	if !strings.Contains(prompt, "预览里缺少登录入口的标注。") {
		t.Fatal("the feedback note must reach the actual prompt")
	}
	for _, want := range []string{"系统对上一轮成品的反馈", "不是用户发言", "完整成品", "重新提交"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("feedback note misses %q", want)
		}
	}
	if !strings.Contains(prompt, "请修复登录超时并直接建单") {
		t.Fatal("the feedback round must keep the conversation turns")
	}
	if !strings.Contains(prompt, "inspect_repo") {
		t.Fatal("the feedback round must keep the ordinary read helpers")
	}
	// The ordinary authorization and scope guidance would fight the
	// correction note, so it stays out entirely.
	for _, gone := range []string{"propose_scope", "create_issue", "Clarify only what blocks agreement"} {
		if strings.Contains(prompt, gone) {
			t.Fatalf("feedback round prompt must not carry %q guidance", gone)
		}
	}
	if strings.Contains(prompt, "提交草稿") {
		t.Fatal("the correction round must not ask to submit a draft")
	}
	plain := leadTestRequest()
	plain.PendingPreflight = true
	plainPrompt := buildIntakePrompt(plain, nil, protocol.Intake{})
	if strings.Contains(plainPrompt, "上一轮成品") {
		t.Fatal("ordinary rounds must not carry the feedback note")
	}
	if !strings.Contains(plainPrompt, "提交草稿") {
		t.Fatal("ordinary preflight rounds must keep the draft guidance")
	}
}

func TestRequestArtifactFeedbackStaysInternal(t *testing.T) {
	// Request carries untagged func fields, so whole-struct marshalling is
	// not a supported operation; the tag itself is the shared contract.
	field, ok := reflect.TypeOf(Request{}).FieldByName("ArtifactFeedback")
	if !ok {
		t.Fatal("Request.ArtifactFeedback is missing")
	}
	if field.Type.Kind() != reflect.String {
		t.Fatalf("ArtifactFeedback must stay a string, got %s", field.Type.Kind())
	}
	if tag := field.Tag.Get("json"); tag != "-" {
		t.Fatalf("ArtifactFeedback json tag = %q, want %q", tag, "-")
	}
}
