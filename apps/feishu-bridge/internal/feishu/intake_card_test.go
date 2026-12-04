package feishu

import (
	"encoding/json"
	"testing"
)

type plainTextJSON struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

type cardHeaderJSON struct {
	Title    plainTextJSON `json:"title"`
	Template string        `json:"template"`
}

type cardEnvelopeJSON struct {
	Schema string `json:"schema"`
	Config struct {
		UpdateMulti bool `json:"update_multi"`
	} `json:"config"`
	Header cardHeaderJSON `json:"header"`
	Body   struct {
		Elements []json.RawMessage `json:"elements"`
	} `json:"body"`
}

// joinedElements renders the body element list as comparable JSON bytes.
func joinedElements(env cardEnvelopeJSON) string {
	data, _ := json.Marshal(env.Body.Elements)
	return string(data)
}

func decodeCard(t *testing.T, card IntakeCardContent) cardEnvelopeJSON {
	t.Helper()
	var env cardEnvelopeJSON
	if err := json.Unmarshal([]byte(intakeCardJSON(card)), &env); err != nil {
		t.Fatalf("intakeCardJSON produced invalid JSON: %v", err)
	}
	if env.Schema != "2.0" {
		t.Errorf("schema = %q, want 2.0", env.Schema)
	}
	if !env.Config.UpdateMulti {
		t.Errorf("config.update_multi = false, want true")
	}
	if env.Header.Title.Tag != "plain_text" {
		t.Errorf("header title tag = %q, want plain_text", env.Header.Title.Tag)
	}
	return env
}

func TestIntakeCardHeaderPhaseTable(t *testing.T) {
	cases := []struct {
		phase    string
		title    string
		template string
	}{
		{CardPhaseIntake, "点点正在分析需求", "blue"},
		{CardPhaseRunning, "点点正在开发中", "blue"},
		{CardPhaseReviewing, "点点正在审查代码", "indigo"},
		{CardPhaseMerging, "点点正在合并 PR", "wathet"},
		{CardPhaseNeedsInput, "等待补充信息", "orange"},
		{CardPhaseReadyToMerge, "等待合并审批", "orange"},
		{CardPhaseReconcile, "需要人工核对", "red"},
		{CardPhaseMerged, "已完成并合并", "green"},
		{CardPhaseCancelled, "本轮处理结束", "grey"},
	}
	for _, tc := range cases {
		for _, finished := range []bool{false, true} {
			card := IntakeCardContent{Phase: tc.phase, Finished: finished}
			title, template := intakeCardHeader(card)
			if title != tc.title || template != tc.template {
				t.Errorf("phase %q finished=%v header = (%q, %q), want (%q, %q)",
					tc.phase, finished, title, template, tc.title, tc.template)
			}
		}
	}
}

func TestIntakeCardJSONPhaseHeaders(t *testing.T) {
	cases := []struct {
		phase    string
		title    string
		template string
	}{
		{CardPhaseIntake, "点点正在分析需求", "blue"},
		{CardPhaseRunning, "点点正在开发中", "blue"},
		{CardPhaseReviewing, "点点正在审查代码", "indigo"},
		{CardPhaseMerging, "点点正在合并 PR", "wathet"},
		{CardPhaseNeedsInput, "等待补充信息", "orange"},
		{CardPhaseReadyToMerge, "等待合并审批", "orange"},
		{CardPhaseReconcile, "需要人工核对", "red"},
		{CardPhaseMerged, "已完成并合并", "green"},
		{CardPhaseCancelled, "本轮处理结束", "grey"},
	}
	for _, tc := range cases {
		env := decodeCard(t, IntakeCardContent{
			Phase: tc.phase, Summary: []string{"总结"}, Timeline: []string{"步骤"},
		})
		if env.Header.Title.Content != tc.title {
			t.Errorf("phase %q title = %q, want %q", tc.phase, env.Header.Title.Content, tc.title)
		}
		if env.Header.Template != tc.template {
			t.Errorf("phase %q template = %q, want %q", tc.phase, env.Header.Template, tc.template)
		}
		if len(env.Body.Elements) != 2 {
			t.Errorf("phase %q body elements = %d, want summary plus progress", tc.phase, len(env.Body.Elements))
		}
	}
}

func TestIntakeCardJSONEmptyPhaseLegacyDefaults(t *testing.T) {
	cases := []struct {
		name     string
		card     IntakeCardContent
		title    string
		template string
	}{
		{"active", IntakeCardContent{}, "点点正在处理", "blue"},
		{"finished", IntakeCardContent{Finished: true}, "本轮处理结束", "grey"},
		{"finished waiting", IntakeCardContent{Finished: true, WaitingForInput: true}, "等待补充信息", "grey"},
	}
	for _, tc := range cases {
		env := decodeCard(t, tc.card)
		if env.Header.Title.Content != tc.title || env.Header.Template != tc.template {
			t.Errorf("%s: header = (%q, %q), want (%q, %q)",
				tc.name, env.Header.Title.Content, env.Header.Template, tc.title, tc.template)
		}
	}
}

