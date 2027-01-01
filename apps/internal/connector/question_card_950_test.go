package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// cardAllBinds decodes every signed button bind and the feedback input flag
// from a delivered card JSON 2.0 document.
func cardAllBinds(t *testing.T, raw string) (map[string]cardBind, bool) {
	t.Helper()
	var doc struct {
		Schema string `json:"schema"`
		Config struct {
			Shared bool `json:"update_multi"`
		} `json:"config"`
		Body struct {
			Elements []struct {
				Tag       string `json:"tag"`
				Name      string `json:"name"`
				FormAs    string `json:"form_action_type"`
				Behaviors []struct {
					Value cardBind `json:"value"`
				} `json:"behaviors"`
				Elements []struct {
					Tag       string `json:"tag"`
					Name      string `json:"name"`
					FormAs    string `json:"form_action_type"`
					Behaviors []struct {
						Value cardBind `json:"value"`
					} `json:"behaviors"`
				} `json:"elements"`
			} `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("card json: %v", err)
	}
	if doc.Schema != "2.0" || !doc.Config.Shared {
		t.Fatalf("shared card schema 2.0 required: %s", raw)
	}
	out := map[string]cardBind{}
	input := false
	for _, el := range doc.Body.Elements {
		if el.Tag == "button" && len(el.Behaviors) == 1 {
			out[el.Behaviors[0].Value.Action] = el.Behaviors[0].Value
		}
		if el.Tag != "form" {
			continue
		}
		for _, fe := range el.Elements {
			if fe.Tag == "input" && fe.Name == "feedback" {
				input = true
			}
			if fe.Tag == "button" && len(fe.Behaviors) == 1 {
				if fe.FormAs != "submit" {
					t.Fatalf("form submit button lost form_action_type: %s", raw)
				}
				out[fe.Behaviors[0].Value.Action] = fe.Behaviors[0].Value
			}
		}
	}
	return out, input
}

// An active Team question is Status=running + QuestionID. Its notification
// must provide an explicit signed reply card bound to that shown question
// (not only text asking the user to reply in the topic), and its wording
// must no longer promise that an ordinary topic message is an answer.
func TestActiveQuestionNotificationSendsBoundAnswerCard(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	// The active question lives on the desk item; the plain message must
	// never touch it.
	live := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-live",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-live",
			Question: "选哪个模型？"}})
	// The real Server emit carries only the running item and question id;
	// the question text is on the Lead comment.
	emitted := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-live"}
	readback, err := desk.Item(context.Background(), "demo", "d1")
	if err != nil || readback.QuestionID != live.QuestionID {
		t.Fatal(readback, err)
	}
	h.notifyIssue(emitted, protocol.Comment{Role: "lead", RequestID: "q-live", Text: "选哪个模型？"})

	notice := waitChan(t, fake.replies)
	for _, want := range []string{"等待你答复", "#d1", "选哪个模型？", "答复卡片", "普通话题留言", "Web Console"} {
		if !strings.Contains(notice, want) {
			t.Fatalf("notification missing %q: %s", want, notice)
		}
	}
	if strings.Contains(notice, "直接回复") {
		t.Fatalf("notification still tells the user to answer by ordinary topic reply: %s", notice)
	}

	sent := waitChan(t, fake.cards)
	if sent.root != "om_root1" || sent.uuid != replyUUID("q-live/actions") {
		t.Fatalf("answer card target/uuid = %s/%s", sent.root, sent.uuid)
	}
	if !strings.Contains(sent.cardRaw, "选哪个模型？") || !strings.Contains(sent.cardRaw, "若卡片未启用，请到 Web Console 这张工单答复") {
		t.Fatalf("answer card must carry the question and card-disabled Web Console guidance: %s", sent.cardRaw)
	}
	binds, input := cardAllBinds(t, sent.cardRaw)
	if !input {
		t.Fatalf("answer card lost its feedback input: %s", sent.cardRaw)
	}
	if len(binds) != 1 {
		t.Fatalf("active question card must offer only an explicit reply action, got %+v", binds)
	}
	reply, ok := binds["reply"]
	if !ok {
		t.Fatalf("answer card missing reply button: %s", sent.cardRaw)
	}
	if reply.Status != "running" || reply.WaitID != "q-live" || reply.Action != "reply" ||
		reply.Project != "demo" || reply.Issue != "d1" || reply.Root != "om_root1" ||
		!reply.verify("card-secret") {
		t.Fatalf("reply button must bind the shown running QuestionID: %+v", reply)
	}
}

// Clicking the active-question card is the explicit answer: it forwards the
// QuestionID the card actually showed as expected_wait_id with
// expected_status=running, and keeps ordinary topic messages unbound.
func TestActiveQuestionCardCallbackBindsShownQuestion(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-shown",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-shown",
			Question: "采用方案 A 还是 B？"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	// This stays a non-auto bound conversation: the reply card's confirmed
	// proposer gate (仅原提出人) only applies outside an auto topic, and this
	// test owns that non-auto coverage (#1142).
	if _, err := h.sendActions(context.Background(), "om_root1", "q-card", item); err != nil {
		t.Fatal(err)
	}
	binds, _ := cardAllBinds(t, waitChan(t, fake.cards).cardRaw)
	reply := binds["reply"]

	// The live question was replaced after the card was shown: the click
	// still carries the displayed credential, never the replacement one.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) {
		it.QuestionID = "q-new"
		it.Result = &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-new", Question: "新问题？"}
	})
	// Authority and form guards stay on the existing card rules.
	if resp := h.handleCardAction(cardEvent(t, "ev-q0", "cli_card", "oc_g", "om_q0", "ou_z",
		bindMap(t, reply), map[string]any{"feedback": "B"})); !wantToast(resp, "error", "未授权用户") {
		t.Fatalf("unauthorized click: %+v", resp)
	}
	if resp := h.handleCardAction(cardEvent(t, "ev-qb", "cli_card", "oc_g", "om_qb", "ou_b",
		bindMap(t, reply), map[string]any{"feedback": "B"})); !wantToast(resp, "error", "仅原提出人") {
		t.Fatalf("bystander click: %+v", resp)
	}
	if resp := h.handleCardAction(cardEvent(t, "ev-qe", "cli_card", "oc_g", "om_qe", "ou_a",
		bindMap(t, reply), nil)); !wantToast(resp, "error", "请输入补充内容") {
		t.Fatalf("empty answer: %+v", resp)
	}
	tampered := bindMap(t, reply)
	tampered["wait_id"] = "q-new"
	if resp := h.handleCardAction(cardEvent(t, "ev-qt", "cli_card", "oc_g", "om_qt", "ou_a",
		tampered, map[string]any{"feedback": "B"})); !wantToast(resp, "error", "卡片数据校验失败") {
		t.Fatalf("tampered wait_id: %+v", resp)
	}
	assertActCount(t, desk, 0)

	if resp := h.handleCardAction(cardEvent(t, "ev-q1", "cli_card", "oc_g", "om_q1", "ou_a",
		bindMap(t, reply), map[string]any{"feedback": "B"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("answer click toast: %+v", resp)
	}
	a := waitActs(t, desk, 1)[0]
	if a.Action != "reply" || a.Text != "B" || a.ExpectedStatus != "running" ||
		a.ExpectedWaitID == nil || *a.ExpectedWaitID != "q-shown" || a.QuestionID != "" ||
		a.Source != "feishu" || a.Actor != "feishu:ou_a" || a.RequestID != "card-ev-q1" || a.MessageID != "om_q1" {
		t.Fatalf("answer action = %+v, want reply B bound to shown q-shown", a)
	}
	if got := fake.waitPatch(t, "om_q1"); !strings.Contains(got, "已提交答复") || strings.Contains(got, "团队") {
		t.Fatalf("answer result card: %s", got)
	}
	// Repeated platform delivery/click of the same card never acts twice.
	for _, tt := range []struct{ evID, msgID string }{{"ev-q1", "om_q1"}, {"ev-q2", "om_q1"}} {
		if resp := h.handleCardAction(cardEvent(t, tt.evID, "cli_card", "oc_g", tt.msgID, "ou_a",
			bindMap(t, reply), map[string]any{"feedback": "B"})); !wantToast(resp, "error", "已提交过") {
			t.Fatalf("duplicate click %+v: %+v", tt, resp)
		}
	}
	assertActCount(t, desk, 1)
}

// A failed answer write patches the card with a bounded redacted failure and
// never retries blindly: a replayed click stays deduplicated and the todo is
// not assumed clear on the connector side.
func TestActiveQuestionCardFailureInformsAndDoesNotRetry(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-fail",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-fail",
			Question: "选哪个模型？"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	if _, err := h.sendActions(context.Background(), "om_root1", "q-fail-card", item); err != nil {
		t.Fatal(err)
	}
	binds, _ := cardAllBinds(t, waitChan(t, fake.cards).cardRaw)
	desk.mu.Lock()
	desk.actErr = errors.New("write failed\napp_secret=card-secret token=vtok-card")
	desk.mu.Unlock()
	if resp := h.handleCardAction(cardEvent(t, "ev-f1", "cli_card", "oc_g", "om_f1", "ou_a",
		bindMap(t, binds["reply"]), map[string]any{"feedback": "B"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("accept toast: %+v", resp)
	}
	patched := fake.waitPatch(t, "om_f1")
	if !strings.Contains(patched, "答复未发送") || !strings.Contains(patched, "write failed") ||
		strings.Contains(patched, "card-secret") || strings.Contains(patched, "vtok-card") ||
		strings.Contains(patched, "\n") || strings.Contains(patched, `\n`) {
		t.Fatalf("failure card must inform with a bounded redacted cause: %s", patched)
	}
	if resp := h.handleCardAction(cardEvent(t, "ev-f1", "cli_card", "oc_g", "om_f1", "ou_a",
		bindMap(t, binds["reply"]), map[string]any{"feedback": "B"})); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("failed click replay must not retry: %+v", resp)
	}
	// The mock desk records only successful actions; the failed first attempt
	// is the only Act call and the replayed click never reaches it.
	assertActCount(t, desk, 0)
	h.eng.mu.Lock()
	live := false
	for _, cv := range h.eng.st.st.Convs {
		if cv.IssueID == "d1" && cv.Root == "om_root1" && cv.Project == "demo" {
			live = true
		}
	}
	h.eng.mu.Unlock()
	if !live {
		t.Fatal("question card failure must not unbind or clear the topic binding")
	}
}

// A reply whose write outcome cannot be determined must neither claim
// success nor failure: the card asks the operator to verify on the Web
// ticket without resubmitting, and the audit records it as unconfirmed.
func TestActiveQuestionCardUnknownReplyAsksVerifyNotResubmit(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-unk",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-unk",
			Question: "选哪个模型？"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	if _, err := h.sendActions(context.Background(), "om_root1", "q-unk-card", item); err != nil {
		t.Fatal(err)
	}
	binds, _ := cardAllBinds(t, waitChan(t, fake.cards).cardRaw)
	desk.mu.Lock()
	desk.actErr = fmt.Errorf("%w（评论写入结果未确认：reply-req-1）", protocol.ErrReplyUnknown)
	desk.mu.Unlock()
	if resp := h.handleCardAction(cardEvent(t, "ev-u1", "cli_card", "oc_g", "om_u1", "ou_a",
		bindMap(t, binds["reply"]), map[string]any{"feedback": "B"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("accept toast: %+v", resp)
	}
	patched := fake.waitPatch(t, "om_u1")
	if !strings.Contains(patched, "答复待核实") || !strings.Contains(patched, "请勿重复提交") ||
		!strings.Contains(patched, "Web Console") || !strings.Contains(patched, "reply-req-1") ||
		strings.Contains(patched, "已提交答复") || strings.Contains(patched, "答复未发送") ||
		strings.Contains(patched, "\n") || strings.Contains(patched, `\n`) {
		t.Fatalf("unknown outcome card must ask to verify on Web without resubmitting: %s", patched)
	}
	ev := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == auditEntryCardAction && e.Audit.Outcome == auditUnconfirmed
	})
	if !strings.Contains(ev.Audit.Reason, "评论写入结果未确认") ||
		!strings.Contains(ev.Audit.Effect, "reply result unknown") {
		t.Fatalf("unknown reply audit must stay unconfirmed with its cause: %+v", ev.Audit)
	}
	// A replayed click stays deduplicated: no blind second submission.
	if resp := h.handleCardAction(cardEvent(t, "ev-u1", "cli_card", "oc_g", "om_u1", "ou_a",
		bindMap(t, binds["reply"]), map[string]any{"feedback": "B"})); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("unknown-outcome click replay must not retry: %+v", resp)
	}
	assertActCount(t, desk, 0)
}

// An ordinary Feishu message on an issue with a live active question is
// still only an unbound user comment: it neither answers nor clears it.
func TestPlainMessageDuringActiveQuestionStaysOrdinaryComment(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	// The active question lives on the desk item; the plain message must
	// never touch it.
	_ = cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "running",
		QuestionID: "q-live",
		Result: &protocol.ResultFact{Kind: protocol.ResultNeedsInput, WaitID: "q-live",
			Question: "选哪个模型？"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	attnAutoBind(t, h, "om_root1")
	ident := fsIdentity(fsChatGrp, "oc_g", "om_root1", "ou_a")
	// A plain message is a private Intake round (#999): the desk never sees
	// it, so the active question and its credential stay untouched.
	cap := &captureStub{fn: func(dialog.Request) dialog.Response {
		return dialog.Response{Question: "已记录，待答问题保持原样。"}
	}}
	h.eng.cfg.Intake = Endpoint{URL: "http://connector-test.invalid", Timeout: 5}
	h.eng.cfg.Token = "intake-test-only"
	h.eng.cfg.Registry = intakeapi.NewRegistry("intake-test-only")
	h.eng.cfg.discussFn = cap.discuss
	turn, err := h.eng.TalkByFeishu(context.Background(), FeishuRef{Chat: "oc_g", Root: "om_root1"}, ident, "转交：HEIC 上传失败")
	if err != nil {
		t.Fatal(err)
	}
	if turn.Question == "" {
		t.Fatalf("plain message must run a private round: %+v", turn)
	}
	desk.mu.Lock()
	defer desk.mu.Unlock()
	if len(desk.comments) != 0 {
		t.Fatalf("comments = %+v, want none", desk.comments)
	}
	if len(desk.acts) != 0 {
		t.Fatalf("plain message must not act: %+v", desk.acts)
	}
}
