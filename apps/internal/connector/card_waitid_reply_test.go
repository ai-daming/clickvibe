package connector

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A Feishu card reply must carry the waiting credential the card actually
// displayed (its signed WaitID) as expected_wait_id, so the desk binds the
// answer to that exact question — never to whatever question is live at
// click time (#950).
func TestCardReplyForwardsShownWaitID(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Question: "选 A 还是 B？", WaitID: "w-shown"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(context.Background(), "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	if buttons["reply"].WaitID != "w-shown" {
		t.Fatalf("card reply button binds wait %q, want w-shown", buttons["reply"].WaitID)
	}
	// The desk meanwhile moved on to a replaced question: the click still
	// forwards the credential the card showed, and the desk re-checks it.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) {
		it.Result = &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Question: "替换后的问题", WaitID: "w-new"}
	})
	if resp := h.handleCardAction(cardEvent(t, "ev-w1", "cli_card", "oc_g", "om_c1", "ou_a", bindMap(t, buttons["reply"]), map[string]any{"feedback": "答复 B"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("accept toast: %+v", resp)
	}
	acts := waitActs(t, desk, 1)
	if len(acts) != 1 {
		t.Fatalf("desk acts = %d, want 1", len(acts))
	}
	a := acts[0]
	if a.Action != "reply" || strings.TrimSpace(a.Text) != "答复 B" {
		t.Fatalf("action = %s text = %q, want reply 答复 B", a.Action, a.Text)
	}
	if a.ExpectedWaitID == nil || *a.ExpectedWaitID != "w-shown" {
		got := "<nil>"
		if a.ExpectedWaitID != nil {
			got = *a.ExpectedWaitID
		}
		t.Fatalf("ExpectedWaitID = %s, want the shown credential w-shown (not the live w-new)", got)
	}
	if a.ExpectedStatus != "needs_input" {
		t.Fatalf("ExpectedStatus = %q, want needs_input", a.ExpectedStatus)
	}
}

// A plain Feishu chat message on a bound issue is a private Intake round:
// it never writes a desk comment, so it can never bind question_id or
// expected_wait_id and a pending question stays untouched (#950).
func TestFeishuPlainMessageStaysPrivate(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "收到，HEIC 反馈已记录。"}
	}}
	h.eng.cfg.Intake = Endpoint{URL: "http://connector-test.invalid", Timeout: 5}
	h.eng.cfg.Token = "intake-test-only"
	h.eng.cfg.Registry = intakeapi.NewRegistry("intake-test-only")
	h.eng.cfg.discussFn = cap.discuss
	cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, Question: "选 A 还是 B？", WaitID: "w-1"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	ident := fsIdentity(fsChatGrp, "oc_g", "om_root1", "ou_a")
	turn, err := h.eng.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc_g", Root: "om_root1"}, ident, "顺便反馈：HEIC 上传会失败")
	if err != nil {
		t.Fatalf("TalkByFeishu: %v", err)
	}
	if turn.Question == "" {
		t.Fatalf("plain message must run a private intake round: %+v", turn)
	}
	desk.mu.Lock()
	defer desk.mu.Unlock()
	if len(desk.comments) != 0 {
		t.Fatalf("plain message must not comment, got %+v", desk.comments)
	}
	if len(desk.acts) != 0 {
		t.Fatalf("plain message must not act on the pending question: %+v", desk.acts)
	}
}
