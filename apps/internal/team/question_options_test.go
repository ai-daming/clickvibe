package team

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// cv_needs_input carries only the real answer choices the Lead supplied:
// surrounding whitespace is trimmed, blank entries are dropped, and a plain
// question or all-blank choices stay a free-form Comment with no options.
func TestNeedsInputQuestionOptions(t *testing.T) {
	cases := []struct {
		name        string
		call        string
		wantOptions []string
		wantText    string
	}{
		{
			name:        "explicit choices",
			call:        `{"name":"cv_needs_input","arguments":{"summary":"采用哪种切换方式？","options":[" 允许自动切换 ","","   ","暂不切换\n"]}}`,
			wantOptions: []string{"允许自动切换", "暂不切换"},
			wantText:    "采用哪种切换方式？",
		},
		{
			name:        "plain question",
			call:        `{"name":"cv_needs_input","arguments":{"summary":"还需要补充哪些信息？"}}`,
			wantOptions: nil,
			wantText:    "还需要补充哪些信息？",
		},
		{
			name:        "blank choices only",
			call:        `{"name":"cv_needs_input","arguments":{"summary":"说明一下期望结果？","options":["", "  ", "\t"]}}`,
			wantOptions: nil,
			wantText:    "说明一下期望结果？",
		},
		{
			name:        "empty choices",
			call:        `{"name":"cv_needs_input","arguments":{"summary":"自由说明即可？","options":[]}}`,
			wantOptions: nil,
			wantText:    "自由说明即可？",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, bin, dir := parallelFixture(t)
			j := baseJob(repo)
			j.Base = headSHA(t, repo)
			j.Branch = "clickvibe/options-" + strings.ReplaceAll(tc.name, " ", "-")
			lead := fakeModelIn(t, bin, "lead", "", []string{tc.call})
			sink := &memSink{repo: repo}
			_, err := Run(context.Background(), j, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
			assertAsked(t, sink, p.Result{}, err, tc.wantText)
			if q := sink.comments[0]; !reflect.DeepEqual(q.Options, tc.wantOptions) {
				t.Fatalf("question options = %#v, want %#v", q.Options, tc.wantOptions)
			}
		})
	}
}

// An explicit question keeps the existing body-proposal behavior and still
// attaches the real options it offered.
func TestNeedsInputOptionsWithBodyProposal(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/options-proposal"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"验收标准需要修正","options":[" 采纳修正 "," 保持原文 "],"proposed_title":"修正后的验收","proposed_body":"## Acceptance Criteria\n- [ ] 修复登录超时"}}`,
	})
	sink := &memSink{repo: repo}
	_, err := Run(context.Background(), j, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected cancellation after posting the question: %v", err)
	}
	if len(sink.proposals) != 1 || len(sink.comments) != 1 {
		t.Fatalf("proposal/question not both recorded: proposals=%+v comments=%+v", sink.proposals, sink.comments)
	}
	if !strings.Contains(sink.comments[0].Text, "正文修改提案") {
		t.Fatalf("proposal text missing from question: %q", sink.comments[0].Text)
	}
	if got, want := sink.comments[0].Options, []string{"采纳修正", "保持原文"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("question options = %#v, want %#v", got, want)
	}
}

// The tool schema advertises options as an optional string array without
// requiring it for ordinary free-form questions.
func TestNeedsInputSchemaAdvertisesOptions(t *testing.T) {
	var schema map[string]any
	var description string
	for _, def := range toolsFor("lead", false, false) {
		if def.Name != "cv_needs_input" {
			continue
		}
		description = def.Description
		if err := json.Unmarshal(def.Schema, &schema); err != nil {
			t.Fatal(err)
		}
	}
	if schema == nil {
		t.Fatal("cv_needs_input schema missing")
	}
	props, _ := schema["properties"].(map[string]any)
	options, ok := props["options"].(map[string]any)
	if !ok || options["type"] != "array" {
		t.Fatalf("options schema = %#v, want optional array", props["options"])
	}
	items, _ := options["items"].(map[string]any)
	if items["type"] != "string" {
		t.Fatalf("options items = %#v, want strings", options["items"])
	}
	if req, _ := schema["required"].([]any); len(req) != 1 || req[0] != "summary" {
		t.Fatalf("required = %#v, want only summary", schema["required"])
	}
	if !strings.Contains(description, "options") {
		t.Fatalf("description does not explain options: %s", description)
	}
}
