package connector

// Shared test helpers and #1142 behaviour tests: every execution-time
// outbound (progress card, approval card, Lead question, completion notice)
// targets the issue's dedicated auto topic; the original demand topic keeps
// only the weak association and the one "已创建 #xxx" receipt of its own
// start click.

import (
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// newCardHubShared is newCardHub over an explicit data directory and desk,
// so restart scenarios can reopen the same persisted state.
func newCardHubShared(t *testing.T, fake *cardFake, desk *mockDesk, dir, baseURL string) *feishuHub {
	t.Helper()
	cfg := Config{DataDir: dir}
	cfg.Feishu = FeishuConfig{
		BaseURL: baseURL, AppID: "cli_card", AppSecret: "card-secret", VerificationToken: "vtok-card",
		Project: "demo", AllowedUsers: []string{"ou_a", "ou_b", "ou_app"}, Approvers: []string{"ou_app"},
	}
	eng, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	h := newFeishuHub(eng, cfg.Feishu)
	// Same drain contract as newCardHub: trailing store writes from the
	// message workers and card-action goroutines must not race the data
	// directory's removal when this dir is a managed TempDir.
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for !h.idle() {
			if time.Now().After(deadline) {
				t.Logf("hub did not drain before cleanup: %d in flight, %d queued", h.inflight.Load(), len(h.queue))
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	return h
}

// readDump reads one captured fixture slot (see fixture_sink_test.go).
func readDump(t *testing.T, sink *fixtureSink, slot string) string {
	t.Helper()
	return sink.get(t, slot)
}

// bindDemandTopic binds a demand-topic conversation fixture with the weak
// issue association (#1142): the conversation keeps the binding for
// evidence, debugging and reads, and never receives execution notices.
func bindDemandTopic(t *testing.T, h *feishuHub, chat, root, openID, issue string) *conversation {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, chat, root, openID), h.cfg.Project, chat)
	c.Root, c.IssueID = root, issue
	return c
}

// TestDemandTopicKeepsWeakBindingOnly drives the unified rule through the
// real progress entry: a demand topic bound to an issue receives no
// progress traffic at all — the first started tick anchors the dedicated
// auto topic in the demand topic's group and the card gathers there —
// while the weak association stays persisted on the demand conversation.
func TestDemandTopicKeepsWeakBindingOnly(t *testing.T) {
	fake := newCardFake()
	h := newCardHubShared(t, fake, newMockDesk(), t.TempDir(), fake.server(t).URL)
	bindDemandTopic(t, h, "oc_g", "om_root1", "ou_a", "demo-1")

	h.onProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
	// The anchor text opens the dedicated topic in the same group...
	anchorRoot := ""
	select {
	case r := <-fake.replyRoots:
		anchorRoot = r
	case <-time.After(5 * time.Second):
		t.Fatal("the dedicated topic was never anchored")
	}
	if anchorRoot != "oc_g" {
		t.Fatalf("the anchor must post into the demand topic's group, got %q", anchorRoot)
	}
	// ...and the progress card gathers in its thread.
	card := waitChan(t, fake.cards)
	if card.root == "oc_g" || card.root == "" || !strings.Contains(card.cardRaw, "开发进展") {
		t.Fatalf("the progress card must gather under the anchor, got %+v", card)
	}
	select {
	case extra := <-fake.cards:
		t.Fatalf("exactly one progress card expected, got a second: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}
	// The demand conversation keeps its weak association, and the dedicated
	// conversation carries the bound root and the card slot.
	h.eng.mu.Lock()
	var demand *conversation
	var auto *conversation
	for _, c := range h.eng.st.st.Convs {
		if c.Auto && c.IssueID == "demo-1" {
			auto = c
		} else if c.Root == "om_root1" && !c.Reused {
			demand = c
		}
	}
	h.eng.mu.Unlock()
	if demand == nil || demand.IssueID != "demo-1" || demand.Auto {
		t.Fatalf("the weak association must stay on the demand conversation: %+v", demand)
	}
	if auto == nil || auto.Root != card.root || auto.RootPending != nil ||
		auto.progressCardIDFor("demo-1") != card.msgID {
		t.Fatalf("the dedicated conversation must carry the binding and the card slot: %+v", auto)
	}
	// A follow-up tick patches the same dedicated card; the demand topic
	// stays silent.
	h.onProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "审查中"}, true)
	again := waitChan(t, fake.patches)
	if again.root != card.msgID || !strings.Contains(again.cardRaw, "审查中") {
		t.Fatalf("follow-up ticks must patch the dedicated card: %+v", again)
	}
	select {
	case extra := <-fake.cards:
		t.Fatalf("never a second card: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}
}
