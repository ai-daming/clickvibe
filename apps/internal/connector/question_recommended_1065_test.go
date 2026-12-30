package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// choiceElement is one decoded card element: a button carries its name, its
// visible label and its signed bind; a form carries nested elements.
type choiceElement struct {
	Tag  string `json:"tag"`
	Name string `json:"name"`
	Text struct {
		Content string `json:"content"`
	} `json:"text"`
	Behaviors []struct {
		Value cardBind `json:"value"`
	} `json:"behaviors"`
	Elements []choiceElement `json:"elements"`
}

// choiceCardButtons decodes every button from a delivered card JSON 2.0
// document in render order (one-click option buttons, the primary/resume
// button, the free-input submit button), the binds keyed by
// "action\x00option" so the option buttons stay distinguishable from the
// free-input submit button, and whether the feedback input stayed on the
// card.
func choiceCardButtons(t *testing.T, raw string) ([]choiceElement, map[string]cardBind, bool) {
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
	var buttons []choiceElement
	input := false
	var walk func(els []choiceElement)
	walk = func(els []choiceElement) {
		for _, el := range els {
			if el.Tag == "button" {
				buttons = append(buttons, el)
				if len(el.Behaviors) == 1 {
					v := el.Behaviors[0].Value
					out[v.Action+"\x00"+v.Option] = v
				}
			}
			if el.Tag == "input" && el.Name == "feedback" {
				input = true
			}
			walk(el.Elements)
		}
	}
	walk(doc.Body.Elements)
	return buttons, out, input
}

func choiceCardBinds(t *testing.T, raw string) (map[string]cardBind, bool) {
	t.Helper()
	_, binds, input := choiceCardButtons(t, raw)
	return binds, input
}

// optionButtons returns the one-click choice buttons (bind.Option non-empty)
// of one card: their names, visible labels and decoded binds, in render order.
func optionButtons(t *testing.T, raw string) (names, labels []string, binds []cardBind) {
	t.Helper()
	buttons, _, _ := choiceCardButtons(t, raw)
	for _, b := range buttons {
		if len(b.Behaviors) != 1 || b.Behaviors[0].Value.Option == "" {
			continue
		}
		names = append(names, b.Name)
		labels = append(labels, b.Text.Content)
		binds = append(binds, b.Behaviors[0].Value)
	}
	return
}

// requireUniqueButtonNames asserts every button name in one card is present
// and unique: the provider rejects a card whose controls repeat a name.
func requireUniqueButtonNames(t *testing.T, raw string) {
	t.Helper()
	buttons, _, _ := choiceCardButtons(t, raw)
	seen := map[string]bool{}
	for _, b := range buttons {
		if b.Name == "" {
			t.Fatalf("button without a name: %s", raw)
		}
		if seen[b.Name] {
			t.Fatalf("duplicate button name %q in one card: %s", b.Name, raw)
		}
		seen[b.Name] = true
	}
}

// The real-time Lead-question entry lists the explicit choices and marks the
// recommendation in the ask text, and its answer card renders each choice as
// one signed one-click button bound to the exact shown question, with the
// recommended choice marked and the free-input fallback kept. Every option
// button's credential verifies and every button name is unique.
func TestRecommendedOptionQuestionCard1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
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
	requireUniqueButtonNames(t, sent.cardRaw)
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
			b.Project != "demo" || b.Issue != "d1" || b.Root != "om_root1" || b.Option != opt || !b.verify("card-secret") {
			t.Fatalf("option button must bind a verifiable signed credential for the shown question: %+v", b)
		}
	}
	names, labels, _ := optionButtons(t, sent.cardRaw)
	if len(names) != 2 || names[0] != "option_btn_0" || names[1] != "option_recommended_btn_1" {
		t.Fatalf("option button names must use the stable index and mark the recommendation: %v", names)
	}
	if labels[0] != "方案A" || labels[1] != "★推荐 · 方案B" {
		t.Fatalf("option labels = %v, want full option text and marked recommendation", labels)
	}
	if !strings.Contains(sent.cardRaw, "★推荐 · 方案B") {
		t.Fatalf("recommended choice not marked on the card: %s", sent.cardRaw)
	}
	if _, ok := binds["reply\x00"]; !ok {
		t.Fatalf("choice card lost the free-input reply submit button: %s", sent.cardRaw)
	}
}

