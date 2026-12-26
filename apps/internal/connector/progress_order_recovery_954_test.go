package connector

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestProgressOvertookStartDisplayCompensated954 drives the one window where
// the stale start display can land on the provider after newer progress: the
// start display PATCH stays in flight past the hold wait budget, so the real
// onProgress entry (desk.emitProgress, the Server's async call shape) stops
// waiting and PATCHes the claimed card. The settling start callback must
// compensate — re-applying the newest progress after its own display — so
// the stale start display never remains the card's final content. The wait
// budget is injected (fsProgressHoldWait) so the expiry is deterministic
// without real waiting.
func TestProgressOvertookStartDisplayCompensated954(t *testing.T) {
	old := fsProgressHoldWait
	fsProgressHoldWait = 150 * time.Millisecond
	defer func() { fsProgressHoldWait = old }()

	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

	// The start-success display PATCH is parked in flight past the budget.
	fake.holdPatches()
	if resp := h.handleCardAction(cardEvent(t, "ev-y1", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("proposer click must be accepted: %+v", resp)
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		if slot := progressSlotOf(t, h, "om_root1", "demo-1"); slot == p.msgID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot never claimed: %q", progressSlotOf(t, h, "om_root1", "demo-1"))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The start display request is on the wire (parked), progress must not
	// POST a second card while waiting behind it.
	startPatch := waitChan(t, fake.patches)
	if !strings.Contains(startPatch.cardRaw, "已建单 #demo-1") {
		t.Fatalf("first PATCH must be the parked start display: %+v", startPatch)
	}
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
	}()
	fake.assertNoCard(t)

	// The injected budget expires: the progress PATCH goes out while the
	// start display is still in flight (provider order undetermined).
	pr := waitChan(t, fake.patches)
	if pr.root != p.msgID || !strings.Contains(pr.cardRaw, "编码中") || !strings.Contains(pr.cardRaw, "开发进展") {
		t.Fatalf("expired wait must PATCH progress onto the clicked card: %+v", pr)
	}

	// The start display settles; the compensation must restore the progress
	// display afterwards — the stale start result never stays the final
	// content of the card.
	fake.releasePatches()
	comp := waitChan(t, fake.patches)
	if comp.root != p.msgID || !strings.Contains(comp.cardRaw, "开发进展") || !strings.Contains(comp.cardRaw, "编码中") {
		t.Fatalf("settling start display must be compensated with the progress display: %+v", comp)
	}
	if strings.Contains(comp.cardRaw, "已建单") {
		t.Fatalf("compensation must restore progress, not the start result: %+v", comp)
	}
	select {
	case <-progressDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivered progress tick never finished")
	}

	// Never a second card, and the business write happened exactly once.
	fake.assertNoCard(t)
	desk.mu.Lock()
	created := len(desk.created)
	desk.mu.Unlock()
	if created != 1 {
		t.Fatalf("exactly one issue must be created, got %d", created)
	}
	// The slot stays the clicked card's; the next tick keeps patching it.
	if slot := progressSlotOf(t, h, "om_root1", "demo-1"); slot != p.msgID {
		t.Fatalf("slot must stay the clicked card: %q", slot)
	}
	h.onProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "审查中"}, true)
	again := waitChan(t, fake.patches)
	if again.root != p.msgID || !strings.Contains(again.cardRaw, "审查中") {
		t.Fatalf("later ticks must keep the same card: %+v", again)
	}
}

// TestStartUnknownCreateNotClaimedUncreated954 is the discriminating fault
// for the unverified create result: the desk rejects the create dispatch
// after the durable request journal was written (write_unknown). The card
// must report the result as UNVERIFIED — never「本次未创建 Issue」, and never
// a claim that the issue was created either — and the journal must survive
// so a retry reconciles by the original request instead of a second create.
func TestStartUnknownCreateNotClaimedUncreated954(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

	desk.mu.Lock()
	desk.createErr = errors.New("connection reset while dispatching create")
	desk.mu.Unlock()
	defer func() {
		desk.mu.Lock()
		desk.createErr = nil
		desk.mu.Unlock()
	}()

	if resp := h.handleCardAction(cardEvent(t, "ev-y1", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("proposer click must be accepted: %+v", resp)
	}
	patch := waitChan(t, fake.patches)
	if strings.Contains(patch.cardRaw, "本次未创建 Issue") {
		t.Fatalf("an unverified create result must never be reported as none: %+v", patch)
	}
	if !strings.Contains(patch.cardRaw, "建单结果未核实") || !strings.Contains(patch.cardRaw, "不会重复建单") {
		t.Fatalf("unverified create must be reported as such with the recovery path: %+v", patch)
	}
	// The recovery hint must match the old card's actual available actions:
	// this result card carries no buttons any more, so the hint must point to
	// the topic continuation — never claim the user can re-click a button
	// that no longer exists on this card (#954).
	if !strings.Contains(patch.cardRaw, "本卡片的按钮已失效") || strings.Contains(patch.cardRaw, "再次点击") {
		t.Fatalf("recovery hint must match the consumed card's real actions: %+v", patch)
	}
	// No created-issue claim either: the card must not say「工单已创建」.
	if strings.Contains(patch.cardRaw, "工单已创建") {
		t.Fatalf("an unverified create result must not claim a created issue: %+v", patch)
	}
	// No second card; the desk never recorded a create.
	fake.assertNoCard(t)
	desk.mu.Lock()
	created, pending := len(desk.created), false
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root1" && c.Pending != nil {
			pending = true
		}
	}
	desk.mu.Unlock()
	if created != 0 {
		t.Fatalf("no issue must be recorded, got %d", created)
	}
	if !pending {
		t.Fatal("the unknown-create journal must survive for request-id reconciliation")
	}
}

