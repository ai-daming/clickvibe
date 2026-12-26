package connector

// #972 regression: the shared progress card carries the open body proposal
// with two signed decision buttons through continuous refreshes and
// coexisting questions, and a decision click on it is only accepted
// (toast) — the shared card is written solely by the authoritative
// onProgress render, so a callback never returns a raw replacement card,
// never patches the shared card from the callback path, and reports its
// actual business outcome (success, stale proposal, read/act failure) as a
// receipt in the original topic through the card_result notice mechanism.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// proposalSummary builds the server-projected summary of one open proposal.
func proposalSummary(id, title string) protocol.ProgressSummary {
	return protocol.ProgressSummary{
		Stage: "提案待确认", Pulse: "正文修改提案等待确认，请确认正文修改提案。",
		NeedsAction: true, ActiveAt: "14:52",
		Proposal: &protocol.ProgressProposal{
			ID: id, Status: "needs_input", Title: title,
			Body: "## Acceptance Criteria\n- [ ] 修复登录超时", Reason: "用户改了验收"},
	}
}

func progressCardID(pt *progressTest, issue string) string {
	pt.t.Helper()
	pt.eng.mu.Lock()
	defer pt.eng.mu.Unlock()
	for _, c := range pt.eng.st.st.Convs {
		if c.IssueID == issue {
			return c.ProgressCardID
		}
	}
	pt.t.Fatalf("no progress card bound for issue %s", issue)
	return ""
}

// bindOf extracts one signed decision button bind from a delivered card.
func bindOf(t *testing.T, card map[string]any, name string) cardBind {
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
		t.Fatalf("card json: %v (%s)", err, raw)
	}
	for _, el := range doc.Body.Elements {
		if el.Tag == "button" && len(el.Behaviors) == 1 && el.Behaviors[0].Value.Action == name {
			return el.Behaviors[0].Value
		}
	}
	t.Fatalf("card carries no %s button: %s", name, raw)
	return cardBind{}
}

// receiptOf waits for the original-topic receipt post of one decision
// outcome and returns its text.
func receiptOf(pt *progressTest, substr string) string {
	pt.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case r := <-pt.feishu.reqs:
			if r.kind != "post" {
				pt.t.Fatalf("expected a topic receipt post, got %s %s", r.kind, r.id)
			}
			var env struct {
				Content string `json:"content"`
			}
			if err := json.Unmarshal(r.body, &env); err != nil {
				pt.t.Fatalf("receipt envelope: %v (%s)", err, r.body)
			}
			if strings.Contains(env.Content, substr) {
				return env.Content
			}
		case <-deadline:
			pt.t.Fatalf("timed out waiting for a topic receipt containing %q", substr)
		}
	}
}

func TestProgressCardRendersProposalThroughRefreshes(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "541", "oc_g", "om_root", "ou_a", false)

	pt.emit("demo", "541", proposalSummary("dg1", "修正后的验收"), true)
	card := progressCardOf(t, pt.waitReq())
	raw := cardText(t, card)
	if !strings.Contains(raw, "正文修改提案待确认") || !strings.Contains(raw, "修正后的验收") ||
		!strings.Contains(raw, "修复登录超时") || !strings.Contains(raw, "普通回复不构成确认") {
		t.Fatalf("the progress card must show the verifiable proposal: %s", raw)
	}
	adopt, reject := bindOf(t, card, "adopt_body"), bindOf(t, card, "reject_body")
	if adopt.Digest != "dg1" || reject.Digest != "dg1" {
		t.Fatalf("decision buttons must bind the exact proposal token: %+v %+v", adopt, reject)
	}
	if adopt.Issue != "541" || adopt.Root != "om_root" || adopt.Sig == "" {
		t.Fatalf("decision buttons must bind issue, topic and signature: %+v", adopt)
	}
	if rawBytes, err := json.Marshal(card); err != nil || len(rawBytes) > fsProgressCardBytes {
		t.Fatalf("progress card with proposal must fit the provider budget: %v %d", err, len(rawBytes))
	}

	// A replacement proposal on the SAME stage re-renders the same persistent
	// card at once — even inside the same-stage pulse throttle window and
	// while other todos coexist: the throttle key includes the proposal
	// brief, so a replaced proposal is never swallowed. Old buttons never
	// survive a replacement.
	pt.emit("demo", "541", proposalSummary("dg2", "再改一版"), false)
	card = progressCardOf(t, pt.waitReq())
	if got := bindOf(t, card, "adopt_body").Digest; got != "dg2" {
		t.Fatalf("a replaced proposal must rebind the buttons immediately: %q", got)
	}

	// A coexisting question keeps the buttons: the decision entry stays
	// clickable on the refreshed card while the question waits.
	withQuestion := proposalSummary("dg2", "再改一版")
	withQuestion.Pulse = "正文修改提案等待确认，团队还有一项提问等待答复"
	withQuestion.Stage = "提案与提问待确认"
	pt.clock.Add(fsProgressThrottle + time.Second)
	pt.emit("demo", "541", withQuestion, false)
	card = progressCardOf(t, pt.waitReq())
	if got := bindOf(t, card, "reject_body").Digest; got != "dg2" {
		t.Fatalf("a coexisting question must keep the decision buttons: %q", got)
	}

	// Once the proposal is decided elsewhere, the authoritative refresh
	// carries no decision entry at all — and a proposal cleared on an
	// otherwise unchanged stage re-renders immediately too.
	decided := protocol.ProgressSummary{Stage: "提案与提问待确认", Pulse: "提案已处理，团队还有一项提问等待答复",
		NeedsAction: true, ActiveAt: "14:52"}
	pt.emit("demo", "541", decided, false)
	raw = cardText(t, progressCardOf(t, pt.waitReq()))
	if strings.Contains(raw, "adopt_body") || strings.Contains(raw, "正文修改提案待确认") {
		t.Fatalf("a decided proposal must leave the refreshed card: %s", raw)
	}
}