// Long options are shown complete on their buttons (never clipped), their
// names stay unique by index, and the plain ask text lists them complete.
func TestRecommendedOptionLongChoicesReadable1065(t *testing.T) {
	long := "先把登录页面的错误提示改成用户能看懂的中文，再继续后面的工作"
	other := "保持现状，先不改动登录页面，等下一轮再决定"
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-long",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-long", Question: "怎么处理？"}})
	emitted := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-long"}
	h.notifyIssue(emitted, protocol.Comment{Role: "lead", RequestID: "q-long", Text: "怎么处理？",
		Options: []string{long, other}, RecommendedOption: long})

	notice := waitChan(t, fake.replies)
	if !strings.Contains(notice, long) || !strings.Contains(notice, other) ||
		!strings.Contains(notice, "★推荐 "+long) {
		t.Fatalf("ask text must list every option complete with its marker: %s", notice)
	}
	sent := waitChan(t, fake.cards)
	requireUniqueButtonNames(t, sent.cardRaw)
	names, labels, binds := optionButtons(t, sent.cardRaw)
	if len(names) != 2 || len(labels) != 2 {
		t.Fatalf("want 2 option buttons, got %v / %v", names, labels)
	}
	if labels[0] != "★推荐 · "+long || labels[1] != other {
		t.Fatalf("long option labels were altered: %q / %q", labels[0], labels[1])
	}
	if names[0] == names[1] || names[0] != "option_recommended_btn_0" || names[1] != "option_btn_1" {
		t.Fatalf("option button names = %v", names)
	}
	for i, b := range binds {
		if !b.verify("card-secret") || b.Option != []string{long, other}[i] || b.WaitID != "q-long" {
			t.Fatalf("option bind %d not verifiable: %+v", i, b)
		}
	}
}

// Two options with the same text never produce duplicate button names or a
// second button without a verifiable credential.
func TestRecommendedOptionDuplicateTextNamesStayUnique1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-dup",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-dup", Question: "选哪个？"}})
	ch := questionChoices{QuestionID: "q-dup", Options: []string{"方案A", "方案A", "方案B"}, Recommend: "方案B"}
	raw, ok := h.cardQuestionPayload(item, "om_root1", ch)
	if !ok {
		t.Fatal("card not rendered")
	}
	buf, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	requireUniqueButtonNames(t, string(buf))
	names, _, binds := optionButtons(t, string(buf))
	if len(names) != 3 {
		t.Fatalf("want 3 option buttons, got %v", names)
	}
	want := []string{"option_btn_0", "option_btn_1", "option_recommended_btn_2"}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("names = %v, want %v", names, want)
		}
		if !binds[i].verify("card-secret") {
			t.Fatalf("bind %d does not verify: %+v", i, binds[i])
		}
	}
}

