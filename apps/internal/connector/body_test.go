package connector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// proposalItem carries an open proposal: Digest is the issue version it is
// bound to, ID is the proposal's own token every decision must name.
func proposalItem(id string) protocol.Item {
	return protocol.Item{
		Issue:    protocol.Issue{ID: "541", Title: "登录错位", Body: "当前的验收正文"},
		Status:   "needs_input",
		Detail:   "验收标准需要修正",
		PR:       protocol.PR{Head: "abc123"},
		Proposal: &protocol.Proposal{Title: "修正后的验收", Body: "## Acceptance Criteria\n- [ ] 修复登录超时", Reason: "用户改了验收", Digest: "iss-541-v1", ID: id},
	}
}

// The Web entry confirms only the original proposer: the owner of the
// conversation that created the issue. Any other identity — no binding, an
// issue-page chat, or a reused topic — is refused before the desk sees an
// action, and the digest binds the decision to the proposal the user saw.
func TestWebBodyDecisionProposerOnly(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", proposalItem("dg1"))
	e := mustEngine(t, d, nil, t.TempDir())
	ctx := context.Background()
	decide := func(user string, accept bool, digest string) error {
		return e.DecideBody(ctx, user, "demo", "541", accept, digest, "")
	}
	// No conversation binding at all: refused without acting.
	if err := decide("web:basic:bob", true, "dg1"); err == nil || !strings.Contains(err.Error(), "仅原提出人") {
		t.Fatalf("missing binding must be refused: %v", err)
	}
	if len(d.acts) != 0 {
		t.Fatalf("no desk action may run: %+v", d.acts)
	}
	// An issue-page development chat is not a proposer binding.
	e.mu.Lock()
	dev := e.st.newConversation("development", "web:basic:carol", "demo", "")
	dev.IssueID = "541"
	e.mu.Unlock()
	if err := decide("web:basic:carol", true, "dg1"); err == nil || !strings.Contains(err.Error(), "仅原提出人") {
		t.Fatalf("development chat must not confirm: %v", err)
	}
	// A reused binding (adopted someone else's issue) must not escalate.
	e.mu.Lock()
	rw := e.st.newConversation("web", "web:basic:dave", "demo", "")
	rw.IssueID, rw.Reused = "541", true
	e.mu.Unlock()
	if err := decide("web:basic:dave", true, "dg1"); err == nil || !strings.Contains(err.Error(), "仅原提出人") {
		t.Fatalf("reused binding must not confirm: %v", err)
	}
	// The original proposer confirms, bound to the exact proposal digest.
	e.mu.Lock()
	pv := e.st.newConversation("web", "web:basic:alice", "demo", "")
	pv.IssueID = "541"
	e.mu.Unlock()
	if err := decide("web:basic:alice", true, "stale"); err == nil || !strings.Contains(err.Error(), "提案已更新") {
		t.Fatalf("a stale view must refuse: %v", err)
	}
	if len(d.acts) != 0 {
		t.Fatalf("no desk action may run on a stale digest: %+v", d.acts)
	}
	if err := decide("web:basic:alice", true, "dg1"); err != nil {
		t.Fatal(err)
	}
	if len(d.acts) != 1 || d.acts[0].Action != "adopt_body" || d.acts[0].Issue != "541" || d.acts[0].Digest != "dg1" {
		t.Fatalf("expected one adopt_body action bound to the proposal: %+v", d.acts)
	}
	// After the proposal is gone the entry reports there is nothing to decide.
	patchItem(t, d, "demo", "541", func(it *protocol.Item) { it.Proposal = nil })
	if err := decide("web:basic:alice", true, "dg1"); err == nil || !strings.Contains(err.Error(), "没有待确认") {
		t.Fatalf("completed proposal must refuse a repeat: %v", err)
	}
	if len(d.acts) != 1 {
		t.Fatalf("duplicate submissions must not act: %+v", d.acts)
	}
}

