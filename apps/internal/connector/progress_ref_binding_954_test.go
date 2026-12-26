package connector

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// waitDone waits for one delivered progress tick to fully return.
func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a delivered progress tick never finished")
	}
}

// cardRefOf returns the card ledger ref recorded for msgID through the real
// send/patch entries (never seeded by the test), or nil when absent.
func cardRefOf(t *testing.T, h *feishuHub, msgID string) *fsRef {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	var out *fsRef
	for i := range h.eng.st.st.Refs {
		if h.eng.st.st.Refs[i].MsgID == msgID && h.eng.st.st.Refs[i].Kind == fsRefCard {
			r := h.eng.st.st.Refs[i]
			out = &r
		}
	}
	return out
}

// waitStartRefBound polls until the card ref for msgID is bound to wantIssue
// with the start fact — the exact reference, same scope, never re-labelled.
func waitStartRefBound(t *testing.T, h *feishuHub, msgID, wantIssue string) fsRef {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if r := cardRefOf(t, h, msgID); r != nil && r.Issue == wantIssue && r.Fact == "start" &&
			r.Chat == "oc_g" && r.AppID == h.cfg.AppID && r.Project == "demo" {
			return *r
		}
		time.Sleep(10 * time.Millisecond)
	}
	r := cardRefOf(t, h, msgID)
	t.Fatalf("no bound start ref for %s (want issue %s): %+v", msgID, wantIssue, r)
	return fsRef{}
}