// Clicking a choice submits exactly the signed option — never the editable
// form value — bound to the shown question_id and expected_wait_id; the
// ordinary reply button keeps its unbound free-form behaviour.
func TestRecommendedOptionClickBindsSignedChoice1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-1065",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-1065", Question: "选哪个方案？"}})
	emitted := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-1065"}
	h.notifyIssue(emitted, protocol.Comment{Role: "lead", RequestID: "q-1065", Text: "选哪个方案？",
		Options: []string{"方案A", "方案B"}, RecommendedOption: "方案B"})
	waitChan(t, fake.replies)
	binds, _ := choiceCardBinds(t, waitChan(t, fake.cards).cardRaw)
	rec := binds["reply\x00方案B"]

	// The choice card lives in the auto topic (#1142), so the confirmed
	// reply-card semantics apply: a user outside the allowlist is still
	// refused before any desk traffic, while an authorized non-proposer may
	// answer in an auto topic (the proposer gate rules only a non-auto
	// conversation, covered in question_card_950_test.go).
	if resp := h.handleCardAction(cardEvent(t, "ev-xu", "cli_card", "oc_g", "om_xu", "ou_z",
		bindMap(t, rec), map[string]any{"feedback": "方案B"})); !wantToast(resp, "error", "未授权用户，禁止操作") {
		t.Fatalf("unauthorized choice click: %s", toastDesc(resp))
	}
	assertActCount(t, desk, 0)
	if resp := h.handleCardAction(cardEvent(t, "ev-x", "cli_card", "oc_g", "om_x", "ou_b",
		bindMap(t, rec), map[string]any{"feedback": "方案B"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("authorized member choice click: %s", toastDesc(resp))
	}
	memberAct := waitActs(t, desk, 1)[0]
	if memberAct.Action != "reply" || memberAct.Text != "方案B" || memberAct.Actor != "feishu:ou_b" ||
		memberAct.ExpectedWaitID == nil || *memberAct.ExpectedWaitID != "q-1065" {
		t.Fatalf("member choice action = %+v, want reply 方案B bound to q-1065", memberAct)
	}
	// A tampered choice never passes the signed credential check.
	tampered := bindMap(t, rec)
	tampered["option"] = "方案A"
	if resp := h.handleCardAction(cardEvent(t, "ev-t", "cli_card", "oc_g", "om_t", "ou_a",
		tampered, nil)); !wantToast(resp, "error", "卡片数据校验失败") {
		t.Fatalf("tampered option click: %s", toastDesc(resp))
	}
	assertActCount(t, desk, 1)
	// A forged option on a status that never renders option buttons is refused
	// structurally before any desk read.
	forged := bindMap(t, h.sign(protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "approval", PR: protocol.PR{Head: "h"}}, "om_root1", "reply"))
	forged["option"] = "方案A"
	if resp := h.handleCardAction(cardEvent(t, "ev-f", "cli_card", "oc_g", "om_f", "ou_a",
		forged, nil)); !wantToast(resp, "error", "卡片数据校验失败") {
		t.Fatalf("option on a non-question status: %s", toastDesc(resp))
	}
	// A properly re-signed bind whose option names a non-question status is
	// refused by the same structural guard before any desk read.
	h2 := h.sign(protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "paused"}, "om_root1", "reply")
	h2.Option = "方案A"
	h2 = h2.signed("card-secret")
	if resp := h.handleCardAction(cardEvent(t, "ev-f2", "cli_card", "oc_g", "om_f2", "ou_a",
		bindMap(t, h2), nil)); !wantToast(resp, "error", "卡片数据校验失败") {
		t.Fatalf("signed option on a paused card: %s", toastDesc(resp))
	}
	assertActCount(t, desk, 1)

	// The real click: the form value is ignored, the signed choice wins and
	// the answer binds to the exact question the card showed.
	if resp := h.handleCardAction(cardEvent(t, "ev-ok", "cli_card", "oc_g", "om_ok", "ou_a",
		bindMap(t, rec), map[string]any{"feedback": "我手写了别的"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("choice click toast: %s", toastDesc(resp))
	}
	acts := waitActs(t, desk, 2)
	a := acts[1]
	if a.Action != "reply" || a.Text != "方案B" || a.ExpectedStatus != "running" ||
		a.QuestionID != "q-1065" || a.ExpectedWaitID == nil || *a.ExpectedWaitID != "q-1065" ||
		a.Source != "feishu" || a.Actor != "feishu:ou_a" || a.RequestID != "card-ev-ok" {
		t.Fatalf("choice action = %+v, want reply 方案B bound to q-1065", a)
	}
	// A repeated delivery of the same click never acts twice.
	if resp := h.handleCardAction(cardEvent(t, "ev-ok", "cli_card", "oc_g", "om_ok", "ou_a",
		bindMap(t, rec), nil)); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("duplicate choice click: %s", toastDesc(resp))
	}
	assertActCount(t, desk, 2)
}

