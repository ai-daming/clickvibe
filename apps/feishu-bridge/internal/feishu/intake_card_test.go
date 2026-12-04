package feishu

import (
	"encoding/json"
	"testing"
)

type plainTextJSON struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

type cardEnvelopeJSON struct {
	Schema string `json:"schema"`
	Config struct {
		UpdateMulti bool `json:"update_multi"`
	} `json:"config"`
	Header struct {
		Title    plainTextJSON `json:"title"`
		Template string        `json:"template"`
	} `json:"header"`
	Body struct {
		Elements []json.RawMessage `json:"elements"`
	} `json:"body"`
}

// decodeCard parses intakeCardJSON output, asserting envelope invariants.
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

func joinedElements(env cardEnvelopeJSON) string {
	data, _ := json.Marshal(env.Body.Elements)
	return string(data)
}

func TestIntakeCardJSONPhaseHeaders(t *testing.T) {
	cases := []struct{ phase, title, template string }{
		{"intake", "点点正在分析需求", "blue"},
		{"running", "点点正在开发中", "blue"},
		{"reviewing", "点点正在审查代码", "indigo"},
		{"merging", "点点正在合并 PR", "wathet"},
		{"needs_input", "等待补充信息", "orange"},
		{"ready_to_merge", "等待合并审批", "orange"},
		{"reconcile", "需要人工核对", "red"},
		{"merged", "已完成并合并", "green"},
		{"cancelled", "本轮处理结束", "grey"},
	}
	for _, tc := range cases {
		env := decodeCard(t, IntakeCardContent{Phase: tc.phase, Timeline: []string{"步骤一"}})
		if env.Header.Title.Content != tc.title || env.Header.Template != tc.template {
			t.Errorf("phase %q header = (%q, %q), want (%q, %q)",
				tc.phase, env.Header.Title.Content, env.Header.Template, tc.title, tc.template)
		}
		if len(env.Body.Elements) != 1 {
			t.Errorf("phase %q body elements = %d, want only the progress panel", tc.phase, len(env.Body.Elements))
		}
	}
}

func TestIntakeCardJSONFallbackHeaders(t *testing.T) {
	// Empty and unknown phases share the legacy defaults in every state.
	states := []struct {
		name              string
		finished, waiting bool
		title, template   string
	}{
		{"active", false, false, "点点正在处理", "blue"},
		{"finished", true, false, "本轮处理结束", "grey"},
		{"finished waiting", true, true, "等待补充信息", "grey"},
	}
	for _, phase := range []string{"", "deploying", "MERGED", " needs_input ", "intake!"} {
		for _, st := range states {
			env := decodeCard(t, IntakeCardContent{Phase: phase, Finished: st.finished, WaitingForInput: st.waiting})
			if env.Header.Title.Content != st.title || env.Header.Template != st.template {
				t.Errorf("phase %q %s: header = (%q, %q), want (%q, %q)",
					phase, st.name, env.Header.Title.Content, env.Header.Template, st.title, st.template)
			}
		}
	}
}

func TestIntakeCardJSONResultDedupLegacyTitle(t *testing.T) {
	const issue = "https://github.com/acme/widget/issues/7"
	cases := []struct {
		name            string
		result          string
		waiting         bool
		wantElements    int
		wantResultBlock bool
	}{
		// A result equal to the new phase title must keep its block.
		{"result equals phase title", "已完成并合并 " + issue, false, 3, true},
		// A result equal to the legacy finished title must stay dropped.
		{"result equals legacy title", "等待补充信息", true, 2, false},
	}
	for _, tc := range cases {
		legacy := IntakeCardContent{Timeline: []string{"步骤一"}, Result: tc.result,
			IssueURL: issue, Finished: true, WaitingForInput: tc.waiting}
		phased := legacy
		phased.Phase = "merged"
		legacyEnv, phasedEnv := decodeCard(t, legacy), decodeCard(t, phased)
		if legacyBody, phasedBody := joinedElements(legacyEnv), joinedElements(phasedEnv); legacyBody != phasedBody {
			t.Errorf("%s: phased body differs from legacy:\nlegacy: %s\nphased: %s", tc.name, legacyBody, phasedBody)
		}
		if len(phasedEnv.Body.Elements) != tc.wantElements {
			t.Errorf("%s: body elements = %d, want %d", tc.name, len(phasedEnv.Body.Elements), tc.wantElements)
		}
		var link struct {
			Tag     string `json:"tag"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(phasedEnv.Body.Elements[0], &link); err != nil {
			t.Fatalf("%s: first block invalid: %v", tc.name, err)
		}
		if link.Tag != "markdown" || link.Content != "[查看 Issue]("+issue+")" {
			t.Errorf("%s: first block = (%q, %q), want issue link", tc.name, link.Tag, link.Content)
		}
		if !tc.wantResultBlock {
			continue
		}
		var result struct {
			Tag  string        `json:"tag"`
			Text plainTextJSON `json:"text"`
		}
		if err := json.Unmarshal(phasedEnv.Body.Elements[1], &result); err != nil {
			t.Fatalf("%s: result block invalid: %v", tc.name, err)
		}
		if result.Tag != "div" || result.Text.Content != "已完成并合并" {
			t.Errorf("%s: result block = (%q, %q), want div with issue URL stripped", tc.name, result.Tag, result.Text.Content)
		}
	}
}

func TestIntakeCardJSONFoldFollowsFinished(t *testing.T) {
	for _, tc := range []struct {
		finished bool
		expanded bool
	}{{false, true}, {true, false}} {
		env := decodeCard(t, IntakeCardContent{Phase: "running", Timeline: []string{"步骤一"}, Finished: tc.finished})
		var panel struct {
			Expanded bool `json:"expanded"`
		}
		if err := json.Unmarshal(env.Body.Elements[0], &panel); err != nil {
			t.Fatalf("progress panel invalid: %v", err)
		}
		if panel.Expanded != tc.expanded {
			t.Errorf("finished=%v expanded = %v, want %v", tc.finished, panel.Expanded, tc.expanded)
		}
	}
}
