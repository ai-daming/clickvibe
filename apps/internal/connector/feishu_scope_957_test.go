package connector

// #957 Feishu entry tests that survive the #1142收口: the multi-item「开始
// 开发」entry card and its stable round binding, the entry-card expiry, and
// the clicked card's authoritative group receipts. The per-start「开工进度」
// card and every execution-time refresh left the demand topic — the
// genuine-entry coverage for the execution paths lives in
// auto_topic_1142_test.go and the #1142 HTTP regressions in
// demand_topic_1142_regress_test.go.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func scope957() *ActiveScope {
	return &ActiveScope{
		Round: "rnd957",
		Scope: dialog.ProposalScope{
			Version: 3,
			Items: []dialog.Proposal{
				{LocalID: "api", Title: "接口层改造", DependsOn: nil},
				{LocalID: "ui", Title: "界面联调", DependsOn: []string{"api"}},
				{LocalID: "docs", Title: "文档补齐", Decision: dialog.ProposalDecisionReuse, Reuse: "#42",
					Duplicates: []dialog.Duplicate{{ID: "#42"}}},
			},
		},
	}
}

func cardText957(t *testing.T, card map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	return string(raw)
}

// The multi-item start card shows the exact current proposal count, every
// item's title, reuse target and proposal-local dependencies, and exactly
// one authorized action bound to the same round token.
func TestScopeStartCardShowsCountItemsDepsOneButton(t *testing.T) {
	h, _ := newCardHub(t, newCardFake(), t.TempDir())
	card := h.scopeStartCard("om_root957", "rnd957", scope957())
	raw := cardText957(t, card)
	if !strings.Contains(raw, "共 3 项") {
		t.Fatalf("start card must show the exact item count: %s", raw)
	}
	for _, want := range []string{"接口层改造", "界面联调", "文档补齐", "依赖：api", "沿用 #42"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("start card must show %q: %s", want, raw)
		}
	}
	buttons := requireTopLevelButtons(t, raw)
	if len(buttons) != 1 {
		t.Fatalf("start card must carry exactly one authorized action: %s", raw)
	}
	b, ok := buttons["start"]
	if !ok || !b.verify("card-secret") || b.Round != "rnd957" || b.Root != "om_root957" {
		t.Fatalf("start button must stay round-bound and signed: %+v", b)
	}
}

// An explicitly paused scope renders its recoverable state without any
// authorized action: the old entry must not be executable.
func TestScopeStartCardPausedRendersNoButton(t *testing.T) {
	h, _ := newCardHub(t, newCardFake(), t.TempDir())
	as := scope957()
	as.Paused = true
	raw := cardText957(t, h.scopeStartCard("om_root957", "rnd957", as))
	buttons := requireTopLevelButtons(t, raw)
	if len(buttons) != 0 {
		t.Fatalf("paused scope must not render a start button: %s", raw)
	}
	if !strings.Contains(raw, "暂缓") {
		t.Fatalf("paused scope must say so: %s", raw)
	}
}

// A nil scope keeps the legacy single-item lightweight card: identical
// render to startCard.
func TestScopeStartCardNilKeepsLegacyCard(t *testing.T) {
	h, _ := newCardHub(t, newCardFake(), t.TempDir())
	legacy := cardText957(t, h.startCard("om_root957", "rnd957"))
	nilScope := cardText957(t, h.scopeStartCard("om_root957", "rnd957", nil))
	if legacy != nilScope {
		t.Fatalf("nil scope must keep the legacy card unchanged:\n%s\n%s", legacy, nilScope)
	}
}

func group957() StartGroup {
	return StartGroup{
		ID: "sg-957", Round: "rnd957", Revision: protocol.DeskRevision(7),
		Phase: RoundFailed, Reason: "第 2 项建单失败：后端超时", UpdatedAt: time.Unix(1700000000, 0),
		Items: []ScopeItemOutcome{
			{LocalID: "api", State: protocol.DeskItemReleased, IssueID: "101"},
			{LocalID: "ui", State: protocol.DeskItemCreated, IssueID: "102", DependsOn: []string{"api"}},
			{LocalID: "docs", State: protocol.DeskItemReused, IssueID: "42", Reused: true},
			{LocalID: "chore", State: protocol.DeskItemPending},
			{LocalID: "extra", State: protocol.DeskItemPending, Withdrawn: true},
		},
	}
}

// groupWithRound clones the shared fixture with a concrete round identity.
func groupWithRound(id, round string, phase string) StartGroup {
	g := group957()
	g.ID, g.Round, g.Phase = id, round, phase
	if phase == RoundDone {
		g.Reason = ""
		g.Items[3] = ScopeItemOutcome{LocalID: "chore", State: protocol.DeskItemReleased, IssueID: "103"}
	}
	return g
}