func TestIntakeCardJSONUnknownPhaseLegacyDefaults(t *testing.T) {
	unknown := []string{"deploying", "MERGED", " Needs_Input ", "reconcile\n", "intake!", "\x00"}
	for _, phase := range unknown {
		cases := []struct {
			name     string
			card     IntakeCardContent
			title    string
			template string
		}{
			{"active", IntakeCardContent{Phase: phase}, "点点正在处理", "blue"},
			{"finished", IntakeCardContent{Phase: phase, Finished: true}, "本轮处理结束", "grey"},
			{"finished waiting", IntakeCardContent{Phase: phase, Finished: true, WaitingForInput: true}, "等待补充信息", "grey"},
		}
		for _, tc := range cases {
			env := decodeCard(t, tc.card)
			if env.Header.Title.Content != tc.title || env.Header.Template != tc.template {
				t.Errorf("phase %q %s: header = (%q, %q), want (%q, %q)",
					phase, tc.name, env.Header.Title.Content, env.Header.Template, tc.title, tc.template)
			}
		}
	}
}

func TestIntakeCardJSONNeedsInputBodyLayoutMatchesLegacy(t *testing.T) {
	base := IntakeCardContent{
		Summary: []string{"总结一行", "总结两行"}, Timeline: []string{"步骤一", "步骤二"},
		Result: "等待补充信息", IssueURL: "https://github.com/acme/widget/issues/7",
		Finished: true, WaitingForInput: true,
	}
	legacy := decodeCard(t, base)
	phased := decodeCard(t, IntakeCardContent{Phase: CardPhaseNeedsInput, Summary: base.Summary,
		Timeline: base.Timeline, Result: base.Result, IssueURL: base.IssueURL, Finished: true})
	legacyBody, phasedBody := joinedElements(legacy), joinedElements(phased)
	if legacyBody != phasedBody {
		t.Errorf("needs_input body differs from legacy WaitingForInput body:\nlegacy: %s\nphased: %s",
			legacyBody, phasedBody)
	}
	// The dedup against the rendered title drops the result block entirely;
	// the Issue link block remains, matching the legacy WaitingForInput card.
	if len(phased.Body.Elements) != 3 {
		t.Fatalf("needs_input body elements = %d, want link, summary, progress", len(phased.Body.Elements))
	}
	var summary struct {
		Tag  string        `json:"tag"`
		Text plainTextJSON `json:"text"`
	}
	if err := json.Unmarshal(phased.Body.Elements[1], &summary); err != nil {
		t.Fatalf("summary block is not valid JSON: %v", err)
	}
	if summary.Tag != "div" || summary.Text.Content != "总结一行\n总结两行" {
		t.Errorf("summary block = (%q, %q), want div with the summary text", summary.Tag, summary.Text.Content)
	}
	var panel struct {
		Tag      string `json:"tag"`
		Expanded bool   `json:"expanded"`
	}
	if err := json.Unmarshal(phased.Body.Elements[2], &panel); err != nil {
		t.Fatalf("progress panel is not valid JSON: %v", err)
	}
	if panel.Tag != "collapsible_panel" || panel.Expanded {
		t.Errorf("progress panel = %+v, want folded collapsible_panel", panel)
	}
}

func TestIntakeCardJSONFinishedBodyBlocks(t *testing.T) {
	card := IntakeCardContent{
		Phase: CardPhaseMerged, Finished: true,
		Result: "完成 #7 的修复", IssueURL: "https://github.com/acme/widget/issues/7",
		Timeline: []string{"步骤一"},
	}
	env := decodeCard(t, card)
	// The Issue link is prepended last, so element order is link, result, progress.
	if len(env.Body.Elements) != 3 {
		t.Fatalf("finished body elements = %d, want link, result, progress", len(env.Body.Elements))
	}
	var link struct {
		Tag     string `json:"tag"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(env.Body.Elements[0], &link); err != nil {
		t.Fatalf("issue link block is not valid JSON: %v", err)
	}
	if link.Tag != "markdown" || link.Content != "[查看 Issue](https://github.com/acme/widget/issues/7)" {
		t.Errorf("issue link = (%q, %q), want markdown link", link.Tag, link.Content)
	}
	var result struct {
		Tag  string        `json:"tag"`
		Text plainTextJSON `json:"text"`
	}
	if err := json.Unmarshal(env.Body.Elements[1], &result); err != nil {
		t.Fatalf("result block is not valid JSON: %v", err)
	}
	if result.Tag != "div" || result.Text.Content != "完成 #7 的修复" {
		t.Errorf("result block = (%q, %q), want div with issue URL stripped", result.Tag, result.Text.Content)
	}
}

func TestIntakeCardJSONFoldControlledByFinished(t *testing.T) {
	unfold := func(finished bool) bool {
		card := IntakeCardContent{Phase: CardPhaseRunning, Timeline: []string{"步骤一"}, Finished: finished}
		env := decodeCard(t, card)
		if len(env.Body.Elements) != 1 {
			t.Fatalf("active body elements = %d, want only the progress panel", len(env.Body.Elements))
		}
		var panel struct {
			Tag      string `json:"tag"`
			Expanded bool   `json:"expanded"`
		}
		if err := json.Unmarshal(env.Body.Elements[0], &panel); err != nil {
			t.Fatalf("progress panel is not valid JSON: %v", err)
		}
		if panel.Tag != "collapsible_panel" {
			t.Fatalf("body element tag = %q, want collapsible_panel", panel.Tag)
		}
		return panel.Expanded
	}
	if !unfold(false) {
		t.Errorf("active card progress panel folded, want expanded")
	}
	if unfold(true) {
		t.Errorf("finished card progress panel expanded, want folded")
	}
}
