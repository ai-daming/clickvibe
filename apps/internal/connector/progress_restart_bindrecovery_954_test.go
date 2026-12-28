package connector

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// newCardHubShared is newCardHub with an externally owned desk, so a
// restart keeps recording into the same downstream and the request count
// stays observable across the process boundary.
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

// TestRestartAfterBindSaveFailureReconcilesOriginalRequest954 drives the
// reset's restart scenario through the real entries only: the first「开始开发」
// click is accepted, the desk creates the issue (known result), and only the
// binding persist fails. The restarted process must then
//
//  1. find the durable Pending journal carrying the ORIGINAL request key and
//     the still-valid round token (the binding save was the only lost write),
//  2. refuse to re-execute the consumed old card: the platform redelivers the
//     same callback and the message-id dedup rejects it without any create,
//  3. converge the product-supported follow-up entry — a real topic message —
//     on the original request: the resume reconciles by the same request key
//     (two requests, one actual issue creation downstream), never a fresh
//     create round,
//  4. never send a second progress card: the durable Pending journal keeps
//     the ORIGINAL clicked card's attribution, so when the resume reconciles
//     the same request the restarted process re-claims the original start
//     card — progress PATCHes it and the whole scenario POSTs zero extra
//     cards, exactly what the start card's own promise (进度将继续更新在本卡片)
//     and the issue's F1 requirement (恢复不另发卡) demand.
func TestRestartAfterBindSaveFailureReconcilesOriginalRequest954(t *testing.T) {
	dir := t.TempDir()
	fake := newCardFake()
	base := fake.server(t).URL
	desk := newMockDesk()
	desk.projects = []string{"demo"}
	h := newCardHubShared(t, fake, desk, dir, base)
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
	h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

	// The binding persist fails after the desk accepted the create: the
	// durable state keeps the Pending journal and the round token, not the
	// binding.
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
	// The known result is reported accurately: the issue exists, the start
	// display failed — never「本次未创建 Issue」and never an unverified claim.
	if !strings.Contains(done.cardRaw, "已建单 #demo-1") || !strings.Contains(done.cardRaw, "开工展示未完成") {
		t.Fatalf("known created issue must be reported as such: %+v", done)
	}
	if strings.Contains(done.cardRaw, "本次未创建") || strings.Contains(done.cardRaw, "未核实") {
		t.Fatalf("a known created issue must not be reported as unverified: %+v", done)
	}
	desk.mu.Lock()
	created, firstKey := len(desk.created), desk.createReqs[0]
	desk.mu.Unlock()
	if created != 1 {
		t.Fatalf("exactly one issue must be created, got %d", created)
	}

	// Restart on the persisted state. The binding save was the only lost
	// write, so the Pending journal must carry the original request key.
	h2 := newCardHubShared(t, fake, desk, dir, base)
	h2.eng.mu.Lock()
	pendKey, devRound := "", ""
	for _, c := range h2.eng.st.st.Convs {
		if c.Root == "om_root1" && c.Project == "demo" {
			if c.Pending != nil {
				pendKey = c.Pending.RequestID
			}
			devRound = c.DevRound
		}
	}
	h2.eng.mu.Unlock()
	if pendKey == "" || pendKey != strings.TrimPrefix(firstKey, "demo/") {
		t.Fatalf("the durable Pending journal must keep the original request key %q, got %q", firstKey, pendKey)
	}
	if devRound == "" {
		t.Fatal("the round token must stay persisted so a retry entry stays authorized")
	}
	// The journal must also keep the ORIGINAL clicked card's attribution, so
	// the resumed round can re-claim the original start card for progress
	// instead of POSTing a fresh card (#954 F1: 恢复不另发卡).
	h2.eng.mu.Lock()
	journalledCard := ""
	for _, c := range h2.eng.st.st.Convs {
		if c.Root == "om_root1" && c.Project == "demo" {
			journalledCard = c.PendingStartCard
		}
	}
	h2.eng.mu.Unlock()
	if journalledCard != p.msgID {
		t.Fatalf("the durable journal must keep the original start card %q, got %q", p.msgID, journalledCard)
	}

	// The platform redelivers the consumed old card's callback: the
	// message-id dedup must reject it without re-executing anything.
	if resp := h2.handleCardAction(cardEvent(t, "ev-y1", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("redelivered old callback must be deduped: %+v", resp)
	}
	time.Sleep(150 * time.Millisecond)
	desk.mu.Lock()
	created, reqs := len(desk.created), len(desk.createReqs)
	desk.mu.Unlock()
	if created != 1 || reqs != 1 {
		t.Fatalf("the consumed old card must not re-execute: created=%d reqs=%d", created, reqs)
	}
	fake.assertNoCard(t)

	// The product-supported follow-up entry — a real topic message —
	// converges by the original request: the resume reconciles under the
	// same key, never a fresh create round and never a fresh key.
	// The follow-up is a plain discussion round (#999): it reports the
	// binding in its own words and never opens a fresh create key.
	h2.eng.cfg.setModel(t, draftScript("绑定已恢复，继续开发。"))
	h2.process(fsJob{Kind: fsChatGrp, Chat: "oc_g", Root: "om_root1",
		Who:  fsIdentity(fsChatGrp, "oc_g", "om_root1", "ou_a"),
		User: "ou_a", MsgID: "m2", Text: "绑定恢复了吗？", Project: "demo"})
	reply := waitChan(t, fake.replies)
	if !strings.Contains(reply, "绑定已恢复") {
		t.Fatalf("the follow-up round must answer: %q", reply)
	}
	desk.mu.Lock()
	created, attempts, keys, comments := len(desk.created), len(desk.createAttempts), append([]string(nil), desk.createAttempts...), len(desk.comments)
	desk.mu.Unlock()
	if created != 1 {
		t.Fatalf("the follow-up must not create, created=%d (%v)", created, keys)
	}
	if attempts != 2 {
		t.Fatalf("exactly two attempts expected (original + reconcile under the same key), got %d: %v", attempts, keys)
	}
	for _, k := range keys {
		if k != firstKey {
			t.Fatalf("the request key must never change: %v", keys)
		}
	}
	if comments != 0 {
		t.Fatalf("the round must not write comments: %d", comments)
	}
	fake.assertNoCard(t)

	// The start card of step one promised 工单已创建且进度将继续更新在本卡片.
	// The recovery now honours that promise across the restart: the resumed
	// round re-claims the ORIGINAL clicked card, so progress PATCHes it and
	// zero extra cards are POSTed — the recovery never sends a second card.
	h2.onProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
	pr := waitChan(t, fake.patches)
	if pr.root != p.msgID || !strings.Contains(pr.cardRaw, "开发进展") || !strings.Contains(pr.cardRaw, "编码中") {
		t.Fatalf("the restarted progress must PATCH the original clicked card: %+v (want %q)", pr, p.msgID)
	}
	fake.assertNoCard(t)
	// The next tick keeps patching that same original card — still zero POSTs.
	h2.onProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "审查中"}, true)
	again := waitChan(t, fake.patches)
	if again.root != p.msgID || !strings.Contains(again.cardRaw, "审查中") {
		t.Fatalf("later ticks must keep the original start card: %+v", again)
	}
	select {
	case extra := <-fake.cards:
		t.Fatalf("never a second progress card — the whole scenario must POST zero extra cards: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}
}
