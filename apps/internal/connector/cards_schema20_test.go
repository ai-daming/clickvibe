package connector

import (
	"encoding/json"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"strings"
	"testing"
	"time"
)

// requireTopLevelButtons decodes a schema 2.0 card and rejects any
// action_group or nested element container: Feishu card JSON 2.0 has no
// action_group component, so buttons must sit directly in body.elements.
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
			t.Fatalf("schema 2.0 card must not contain action_group or nested elements: %s", raw)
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

// When the actual card send fails, the start-card path keeps the redacted
// diagnostic log line and records a failed start_card audit fact.
func TestStartCardSendFailureLogAndAudit(t *testing.T) {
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
	if strings.Contains(line, "card-secret") {
		t.Fatalf("failure log must stay redacted: %s", line)
	}
	// An HTTP 500 is a known failure whose outcome the provider reported;
	// the fact records it redacted either way.
	failed := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "start_card" &&
			(e.Audit.Outcome == "failed" || e.Audit.Outcome == "unconfirmed")
	})
	if failed.Audit.Reason == "" || strings.Contains(failed.Audit.Reason, "card-secret") ||
		failed.Audit.RequestID != "feishu-m1-start" {
		t.Fatalf("failed start_card audit must keep a redacted reason and the request key: %+v", failed.Audit)
	}
	// No card reached the platform.
	select {
	case got := <-fake.cards:
		t.Fatalf("failed send must not deliver a card: %+v", got)
	case <-time.After(120 * time.Millisecond):
	}
}
