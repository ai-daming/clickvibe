package connector

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// choiceCardBinds decodes every button bind from a delivered card JSON 2.0
// document, keyed by "action\x00option" so the one-click choice buttons
// (#1065) stay distinguishable from the free-input submit button, and
// reports whether the feedback input stayed on the card.
type choiceElement struct {
	Tag       string `json:"tag"`
	Name      string `json:"name"`
	Behaviors []struct {
		Value cardBind `json:"value"`
	} `json:"behaviors"`
	Elements []choiceElement `json:"elements"`
}

func choiceCardBinds(t *testing.T, raw string) (map[string]cardBind, bool) {
	t.Helper()
	var doc struct {
		Schema string `json:"schema"`
		Config struct {
			Shared bool `json:"update_multi"`
		} `json:"config"`
		Body struct {
			Elements []choiceElement `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("card json: %v", err)
	}
	out := map[string]cardBind{}
	input := false
	var walk func(els []choiceElement)
	walk = func(els []choiceElement) {
		for _, el := range els {
			if el.Tag == "button" && len(el.Behaviors) == 1 {
				v := el.Behaviors[0].Value
				out[v.Action+"\x00"+v.Option] = v
			}
			if el.Tag == "input" && el.Name == "feedback" {
				input = true
			}
			walk(el.Elements)
		}
	}
	walk(doc.Body.Elements)
	return out, input
}

// The real-time Lead-question entry lists the explicit choices and marks the
// recommendation in the ask text, and its answer card renders each choice as
// one signed one-click button bound to the exact shown question, with the
// recommended choice marked and the free-input fallback kept.
func TestRecommendedOptionQuestionCard1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-1065",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-1065", Question: "选哪个方案？"}})
	emitted := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-1065"}
	h.notifyIssue(emitted, protocol.Comment{Role: "lead", RequestID: "q-1065", Text: "选哪个方案？",
		Options: []string{"方案A", "方案B"}, RecommendedOption: "方案B"})

	notice := waitChan(t, fake.replies)
	for _, want := range []string{"可选：", "★推荐 方案B", "方案A", "点选答复卡片或自由输入均可"} {
		if !strings.Contains(notice, want) {
			t.Fatalf("ask text missing %q: %s", want, notice)
		}
	}
	sent := waitChan(t, fake.cards)
	binds, input := choiceCardBinds(t, sent.cardRaw)
	if !input {
		t.Fatalf("choice card lost its free-input form: %s", sent.cardRaw)
	}
	for _, opt := range []string{"方案A", "方案B"} {
		b, ok := binds["reply\x00"+opt]
		if !ok {
			t.Fatalf("choice card missing one-click button for %q: %s", opt, sent.cardRaw)
		}
		if b.Action != "reply" || b.Status != "running" || b.WaitID != "q-1065" ||
			b.Project != "demo" || b.Issue != "d1" || b.Root != "om_root1" || !b.verify("card-secret") {
			t.Fatalf("option button must bind the signed shown question: %+v", b)
		}
	}
	if !strings.Contains(sent.cardRaw, "★推荐 · 方案B") {
		t.Fatalf("recommended choice not marked on the card: %s", sent.cardRaw)
	}
	if _, ok := binds["reply\x00"]; !ok {
		t.Fatalf("choice card lost the free-input reply submit button: %s", sent.cardRaw)
	}
}

// Clicking a choice submits exactly the signed option — never the editable
// form value — bound to the shown question_id and expected_wait_id; the
// ordinary reply button keeps its unbound free-form behaviour.
func TestRecommendedOptionClickBindsSignedChoice1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-1065",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-1065", Question: "选哪个方案？"}})
	emitted := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-1065"}
	h.notifyIssue(emitted, protocol.Comment{Role: "lead", RequestID: "q-1065", Text: "选哪个方案？",
		Options: []string{"方案A", "方案B"}, RecommendedOption: "方案B"})
	waitChan(t, fake.replies)
	binds, _ := choiceCardBinds(t, waitChan(t, fake.cards).cardRaw)
	rec := binds["reply\x00方案B"]

	// A bystander may never answer through the choice buttons.
	if resp := h.handleCardAction(cardEvent(t, "ev-x", "cli_card", "oc_g", "om_x", "ou_z",
		bindMap(t, rec), map[string]any{"feedback": "方案B"})); !wantToast(resp, "error", "仅原提出人") {
		t.Fatalf("bystander choice click: %+v", resp)
	}
	assertActCount(t, desk, 0)
	// A tampered choice never passes the signed credential check.
	tampered := bindMap(t, rec)
	tampered["option"] = "方案A"
	if resp := h.handleCardAction(cardEvent(t, "ev-t", "cli_card", "oc_g", "om_t", "ou_a",
		tampered, nil)); !wantToast(resp, "error", "卡片数据校验失败") {
		t.Fatalf("tampered option click: %+v", resp)
	}
	assertActCount(t, desk, 0)

	// The real click: the form value is ignored, the signed choice wins and
	// the answer binds to the exact question the card showed.
	if resp := h.handleCardAction(cardEvent(t, "ev-ok", "cli_card", "oc_g", "om_ok", "ou_a",
		bindMap(t, rec), map[string]any{"feedback": "我手写了别的"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("choice click toast: %+v", resp)
	}
	acts := waitActs(t, desk, 1)
	a := acts[0]
	if a.Action != "reply" || a.Text != "方案B" || a.ExpectedStatus != "running" ||
		a.QuestionID != "q-1065" || a.ExpectedWaitID == nil || *a.ExpectedWaitID != "q-1065" ||
		a.Source != "feishu" || a.Actor != "feishu:ou_a" || a.RequestID != "card-ev-ok" {
		t.Fatalf("choice action = %+v, want reply 方案B bound to q-1065", a)
	}
	// A repeated delivery of the same click never acts twice.
	if resp := h.handleCardAction(cardEvent(t, "ev-ok", "cli_card", "oc_g", "om_ok", "ou_a",
		bindMap(t, rec), nil)); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("duplicate choice click: %+v", resp)
	}
	assertActCount(t, desk, 1)
}

// An old question's choice button stays bound to the question the card
// showed: after the live question was replaced the click still carries the
// shown question_id/expected_wait_id credential, which the Server refuses —
// never the replacement question's identity.
func TestRecommendedOptionClickStaleQuestion1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-old",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-old", Question: "旧问题？"}})
	emitted := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-old"}
	h.notifyIssue(emitted, protocol.Comment{Role: "lead", RequestID: "q-old", Text: "旧问题？",
		Options: []string{"方案A"}, RecommendedOption: "方案A"})
	waitChan(t, fake.replies)
	binds, _ := choiceCardBinds(t, waitChan(t, fake.cards).cardRaw)
	old := binds["reply\x00方案A"]

	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) {
		it.QuestionID = "q-new"
		it.Result = &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-new", Question: "新问题？"}
	})
	if resp := h.handleCardAction(cardEvent(t, "ev-old", "cli_card", "oc_g", "om_old", "ou_a",
		bindMap(t, old), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale choice click toast: %+v", resp)
	}
	a := waitActs(t, desk, 1)[0]
	if a.QuestionID != "q-old" || a.ExpectedWaitID == nil || *a.ExpectedWaitID != "q-old" || a.Text != "方案A" {
		t.Fatalf("stale choice must carry the shown credential q-old, got %+v", a)
	}
}

// Choices only render on the exact active question they belong to: a card
// for another question or a legacy shape without choices is unchanged, and
// the console history passthrough carries the recommendation only with its
// options.
func TestRecommendedOptionScoping1065(t *testing.T) {
	it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-live",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-live", Question: "当前问题？"}}
	if got := (questionChoices{QuestionID: "q-other", Options: []string{"X"}, Recommend: "X"}).forQuestion(it); got != nil {
		t.Fatalf("choices of another question must not render: %v", got)
	}
	if got := (questionChoices{QuestionID: "q-live"}).forQuestion(it); got != nil {
		t.Fatalf("empty choices must not render: %v", got)
	}
	if got := (questionChoices{QuestionID: "q-live", Options: []string{"X"}, Recommend: "X"}).forQuestion(it); len(got) != 1 {
		t.Fatalf("matching choices missing: %v", got)
	}
	// A needs_input (non-running) card never carries question choice buttons.
	stopped := it
	stopped.Status = "needs_input"
	if got := (questionChoices{QuestionID: "q-live", Options: []string{"X"}, Recommend: "X"}).forQuestion(stopped); got != nil {
		t.Fatalf("non-running item must not render choice buttons: %v", got)
	}

	m := commentMessages([]protocol.Comment{
		{Role: "lead", RequestID: "q1", Text: "选哪个？", Options: []string{"A ", "B"}, RecommendedOption: "B"},
		{Role: "lead", RequestID: "q2", Text: "无选项？"},
		{Role: "user", RequestID: "r1", QuestionID: "q1", Text: "B"},
	}, nil)
	if m[0].RecommendedOption != "B" || len(m[0].Options) != 2 {
		t.Fatalf("lead recommendation passthrough = %+v", m[0])
	}
	if m[1].RecommendedOption != "" || len(m[1].Options) != 0 {
		t.Fatalf("question without options must stay legacy-shaped: %+v", m[1])
	}
	if m[2].RecommendedOption != "" {
		t.Fatalf("a user answer never carries a recommendation: %+v", m[2])
	}
}