// TestStartCardRefBoundWhenDisplayMissed954 is the discriminating check for
// the pre-issue reference gap: whenever the confirmed「已建单」display PATCH
// is missed, the pre-issue start card's ledger ref used to stay unbound, so
// a later quote carried a stale locator. All entry points here are real —
// the card callback handleCardAction, the registered progress entry
// desk.emitProgress / h.onProgress and a restart reload — against the
// Feishu HTTP fake whose sends/patches record the refs; the test never
// seeds a ref by hand. Each subtest also pins: exactly one issue created,
// never a second card, and the slot stays the clicked card.
func TestStartCardRefBoundWhenDisplayMissed954(t *testing.T) {
	t.Run("progress arrives first, start display yields", func(t *testing.T) {
		old := fsProgressHoldWait
		fsProgressHoldWait = 150 * time.Millisecond
		defer func() { fsProgressHoldWait = old }()

		fake := newCardFake()
		h, desk := newCardHub(t, fake, t.TempDir())
		h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
		p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
		h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

		// Park the round after the bind/claim: the callback never reaches
		// its display patch before the hold budget expires.
		gate := make(chan struct{})
		desk.mu.Lock()
		desk.itemGate = gate
		desk.mu.Unlock()
		if resp := h.handleCardAction(cardEvent(t, "ev-r1", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
			t.Fatalf("proposer click must be accepted: %+v", resp)
		}
		for deadline := time.Now().Add(5 * time.Second); ; {
			if slot := progressSlotOf(t, h, "om_root1", "demo-1"); slot == p.msgID {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("slot never claimed: %q", progressSlotOf(t, h, "om_root1", "demo-1"))
			}
			time.Sleep(2 * time.Millisecond)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
		}()
		pr := waitChan(t, fake.patches)
		if !strings.Contains(pr.cardRaw, "编码中") {
			t.Fatalf("progress must take the claimed card first: %+v", pr)
		}
		close(gate)
		notice := waitChan(t, fake.replies)
		if !strings.Contains(notice, "让位于进展卡片") {
			t.Fatalf("the start display must yield: %q", notice)
		}
		waitDone(t, done)
		waitStartRefBound(t, h, p.msgID, "demo-1")
		if slot := progressSlotOf(t, h, "om_root1", "demo-1"); slot != p.msgID {
			t.Fatalf("slot must stay the clicked card: %q", slot)
		}
		fake.assertNoCard(t)
		desk.mu.Lock()
		created := len(desk.created)
		desk.mu.Unlock()
		if created != 1 {
			t.Fatalf("exactly one issue must be created, got %d", created)
		}
	})

	t.Run("start display failed, restarted progress PATCH binds", func(t *testing.T) {
		dir := t.TempDir()
		fake := newCardFake()
		h, desk := newCardHub(t, fake, dir)
		h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
		p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
		h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

		// The start display PATCH itself fails: the callback must not bind
		// the ref from a failed write.
		fake.mu.Lock()
		fake.patchFail = true
		fake.mu.Unlock()
		if resp := h.handleCardAction(cardEvent(t, "ev-r2", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
			t.Fatalf("proposer click must be accepted: %+v", resp)
		}
		patch := waitChan(t, fake.patches)
		if !strings.Contains(patch.cardRaw, "已建单 #demo-1") {
			t.Fatalf("start display expected: %+v", patch)
		}
		if r := cardRefOf(t, h, p.msgID); r == nil || r.Issue != "" {
			t.Fatalf("a failed display PATCH must not bind the ref: %+v", r)
		}
		// Other-card ownership untouched: the discussion reply ref is not a
		// card and the ledger carries exactly one card ref in this topic.
		h.eng.mu.Lock()
		cardRefs := 0
		for _, r := range h.eng.st.st.Refs {
			if r.Kind == fsRefCard {
				cardRefs++
			}
		}
		h.eng.mu.Unlock()
		if cardRefs != 1 {
			t.Fatalf("exactly one card ref expected before restart, got %d", cardRefs)
		}

		// Restart: state reloads with the binding and the slot; the first
		// confirmed progress PATCH is the evidence that binds the ref.
		h2, desk2 := newCardHub(t, fake, dir)
		fake.mu.Lock()
		fake.patchFail = false
		fake.mu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			desk2.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
		}()
		pr := waitChan(t, fake.patches)
		if pr.root != p.msgID || !strings.Contains(pr.cardRaw, "编码中") {
			t.Fatalf("restarted progress must PATCH the clicked card: %+v", pr)
		}
		waitDone(t, done)
		waitStartRefBound(t, h2, p.msgID, "demo-1")
		fake.assertNoCard(t)
		desk.mu.Lock()
		created := len(desk.created)
		desk.mu.Unlock()
		if created != 1 {
			t.Fatalf("restart must never create a second issue, got %d", created)
		}
	})

	t.Run("known-issue failure display confirmed binds", func(t *testing.T) {
		fake := newCardFake()
		h, desk := newCardHub(t, fake, t.TempDir())
		h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
		p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
		h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

		// The binding persist fails after the create (the known-issue branch
		// trigger), while the display PATCH response is parked: once the
		// confirmed display is provably dispatched, the store path is
		// restored, so the display's own re-bind persist succeeds — exactly
		// the recovery shape of a transient persist outage.
		broken := filepath.Join(t.TempDir(), "missing", "state.json")
		desk.mu.Lock()
		desk.createHook = func() {
			h.eng.mu.Lock()
			h.eng.st.path = broken
			h.eng.mu.Unlock()
		}
		desk.mu.Unlock()
		defer func() {
			h.eng.mu.Lock()
			h.eng.st.path = ""
			h.eng.mu.Unlock()
		}()
		fake.holdPatches()
		if resp := h.handleCardAction(cardEvent(t, "ev-r3", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
			t.Fatalf("proposer click must be accepted: %+v", resp)
		}
		patch := waitChan(t, fake.patches)
		if !strings.Contains(patch.cardRaw, "已建单 #demo-1") || !strings.Contains(patch.cardRaw, "开工展示未完成") {
			t.Fatalf("known-issue failure display expected: %+v", patch)
		}
		// The confirmed display is in flight; the persist outage is over.
		h.eng.mu.Lock()
		h.eng.st.path = ""
		h.eng.mu.Unlock()
		fake.releasePatches()
		waitStartRefBound(t, h, p.msgID, "demo-1")
		// A later progress tick patches the same card; the bound ref keeps
		// the precise start locator and the issue.
		done := make(chan struct{})
		go func() {
			defer close(done)
			desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
		}()
		pr := waitChan(t, fake.patches)
		if !strings.Contains(pr.cardRaw, "编码中") {
			t.Fatalf("progress must patch the same card: %+v", pr)
		}
		waitDone(t, done)
		waitStartRefBound(t, h, p.msgID, "demo-1")
		fake.assertNoCard(t)
		desk.mu.Lock()
		created := len(desk.created)
		desk.mu.Unlock()
		if created != 1 {
			t.Fatalf("exactly one issue must be created, got %d", created)
		}
	})
}

// TestStartRefAttributionStaysPerCard954 pins that the re-bind never mixes
// cards in one topic: two issues started from two different start cards in
// the same original topic each keep their own exact ref, fact and issue —
// the second issue's confirmed display never re-binds the first card.
func TestStartRefAttributionStaysPerCard954(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.FeishuDiscussion = true
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p1, b1 := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	if resp := h.handleCardAction(cardEvent(t, "ev-c1", "cli_card", "oc_g", p1.msgID, "ou_a", bindMap(t, b1), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("first click must be accepted: %+v", resp)
	}
	waitChan(t, fake.patches)
	waitStartRefBound(t, h, p1.msgID, "demo-1")

	// A second discussion round in the same topic delivers its own start
	// card; clicking it creates a second issue with its own card.
	h.eng.cfg.setModel(t, startReadyScript("另一个需求。"))
	h.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: "om_root1",
		Who:  fsIdentity(fsChatGrp, "oc_g", "om_root1", "ou_a"),
		User: "ou_a", MsgID: "m2", Text: "顺便把导出也做了", Project: "demo"})
	if got := waitChan(t, fake.replies); got == "" {
		t.Fatal("expected the second discussion reply text")
	}
	p2 := waitChan(t, fake.cards)
	b2, ok := startCardButtons(t, p2.cardRaw)["start"]
	if !ok || p2.root != "om_root1" {
		t.Fatalf("expected a second start card in the topic: %+v", p2)
	}
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	if resp := h.handleCardAction(cardEvent(t, "ev-c2", "cli_card", "oc_g", p2.msgID, "ou_a", bindMap(t, b2), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("second click must be accepted: %+v", resp)
	}
	waitChan(t, fake.patches)
	waitStartRefBound(t, h, p2.msgID, "demo-2")

	r1 := cardRefOf(t, h, p1.msgID)
	if r1 == nil || r1.Issue != "demo-1" || r1.Fact != "start" {
		t.Fatalf("the first card's attribution must stay its own issue: %+v", r1)
	}
	// Exactly two issues, never a third card: each start card keeps its own
	// progress slot and ref.
	h.eng.mu.Lock()
	created := 0
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root1" && c.Project == "demo" {
			if c.IssueID != "" {
				created++
			}
			created += len(c.Issues)
		}
	}
	h.eng.mu.Unlock()
	if created != 2 {
		t.Fatalf("exactly two issues must exist, got %d", created)
	}
	fake.assertNoCard(t)
}
