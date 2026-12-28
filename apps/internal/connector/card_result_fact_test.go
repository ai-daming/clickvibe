package connector

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// cardBindValues decodes every signed button bind on a rendered card.
func cardBindValues(t *testing.T, card map[string]any) []cardBind {
	t.Helper()
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Body struct {
			Elements []struct {
				Tag       string `json:"tag"`
				Behaviors []struct {
					Value cardBind `json:"value"`
				} `json:"behaviors"`
			} `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var binds []cardBind
	for _, e := range doc.Body.Elements {
		if e.Tag == "button" && len(e.Behaviors) > 0 {
			binds = append(binds, e.Behaviors[0].Value)
		}
	}
	return binds
}

func cardHeaderTitle(t *testing.T, card map[string]any) string {
	t.Helper()
	header, _ := card["header"].(map[string]any)
	title, _ := header["title"].(map[string]any)
	content, _ := title["content"].(string)
	return content
}

func TestCardResultFactKinds(t *testing.T) {
	h := &feishuHub{secrets: []string{"card-secret"}, cfg: FeishuConfig{AppID: "app", AppSecret: "card-secret"}}
	t.Run("real_question_shows_question_and_binds_wait", func(t *testing.T) {
		item := protocol.Item{Status: "needs_input",
			Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput,
				Question: "登录失败后应跳转哪里？", WaitID: "w-1"}}
		card, ok := h.cardPayload(item, "om_root")
		if !ok {
			t.Fatal("question card missing")
		}
		if title := cardHeaderTitle(t, card); !strings.Contains(title, "需要你的答复") {
			t.Errorf("title = %q, want 答复 wording", title)
		}
		if md := cardMarkdown(t, card); !strings.Contains(md, "登录失败后应跳转哪里？") {
			t.Errorf("question text missing from card body: %s", md)
		}
		for _, b := range cardBindValues(t, card) {
			if b.WaitID != "w-1" {
				t.Errorf("button action %s bound wait %q, want w-1", b.Action, b.WaitID)
			}
			if !b.verify("card-secret") {
				t.Errorf("button action %s signature broken by wait_id", b.Action)
			}
		}
	})
	t.Run("failure_shows_facts_and_no_question", func(t *testing.T) {
		item := protocol.Item{Status: "needs_input",
			Result: &protocol.ResultFact{Kind: protocol.ResultFailed,
				Detail: "失败阶段：CI 校验；原因：测试超时", WaitID: "w-2"}}
		card, ok := h.cardPayload(item, "om_root")
		if !ok {
			t.Fatal("failure card missing")
		}
		if title := cardHeaderTitle(t, card); !strings.Contains(title, "执行失败") || strings.Contains(title, "等待你的输入") {
			t.Errorf("title = %q, want failure wording", title)
		}
		md := cardMarkdown(t, card)
		if !strings.Contains(md, "CI 校验") || !strings.Contains(md, "测试超时") {
			t.Errorf("failure facts missing: %s", md)
		}
		if strings.Contains(md, "问题：") {
			t.Errorf("failure card invented a question: %s", md)
		}
		for _, b := range cardBindValues(t, card) {
			if b.WaitID != "w-2" {
				t.Errorf("button action %s bound wait %q, want w-2", b.Action, b.WaitID)
			}
		}
	})
	t.Run("no_changes_shows_conclusion", func(t *testing.T) {
		item := protocol.Item{Status: "paused",
			Result: &protocol.ResultFact{Kind: protocol.ResultNoChanges,
				Detail: "结论：无需改动；依据：仅改了注释"}}
		card, ok := h.cardPayload(item, "om_root")
		if !ok {
			t.Fatal("no-change card missing")
		}
		if title := cardHeaderTitle(t, card); !strings.Contains(title, "无需改动") {
			t.Errorf("title = %q, want 无需改动", title)
		}
		if md := cardMarkdown(t, card); !strings.Contains(md, "仅改了注释") {
			t.Errorf("conclusion basis missing: %s", md)
		}
	})
	t.Run("unclassified_keeps_legacy_card", func(t *testing.T) {
		item := protocol.Item{Status: "paused", Detail: "历史暂停"}
		card, ok := h.cardPayload(item, "om_root")
		if !ok {
			t.Fatal("legacy card missing")
		}
		if title := cardHeaderTitle(t, card); !strings.Contains(title, "已暂停") {
			t.Errorf("title = %q, want legacy 已暂停", title)
		}
		if md := cardMarkdown(t, card); strings.Contains(md, "历史暂停") {
			t.Errorf("legacy Detail echoed: %s", md)
		}
		binds := cardBindValues(t, card)
		if len(binds) == 0 {
			t.Fatal("legacy card lost its buttons")
		}
		for _, b := range binds {
			if !cardAllowed(b.Status, b.Action) {
				t.Errorf("legacy bind %s/%s not allowed", b.Status, b.Action)
			}
			if b.WaitID != "" {
				t.Errorf("legacy bind carries wait %q, want empty", b.WaitID)
			}
		}
	})
	t.Run("needs_input_without_question_never_invents_one", func(t *testing.T) {
		item := protocol.Item{Status: "needs_input",
			Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Detail: "等待补充说明"}}
		card, ok := h.cardPayload(item, "om_root")
		if !ok {
			t.Fatal("card missing")
		}
		if md := cardMarkdown(t, card); strings.Contains(md, "问题：") {
			t.Errorf("unverified question invented: %s", md)
		}
		if binds := cardBindValues(t, card); len(binds) == 0 {
			t.Fatal("existing ops were dropped")
		}
	})
	t.Run("auto_wait_renders_no_card", func(t *testing.T) {
		now := time.Now().UTC()
		item := protocol.Item{Status: "paused", WaitKind: "checks", WaitNext: &now,
			Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Question: "自动等待不该显示为问题"}}
		if card, ok := h.cardPayload(item, "om_root"); ok {
			t.Errorf("auto wait rendered a card: %s", cardHeaderTitle(t, card))
		}
	})
	t.Run("replaced_question_binds_new_wait_id", func(t *testing.T) {
		item := protocol.Item{Status: "needs_input", QuestionID: "q-9",
			Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput,
				Question: "替换后的问题", WaitID: "w-9"}}
		card, ok := h.cardPayload(item, "om_root")
		if !ok {
			t.Fatal("card missing")
		}
		for _, b := range cardBindValues(t, card) {
			if b.WaitID != "w-9" {
				t.Errorf("button action %s bound stale wait %q, want w-9", b.Action, b.WaitID)
			}
		}
	})
	t.Run("question_id_fallback_when_result_has_no_wait", func(t *testing.T) {
		item := protocol.Item{Status: "needs_input", QuestionID: "q-3",
			Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Question: "旧卡片事实不全"}}
		card, _ := h.cardPayload(item, "om_root")
		for _, b := range cardBindValues(t, card) {
			if b.WaitID != "q-3" {
				t.Errorf("button action %s bound wait %q, want q-3", b.Action, b.WaitID)
			}
		}
	})
}

func TestParseCardActionCarriesWaitID(t *testing.T) {
	h := &feishuHub{secrets: []string{"card-secret"}, cfg: FeishuConfig{AppID: "app", AppSecret: "card-secret"}}
	item := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "1"}, Status: "needs_input",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Question: "q", WaitID: "w-1"}}
	bind := h.sign(item, "om_root", "reply")
	raw, err := json.Marshal(map[string]any{"value": bind})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	parsed, _ := parseCardAction(m["value"].(map[string]interface{}), map[string]interface{}{"feedback": "答复"})
	if parsed.WaitID != "w-1" {
		t.Errorf("parsed WaitID = %q, want w-1", parsed.WaitID)
	}
	if !parsed.verify("card-secret") {
		t.Error("parsed bind failed signature verification")
	}
}

func TestHandbackActionsDependOnFacts(t *testing.T) {
	h := &feishuHub{cfg: FeishuConfig{AppID: "app", AppSecret: "card-secret"}}
	for _, detail := range []string{"需要答复，继续执行吗？", "网络超时", "A 或 B"} {
		for _, kind := range []protocol.ResultKind{protocol.ResultFailed, protocol.ResultNeedsInput, protocol.ResultNoChanges} {
			for _, ask := range []bool{false, true} {
				if ask && kind != protocol.ResultNeedsInput {
					continue
				}
				result := &protocol.ResultFact{Kind: kind, Detail: detail}
				if ask {
					result.WaitID = "wait"
					result.Question = detail
				}
				item := protocol.Item{Status: "needs_input", Detail: detail, Result: result}
				card, ok := h.cardPayload(item, "om_root")
				if !ok {
					t.Fatal("missing handback")
				}
				raw, err := json.Marshal(card)
				if err != nil {
					t.Fatal(err)
				}
				buttons, input := cardAllBinds(t, string(raw))
				reply, ok := buttons["reply"]
				if ok != ask || input != ask || buttons["resume"].Action != "resume" {
					t.Fatalf("kind %s ask %v actions %v", kind, ask, buttons)
				}
				if ask && (reply.WaitID != result.WaitID || !reply.verify("card-secret")) {
					t.Fatal(reply)
				}
			}
		}
	}
}
