package connector

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestProgressBindVisibleBeforeStartReturns954 is the deterministic #954
// regression for the original binding window: the desk status read (the real
// statusItem call on the round path) is parked after createGuarded has
// published the confirmed binding — association and progress-slot claim are
// already visible — but before StartDevelopment returns. The first progress
// tick is delivered through the real onProgress entry in exactly that
// window: it must never POST a second card, must wait behind the start
// display hold, and must land on the clicked card only after the start
// display settled.
func TestProgressBindVisibleBeforeStartReturns954(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

	// Park the round's real status read: createGuarded has bound the issue
	// and released the lock, StartDevelopment has not returned.
	gate := make(chan struct{})
	gateClosed := false
	closeGate := func() {
		desk.mu.Lock()
		desk.itemGate = nil
		desk.mu.Unlock()
		if !gateClosed {
			gateClosed = true
			close(gate)
		}
	}
	defer closeGate()
	desk.mu.Lock()
	desk.itemGate = gate
	desk.mu.Unlock()

	if resp := h.handleCardAction(cardEvent(t, "ev-y1", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("proposer click must be accepted: %+v", resp)
	}

	// The binding and the slot claim became visible together, while the
	// click is still parked inside StartDevelopment.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if slot := progressSlotOf(t, h, "om_root1", "demo-1"); slot == p.msgID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("binding/claim not visible before StartDevelopment returned: %q", progressSlotOf(t, h, "om_root1", "demo-1"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.eng.mu.Lock()
	bound := ""
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root1" && c.Project == h.cfg.Project && c.IssueID != "" {
			bound = c.IssueID
		}
	}
	h.eng.mu.Unlock()
	if bound != "demo-1" {
		t.Fatalf("issue binding = %q, want demo-1, while StartDevelopment has not returned", bound)
	}

	// First progress through the real onProgress entry while StartDevelopment
	// is still parked: no second POST, and no PATCH either — it waits behind
	// the start display hold.
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
	}()
	fake.assertNoCard(t)
	select {
	case patch := <-fake.patches:
		t.Fatalf("progress must wait behind the start display hold: %+v", patch)
	case <-time.After(200 * time.Millisecond):
	}

	// The click completes; the start display PATCH settles, then the held
	// progress PATCH lands on the same clicked card.
	closeGate()
	start := waitChan(t, fake.patches)
	if !strings.Contains(start.cardRaw, "已建单 #demo-1") {
		t.Fatalf("start display must confirm the created issue: %+v", start)
	}
	progress := waitChan(t, fake.patches)
	if progress.root != p.msgID || !strings.Contains(progress.cardRaw, "编码中") {
		t.Fatalf("first progress must PATCH the clicked card: %+v", progress)
	}
	select {
	case <-progressDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivered progress tick never finished")
	}
	fake.assertNoCard(t)
	desk.mu.Lock()
	created := len(desk.created)
	desk.mu.Unlock()
	if created != 1 {
		t.Fatalf("exactly one issue must be created, got %d", created)
	}
}

// TestStartBindSaveFailureKnownIssue954 is the targeted persistence fault:
// the binding save inside createGuarded fails after the desk accepted the
// create. The round must report the KNOWN created issue (never「本次未创建
// Issue」), the clicked card must say so, the in-process slot claim must
// survive so progress keeps patching the clicked card, no second card may
// appear, and the business write must have happened exactly once. A restart
// (state without the claim) falls back to the existing first-send path —
// that is the documented recovery, not silently claimed as displayed.
func TestStartBindSaveFailureKnownIssue954(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

	// Fault injection: after the create is accepted but before the binding
	// persist, break the store path — the pre-create intent save already
	// succeeded, so exactly the binding save fails.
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

	if resp := h.handleCardAction(cardEvent(t, "ev-y1", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("proposer click must be accepted: %+v", resp)
	}
	// The known result is patched onto the clicked card — not「未创建 Issue」.
	patch := waitChan(t, fake.patches)
	if !strings.Contains(patch.cardRaw, "已建单 #demo-1") || !strings.Contains(patch.cardRaw, "工单已创建") {
		t.Fatalf("known created issue must be reported on the card: %+v", patch)
	}
	if strings.Contains(patch.cardRaw, "本次未创建 Issue") {
		t.Fatalf("a known created issue must never be reported as none: %+v", patch)
	}
	fake.assertNoCard(t)

	// The business write happened exactly once.
	desk.mu.Lock()
	created, hook := len(desk.created), desk.createHook
	desk.createHook = nil
	desk.mu.Unlock()
	if created != 1 {
		t.Fatalf("exactly one issue must be created, got %d", created)
	}
	_ = hook

	// The in-process claim survived the persist failure: progress keeps
	// patching the clicked card, never posting a second one.
	if slot := progressSlotOf(t, h, "om_root1", "demo-1"); slot != p.msgID {
		t.Fatalf("in-process claim must survive a failed persist: %q", slot)
	}
	desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
	pr := waitChan(t, fake.patches)
	if pr.root != p.msgID || !strings.Contains(pr.cardRaw, "编码中") {
		t.Fatalf("progress must reuse the clicked card: %+v", pr)
	}
	fake.assertNoCard(t)
}