// The HTTP route carries the authenticated session identity and passes the
// digest; a foreign user gets 403 without a desk action.
func TestWebBodyDecisionHTTPRoute(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", proposalItem("dg1"))
	h, err := New(d, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	c := newClient(t, srv)
	// The proposer's binding comes from this connector: a conversation owned
	// by the same authenticated user, exactly like the console's 需求会话 flow
	// (direct create is retired; the session chain still binds the proposer).
	issueID := "d555"
	h.eng.mu.Lock()
	pv := h.eng.st.newConversation("web", "web:basic:alice", "demo", "")
	pv.IssueID = issueID
	h.eng.mu.Unlock()
	// The desk now carries the open proposal on that very issue.
	prop := proposalItem("dg1")
	prop.Issue.ID = issueID
	d.addItem("demo", prop)
	post := func(user, payload string) (*http.Response, []byte) {
		return c.do("POST", "/api/issues/body", "application/json", payload, user)
	}
	if res, _ := post("bob", `{"project":"demo","issue":"`+issueID+`","accept":true,"digest":"dg1"}`); res.StatusCode != 403 {
		t.Fatalf("non-proposer must get 403, got %d", res.StatusCode)
	}
	assertActCount(t, d, 0)
	// A request without an explicit accept is never a rejection.
	if res, _ := post("alice", `{"project":"demo","issue":"`+issueID+`","digest":"dg1"}`); res.StatusCode != 400 {
		t.Fatalf("missing accept must 400, got %d", res.StatusCode)
	}
	// The generic action endpoint must never decide a body proposal.
	res, _ := c.do("POST", "/api/actions", "application/json", `{"project":"demo","issue":"`+issueID+`","action":"adopt_body"}`, "alice")
	if res.StatusCode != 400 {
		t.Fatalf("generic adopt_body must be refused, got %d", res.StatusCode)
	}
	assertActCount(t, d, 0)
	res, body := post("alice", `{"project":"demo","issue":"`+issueID+`","accept":false,"digest":"dg1"}`)
	if res.StatusCode != 200 || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("proposer reject: %d %s", res.StatusCode, body)
	}
	acts := waitActs(t, d, 1)
	if acts[0].Action != "reject_body" || acts[0].Digest != "dg1" {
		t.Fatalf("expected a bound reject_body: %+v", acts)
	}
	// A proposal replaced on the same issue version carries a new token: the
	// old digest is refused, the new one decides.
	patchItem(t, d, "demo", issueID, func(it *protocol.Item) { it.Proposal = proposalItem("dg2").Proposal })
	if res, _ = post("alice", `{"project":"demo","issue":"`+issueID+`","accept":true,"digest":"dg1"}`); res.StatusCode != 409 {
		t.Fatalf("an old binding must get 409, got %d", res.StatusCode)
	}
	assertActCount(t, d, 1)
	if res, body = post("alice", `{"project":"demo","issue":"`+issueID+`","accept":true,"digest":"dg2"}`); res.StatusCode != 200 {
		t.Fatalf("the replacement decides: %d %s", res.StatusCode, body)
	}
	acts = waitActs(t, d, 2)
	if acts[1].Action != "adopt_body" || acts[1].Digest != "dg2" {
		t.Fatalf("expected the replacement adopted: %+v", acts)
	}
	// The digest is required: a client without it cannot decide blind.
	if res, _ := post("alice", `{"project":"demo","issue":"`+issueID+`","accept":true}`); res.StatusCode != 400 {
		t.Fatalf("missing digest must 400, got %d", res.StatusCode)
	}
	assertActCount(t, d, 2)
}