// A partial start failure must never be reported as "nothing was created":
// the clicked card shows the actual created/released receipts of the
// durable group, and no execution-time card enters the demand topic
// (#1142).
func TestRunStartActionPartialFailureShowsActualReceipts(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957e", "om_root957", "ou_a"), h.cfg.Project, "chat957e")
	c.Root = "om_root957"
	c.DevRound = "rnd957"
	c.StartGroups = []StartGroup{group957()}
	h.eng.mu.Unlock()

	b := cardBind{App: h.cfg.AppID, Project: h.cfg.Project, Root: "om_root957",
		Round: "rnd957", Action: "start"}.signed("card-secret")
	h.runStartAction(b, "ou_a", "chat957e", context.Background(), "om_clicked", "ev957p")

	// The clicked card's patch carries the actual partial receipts and never
	// the misleading "nothing created" claim.
	patch := waitChan(t, fake.patches)
	if !strings.Contains(patch.cardRaw, "开工部分完成") ||
		!strings.Contains(patch.cardRaw, "实际已建 3 项、已放行 1 项") {
		t.Fatalf("partial failure must show actual receipts: %s", patch.cardRaw)
	}
	if strings.Contains(patch.cardRaw, "未创建 Issue") || strings.Contains(patch.cardRaw, "本次未创建") {
		t.Fatalf("partial failure must not claim nothing was created: %s", patch.cardRaw)
	}
	// #1142: the demand topic receives no execution-time progress card.
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)
}

// A pre-start refusal with no confirmed receipts keeps the legacy wording.
func TestRunStartActionReceiptFreeFailureKeepsLegacyCard(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957f", "om_root957", "ou_a"), h.cfg.Project, "chat957f")
	c.Root = "om_root957"
	c.DevRound = "rnd957"
	h.eng.mu.Unlock()

	b := cardBind{App: h.cfg.AppID, Project: h.cfg.Project, Root: "om_root957",
		Round: "rnd957", Action: "start"}.signed("card-secret")
	h.runStartAction(b, "ou_a", "chat957f", context.Background(), "om_clicked2", "ev957q")

	patch := waitChan(t, fake.patches)
	// Intake disabled: the round failed with no issue bound and no durable
	// group — only here may the card say nothing was created.
	if !strings.Contains(patch.cardRaw, "本次未创建 Issue，工单无变化") {
		t.Fatalf("receipt-free failure keeps the legacy wording: %s", patch.cardRaw)
	}
	fake.assertNoCard(t)
}

// A done group is authoritative for success: the clicked card shows the
// group's actual created/released counts, never「尚未创建 Issue」, and no
// execution-time card enters the demand topic (#1142).
func TestRunStartActionGroupSuccessIsAuthoritative(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	done := groupWithRound("sg-done", "rnd-done", RoundDone)
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957h", "om_root957", "ou_a"), h.cfg.Project, "chat957h")
	c.Root = "om_root957"
	c.DevRound = "rnd-done"
	c.StartGroups = []StartGroup{done}
	h.eng.mu.Unlock()
	h.eng.cfg.Intake.URL = "stub"
	h.eng.cfg.Token = "intake-test-only"
	h.eng.cfg.Registry = intakeapi.NewRegistry("intake-test-only")
	h.eng.cfg.discussFn = func(ctx context.Context, q dialog.Request) (dialog.Response, error) {
		return dialog.Response{Question: "已按授权范围开工"}, nil
	}

	b := cardBind{App: h.cfg.AppID, Project: h.cfg.Project, Root: "om_root957",
		Round: "rnd-done", Action: "start"}.signed("card-secret")
	h.runStartAction(b, "ou_a", "chat957h", context.Background(), "om_clicked_done", "ev957done")

	patch := waitChan(t, fake.patches)
	if !strings.Contains(patch.cardRaw, "开工完成") ||
		!strings.Contains(patch.cardRaw, "实际已建 4 项、已放行 2 项") {
		t.Fatalf("group success must be authoritative: %s", patch.cardRaw)
	}
	if strings.Contains(patch.cardRaw, "未创建 Issue") {
		t.Fatalf("a done group must never read as nothing created: %s", patch.cardRaw)
	}
	if strings.Contains(patch.cardRaw, "「开工进度」") {
		t.Fatalf("the receipt must not reference the removed demand-topic card: %s", patch.cardRaw)
	}
	fake.assertNoCard(t)
}