// TestRestartRecoveryProgressNeverSecondCard954 covers restart recovery with
// and without the durable binding: with the binding and slot persisted, the
// restarted process routes progress to the clicked card and never POSTs a
// second one; with the binding lost (persist failed after the create), the
// restarted process cannot route the issue to any topic, so it sends nothing
// rather than inventing a second progress card.
func TestRestartRecoveryProgressNeverSecondCard954(t *testing.T) {
	t.Run("binding persisted", func(t *testing.T) {
		dir := t.TempDir()
		fake := newCardFake()
		h, _ := newCardHub(t, fake, dir)
		h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
		p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
		h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
		if resp := h.handleCardAction(cardEvent(t, "ev-y1", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
			t.Fatalf("proposer click must be accepted: %+v", resp)
		}
		done := waitChan(t, fake.patches)
		if !strings.Contains(done.cardRaw, "已建单 #demo-1") {
			t.Fatalf("start display expected: %+v", done)
		}

		// Restart: a fresh engine loads the persisted state, claim included.
		h2, _ := newCardHub(t, fake, dir)
		if slot := progressSlotOf(t, h2, "om_root1", "demo-1"); slot != p.msgID {
			t.Fatalf("persisted claim must survive the restart: %q", slot)
		}
		h2.onProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
		patch := waitChan(t, fake.patches)
		if patch.root != p.msgID || !strings.Contains(patch.cardRaw, "编码中") {
			t.Fatalf("restarted progress must PATCH the clicked card: %+v", patch)
		}
		select {
		case extra := <-fake.cards:
			t.Fatalf("restart recovery must never POST a second progress card: %+v", extra)
		case <-time.After(120 * time.Millisecond):
		}
		// A later tick keeps patching the same card — still exactly one card.
		h2.onProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "审查中"}, true)
		again := waitChan(t, fake.patches)
		if again.root != p.msgID || !strings.Contains(again.cardRaw, "审查中") {
			t.Fatalf("later ticks must keep the same card: %+v", again)
		}
		select {
		case extra := <-fake.cards:
			t.Fatalf("restart recovery must never POST a second progress card: %+v", extra)
		case <-time.After(120 * time.Millisecond):
		}
	})

	t.Run("binding lost after create", func(t *testing.T) {
		dir := t.TempDir()
		fake := newCardFake()
		h, desk := newCardHub(t, fake, dir)
		h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
		p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
		h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

		// The binding persist fails after the desk accepted the create: the
		// claim survives only in memory, nothing durable carries the binding.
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
		done := waitChan(t, fake.patches)
		if !strings.Contains(done.cardRaw, "已建单 #demo-1") {
			t.Fatalf("known created issue must be reported: %+v", done)
		}
		desk.mu.Lock()
		created, hook := len(desk.created), desk.createHook
		desk.createHook = nil
		desk.mu.Unlock()
		_ = hook
		if created != 1 {
			t.Fatalf("exactly one issue must be created, got %d", created)
		}

		// Restart: the persisted state has no binding and no claim, so the
		// issue cannot be routed to any topic — recovery sends nothing
		// instead of inventing a second progress card.
		h2, _ := newCardHub(t, fake, dir)
		h2.onProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
		select {
		case extra := <-fake.cards:
			t.Fatalf("a lost binding must never produce a fresh progress card: %+v", extra)
		case <-time.After(200 * time.Millisecond):
		}
		select {
		case extra := <-fake.patches:
			t.Fatalf("no PATCH without a routed topic: %+v", extra)
		case <-time.After(200 * time.Millisecond):
		}
		fake.assertNoCard(t)
	})
}