// proposalButtons parses one card's signed buttons and asserts the card
// carries only the two decision buttons — never a reply form, which the
// program would refuse for a running item.
func proposalButtons(t *testing.T, raw string) map[string]cardBind {
	t.Helper()
	var doc struct {
		Schema string `json:"schema"`
		Body   struct {
			Elements []cardElement `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("card json: %v", err)
	}
	out := map[string]cardBind{}
	input := false
	for _, el := range doc.Body.Elements {
		// Our card contract puts buttons at the top level of body.elements;
		// the action_group container is not supported in schema 2.0.
		if el.Tag == "action_group" || len(el.Elements) > 0 {
			t.Fatalf("schema 2.0 proposal card must not nest buttons in an action_group: %s", raw)
		}
		if el.Tag == "input" && el.Name == "feedback" {
			input = true
		}
		for _, b := range el.Behaviors {
			if b.Value.Action != "" {
				out[b.Value.Action] = b.Value
			}
		}
	}
	if doc.Schema != "2.0" || input || out["adopt_body"].Sig == "" || out["reject_body"].Sig == "" || len(out) != 2 {
		t.Fatalf("proposal card must carry exactly the two signed decision buttons and no form: %s", raw)
	}
	return out
}

type cardElement struct {
	Tag       string `json:"tag"`
	Name      string `json:"name"`
	Content   string `json:"content"`
	FormAs    string `json:"form_action_type"`
	Behaviors []struct {
		Value cardBind `json:"value"`
	} `json:"behaviors"`
	Elements []cardElement `json:"elements"`
}

// The Feishu proposal card shows the proposed content with reason, carries
// signed accept and reject buttons bound to the proposal token, and only
// the original proposer in the original topic can click them.
// Fixture note: the Feishu card flow below and the integration race use
// trusted Feishu-equivalent fixtures (card fakes driven through
// handleCardAction, or the exact desk.Act call the signed-card flow issues),
// not real Feishu HTTP; no Feishu sandbox round-trip is covered.
func TestFeishuBodyProposalCardFlow(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	ctx := context.Background()
	item := cardItem(t, desk, "demo", proposalItem("dg1"))
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "541", false)
	if _, err := h.sendActions(ctx, "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	raw := waitChan(t, fake.cards).cardRaw
	buttons := proposalButtons(t, raw)
	adopt, reject := buttons["adopt_body"], buttons["reject_body"]
	if adopt.Digest != "dg1" || reject.Digest != "dg1" {
		t.Fatalf("decision buttons must be bound to the proposal token: %+v", buttons)
	}
	if !strings.Contains(raw, "提议正文") || !strings.Contains(raw, "修复登录超时") || !strings.Contains(raw, "普通回复不构成确认") {
		t.Fatalf("the card must show the proposal and the confirmation rule: %s", raw)
	}
	// A repeated send for the same proposal keeps the stable uuid.
	if _, err := h.sendActions(ctx, "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	if again := waitChan(t, fake.cards); again.uuid != replyUUID("k1/actions") {
		t.Fatalf("stable uuid required: %q", again.uuid)
	}
	click := func(eventID, openID string, b cardBind) *larkcallback.CardActionTriggerResponse {
		return h.handleCardAction(cardEvent(t, eventID, "cli_card", "oc_g", "om_"+eventID, openID, bindMap(t, b), nil))
	}
	// Another participant in the same topic is not the proposer.
	if resp := click("ev-b1", "ou_b", adopt); !wantToast(resp, "error", "仅原提出人") {
		t.Fatalf("non-proposer must be refused: %+v", resp)
	}
	assertActCount(t, desk, 0)
	// The owner accepts; the desk action runs exactly once per click.
	if resp := click("ev-a1", "ou_a", adopt); !wantToast(resp, "success", "已受理") {
		t.Fatalf("owner adopt must be accepted: %+v", resp)
	}
	acts := waitActs(t, desk, 1)
	if acts[0].Action != "adopt_body" || acts[0].Issue != "541" {
		t.Fatalf("expected adopt_body: %+v", acts)
	}
	// Platform redelivery of the same click never acts twice.
	if resp := click("ev-a1", "ou_a", adopt); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("card replay must be deduped: %+v", resp)
	}
	assertActCount(t, desk, 1)
	// Reject through the same card rules.
	if resp := click("ev-a2", "ou_a", reject); !wantToast(resp, "success", "已受理") {
		t.Fatalf("owner reject must be accepted: %+v", resp)
	}
	acts = waitActs(t, desk, 2)
	if acts[1].Action != "reject_body" {
		t.Fatalf("expected reject_body: %+v", acts)
	}
	// A card kept from an older proposal cannot act on a newer one: the run
	// refuses by token and patches the card with the reason.
	newItem := proposalItem("dg2")
	patchItem(t, desk, "demo", "541", func(it *protocol.Item) { it.Proposal = newItem.Proposal })
	if resp := click("ev-a3", "ou_a", adopt); !wantToast(resp, "success", "已受理") {
		t.Fatalf("a signed card is still accepted for checking: %+v", resp)
	}
	// Earlier decisions already patched their cards; find the stale refusal.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case patch := <-fake.patches:
			if strings.Contains(patch.cardRaw, "提案已处理或有更新") {
				goto refused
			}
		case <-deadline:
			t.Fatal("timed out waiting for the stale-card refusal patch")
		}
	}
refused:
	assertActCount(t, desk, 2)
}

// The proposal item reaches a bound topic's words round untouched: ordinary
// words stay an ordinary comment and never act, while the item the channel
// renders carries the proposal for the decision entry.
func TestFeishuProposalWordsStayComments(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", proposalItem("dg1"))
	e := mustEngine(t, d, nil, t.TempDir())
	e.cfg.setModel(t, []string{"/bin/sh", "-c", "echo unexpected-model-round >&2; exit 3"})
	e.mu.Lock()
	c := fsOwnedConv(e, "sender", "demo", "chat")
	c.IssueID = "541"
	e.mu.Unlock()
	turn, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat", Root: "topic"}, "sender", "提案里圆角改成 8px")
	if err != nil {
		t.Fatal(err)
	}
	if turn.Item == nil || turn.Item.Proposal == nil || turn.Item.Proposal.ID != "dg1" {
		t.Fatalf("the item must carry the proposal: %+v", turn.Item)
	}
	if len(d.comments) != 1 || d.comments[0].Text != "提案里圆角改成 8px" || d.comments[0].RequestID == "" {
		t.Fatalf("ordinary words stay an ordinary comment: %+v", d.comments)
	}
	if len(d.acts) != 0 {
		t.Fatalf("words must never act: %+v", d.acts)
	}
}
