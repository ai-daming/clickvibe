package connector

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// progressSlotOf returns the issue's persisted progress card slot on the
// conversation bound to root.
func progressSlotOf(t *testing.T, h *feishuHub, root, issue string) string {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == root && c.Project == h.cfg.Project {
			return c.progressCardIDFor(issue)
		}
	}
	return ""
}

// startCardFor954 converges one discussion round in the topic and returns
// the delivered start card together with its live round binding.
func startCardFor954(t *testing.T, h *feishuHub, fake *cardFake, root, msgID, text string) (cardPost, cardBind) {
	t.Helper()
	h.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: root,
		Who:  fsIdentity(fsChatGrp, "oc_g", root, "ou_a"),
		User: "ou_a", MsgID: msgID, Text: text, Project: "demo"})
	if got := waitChan(t, fake.replies); got == "" {
		t.Fatal("expected the discussion reply text")
	}
	p := waitChan(t, fake.cards)
	b, ok := startCardButtons(t, p.cardRaw)["start"]
	if !ok || p.root != root {
		t.Fatalf("expected a start card in the original topic: %+v", p)
	}
	return p, b
}

// clickStartFor954 drives one proposer start click through the real card
// callback and returns the created issue id after the confirmed patch.
func clickStartFor954(t *testing.T, h *feishuHub, fake *cardFake, eventID, msgID string, b cardBind) string {
	t.Helper()
	if resp := h.handleCardAction(cardEvent(t, eventID, "cli_card", "oc_g", msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("proposer click must be accepted: %+v", resp)
	}
	done := waitChan(t, fake.patches)
	if !strings.Contains(done.cardRaw, "已建单 #") {
		t.Fatalf("success card expected: %+v", done)
	}
	h.eng.mu.Lock()
	var ids []string
	for _, c := range h.eng.st.st.Convs {
		if c.Root != b.Root || c.Project != h.cfg.Project {
			continue
		}
		if c.IssueID != "" {
			ids = append(ids, c.IssueID)
		}
		for _, l := range c.Issues {
			ids = append(ids, l.ID)
		}
	}
	h.eng.mu.Unlock()
	if len(ids) == 0 {
		t.Fatal("no bound issue after the start click")
	}
	issue := ids[len(ids)-1]
	// The callback worker claims the progress slot asynchronously, after
	// the display patch: poll until the claim has landed so the caller's
	// assertions never race the worker, and the temp directory never
	// outlives it.
	for deadline := time.Now().Add(5 * time.Second); ; {
		if slot := progressSlotOf(t, h, b.Root, issue); slot == msgID {
			return issue
		}
		if time.Now().After(deadline) {
			t.Fatalf("progress slot was never claimed for %s: %q", issue, progressSlotOf(t, h, b.Root, issue))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The first progress tick after a start-card create must PATCH the clicked
// card itself — no second card in the topic — and every later tick keeps
// patching that same message (#954).
func TestProgressContinuesOnClickedStartCard954(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	issue := clickStartFor954(t, h, fake, "ev-y1", p.msgID, b)
	if ref := waitCardRef(t, h.eng, p.msgID, issue); ref.Fact != "start" {
		t.Fatalf("re-bound ref must keep the start fact: %+v", ref)
	}
	if slot := progressSlotOf(t, h, "om_root1", issue); slot != p.msgID {
		t.Fatalf("progress slot = %q, want the clicked card %q", slot, p.msgID)
	}

	// First progress: a PATCH of the original start card, no new card.
	h.onProgress("demo", issue, protocol.ProgressSummary{Stage: "编码中"}, true)
	patch := waitChan(t, fake.patches)
	if patch.root != p.msgID {
		t.Fatalf("first progress must PATCH the start card %q, got %q", p.msgID, patch.root)
	}
	if !strings.Contains(patch.cardRaw, "#"+issue+" 开发进展") || !strings.Contains(patch.cardRaw, "编码中") {
		t.Fatalf("progress card must name the issue and stage: %s", patch.cardRaw)
	}
	select {
	case extra := <-fake.cards:
		t.Fatalf("start-card issues must not get a second progress card: %+v", extra)
	case <-time.After(120 * time.Millisecond):
	}
	// A second tick keeps patching the same message.
	h.onProgress("demo", issue, protocol.ProgressSummary{Stage: "审查中"}, true)
	again := waitChan(t, fake.patches)
	if again.root != p.msgID || !strings.Contains(again.cardRaw, "审查中") {
		t.Fatalf("later ticks must keep the same card: %+v", again)
	}
	select {
	case extra := <-fake.cards:
		t.Fatalf("no second progress card: %+v", extra)
	case <-time.After(120 * time.Millisecond):
	}
}

// Two start cards in one topic each keep their own issue's progress: the
// second click claims the second card, and the two progress streams never
// patch over each other's card (#954).
func TestProgressTwoStartCardsKeepOwnProgress954(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.FeishuDiscussion = true // opted-in channel: a bound topic may start again
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p1, b1 := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	issue1 := clickStartFor954(t, h, fake, "ev-y1", p1.msgID, b1)
	h.eng.cfg.setModel(t, startReadyScript("导出范围也清楚了。"))
	draft2 := strings.Replace(startDraftBody, "修复登录超时", "新增导出功能", 2)
	p2, b2 := startCardFor954(t, h, fake, "om_root1", "m2", "再做导出功能")
	if p2.msgID == p1.msgID {
		t.Fatal("the second round must deliver its own card")
	}
	h.eng.cfg.setModel(t, startCreateScript(draft2))
	issue2 := clickStartFor954(t, h, fake, "ev-y2", p2.msgID, b2)
	if issue1 == issue2 {
		t.Fatalf("two rounds must create two issues: %q vs %q", issue1, issue2)
	}
	if slot := progressSlotOf(t, h, "om_root1", issue2); slot != p2.msgID {
		t.Fatalf("second issue slot = %q, want its own card %q", slot, p2.msgID)
	}
	if slot := progressSlotOf(t, h, "om_root1", issue1); slot != p1.msgID {
		t.Fatalf("first issue slot must survive: %q", slot)
	}

	// Each issue's progress PATCHes its own clicked card.
	h.onProgress("demo", issue2, protocol.ProgressSummary{Stage: "导出开发中"}, true)
	patch2 := waitChan(t, fake.patches)
	if patch2.root != p2.msgID || !strings.Contains(patch2.cardRaw, "#"+issue2+" 开发进展") {
		t.Fatalf("issue2 progress must PATCH card2: %+v", patch2)
	}
	h.onProgress("demo", issue1, protocol.ProgressSummary{Stage: "登录开发中"}, true)
	patch1 := waitChan(t, fake.patches)
	if patch1.root != p1.msgID || !strings.Contains(patch1.cardRaw, "#"+issue1+" 开发进展") {
		t.Fatalf("issue1 progress must PATCH card1: %+v", patch1)
	}
	select {
	case extra := <-fake.cards:
		t.Fatalf("two started issues must not post fresh cards: %+v", extra)
	case <-time.After(120 * time.Millisecond):
	}
}

// Without a start card — an external or older issue — the first progress
// tick keeps the existing behavior: one fresh card in the topic.
func TestProgressExternalIssueStillPostsFreshCard954(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d-external", false)
	h.onProgress("demo", "d-external", protocol.ProgressSummary{Stage: "编码中"}, true)
	p := waitChan(t, fake.cards)
	if !strings.Contains(p.cardRaw, "#d-external 开发进展") {
		t.Fatalf("external issue first progress must POST a fresh card: %+v", p)
	}
	if slot := progressSlotOf(t, h, "om_root1", "d-external"); slot != p.msgID {
		t.Fatalf("slot = %q, want the posted card %q", slot, p.msgID)
	}
	// The next tick PATCHes the posted card as before.
	h.onProgress("demo", "d-external", protocol.ProgressSummary{Stage: "审查中"}, true)
	patch := waitChan(t, fake.patches)
	if patch.root != p.msgID {
		t.Fatalf("later ticks must PATCH the posted card: %+v", patch)
	}
}

// The deterministic #954 regression: the first progress tick is delivered
// while the start-success display PATCH is provably still in flight. The
// progress must not POST a second card, must not overwrite — or be
// overwritten by — the in-flight start display, and the final start card
// must show the progress.
func TestProgressFirstTickWhileStartPatchInFlight954(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
	// Block the start-success PATCH: its request has been seen but the
	// response never returns — the exact window where Server.started /
	// snapshot asynchronously calls onProgress(started=true).
	fake.holdPatches()
	issue := clickStartFor954(t, h, fake, "ev-y1", p.msgID, b)
	// The slot is claimed inside the same critical section that bound the
	// issue, so it is taken even though the display patch has not returned.
	if slot := progressSlotOf(t, h, "om_root1", issue); slot != p.msgID {
		t.Fatalf("slot must be claimed while the start patch is in flight: %q", slot)
	}
	// First progress before the start PATCH returned: no second card, and
	// no PATCH either — it waits behind the in-flight start display.
	// onProgress is synchronous, so it is delivered on its own goroutine
	// exactly like the Server's async started/snapshot call.
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		h.onProgress("demo", issue, protocol.ProgressSummary{Stage: "编码中"}, true)
	}()
	fake.assertNoCard(t)
	select {
	case patch := <-fake.patches:
		t.Fatalf("progress must wait behind the in-flight start patch: %+v", patch)
	case <-time.After(200 * time.Millisecond):
	}
	// The late start display settles; only now does the progress PATCH the
	// clicked card. The provider applies the start display first and the
	// progress last, so the late-arriving old display can never overwrite
	// the progress and the final start card shows the progress.
	fake.releasePatches()
	patch := waitChan(t, fake.patches)
	if patch.root != p.msgID || !strings.Contains(patch.cardRaw, "#"+issue+" 开发进展") || !strings.Contains(patch.cardRaw, "编码中") {
		t.Fatalf("first progress must land on the settled start card: %+v", patch)
	}
	select {
	case <-progressDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivered progress tick never finished")
	}
	if ref := waitCardRef(t, h.eng, p.msgID, issue); ref.Fact != "start" {
		t.Fatalf("re-bound ref must keep the start fact: %+v", ref)
	}
	// Never a second card, during or after the race window.
	fake.assertNoCard(t)
	// A later tick keeps patching the same card.
	h.onProgress("demo", issue, protocol.ProgressSummary{Stage: "审查中"}, true)
	again := waitChan(t, fake.patches)
	if again.root != p.msgID || !strings.Contains(again.cardRaw, "审查中") {
		t.Fatalf("later ticks must keep the same card: %+v", again)
	}
}

// A start display PATCH that fails (definite refusal) or whose outcome
// stays unknown (5xx — the same fsOutcomeUnknown class as a timeout) must
// not resend: the clicked card stays claimed, the existing topic notice
// restores the display, the business write happened exactly once, an event
// replay is deduped, and progress reuses the clicked card instead of
// posting a second one (#954 卡片更新失败只恢复展示、不重发).
func TestProgressPatchFailureReusesStartCard954(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"outcome unknown", http.StatusServiceUnavailable},
		{"definite refusal", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newCardFake()
			h, desk := newCardHub(t, fake, t.TempDir())
			h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
			p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
			h.eng.cfg.setModel(t, startCreateScript(startDraftBody))
			fake.mu.Lock()
			fake.patchFail, fake.patchStatus = true, tc.status
			fake.mu.Unlock()
			issue := clickStartFor954(t, h, fake, "ev-y1", p.msgID, b)
			// The failed patch fell back to the existing topic notice, which
			// carries the known result (restore display, no resend).
			notice := waitChan(t, fake.replies)
			if !strings.Contains(notice, "已建单 #"+issue) {
				t.Fatalf("fallback notice must carry the known result: %s", notice)
			}
			fake.mu.Lock()
			fake.patchFail = false
			fake.mu.Unlock()
			// The business write happened exactly once.
			desk.mu.Lock()
			created := len(desk.created)
			desk.mu.Unlock()
			if created != 1 {
				t.Fatalf("exactly one issue must be created, got %d", created)
			}
			// The clicked card stays claimed even though the display patch
			// failed: the slot mechanism forbids a second card.
			if slot := progressSlotOf(t, h, "om_root1", issue); slot != p.msgID {
				t.Fatalf("clicked card must stay claimed after a failed patch: %q", slot)
			}
			// An event replay of the same click must be refused without any
			// side effect: the now-bound conversation fails the start pre-check
			// (and the dedup receipt guards the same keys underneath), so the
			// error toast fires before any second write or card.
			if resp := h.handleCardAction(cardEvent(t, "ev-y1", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); resp == nil || resp.Toast == nil || resp.Toast.Type != "error" {
				t.Fatalf("replay must be refused: %+v", resp)
			}
			fake.assertNoCard(t)
			// Progress reuses the clicked card instead of posting fresh.
			h.onProgress("demo", issue, protocol.ProgressSummary{Stage: "编码中"}, true)
			patch := waitChan(t, fake.patches)
			if patch.root != p.msgID || !strings.Contains(patch.cardRaw, "编码中") {
				t.Fatalf("progress must reuse the clicked card: %+v", patch)
			}
			fake.assertNoCard(t)
		})
	}
}