// TestStartSaveFailureProgressOrdersAfterDisplay954 pins the known-issue
// branch's display order: the start display patch is dispatched first and
// the hold closes only after it settles, so a progress tick delivered during
// the failure window PATCHes after the start display — the stale start
// display can never overwrite already shown progress, and no compensation
// is even needed. (Settling the hold before dispatching the display would
// let progress land first and be overwritten by the late start result.)
func TestStartSaveFailureProgressOrdersAfterDisplay954(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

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

	// Park the round's real status read: createGuarded has bound the issue
	// and claimed the slot, StartDevelopment has not returned, so the click's
	// error branch (display patch vs. hold settle) has not run yet.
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
	// The binding and claim are visible while StartDevelopment is parked.
	for deadline := time.Now().Add(5 * time.Second); ; {
		if slot := progressSlotOf(t, h, "om_root1", "demo-1"); slot == p.msgID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot never claimed: %q", progressSlotOf(t, h, "om_root1", "demo-1"))
		}
		time.Sleep(2 * time.Millisecond)
	}
	// Deliver the first progress through the real entry inside the failure
	// window: it must wait behind the still-open hold, never patch first.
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
	time.Sleep(50 * time.Millisecond) // the tick is provably inside the hold wait

	// Gate PATCH responses so the dispatch order becomes observable: the
	// start display must be dispatched (request recorded) while the hold is
	// still open — settling the hold before the dispatch would let the
	// waiting progress record its request first.
	fake.holdPatches()
	closeGate()
	// Order: the known-issue start display first, then the progress PATCH on
	// the same clicked card. No second card, exactly one create.
	start := waitChan(t, fake.patches)
	if !strings.Contains(start.cardRaw, "已建单 #demo-1") || !strings.Contains(start.cardRaw, "工单已创建") {
		t.Fatalf("known created issue must be reported on the card: %+v", start)
	}
	// The gate is still closed: the start display has not settled, so the
	// hold must still be open and the waiting progress must not have gone
	// out. (Settling the hold before dispatching the display would already
	// have released this PATCH.)
	select {
	case early := <-fake.patches:
		t.Fatalf("progress must not dispatch before the start display settled: %+v", early)
	case <-time.After(300 * time.Millisecond):
	}
	fake.releasePatches()
	pr := waitChan(t, fake.patches)
	if pr.root != p.msgID || !strings.Contains(pr.cardRaw, "编码中") {
		t.Fatalf("progress must PATCH after the settled start display: %+v", pr)
	}
	select {
	case <-progressDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivered progress tick never finished")
	}
	fake.assertNoCard(t)
	desk.mu.Lock()
	created := len(desk.created)
	desk.createHook = nil
	desk.mu.Unlock()
	if created != 1 {
		t.Fatalf("exactly one issue must be created, got %d", created)
	}
}

// TestStartDisplayYieldsToOvertookProgress954 pins the yield path: the hold
// budget expires while the callback has NOT yet dispatched its start display
// (the round is parked after the bind/claim), so progress is already PATCHed
// onto the claimed card when the callback gets its turn. The not-yet-
// dispatched start display must then yield outright — no display write goes
// out at all, the start result is reported by the topic notice instead, and
// no compensation write is needed: exactly one writer touches the card in
// this interleaving (#954).
func TestStartDisplayYieldsToOvertookProgress954(t *testing.T) {
	old := fsProgressHoldWait
	fsProgressHoldWait = 150 * time.Millisecond
	defer func() { fsProgressHoldWait = old }()

	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

	// Park the round after createGuarded bound the issue and claimed the
	// slot: the callback has not reached its display patch yet.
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

	if resp := h.handleCardAction(cardEvent(t, "ev-y2", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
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

	// The real progress entry fires inside the window: the hold budget
	// expires and the progress PATCH goes out while no start display was
	// ever dispatched.
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
	}()
	pr := waitChan(t, fake.patches)
	if pr.root != p.msgID || !strings.Contains(pr.cardRaw, "编码中") || !strings.Contains(pr.cardRaw, "开发进展") {
		t.Fatalf("expired wait must PATCH progress onto the clicked card: %+v", pr)
	}

	// Release the round: the callback must let the start display yield — no
	// display write, the start result is reported by the topic notice.
	closeGate()
	notice := waitChan(t, fake.replies)
	if !strings.Contains(notice, "已建单 #demo-1") || !strings.Contains(notice, "让位于进展卡片") {
		t.Fatalf("the yielded start result must be reported by the topic notice: %q", notice)
	}
	select {
	case <-progressDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivered progress tick never finished")
	}

	// The hold is closed, so the next tick proceeds without waiting — and
	// the FIFO patch stream proves no display patch (已建单) slipped in
	// between: the very next PATCH is the new progress stage.
	h.onProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "审查中"}, true)
	again := waitChan(t, fake.patches)
	if again.root != p.msgID || !strings.Contains(again.cardRaw, "审查中") {
		t.Fatalf("the next write must be the newer progress tick, not a late start display: %+v", again)
	}
	// No compensation patch and never a second card; exactly one create.
	select {
	case extra := <-fake.patches:
		t.Fatalf("the yield path must not compensate — the card already shows the newest progress: %+v", extra)
	case <-time.After(200 * time.Millisecond):
	}
	fake.assertNoCard(t)
	desk.mu.Lock()
	created := len(desk.created)
	desk.mu.Unlock()
	if created != 1 {
		t.Fatalf("exactly one issue must be created, got %d", created)
	}
}