func TestProgressCardProposalDecisionCallback(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "541", "oc_g", "om_root", "ou_a", false)
	pt.desk.addItem("demo", proposalItem("dg1"))
	pt.emit("demo", "541", proposalSummary("dg1", "修正后的验收"), true)
	card := progressCardOf(t, pt.waitReq())
	msgID := progressCardID(pt, "541")
	adopt, reject := bindOf(t, card, "adopt_body"), bindOf(t, card, "reject_body")
	click := func(eventID, openID string, b cardBind) *larkcallback.CardActionTriggerResponse {
		return pt.hub.handleCardAction(cardEvent(t, eventID, "cli_x", "oc_g", msgID, openID, bindMap(t, b), nil))
	}

	// Another participant is not an allowed user at all: refused before any
	// action, toast only.
	if resp := click("ev-b1", "ou_b", adopt); !wantToast(resp, "error", "未授权用户") {
		t.Fatalf("unauthorized click must be refused: %+v", resp)
	}
	assertActCount(t, pt.desk, 0)

	// The original proposer adopts in place; the response is the acceptance
	// toast WITHOUT a raw replacement card — a raw card here would overwrite
	// the newest shared content of the persistent progress card for every
	// viewer.
	resp := click("ev-a1", "ou_a", adopt)
	if !wantToast(resp, "success", "已受理") {
		t.Fatalf("proposer adopt must be accepted: %+v", resp)
	}
	if resp.Card != nil {
		t.Fatalf("a shared-card callback must never return a raw replacement card: %+v", resp.Card)
	}
	acts := waitActs(t, pt.desk, 1)
	if acts[0].Action != "adopt_body" || acts[0].Digest != "dg1" || acts[0].Issue != "541" {
		t.Fatalf("expected adopt_body bound to dg1: %+v", acts[0])
	}
	// The decision truth reaches the original topic as a receipt through the
	// card_result notice mechanism; the shared card is never patched from the
	// callback path — the authoritative progress tick owns it.
	receiptOf(pt, "已确认采纳正文修改")
	pt.assertNoReq()

	// The authoritative tick re-renders the shared card without the decided
	// entry — immediately, since the proposal brief changed.
	pt.emit("demo", "541", protocol.ProgressSummary{Stage: "提案待确认",
		Pulse: "请确认正文修改提案。", NeedsAction: true, ActiveAt: "14:52"}, false)
	req := pt.waitReq()
	if req.kind != "patch" || req.id != msgID {
		t.Fatalf("the authoritative refresh must patch the progress card in place: %+v", req)
	}
	refreshed := cardText(t, progressCardOf(t, req))
	if strings.Contains(refreshed, "adopt_body") {
		t.Fatalf("the decided proposal's buttons must be gone: %s", refreshed)
	}
	if !strings.Contains(refreshed, "阶段：") {
		t.Fatalf("the card must keep its progress character: %s", refreshed)
	}

	// A repeated click on the same proposal is refused without acting again.
	if resp := click("ev-a2", "ou_a", reject); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("a repeated decision on the same proposal must be deduped: %+v", resp)
	}
	assertActCount(t, pt.desk, 1)

	// A click bound to a replaced proposal never acts: the run refuses it by
	// token against the desk's live item and reports the refusal as a topic
	// receipt — never as a patch over the shared card.
	patchItem(t, pt.desk, "demo", "541", func(it *protocol.Item) { it.Proposal = proposalItem("dg3").Proposal })
	stale := cardBind{App: "cli_x", Project: "demo", Issue: "541", Root: "om_root",
		Status: "needs_input", Digest: "dg2", Action: "adopt_body"}.signed("s3cret-app")
	if resp := click("ev-a4", "ou_a", stale); !wantToast(resp, "success", "已受理") {
		t.Fatalf("a signed stale click is still accepted for checking: %+v", resp)
	}
	receiptOf(pt, "提案已处理或有更新")
	pt.assertNoReq()
	assertActCount(t, pt.desk, 1)
}