// A stale callback for an older start binds to its own group only: after a
// second start appended a newer group, the old callback's clicked-card
// patch reports the old group's receipts, and no card write of any kind
// follows (#1142: the demand topic carries no execution-time cards).
func TestRunStartActionOldCallbackAfterTwoStartsBindsOwnGroup(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	gA := groupWithRound("sg-A", "rndA", RoundFailed)
	gB := groupWithRound("sg-B", "rndB", RoundRunning)
	gB.Items[0].State = protocol.DeskItemCreated
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957g", "om_root957", "ou_a"), h.cfg.Project, "chat957g")
	c.Root = "om_root957"
	c.DevRound = "rndB"
	c.StartGroups = []StartGroup{gA, gB}
	h.eng.mu.Unlock()

	b := cardBind{App: h.cfg.AppID, Project: h.cfg.Project, Root: "om_root957",
		Round: "rndA", Action: "start"}.signed("card-secret")
	h.runStartAction(b, "ou_a", "chat957g", context.Background(), "om_clicked_old", "ev957old")

	// The expired round fails before any engine write; the clicked card is
	// patched with group A's own receipts, and no group card write happens.
	patch := waitChan(t, fake.patches)
	if !strings.Contains(patch.cardRaw, "开工部分完成") ||
		!strings.Contains(patch.cardRaw, "实际已建 3 项、已放行 1 项") {
		t.Fatalf("stale callback must report its own group's receipts: %s", patch.cardRaw)
	}
	fake.assertNoCard(t)
	// No second write of any kind followed.
	fake.assertNoPatch957(t)
}

func TestNotifyScopeCardsInvalidatesClearedStartCard(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957l", "om_root957", "ou_a"), h.cfg.Project, "chat957l")
	c.Root = "om_root957"
	// The previous round's converged entry was delivered and confirmed.
	c.StartCard = &startCardSlot{Round: "rnd-old", ID: "om_start_old", Version: "v"}
	h.eng.mu.Unlock()
	who := fsIdentity(fsChatGrp, "chat957l", "om_root957", "ou_a")

	h.notifyScopeCardsAfterRound("chat957l", "om_root957", who)
	patch := waitChan(t, fake.patches)
	if patch.root != "om_start_old" || !strings.Contains(patch.cardRaw, "已失效") {
		t.Fatalf("the superseded entry must be invalidated in place: %+v %s", patch, patch.cardRaw)
	}
	if strings.Contains(patch.cardRaw, `"button"`) {
		t.Fatalf("the expired entry must be read-only: %s", patch.cardRaw)
	}
	fake.assertNoCard(t)
	h.eng.mu.Lock()
	if c.StartCard != nil {
		t.Fatalf("the invalidated slot must be cleared: %+v", c.StartCard)
	}
	h.eng.mu.Unlock()
	// Exactly once: the next reconcile has nothing left to invalidate.
	h.notifyScopeCardsAfterRound("chat957l", "om_root957", who)
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)
}

// A newer converged round replaces the old entry through the real process
// path: the recorded old card is patched to its expired rendering first,
// then the fresh entry is delivered under its own round-bound key, and the
// confirmed slot records the new card.
func TestScopeCardsProcessReplacesStartCard(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957m", "om_root1", "ou_a"), h.cfg.Project, "chat957m")
	c.Root = "om_root1"
	c.StartCard = &startCardSlot{Round: "rnd-old", ID: "om_start_old", Version: "v"}
	h.eng.mu.Unlock()
	h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
	h.process(fsJob{Kind: fsChatGrp, Chat: "chat957m", Root: "om_root1",
		Who:  fsIdentity(fsChatGrp, "chat957m", "om_root1", "ou_a"),
		User: "ou_a", MsgID: "m957", Text: "修复登录超时", Project: "demo"})
	// The old entry is invalidated in place...
	patch := waitChan(t, fake.patches)
	if patch.root != "om_start_old" || !strings.Contains(patch.cardRaw, "已失效") {
		t.Fatalf("the replaced entry must be invalidated first: %+v %s", patch, patch.cardRaw)
	}
	// ...then the fresh entry is delivered under its own round key and the
	// confirmed slot records it.
	card := waitChan(t, fake.cards)
	b := startCardButtons(t, card.cardRaw)["start"]
	if b.Round == "" || card.uuid != replyUUID("feishu-start-"+b.Round) {
		t.Fatalf("fresh entry must ride its own round-bound key: %+v", card)
	}
	h.eng.mu.Lock()
	slot := c.StartCard
	round := c.DevRound
	h.eng.mu.Unlock()
	if slot == nil || slot.Round != round || slot.Round != b.Round || slot.ID != card.msgID {
		t.Fatalf("confirmed slot must record the new card: slot=%+v round=%q card=%q", slot, round, card.msgID)
	}
}

// assertNoPatch957 fails when any card PATCH arrives shortly after.
func (f *cardFake) assertNoPatch957(t *testing.T) {
	t.Helper()
	time.Sleep(120 * time.Millisecond)
	select {
	case p := <-f.patches:
		t.Fatalf("unexpected card patch: %+v", p)
	default:
	}
}