// TestStartCompensationReplaysNewestProgress954 pins the compensation's
// content: it must re-apply the NEWEST progress render dispatched to the
// claimed card — never an expiry-time snapshot. The display PATCH is parked,
// the hold budget expires (overtook marked by tick 编码中), and then the hold
// is closed the way the settling callback closes it (settleProgressHold, the
// very method the callback runs after its display returns), so a NEWER tick
// (审查中) proceeds without its own expiry. Both renders are released and the
// compensation must wait for the in-flight renders and replay 审查中 — an
// expiry-time snapshot would replay the stale 编码中 over the newer stage.
func TestStartCompensationReplaysNewestProgress954(t *testing.T) {
	old := fsProgressHoldWait
	fsProgressHoldWait = 150 * time.Millisecond
	defer func() { fsProgressHoldWait = old }()

	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

	h.eng.mu.Lock()
	convID := ""
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root1" && c.Project == "demo" {
			convID = c.ID
		}
	}
	h.eng.mu.Unlock()

	// Park every PATCH response: the start display, then both progress
	// renders, go out but none settles yet.
	fake.holdPatches()
	if resp := h.handleCardAction(cardEvent(t, "ev-y3", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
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
	startPatch := waitChan(t, fake.patches)
	if !strings.Contains(startPatch.cardRaw, "已建单 #demo-1") {
		t.Fatalf("first PATCH must be the parked start display: %+v", startPatch)
	}

	// Tick 1 (编码中): its hold wait expires, the overtook is marked and the
	// render is dispatched (parked). dispSeq/dispSummary now carry 编码中.
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
	}()
	pr1 := waitChan(t, fake.patches)
	if !strings.Contains(pr1.cardRaw, "编码中") {
		t.Fatalf("tick 1 must be dispatched onto the claimed card: %+v", pr1)
	}

	// Close the hold exactly as the settling callback does, so tick 2
	// (审查中) proceeds WITHOUT its own expiry — its content is newer than
	// anything any expiry-time snapshot could hold.
	h.settleProgressHold(convID, "demo-1")
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "审查中"}, true)
	}()
	pr2 := waitChan(t, fake.patches)
	if !strings.Contains(pr2.cardRaw, "审查中") {
		t.Fatalf("tick 2 must proceed directly after the hold closed: %+v", pr2)
	}

	// Release everything: display, tick 1 and tick 2 settle, and the
	// settling callback compensates. It must wait for the in-flight renders
	// and replay the NEWEST dispatched stage 审查中 — never the stale 编码中.
	fake.releasePatches()
	comp := waitChan(t, fake.patches)
	if comp.root != p.msgID || !strings.Contains(comp.cardRaw, "审查中") {
		t.Fatalf("the compensation must replay the newest dispatched stage 审查中: %+v", comp)
	}
	if strings.Contains(comp.cardRaw, "已建单") {
		t.Fatalf("the compensation must replay progress, not the start result: %+v", comp)
	}
	for _, done := range []chan struct{}{done1, done2} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("a delivered progress tick never finished")
		}
	}
	// The stale start display never remains the final content: the last
	// write of the whole interleaving carries the newest progress stage.
	select {
	case extra := <-fake.patches:
		t.Fatalf("one compensation write only: %+v", extra)
	case <-time.After(200 * time.Millisecond):
	}
	fake.assertNoCard(t)
	desk.mu.Lock()
	created := len(desk.created)
	desk.mu.Unlock()
	if created != 1 {
		t.Fatalf("exactly one issue must be created, got %d", created)
	}
}