// A proposal processed through another entry leaves the desk without an
// open proposal: a late click on the progress card refuses honestly as a
// topic receipt and never touches the shared card.
func TestProgressCardProposalDecidedElsewhere(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "541", "oc_g", "om_root", "ou_a", false)
	pt.desk.addItem("demo", proposalItem("dg1"))
	pt.emit("demo", "541", proposalSummary("dg1", "修正后的验收"), true)
	card := progressCardOf(t, pt.waitReq())
	msgID := progressCardID(pt, "541")
	reject := bindOf(t, card, "reject_body")

	// The other entry consumed the proposal before the card click lands.
	patchItem(t, pt.desk, "demo", "541", func(it *protocol.Item) { it.Proposal = nil })
	resp := pt.hub.handleCardAction(cardEvent(t, "ev-x1", "cli_x", "oc_g", msgID, "ou_a", bindMap(t, reject), nil))
	if !wantToast(resp, "success", "已受理") || resp.Card != nil {
		t.Fatalf("a signed click is accepted for checking, toast only: %+v", resp)
	}
	assertActCount(t, pt.desk, 0)
	receiptOf(pt, "提案已处理或有更新")
	pt.assertNoReq()
}

// A read failure before the desk action is reported honestly as a topic
// receipt — never misrendered onto the shared card.
func TestProgressCardProposalReadFailureReceipt(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "541", "oc_g", "om_root", "ou_a", false)
	pt.desk.addItem("demo", proposalItem("dg1"))
	pt.desk.itemErr = errors.New("desk read failed")
	pt.emit("demo", "541", proposalSummary("dg1", "修正后的验收"), true)
	card := progressCardOf(t, pt.waitReq())
	msgID := progressCardID(pt, "541")
	adopt := bindOf(t, card, "adopt_body")

	resp := pt.hub.handleCardAction(cardEvent(t, "ev-r1", "cli_x", "oc_g", msgID, "ou_a", bindMap(t, adopt), nil))
	if !wantToast(resp, "success", "已受理") || resp.Card != nil {
		t.Fatalf("the click is accepted for checking, toast only: %+v", resp)
	}
	assertActCount(t, pt.desk, 0)
	receiptOf(pt, "读取工单失败")
	pt.assertNoReq()
}

// An act failure after the desk refused or failed is reported as a topic
// receipt too; the shared card stays under the authoritative tick's
// exclusive write.
func TestProgressCardProposalActFailureReceipt(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "541", "oc_g", "om_root", "ou_a", false)
	pt.desk.addItem("demo", proposalItem("dg1"))
	pt.desk.actErr = errors.New("desk act failed")
	pt.emit("demo", "541", proposalSummary("dg1", "修正后的验收"), true)
	card := progressCardOf(t, pt.waitReq())
	msgID := progressCardID(pt, "541")
	adopt := bindOf(t, card, "adopt_body")

	resp := pt.hub.handleCardAction(cardEvent(t, "ev-f1", "cli_x", "oc_g", msgID, "ou_a", bindMap(t, adopt), nil))
	if !wantToast(resp, "success", "已受理") || resp.Card != nil {
		t.Fatalf("the click is accepted for checking, toast only: %+v", resp)
	}
	receiptOf(pt, "操作失败")
	pt.assertNoReq()
}

// An independent proposal card keeps its original contract: the raw
// processing card replaces the clicked card in place, and the outcome is
// patched onto that card.
func TestIndependentProposalCardKeepsRawContract(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "541", "oc_g", "om_root", "ou_a", false)
	pt.desk.addItem("demo", proposalItem("dg1"))
	b := cardBind{App: "cli_x", Project: "demo", Issue: "541", Root: "om_root",
		Status: "needs_input", Digest: "dg1", Action: "adopt_body"}.signed("s3cret-app")
	resp := pt.hub.handleCardAction(cardEvent(t, "ev-i1", "cli_x", "oc_g", "om_other", "ou_a", bindMap(t, b), nil))
	if resp == nil || resp.Toast == nil || resp.Card == nil || resp.Card.Type != "raw" {
		t.Fatalf("an independent card click must return the raw processing card: %+v", resp)
	}
	acts := waitActs(t, pt.desk, 1)
	if acts[0].Action != "adopt_body" || acts[0].Digest != "dg1" {
		t.Fatalf("expected adopt_body bound to dg1: %+v", acts[0])
	}
	req := pt.waitReq()
	if req.kind != "patch" || req.id != "om_other" {
		t.Fatalf("the independent card outcome patches the clicked card: %+v", req)
	}
	// The response audit records exactly what was returned: the raw
	// processing card, with its version — unlike a shared progress-card
	// callback, which returns a toast only and audits no card version.
	respEv := waitAudit(t, pt.desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == "card_response" && e.Audit.RequestID == "card-ev-i1"
	})
	if respEv.Audit.Outcome != "returned" || respEv.Audit.Version == "" ||
		respEv.Audit.Effect != "callback response processing card" {
		t.Fatalf("the independent click must audit the returned processing card version: %+v", respEv.Audit)
	}
}