// Clicking a choice on an expired or already-answered question: the click
// carries the exact shown credential, the Server refuses the write with its
// own reason (409 ErrReplyConflict), and the card tells the user plainly the
// answer was NOT written and how to recover — never "已提交答复". No second
// wake: the user may then type a free-form answer on the same card.
func TestRecommendedOptionStaleQuestionRefusedWithClearNotice1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-old",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-old", Question: "旧问题？"}})
	emitted := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-old"}
	h.notifyIssue(emitted, protocol.Comment{Role: "lead", RequestID: "q-old", Text: "旧问题？",
		Options: []string{"方案A"}, RecommendedOption: "方案A"})
	waitChan(t, fake.replies)
	binds, _ := choiceCardBinds(t, waitChan(t, fake.cards).cardRaw)
	old := binds["reply\x00方案A"]

	// The question was replaced while the card was still showing q-old.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) {
		it.QuestionID = "q-new"
		it.Result = &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-new", Question: "新问题？"}
	})
	// The Server's reply guard refuses the write with its own reason.
	desk.mu.Lock()
	desk.actErr = fmt.Errorf("%w（%s）", protocol.ErrReplyConflict,
		"当前等待的问题已变更，请刷新后对当前问题答复")
	desk.mu.Unlock()
	if resp := h.handleCardAction(cardEvent(t, "ev-old", "cli_card", "oc_g", "om_old", "ou_a",
		bindMap(t, old), map[string]any{"feedback": "方案A"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale choice click toast: %s", toastDesc(resp))
	}
	patched := fake.waitPatch(t, "om_old")
	for _, want := range []string{"答复未发送", "当前等待的问题已变更，请刷新后对当前问题答复", "本次所选答复未写入", "自由输入", "Web Console"} {
		if !strings.Contains(patched, want) {
			t.Fatalf("refusal card missing %q: %s", want, patched)
		}
	}
	if strings.Contains(patched, "已提交答复") {
		t.Fatalf("refused choice must never read as submitted: %s", patched)
	}
	// The action reached the Server with the credential the card showed —
	// never q-new and never the missed hold's other fields. The desk
	// refused it (actErr), so the attempt is recorded but no successful
	// write or wake happened: attempts carry the refused payload, acts stay
	// empty.
	a := waitActAttempts(t, desk, 1)[0]
	if a.QuestionID != "q-old" || a.ExpectedWaitID == nil || *a.ExpectedWaitID != "q-old" ||
		a.Text != "方案A" || a.ExpectedStatus != "running" {
		t.Fatalf("stale choice must carry the shown credential q-old, got %+v", a)
	}
	assertActCount(t, desk, 0)

	// Expired question (no wait at all): the Server's own reason is shown.
	desk.mu.Lock()
	desk.actErr = fmt.Errorf("%w（%s）", protocol.ErrReplyConflict,
		"原问题已不在等待答复（可能已回答或已结束），请刷新后核对")
	desk.mu.Unlock()
	if resp := h.handleCardAction(cardEvent(t, "ev-exp", "cli_card", "oc_g", "om_exp", "ou_a",
		bindMap(t, binds["reply\x00方案A"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("expired choice click toast: %s", toastDesc(resp))
	}
	patched = fake.waitPatch(t, "om_exp")
	for _, want := range []string{"答复未发送", "原问题已不在等待答复", "本次所选答复未写入"} {
		if !strings.Contains(patched, want) {
			t.Fatalf("expired card missing %q: %s", want, patched)
		}
	}
	// The expired click also reached the desk with the old shown credential
	// and was refused: two attempts total, still zero successful writes.
	tried := waitActAttempts(t, desk, 2)
	exp := tried[1]
	if exp.QuestionID != "q-old" || exp.ExpectedWaitID == nil || *exp.ExpectedWaitID != "q-old" ||
		exp.Text != "方案A" || exp.ExpectedStatus != "running" {
		t.Fatalf("expired choice must carry the shown credential q-old, got %+v", exp)
	}
	assertActCount(t, desk, 0)
}

// The free-input fallback still works after a choice click is refused, and a
// free-input reply is never given a question binding from the clicked option.
func TestRecommendedOptionFreeInputFallback1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-1065",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-1065", Question: "选哪个方案？"}})
	emitted := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-1065"}
	h.notifyIssue(emitted, protocol.Comment{Role: "lead", RequestID: "q-1065", Text: "选哪个方案？",
		Options: []string{"方案A", "方案B"}, RecommendedOption: "方案A"})
	waitChan(t, fake.replies)
	binds, _ := choiceCardBinds(t, waitChan(t, fake.cards).cardRaw)
	form := binds["reply\x00"]
	if form.Option != "" {
		t.Fatalf("free-input submit button must not carry an option: %+v", form)
	}
	if resp := h.handleCardAction(cardEvent(t, "ev-form", "cli_card", "oc_g", "om_form", "ou_a",
		bindMap(t, form), map[string]any{"feedback": "我想补充一点：先选方案B，但请顺便补测试"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("free-input toast: %s", toastDesc(resp))
	}
	a := waitActs(t, desk, 1)[0]
	if a.QuestionID != "" || a.Text != "我想补充一点：先选方案B，但请顺便补测试" ||
		a.ExpectedWaitID == nil || *a.ExpectedWaitID != "q-1065" {
		t.Fatalf("free-input reply = %+v, want unbound text with shown wait id", a)
	}
}

// Persistent pending-answer path: an item persisted as ResultNeedsInput with
// WaitID=W (status needs_input, no running Team) renders its option buttons
// through the existing status/card flow, reading the original Lead question
// (RequestID==W) back from the desk's Discussion; clicking a choice answers
// that persisted hold with question_id=W and expected_wait_id=W.
func TestPersistedNeedsInputQuestionChoices1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-1065", Question: "选哪个方案？"}})
	if err := desk.Comment(context.Background(), "demo", "d1", protocol.Comment{Role: "lead", RequestID: "w-1065",
		Text: "选哪个方案？", Options: []string{" 方案A ", "方案B", ""}, RecommendedOption: "方案B"}); err != nil {
		t.Fatal(err)
	}
	// The existing status/action card flow (sendActions) is the entry: the
	// item itself carries no choices.
	if _, err := h.sendActions(context.Background(), "om_root1", "persist-q", item); err != nil {
		t.Fatal(err)
	}
	sent := waitChan(t, fake.cards)
	requireUniqueButtonNames(t, sent.cardRaw)
	binds, input := choiceCardBinds(t, sent.cardRaw)
	if !input {
		t.Fatalf("persisted hold card lost its free-input form: %s", sent.cardRaw)
	}
	names, labels, _ := optionButtons(t, sent.cardRaw)
	if len(names) != 2 || names[0] != "option_btn_0" || names[1] != "option_recommended_btn_1" {
		t.Fatalf("persisted option buttons = %v", names)
	}
	if labels[0] != "方案A" || labels[1] != "★推荐 · 方案B" {
		t.Fatalf("persisted option labels = %v (normalized, marker kept)", labels)
	}
	rec := binds["reply\x00方案B"]
	if rec.Status != "needs_input" || rec.WaitID != "w-1065" || rec.Option != "方案B" || !rec.verify("card-secret") {
		t.Fatalf("persisted option bind not verifiable to the shown wait: %+v", rec)
	}
	if _, ok := binds["reply\x00方案A"]; !ok {
		t.Fatalf("first persisted option missing: %s", sent.cardRaw)
	}
	// The ordinary resume and free-input buttons keep their legacy behavior.
	if _, ok := binds["resume\x00"]; !ok {
		t.Fatalf("persisted card lost its resume button: %s", sent.cardRaw)
	}

	if resp := h.handleCardAction(cardEvent(t, "ev-p1", "cli_card", "oc_g", "om_p1", "ou_a",
		bindMap(t, rec), map[string]any{"feedback": "手写别的"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("persisted choice click toast: %s", toastDesc(resp))
	}
	a := waitActs(t, desk, 1)[0]
	if a.Action != "reply" || a.Text != "方案B" || a.ExpectedStatus != "needs_input" ||
		a.QuestionID != "w-1065" || a.ExpectedWaitID == nil || *a.ExpectedWaitID != "w-1065" ||
		a.Source != "feishu" || a.Actor != "feishu:ou_a" {
		t.Fatalf("persisted choice action = %+v", a)
	}
	patched := fake.waitPatch(t, "om_p1")
	if !strings.Contains(patched, "已提交所选答复") || !strings.Contains(patched, "方案B") ||
		strings.Contains(patched, "未发送") {
		t.Fatalf("persisted accepted choice receipt: %s", patched)
	}
}

// The persisted path never affects ordinary holds: a needs_input card with
// no verified question wait, a legacy detail-only hold, a proposal hold, an
// approval card, a paused hold and a hold whose read-back moved on all keep
// their legacy card shape (no option buttons).
func TestPersistedChoicesNotAppliedToOrdinaryHolds1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	// A Lead comment with options exists on the issue; only items whose own
	// persisted fact names that wait may use it.
	// A Lead comment with options exists on the issue; only items whose own
	// persisted fact names that wait may use it. The comments use the real
	// stored shape: the persisted comment wire format never encodes the live
	// needs_input flag, so the match must rely on the Lead RequestID and the
	// explicit options alone.
	if err := desk.Comment(context.Background(), "demo", "d1", protocol.Comment{Role: "lead", RequestID: "w-1",
		Text: "选哪个？", Options: []string{"A", "B"}, RecommendedOption: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := desk.Comment(context.Background(), "demo", "d1", protocol.Comment{Role: "lead", RequestID: "p-1",
		Text: "选哪个？", Options: []string{"A", "B"}, RecommendedOption: "A"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		it   protocol.Item
	}{
		{"legacy detail only", protocol.Item{Status: "needs_input", Detail: "需要你确认一下"}},
		{"result without wait id", protocol.Item{Status: "needs_input", Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Detail: "待确认"}}},
		{"failed result", protocol.Item{Status: "needs_input", Result: &protocol.ResultFact{Kind: protocol.ResultFailed, Detail: "失败", WaitID: "w-1"}}},
		{"paused", protocol.Item{Status: "paused", Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-1"}}},
		{"proposal", protocol.Item{Status: "needs_input", Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-1", Question: "选哪个？"},
			Proposal: &protocol.Proposal{ID: "prop-1", Title: "新标题", Body: "新正文"}}},
		{"approval", protocol.Item{Status: "approval", PR: protocol.PR{Head: "h1"}}},
		{"automatic wait", protocol.Item{Status: "needs_input", WaitKind: "checks", Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-1"}}},
		{"other wait", protocol.Item{Status: "needs_input", Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-other", Question: "别的？"}}},
	}
	for _, tc := range cases {
		it := tc.it
		it.Project, it.Issue = "demo", protocol.Issue{ID: "d1"}
		ch := h.resolveCardChoices(context.Background(), it, questionChoices{})
		raw, ok := h.cardQuestionPayload(it, "om_root1", ch)
		if tc.name == "automatic wait" {
			// A persisted automatic wait never renders as a card that asks the
			// user anything (cardQuestionPayload suppresses WaitKind items);
			// its progress travels the status/notice channel — no options.
			if ok {
				buf, _ := json.Marshal(raw)
				t.Fatalf("automatic wait must not render a card: %s", buf)
			}
			continue
		}
		if !ok {
			t.Fatalf("%s: no card rendered", tc.name)
		}
		buf, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		if names, _, _ := optionButtons(t, string(buf)); len(names) != 0 {
			t.Fatalf("%s: ordinary hold must not show option buttons, got %v: %s", tc.name, names, buf)
		}
	}
}

// A Discussion read failure falls back to free input only: the card is still
// sent with the legacy shape and a reply on it still reaches the hold.
func TestPersistedChoicesDiscussionFailureFallsBack1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-fail", Question: "选哪个方案？"}})
	hd := &discussionFailDesk{mockDesk: desk, err: errors.New("discussion read failed")}
	h.eng.desk = hd
	if _, err := h.sendActions(context.Background(), "om_root1", "persist-fail", item); err != nil {
		t.Fatal(err)
	}
	sent := waitChan(t, fake.cards)
	binds, input := choiceCardBinds(t, sent.cardRaw)
	if !input {
		t.Fatalf("fallback card lost free input: %s", sent.cardRaw)
	}
	if names, _, _ := optionButtons(t, sent.cardRaw); len(names) != 0 {
		t.Fatalf("discussion failure must not fabricate options: %s", sent.cardRaw)
	}
	if _, ok := binds["reply\x00"]; !ok {
		t.Fatalf("free-input submit missing: %s", sent.cardRaw)
	}
	// Free input still reaches the persisted hold reply.
	if resp := h.handleCardAction(cardEvent(t, "ev-ff", "cli_card", "oc_g", "om_ff", "ou_a",
		bindMap(t, binds["reply\x00"]), map[string]any{"feedback": "我选方案B"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("fallback reply toast: %s", toastDesc(resp))
	}
	a := waitActs(t, desk, 1)[0]
	if a.Action != "reply" || a.Text != "我选方案B" || a.QuestionID != "" ||
		a.ExpectedWaitID == nil || *a.ExpectedWaitID != "w-fail" || a.ExpectedStatus != "needs_input" {
		t.Fatalf("fallback free-input action = %+v", a)
	}
}

// The read-back item changed (hold answered or replaced) between the card
// render and the Discussion read: no stale choices ever render.
func TestPersistedChoicesReadbackMovedOn1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-old", Question: "旧问题？"}})
	if err := desk.Comment(context.Background(), "demo", "d1", protocol.Comment{Role: "lead", RequestID: "w-old",
		Text: "旧问题？", Options: []string{"A", "B"}, RecommendedOption: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := desk.Comment(context.Background(), "demo", "d1", protocol.Comment{Role: "lead", RequestID: "w-new",
		Text: "新问题？", Options: []string{"X", "Y"}, RecommendedOption: "Y"}); err != nil {
		t.Fatal(err)
	}
	hd := &discussionItemDesk{mockDesk: desk, item: protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"},
		Status: "needs_input", Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-new", Question: "新问题？"}}}
	h.eng.desk = hd
	ch := h.resolveCardChoices(context.Background(), item, questionChoices{})
	if len(ch.forQuestion(item)) != 0 {
		t.Fatalf("stale choices must not render after the hold moved on: %+v", ch)
	}
	// Same wait but answered: no QuestionID but still needs_input is fine
	// only if the wait itself is still the persisted wait; a running item
	// is not a persisted hold.
	hd.item = protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "w-old"}
	if ch := h.resolveCardChoices(context.Background(), item, questionChoices{}); ch.QuestionID != "" {
		t.Fatalf("a persistence read-back that is no longer the hold must not offer its choices: %+v", ch)
	}
}

// Web-side reply on a persisted needs_input question: the refreshed Feishu
// status card (the existing post-reply actions send) resolves the hold's
// choices itself through sendCard → resolveCardChoices — the choices re-offer
// only while the same hold is still waiting; once answered/replaced the card
// keeps the legacy free-input shape. No answered-question bookkeeping exists
// on the turn.
func TestPersistedNeedsInputWebReplyRefreshesChoices1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-1065", Question: "选哪个方案？"}})
	if err := desk.Comment(context.Background(), "demo", "d1", protocol.Comment{Role: "lead", RequestID: "w-1065",
		Text: "选哪个方案？", Options: []string{"方案A", "方案B"}, RecommendedOption: "方案B"}); err != nil {
		t.Fatal(err)
	}
	w := "w-1065"
	turn, err := h.eng.Talk(context.Background(), TalkInput{Project: "demo", Issue: "d1", User: "alice",
		Text: "我补充一句：先别急", ExpectedWaitID: &w})
	if err != nil {
		t.Fatal(err)
	}
	// The existing post-reply actions send (the same call feishu.go makes)
	// is the entry: the card re-offers the hold's choices while it waits.
	if _, err := h.sendActions(context.Background(), "om_root1", "feishu-m1", *turn.Item); err != nil {
		t.Fatal(err)
	}
	sent := waitChan(t, fake.cards)
	requireUniqueButtonNames(t, sent.cardRaw)
	binds, _ := choiceCardBinds(t, sent.cardRaw)
	if b, ok := binds["reply\x00方案B"]; !ok || !b.verify("card-secret") || b.Status != "needs_input" || b.WaitID != "w-1065" {
		t.Fatalf("refreshed card must carry a verifiable signed option for the same hold: %s", sent.cardRaw)
	}

	// Once the hold is answered (read-back moved on) the same path renders
	// the legacy free-input card: choices never re-show after an answer.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) {
		// The hold was answered and the Team resumed with a new question:
		// the realistic read-back is a running item whose QuestionID is the
		// NEW wait (a running item never renders without one).
		it.Status = "running"
		it.Result = nil
		it.QuestionID = "w-next"
	})
	answered, err := desk.Item(context.Background(), "demo", "d1")
	if err != nil {
		t.Fatal(err)
	}
	if ch := h.resolveCardChoices(context.Background(), answered, questionChoices{}); ch.QuestionID != "" {
		t.Fatalf("an answered hold must not re-offer its choices: %+v", ch)
	}
	if _, err := h.sendActions(context.Background(), "om_root1", "feishu-m2", answered); err != nil {
		t.Fatal(err)
	}
	sent = waitChan(t, fake.cards)
	if names, _, _ := optionButtons(t, sent.cardRaw); len(names) != 0 {
		t.Fatalf("answered hold's card must not show option buttons: %s", sent.cardRaw)
	}
	if got := h.persistedChoicesFor(context.Background(), answered, "w-1065"); got.QuestionID != "" {
		t.Fatalf("a different/moved-on read must not read the hold's choices: %+v", got)
	}
}

type discussionItemDesk struct {
	*mockDesk
	item protocol.Item
}

func (d *discussionItemDesk) Discussion(ctx context.Context, project, issue string) (protocol.Item, []protocol.Comment, error) {
	cs, err := d.mockDesk.Comments(ctx, project, issue)
	return d.item, cs, err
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
	// A paused or approval item never carries question choice buttons.
	// A needs_input status is deliberately absent: under the persisted-hold
	// rule a stored ResultNeedsInput wait whose WaitID matches the choices
	// legitimately renders them — that exact case is asserted below as
	// `held`; a needs_input item with any other wait shows nothing (`held`
	// vs `w-other`), and a proposal hold is refused further down.
	for _, status := range []string{"paused", "approval"} {
		stopped := it
		stopped.Status = status
		if got := (questionChoices{QuestionID: "q-live", Options: []string{"X"}, Recommend: "X"}).forQuestion(stopped); got != nil {
			t.Fatalf("%s item must not render option buttons: %v", status, got)
		}
	}
	// A persisted needs_input hold matches only its own Result.WaitID, never
	// an open proposal's wait and never the live QuestionID.
	held := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "needs_input",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "w-live", Question: "持久问题？"}}
	if got := (questionChoices{QuestionID: "w-live", Options: []string{"X"}, Recommend: "X"}).forQuestion(held); len(got) != 1 {
		t.Fatalf("persisted hold choices missing: %v", got)
	}
	if got := (questionChoices{QuestionID: "w-other", Options: []string{"X"}, Recommend: "X"}).forQuestion(held); got != nil {
		t.Fatalf("another wait's choices must not render on a persisted hold: %v", got)
	}
	proposal := held
	proposal.Proposal = &protocol.Proposal{ID: "prop", Title: "t", Body: "b"}
	if got := (questionChoices{QuestionID: "w-live", Options: []string{"X"}, Recommend: "X"}).forQuestion(proposal); got != nil {
		t.Fatalf("a proposal hold must not render question option buttons: %v", got)
	}

	m := commentMessages([]protocol.Comment{
		{Role: "lead", RequestID: "q1", Text: "选哪个？", Options: []string{"A ", "B"}, RecommendedOption: "B"},
		{Role: "lead", RequestID: "q2", Text: "无选项？"},
		{Role: "lead", RequestID: "q3", Text: "推荐不在选项内？", Options: []string{"A"}, RecommendedOption: "Z"},
		{Role: "user", RequestID: "r1", QuestionID: "q1", Text: "B"},
	}, nil)
	if m[0].RecommendedOption != "B" || len(m[0].Options) != 2 || m[0].Options[0] != "A" {
		t.Fatalf("lead recommendation passthrough = %+v", m[0])
	}
	if m[1].RecommendedOption != "" || len(m[1].Options) != 0 {
		t.Fatalf("question without options must stay legacy-shaped: %+v", m[1])
	}
	if m[2].RecommendedOption != "" || len(m[2].Options) != 1 {
		t.Fatalf("a recommendation outside the options must be dropped: %+v", m[2])
	}
	if m[3].RecommendedOption != "" {
		t.Fatalf("a user answer never carries a recommendation: %+v", m[3])
	}
}

// An option click whose write outcome is unknown (timeout, network error)
// keeps the existing unconfirmed wording — it never asserts the reply was
// not written, and the audit stays unconfirmed. Only an explicit 409
// refusal says 未写入.
func TestOptionClickUnknownOutcomeAsksVerify1065(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-unk",
		Result:     &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-unk", Question: "选哪个方案？"}})
	h.notifyIssue(protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-unk"},
		protocol.Comment{Role: "lead", RequestID: "q-unk", Text: "选哪个方案？",
			Options: []string{"方案A", "方案B"}, RecommendedOption: "方案A"})
	binds, _ := choiceCardBinds(t, waitChan(t, fake.cards).cardRaw)
	opt := binds["reply\x00方案A"]
	if opt.Option != "方案A" || !opt.verify("card-secret") {
		t.Fatalf("option bind missing or unverifiable: %+v", opt)
	}
	desk.mu.Lock()
	desk.actErr = errors.New("context deadline exceeded")
	desk.mu.Unlock()
	if resp := h.handleCardAction(cardEvent(t, "ev-unk", "cli_card", "oc_g", "om_unk", "ou_a",
		bindMap(t, opt), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("unknown outcome toast: %s", toastDesc(resp))
	}
	patched := fake.waitPatch(t, "om_unk")
	for _, want := range []string{"答复待核实", "请勿重复提交", "Web Console"} {
		if !strings.Contains(patched, want) {
			t.Fatalf("unknown outcome card missing %q: %s", want, patched)
		}
	}
	if strings.Contains(patched, "未写入") || strings.Contains(patched, "答复未发送") || strings.Contains(patched, "已提交所选答复") {
		t.Fatalf("unknown outcome must not assert written or submitted: %s", patched)
	}
}
