package connector

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"strings"
	"testing"
	"time"
)

// requireTopLevelButtons decodes a schema 2.0 card and checks our card
// contract: signed buttons sit directly in body.elements, mirroring the
// online-verified actionCard layout. action_group is not a supported
// schema 2.0 component, and this card does not nest buttons in containers.
func requireTopLevelButtons(t *testing.T, raw string) map[string]cardBind {
	t.Helper()
	var doc struct {
		Schema string `json:"schema"`
		Body   struct {
			Elements []struct {
				Tag       string `json:"tag"`
				Behaviors []struct {
					Value cardBind `json:"value"`
				} `json:"behaviors"`
				Elements []struct {
					Tag string `json:"tag"`
				} `json:"elements"`
			} `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("card json: %v", err)
	}
	if doc.Schema != "2.0" {
		t.Fatalf("card schema must be 2.0, got %q", doc.Schema)
	}
	out := map[string]cardBind{}
	for _, el := range doc.Body.Elements {
		if el.Tag == "action_group" || len(el.Elements) > 0 {
			t.Fatalf("card must carry buttons at the top level of body.elements, no action_group or nested elements: %s", raw)
		}
		if el.Tag == "button" && len(el.Behaviors) == 1 {
			out[el.Behaviors[0].Value.Action] = el.Behaviors[0].Value
		}
	}
	return out
}

// The start card renders as schema 2.0 with the signed button at the top
// level of body.elements; the round-bound signature stays intact.
func TestStartCardSchema20TopLevelButton(t *testing.T) {
	h, _ := newCardHub(t, newCardFake(), t.TempDir())
	card := h.startCard("om_root9", "rnd9")
	raw, _ := json.Marshal(card)
	buttons := requireTopLevelButtons(t, string(raw))
	b, ok := buttons["start"]
	if !ok || b.Sig == "" || b.Round != "rnd9" || b.Root != "om_root9" || b.Issue != "" || b.Status != "" {
		t.Fatalf("start button must bind the round token only: %+v", b)
	}
	if !b.verify("card-secret") {
		t.Fatal("start button signature must verify")
	}
}

// The proposal card renders as schema 2.0 with the two signed decision
// buttons at the top level of body.elements, bound to the proposal token.
func TestProposalCardSchema20TopLevelButtons(t *testing.T) {
	h, desk := newCardHub(t, newCardFake(), t.TempDir())
	item := cardItem(t, desk, "demo", proposalItem("dg9"))
	card := h.proposalCard(item, "om_root9")
	raw, _ := json.Marshal(card)
	buttons := requireTopLevelButtons(t, string(raw))
	if len(buttons) != 2 {
		t.Fatalf("proposal card must carry exactly two buttons: %s", raw)
	}
	for action, want := range map[string]string{"adopt_body": "dg9", "reject_body": "dg9"} {
		b, ok := buttons[action]
		if !ok || b.Sig == "" || b.Digest != want || b.Action != action {
			t.Fatalf("%s button must be signed and bound to the proposal digest: %+v", action, b)
		}
		if !b.verify("card-secret") {
			t.Fatalf("%s button signature must verify: %+v", action, b)
		}
	}
}

// The recorded production failure (v1.34.0) was Feishu rejecting the actual
// start-card POST with HTTP 400 — an explicit refusal before dispatch. The
// diagnostic must carry the card phase and status, and the audit fact must
// record the exact failed outcome and cause.
func TestStartCardSendRejected400LogAndAudit(t *testing.T) {
	fake := newCardFake()
	fake.fail = true
	fake.failStatus = http.StatusBadRequest
	h, desk := newCardHub(t, fake, t.TempDir())
	logs := make(chan string, 4)
	h.logf = func(format string, args ...any) { logs <- fmt.Sprintf(format, args...) }
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	bindConv(t, h, "oc_g", "om_root4", "ou_a", "", false)
	h.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: "om_root4",
		Who:  fsIdentity(fsChatGrp, "oc_g", "om_root4", "ou_a"),
		User: "ou_a", MsgID: "m1", Text: "修复登录超时", Project: "demo"})
	// The fake fails every post, so the discussion reply itself also fails;
	// the start-card send failure must still be logged and audited.
	deadline := time.After(5 * time.Second)
	var line string
	for {
		select {
		case got := <-logs:
			if strings.Contains(got, "开始开发卡片发送失败") {
				line = got
				goto logged
			}
		case <-deadline:
			t.Fatal("timed out waiting for the start card failure log")
		}
	}
logged:
	if !strings.Contains(line, "intake: feishu 开始开发卡片发送失败：feishu card: http 400") {
		t.Fatalf("failure log must keep the card phase and HTTP status: %s", line)
	}
	if strings.Contains(line, "card-secret") {
		t.Fatalf("failure log must stay redacted: %s", line)
	}
	// A 4xx is a definite refusal: the exact failed outcome and cause.
	// The stable round-bound request key (not the triggering message id).
	failed := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "start_card" && e.Audit.Outcome == "failed"
	})
	h.eng.mu.Lock()
	var round string
	for _, cc := range h.eng.st.st.Convs {
		if cc.Root == "om_root4" {
			round = cc.DevRound
		}
	}
	h.eng.mu.Unlock()
	if failed.Audit.Reason != "feishu card: http 400" || round == "" ||
		failed.Audit.RequestID != "feishu-start-"+round {
		t.Fatalf("failed start_card audit must record the exact cause and round key: %+v round=%q", failed.Audit, round)
	}
	// No card reached the platform.
	select {
	case got := <-fake.cards:
		t.Fatalf("failed send must not deliver a card: %+v", got)
	case <-time.After(120 * time.Millisecond):
	}
}

// An HTTP 500 on the send leaves the delivery outcome unknown: the provider
// may have dispatched the message despite the error, so the audit records
// the unconfirmed outcome, redacted.
func TestStartCardSendFailure500Unconfirmed(t *testing.T) {
	fake := newCardFake()
	fake.fail = true
	h, desk := newCardHub(t, fake, t.TempDir())
	logs := make(chan string, 4)
	h.logf = func(format string, args ...any) { logs <- fmt.Sprintf(format, args...) }
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	bindConv(t, h, "oc_g", "om_root4", "ou_a", "", false)
	h.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: "om_root4",
		Who:  fsIdentity(fsChatGrp, "oc_g", "om_root4", "ou_a"),
		User: "ou_a", MsgID: "m1", Text: "修复登录超时", Project: "demo"})
	deadline := time.After(5 * time.Second)
	for {
		select {
		case got := <-logs:
			if strings.Contains(got, "开始开发卡片发送失败") {
				goto logged
			}
		case <-deadline:
			t.Fatal("timed out waiting for the start card failure log")
		}
	}
logged:
	failed := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "start_card" && e.Audit.Outcome == "unconfirmed"
	})
	h.eng.mu.Lock()
	var round string
	for _, cc := range h.eng.st.st.Convs {
		if cc.Root == "om_root4" {
			round = cc.DevRound
		}
	}
	h.eng.mu.Unlock()
	if failed.Audit.Reason != "feishu card: http 500" || round == "" ||
		failed.Audit.RequestID != "feishu-start-"+round {
		t.Fatalf("unconfirmed start_card audit must record the exact cause and round key: %+v round=%q", failed.Audit, round)
	}
}
