package connector

// #972 regression: the shared progress card carries the open body proposal
// with two signed decision buttons through continuous refreshes and
// coexisting questions, the original proposer decides in place, and the
// decided (or replaced, or elsewhere-processed) proposal's buttons
// disappear without ever patching an unrelated result card over the
// progress card or misreporting a card-update failure as a decision result.

import (
	"encoding/json"
	"net/http"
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

	// A replacement proposal on the same stage re-renders the same persistent
	// card with the new token: old buttons never survive a replacement.
	pt.clock.Add(fsProgressThrottle + time.Second) // leave the same-stage throttle window
	pt.emit("demo", "541", proposalSummary("dg2", "再改一版"), false)
	card = progressCardOf(t, pt.waitReq())
	if got := bindOf(t, card, "adopt_body").Digest; got != "dg2" {
		t.Fatalf("a replaced proposal must rebind the buttons: %q", got)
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

	// Once the proposal is decided elsewhere, the refreshed card carries no
	// decision entry at all.
	decided := protocol.ProgressSummary{Stage: "等待答复", Pulse: "提案已处理。",
		NeedsAction: true, ActiveAt: "14:52"}
	pt.clock.Add(fsProgressThrottle + time.Second)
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

	// Another participant is not the proposer: refused before any action.
	// ou_b is not an allowed user at all: refused before any action.
	if resp := click("ev-b1", "ou_b", adopt); !wantToast(resp, "error", "未授权用户") {
		t.Fatalf("unauthorized click must be refused: %+v", resp)
	}
	assertActCount(t, pt.desk, 0)

	// The original proposer adopts in place; the desk action binds the exact
	// proposal token.
	if resp := click("ev-a1", "ou_a", adopt); !wantToast(resp, "success", "已受理") {
		t.Fatalf("proposer adopt must be accepted: %+v", resp)
	}
	acts := waitActs(t, pt.desk, 1)
	if acts[0].Action != "adopt_body" || acts[0].Digest != "dg1" || acts[0].Issue != "541" {
		t.Fatalf("expected adopt_body bound to dg1: %+v", acts[0])
	}
	// The shared progress card is re-rendered in place without the decided
	// entry — never a result card over it.
	req := pt.waitReq()
	if req.kind != "patch" || req.id != msgID {
		t.Fatalf("the refresh must patch the progress card in place: %+v", req)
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

	// A click bound to a replaced proposal never acts: the run refuses by
	// token and clears the stale decision entry from the progress card.
	patchItem(t, pt.desk, "demo", "541", func(it *protocol.Item) { it.Proposal = proposalItem("dg2").Proposal })
	// A button kept from the replaced proposal carries dg1: the same-digest
	// repeat is refused by dedup without acting.
	if resp := click("ev-a3", "ou_a", adopt); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("a repeated decision on the same proposal must be deduped: %+v", resp)
	}
	// A button from the replaced card generation (dg2) is a fresh click: the
	// run refuses it by token once the proposal moves on again and clears
	// the stale entry from the progress card.
	patchItem(t, pt.desk, "demo", "541", func(it *protocol.Item) { it.Proposal = proposalItem("dg3").Proposal })
	stale := cardBind{App: "cli_x", Project: "demo", Issue: "541", Root: "om_root",
		Status: "needs_input", Digest: "dg2", Action: "adopt_body"}.signed("s3cret-app")
	if resp := click("ev-a4", "ou_a", stale); !wantToast(resp, "success", "已受理") {
		t.Fatalf("a signed stale click is still accepted for checking: %+v", resp)
	}
	req = pt.waitReq()
	refreshed = cardText(t, progressCardOf(t, req))
	if strings.Contains(refreshed, "adopt_body") {
		t.Fatalf("a replaced proposal's stale buttons must be gone: %s", refreshed)
	}
	assertActCount(t, pt.desk, 1)
	pt.assertNoReq()
}

// A proposal processed through another entry leaves the desk without an
// open proposal: a late click on the progress card refuses honestly and the
// card loses the stale entry.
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
	if !wantToast(resp, "success", "已受理") {
		t.Fatalf("a signed click is accepted for checking: %+v", resp)
	}
	assertActCount(t, pt.desk, 0)
	req := pt.waitReq()
	refreshed := cardText(t, progressCardOf(t, req))
	if strings.Contains(refreshed, "reject_body") {
		t.Fatalf("a processed proposal's buttons must be gone from the card: %s", refreshed)
	}
	pt.assertNoReq()
}

// A Feishu card-update failure must never be reported as a decision
// failure: the desk action stands, the decision truth reaches the topic as
// the fallback notice, and the failed patches stay separate card facts.
func TestProgressCardDecisionUpdateFailureHonest(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "541", "oc_g", "om_root", "ou_a", false)
	pt.desk.addItem("demo", proposalItem("dg1"))
	pt.emit("demo", "541", proposalSummary("dg1", "修正后的验收"), true)
	card := progressCardOf(t, pt.waitReq())
	msgID := progressCardID(pt, "541")
	adopt := bindOf(t, card, "adopt_body")

	pt.feishu.mu.Lock()
	pt.feishu.patchHook = func() (int, int) { return http.StatusServiceUnavailable, 1 }
	pt.feishu.mu.Unlock()
	resp := pt.hub.handleCardAction(cardEvent(t, "ev-f1", "cli_x", "oc_g", msgID, "ou_a", bindMap(t, adopt), nil))
	if !wantToast(resp, "success", "已受理") {
		t.Fatalf("the decision must be accepted regardless of card patches: %+v", resp)
	}
	acts := waitActs(t, pt.desk, 1)
	if acts[0].Action != "adopt_body" || acts[0].Digest != "dg1" {
		t.Fatalf("the decision must still act: %+v", acts[0])
	}
	// Both in-place patches fail; the fallback notice carries the decision
	// truth into the original topic.
	for i := 0; i < 2; i++ {
		if r := pt.waitReq(); r.kind != "patch" {
			t.Fatalf("expected two failed patches first, got %s", r.kind)
		}
	}
	r := pt.waitReq()
	if r.kind != "post" {
		t.Fatalf("expected the fallback notice post, got %s", r.kind)
	}
	var env struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(r.body, &env); err != nil {
		t.Fatalf("notice envelope: %v (%s)", err, r.body)
	}
	if !strings.Contains(env.Content, "已确认采纳正文修改") {
		t.Fatalf("the fallback notice must carry the decision truth: %s", env.Content)
	}
	pt.feishu.mu.Lock()
	pt.feishu.patchHook = nil
	pt.feishu.mu.Unlock()
}
