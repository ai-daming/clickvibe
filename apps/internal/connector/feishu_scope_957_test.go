package connector

// #957 Feishu presentation tests: the multi-item start card, the stable
// per-start group progress card and their stable delivery keys. Rendering
// reads only the durable connector-owned facts (ActiveScope, StartGroup);
// the signed button bindings reuse the existing start-entry contract, so
// ownership, replay, expiry and routing checks stay unchanged.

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

// The group progress card shows actual issue IDs, reuse, dependencies,
// pending/execution states, the partial counts and the interruption reason
// with a working recovery entry bound to the still-valid round token.
func TestScopeGroupCardPartialWithRetry(t *testing.T) {
	h, _ := newCardHub(t, newCardFake(), t.TempDir())
	raw := cardText957(t, h.scopeGroupCard("om_root957", group957(), "rnd957", nil))
	for _, want := range []string{
		"共 5 项：已建 3，已放行 1，待开工 1，撤回 1",
		"#101", "#102", "#42（沿用）", "已放行", "已创建", "已沿用", "已撤回（不放行）", "待开工",
		"依赖：api", "中断原因：第 2 项建单失败", "继续开工",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("group card must show %q: %s", want, raw)
		}
	}
	buttons := requireTopLevelButtons(t, raw)
	if len(buttons) != 1 {
		t.Fatalf("interrupted group must carry exactly one recovery action: %s", raw)
	}
	if b := buttons["start"]; !b.verify("card-secret") || b.Round != "rnd957" {
		t.Fatalf("recovery button must reuse the still-valid round token: %+v", b)
	}
}

// Without a still-valid round token the card keeps the recovery guidance
// text but carries no executable button; a done group never renders one.
func TestScopeGroupCardNoStaleRetry(t *testing.T) {
	h, _ := newCardHub(t, newCardFake(), t.TempDir())
	raw := cardText957(t, h.scopeGroupCard("om_root957", group957(), "", nil))
	if strings.Contains(raw, `"start"`) {
		t.Fatalf("no valid token, no recovery button: %s", raw)
	}
	if !strings.Contains(raw, "新的「开始开发」入口") {
		t.Fatalf("card must name the real recovery flow: %s", raw)
	}
	done := group957()
	done.Phase = RoundDone
	done.Reason = ""
	raw = cardText957(t, h.scopeGroupCard("om_root957", done, "rnd957", nil))
	if strings.Contains(raw, `"start"`) || strings.Contains(raw, "继续开工") {
		t.Fatalf("done group must not offer a retry: %s", raw)
	}
}

// A fully withdrawn group has nothing to resume: no retry entry even on a
// still-valid token, and the withdrawn item never shows as releasable.
func TestScopeGroupCardWithdrawnOnlyNoRetry(t *testing.T) {
	h, _ := newCardHub(t, newCardFake(), t.TempDir())
	g := StartGroup{ID: "sg-w", Round: "rnd957", Phase: RoundRunning,
		Items: []ScopeItemOutcome{{LocalID: "extra", State: protocol.DeskItemPending, Withdrawn: true}}}
	raw := cardText957(t, h.scopeGroupCard("om_root957", g, "rnd957", nil))
	if strings.Contains(raw, `"start"`) {
		t.Fatalf("withdrawn-only group must not offer a retry: %s", raw)
	}
	if !strings.Contains(raw, "已撤回（不放行）") {
		t.Fatalf("withdrawn item must be explicit: %s", raw)
	}
}

// The stable per-start card is delivered once per group under its stable
// key, and a repeated (replayed/recovered) call reuses the same key — the
// provider's uuid dedup and the audit ledger keep one card per group.
func TestSendScopeGroupCardStableKey(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957", "om_root957", "ou_a"), h.cfg.Project, "chat957")
	c.Root = "om_root957"
	c.DevRound = "rnd957"
	c.StartGroups = []StartGroup{group957()}
	id := c.ID
	h.eng.mu.Unlock()

	h.sendScopeGroupCard(id, "om_root957", "sg-957", "ev957")
	p := waitChan(t, fake.cards)
	want := replyUUID(fsScopeGroupSendKey("om_root957", "sg-957"))
	if p.uuid != want {
		t.Fatalf("group card send key must be stable: got %q want %q", p.uuid, want)
	}
	if !strings.Contains(p.cardRaw, "#101") || !strings.Contains(p.cardRaw, "中断原因") {
		t.Fatalf("delivered card must carry the durable group facts: %s", p.cardRaw)
	}
	// A replayed/recovered call on the unchanged receipt performs no write
	// at all: the persisted slot knows the card already renders exactly
	// this content (patch-on-changed-receipt, #957).
	h.sendScopeGroupCard(id, "om_root957", "sg-957", "ev957")
	fake.assertNoCard(t)
}

// A conversation without start groups sends nothing: the single-item
// lightweight path stays untouched.
func TestSendScopeGroupCardWithoutGroupsSendsNothing(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957b", "om_root957", "ou_a"), h.cfg.Project, "chat957b")
	c.Root = "om_root957"
	id := c.ID
	h.eng.mu.Unlock()
	h.sendScopeGroupCard(id, "om_root957", "sg-957", "ev957")
	fake.assertNoCard(t)
}

// A failed card send records its audit fact and never blocks the caller:
// the recovery ledger can replay it later under the same stable key.
func TestSendScopeGroupCardFailedSendKeepsFact(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957c", "om_root957", "ou_a"), h.cfg.Project, "chat957c")
	c.Root = "om_root957"
	c.DevRound = "rnd957"
	c.StartGroups = []StartGroup{group957()}
	id := c.ID
	h.eng.mu.Unlock()
	fake.setFail(true)
	h.sendScopeGroupCard(id, "om_root957", "sg-957", "ev957")
	fake.assertNoCard(t)
	// The reconciler sees the still-reserved slot and keeps the attempt
	// pending: the first send never confirmed (the actual reconciler, not
	// the audit alone).
	rec := auditAttempt{Kind: "scopegroup_send", ConvID: id,
		RequestID: fsScopeGroupSendKey("om_root957", "sg-957")}
	if ok, _, _, _, cause := h.reconcileAuditAttempt(rec); ok {
		t.Fatalf("an unconfirmed first send must stay unresolved: %q", cause)
	}
	// Recover the send under the same stable key after the failure clears:
	// the provider dedups the replayed uuid, so this is never a second card.
	fake.setFail(false)
	h.sendScopeGroupCard(id, "om_root957", "sg-957", "ev957")
	p := waitChan(t, fake.cards)
	if p.uuid != replyUUID(fsScopeGroupSendKey("om_root957", "sg-957")) {
		t.Fatalf("recovery must keep the stable key: %q", p.uuid)
	}
	// With the message id persisted (the restart-surviving fact), the
	// reconciler confirms the exact delivered message.
	ok, outcome, messageID, _, _ := h.reconcileAuditAttempt(rec)
	if !ok || outcome != auditSent || messageID != p.msgID {
		t.Fatalf("reconciler must confirm the persisted slot: ok=%v outcome=%q id=%q", ok, outcome, messageID)
	}
}

// A natural-language authorized first start has no previous card at all:
// its own durable start group must still get its own per-start progress
// card, and an unchanged group on later follow-up messages sends nothing.
func TestNotifyNewScopeGroupCardFirstNaturalLanguageStart(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957d", "om_root957", "ou_a"), h.cfg.Project, "chat957d")
	c.Root = "om_root957"
	id := c.ID
	h.eng.mu.Unlock()

	// No group yet: a plain follow-up message sends nothing.
	h.notifyScopeCardsAfterRound("chat957d", "om_root957", fsIdentity(fsChatGrp, "chat957d", "om_root957", "ou_a"))
	fake.assertNoCard(t)

	// The natural-language start appends the conversation's first durable
	// start group: its own progress card goes out, no previous card needed.
	h.eng.mu.Lock()
	c.StartGroups = []StartGroup{group957()}
	h.eng.mu.Unlock()
	h.notifyScopeCardsAfterRound("chat957d", "om_root957", fsIdentity(fsChatGrp, "chat957d", "om_root957", "ou_a"))
	p := waitChan(t, fake.cards)
	if p.uuid != replyUUID(fsScopeGroupSendKey("om_root957", "sg-957")) {
		t.Fatalf("first NL start must send its own card under the stable key: %q", p.uuid)
	}
	if !strings.Contains(p.cardRaw, "#101") || !strings.Contains(p.cardRaw, "已建 3") {
		t.Fatalf("card must show the actual group receipts: %s", p.cardRaw)
	}

	// A later follow-up on the same group must not re-deliver the card —
	// an ordinary unrelated query never creates a duplicate active card.
	h.notifyScopeCardsAfterRound("chat957d", "om_root957", fsIdentity(fsChatGrp, "chat957d", "om_root957", "ou_a"))
	fake.assertNoCard(t)
	_ = id
}

// A partial start failure must never be reported as "nothing was created":
// the clicked card shows the actual created/released receipts of the
// durable group, and the full per-item progress card goes out first.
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

	// The per-start progress card goes out before the clicked card patch,
	// under this round's own group key.
	p := waitChan(t, fake.cards)
	if p.uuid != replyUUID(fsScopeGroupSendKey("om_root957", "sg-957")) {
		t.Fatalf("progress card must be sent under the stable key: %q", p.uuid)
	}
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

// scopeRuntimeNoTicks returns the runtime label map the product derives for
// a group whose issues have no confirmed progress tick yet (#957): every
// item with an actual issue shows the queue state 待领取. Tests use it to
// record delivered-card versions exactly as the renderer computes them.
func scopeRuntimeNoTicks(g StartGroup) map[string]string {
	rt := map[string]string{}
	for _, it := range g.Items {
		if it.IssueID != "" {
			rt[it.IssueID] = "待领取"
		}
	}
	return rt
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

// A stale callback for an older start binds to its own group only: after a
// second start appended a newer group, the old callback's clicked-card
// patch reports the old group's receipts, and the unchanged old group's
// card is not rewritten — no duplicate active card, no cross-start facts.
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
	// Group A's card was already delivered and renders its current receipt:
	// record the exact content digest so the unchanged receipt skips writes.
	verA := cardVersion(h.scopeGroupCard("om_root957", gA, "", scopeRuntimeNoTicks(gA)))
	c.setScopeGroupCardFor("sg-A", scopeCardSlot{ID: "om_sgcard_a", Version: verA})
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
	// No patch reached group B's card (it has none yet) and no second write
	// of any kind followed.
	select {
	case p := <-fake.patches:
		t.Fatalf("unexpected extra patch: %+v", p)
	default:
	}
}

// A completed group is authoritative for success as well as error: a
// multi-item start whose per-item facts live only in the durable group
// receipt (Turn.Item nil) is displayed as a success, never as
// 「尚未创建 Issue」.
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

	// The group progress card goes out first, then the clicked card shows
	// the group's actual success — with the actual created/released counts.
	p := waitChan(t, fake.cards)
	if p.uuid != replyUUID(fsScopeGroupSendKey("om_root957", "sg-done")) {
		t.Fatalf("group card must go out under the stable key: %q", p.uuid)
	}
	patch := waitChan(t, fake.patches)
	if !strings.Contains(patch.cardRaw, "开工完成") ||
		!strings.Contains(patch.cardRaw, "实际已建 4 项、已放行 2 项") {
		t.Fatalf("group success must be authoritative: %s", patch.cardRaw)
	}
	if strings.Contains(patch.cardRaw, "未创建 Issue") {
		t.Fatalf("a done group must never read as nothing created: %s", patch.cardRaw)
	}
}

// Patch-on-changed-receipt: a confirmed group card is patched in place only
// when the durable receipt actually changed; an unchanged receipt (same-
// group resume, callback retry) performs no write at all.
func TestSendScopeGroupCardPatchesOnlyChangedReceipt(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957i", "om_root957", "ou_a"), h.cfg.Project, "chat957i")
	c.Root = "om_root957"
	c.DevRound = "rnd957"
	c.StartGroups = []StartGroup{group957()}
	id := c.ID
	h.eng.mu.Unlock()

	h.sendScopeGroupCard(id, "om_root957", "sg-957", "ev957a")
	sent := waitChan(t, fake.cards)
	// Same receipt again (e.g. a replayed callback or a same-group NL
	// resume): nothing is written.
	h.sendScopeGroupCard(id, "om_root957", "sg-957", "ev957a")
	fake.assertNoCard(t)
	select {
	case p := <-fake.patches:
		t.Fatalf("unchanged receipt must not patch: %+v", p)
	default:
	}
	// The receipt changes (an item releases): the same card is patched in
	// place — never a second card.
	h.eng.mu.Lock()
	cur := h.eng.st.st.Convs[id]
	g := cur.StartGroups[0]
	g.Items[1].State = protocol.DeskItemReleased
	cur.StartGroups[0] = g
	h.eng.mu.Unlock()
	h.sendScopeGroupCard(id, "om_root957", "sg-957", "ev957b")
	patch := waitChan(t, fake.patches)
	if patch.root != sent.msgID {
		t.Fatalf("changed receipt must patch the same card: got %q want %q", patch.root, sent.msgID)
	}
	if !strings.Contains(patch.cardRaw, "已建 3，已放行 2") {
		t.Fatalf("patch must render the changed receipt: %s", patch.cardRaw)
	}
}

// A DM conversation (existing durable topic root) gets the same per-start
// card under its own stable key: group and DM paths share one contract.
func TestSendScopeGroupCardDMPath(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatP2P, "chat957dm", "om_rootdm", "ou_a"), h.cfg.Project, "chat957dm")
	c.Root = "om_rootdm"
	c.DevRound = "rnd957"
	c.StartGroups = []StartGroup{group957()}
	h.eng.mu.Unlock()
	h.sendScopeGroupCard(c.ID, "om_rootdm", "sg-957", "ev957dm")
	p := waitChan(t, fake.cards)
	if p.uuid != replyUUID(fsScopeGroupSendKey("om_rootdm", "sg-957")) || p.root != "om_rootdm" {
		t.Fatalf("DM path must use the same stable per-group key: %+v", p)
	}
}

// An unresolved newest group (first send failed or unknown) is rebuilt by
// the next ordinary message round under the same stable key — an ordinary
// unrelated query never creates a duplicate active card, but it does carry
// the pending rebuild.
func TestNotifyNewScopeGroupCardRebuildsUnresolvedFirstSend(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957j", "om_root957", "ou_a"), h.cfg.Project, "chat957j")
	c.Root = "om_root957"
	c.DevRound = "rnd957"
	c.StartGroups = []StartGroup{group957()}
	// Simulate a reserved-but-unconfirmed first send (crash or unknown).
	c.setScopeGroupCardFor("sg-957", scopeCardSlot{ID: fsScopeGroupSentinel})
	h.eng.mu.Unlock()

	who := fsIdentity(fsChatGrp, "chat957j", "om_root957", "ou_a")
	h.notifyScopeCardsAfterRound("chat957j", "om_root957", who)
	p := waitChan(t, fake.cards)
	if p.uuid != replyUUID(fsScopeGroupSendKey("om_root957", "sg-957")) {
		t.Fatalf("rebuild must ride the same stable key: %q", p.uuid)
	}
	// Once confirmed, an ordinary unrelated query on the same newest group
	// writes nothing at all.
	h.notifyScopeCardsAfterRound("chat957j", "om_root957", who)
	fake.assertNoCard(t)
}

// A natural-language resume or withdrawal of a previously sent start group
// changes that group's durable receipt while the group identity — and its
// already delivered card — stay the same: the change must patch the exact
// delivered card in place (never a second card), and a follow-up on the
// unchanged receipt writes nothing at all.
func TestNotifyScopeCardsPatchesResumedGroupReceipt(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	g := group957()
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957k", "om_root957", "ou_a"), h.cfg.Project, "chat957k")
	c.Root = "om_root957"
	c.DevRound = "rnd957" // the failed round's token is still valid for retry
	c.StartGroups = []StartGroup{g}
	// The card was already delivered for the group's earlier receipt.
	verOld := cardVersion(h.scopeGroupCard("om_root957", g, "", scopeRuntimeNoTicks(g)))
	c.setScopeGroupCardFor("sg-957", scopeCardSlot{ID: "om_sgcard_k", Version: verOld})
	h.eng.mu.Unlock()

	// The resume advances the same group's receipt: the second item reached
	// released. The card slot is untouched by the resume itself.
	h.eng.mu.Lock()
	c.StartGroups[0].Items[1].State = protocol.DeskItemReleased
	h.eng.mu.Unlock()
	who := fsIdentity(fsChatGrp, "chat957k", "om_root957", "ou_a")
	h.notifyScopeCardsAfterRound("chat957k", "om_root957", who)
	patch := waitChan(t, fake.patches)
	if patch.root != "om_sgcard_k" {
		t.Fatalf("changed receipt must patch the delivered card in place: %+v", patch)
	}
	if !strings.Contains(patch.cardRaw, "已放行 2") {
		t.Fatalf("patch must show the advanced receipt: %s", patch.cardRaw)
	}
	// No second card was created for the same group.
	fake.assertNoCard(t)
	// A follow-up on the now-unchanged receipt performs no write at all.
	h.notifyScopeCardsAfterRound("chat957k", "om_root957", who)
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)
}

// The production P2P process must target the conversation's durable root —
// the first topic anchor, never the incoming message's own root — and this
// is exercised through the real process() path, not the send helper alone.
func TestScopeCardsP2PUsesDurableRootThroughProcess(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatP2P, "oc_p957", "om_first", "ou_a"), h.cfg.Project, "oc_p957")
	c.Root = "om_first" // the durable first-topic anchor
	c.DevRound = "rnd957"
	c.StartGroups = []StartGroup{group957()}
	// The group's first send never confirmed: this round's follow-up must
	// rebuild it into the durable topic, not the message's own root.
	c.setScopeGroupCardFor("sg-957", scopeCardSlot{ID: fsScopeGroupSentinel})
	h.eng.mu.Unlock()
	h.eng.cfg.Intake.URL = "stub"
	h.eng.cfg.Token = "intake-test-only"
	h.eng.cfg.Registry = intakeapi.NewRegistry("intake-test-only")
	h.eng.cfg.discussFn = func(ctx context.Context, q dialog.Request) (dialog.Response, error) {
		return dialog.Response{Question: "还差一点"}, nil
	}
	h.process(fsJob{Kind: fsChatP2P, Chat: "oc_p957", Root: "om_later",
		Who:  fsIdentity(fsChatP2P, "oc_p957", "om_later", "ou_a"),
		User: "ou_a", MsgID: "om_p957", Text: "补充一点", Project: "demo"})
	p := waitChan(t, fake.cards)
	if p.root != "om_first" {
		t.Fatalf("group card rebuild must target the durable P2P root: %+v", p)
	}
	if p.uuid != replyUUID(fsScopeGroupSendKey("om_first", "sg-957")) {
		t.Fatalf("rebuild must ride the stable per-group key: %q", p.uuid)
	}
}

// A recorded「开始开发」card whose round token is no longer the conversation's
// valid one is invalidated in place exactly once: an ordinary follow-up
// that clears the token must not leave a dead entry next to a live one.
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

// scope957Conv builds a conversation fixture with one delivered group card
// slot: group957 released under DevRound rnd957, issue 101 associated so
// topic routing reaches the conversation, and the group card already out.
func scope957Conv(t *testing.T, h *feishuHub, fake *cardFake, chat string) (string, cardPost) {
	t.Helper()
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, chat, "om_root957", "ou_a"), h.cfg.Project, chat)
	c.Root = "om_root957"
	c.Auto = true // #1142: progress targets the dedicated auto topic
	c.DevRound = "rnd957"
	c.StartGroups = []StartGroup{group957()}
	c.associateIssue("101", "https://issue/101", time.Unix(1700000000, 0))
	id := c.ID
	h.eng.mu.Unlock()
	h.sendScopeGroupCard(id, "om_root957", "sg-957", "ev-"+chat)
	p := waitChan(t, fake.cards)
	if !strings.Contains(p.cardRaw, "#101 待领取") {
		t.Fatalf("before the first confirmed tick a released item must show the queue state: %s", p.cardRaw)
	}
	return id, p
}

// Acceptance: before the first progress tick the group card names each
// released item's actual issue as 待领取; the first confirmed tick
// transitions the line to the authoritative stage by patching the group
// card in place, while the issue's own progress card is POSTed separately
// and stays the only writer of its own display.
func TestScopeGroupCardWaitingBeforeFirstTickThenProgress(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	id, gp := scope957Conv(t, h, fake, "chat957w")

	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "方案与开发验证"}, true)
	post := waitChan(t, fake.cards)
	if post.uuid != replyUUID(fsProgressSendKey("om_root957", "101")) {
		t.Fatalf("the issue's own progress card is a distinct message: %+v", post)
	}
	patch := waitChan(t, fake.patches)
	if patch.root != gp.msgID {
		t.Fatalf("the group card must be patched in place, got target %q want %q", patch.root, gp.msgID)
	}
	if !strings.Contains(patch.cardRaw, "#101 方案与开发验证") || strings.Contains(patch.cardRaw, "待领取") {
		t.Fatalf("the released item must transition to the authoritative stage: %s", patch.cardRaw)
	}
	// The confirmed render is one write: no card repost, no extra patch.
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)
	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[id]
	slot := c.scopeGroupCardFor("sg-957")
	fact := c.ProgFacts["101"]
	h.eng.mu.Unlock()
	if slot.Version == "" || slot.Version == gp.uuid {
		t.Fatalf("the confirmed render must record the new content digest: %+v", slot)
	}
	if fact.Stage != "方案与开发验证" {
		t.Fatalf("the durable per-issue projection must hold the confirmed tick: %+v", fact)
	}
	// An unchanged group after the tick performs no write: the ordinary
	// throttle-skipped ticks never re-deliver the group card.
	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "方案与开发验证"}, true)
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)
}

// Acceptance: a per-issue pending approval shows as 待拍板 on the group
// card line, the decision buttons stay on the issue's own progress card,
// and the group card never grows a second decision entry.
func TestScopeGroupCardPendingApprovalShowsLabelOnly(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	id, gp := scope957Conv(t, h, fake, "chat957a")

	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "等待批准", NeedsAction: true}, true)
	waitChan(t, fake.cards) // the issue's own progress card (with its buttons)
	patch := waitChan(t, fake.patches)
	if patch.root != gp.msgID {
		t.Fatalf("the group card must be patched in place: %+v", patch)
	}
	if !strings.Contains(patch.cardRaw, "#101 待拍板") {
		t.Fatalf("a pending approval must show on the group line: %s", patch.cardRaw)
	}
	buttons := requireTopLevelButtons(t, patch.cardRaw)
	if len(buttons) != 1 {
		t.Fatalf("the group card keeps exactly its one recovery action, never a decision entry: %s", patch.cardRaw)
	}
	_ = id
}

// Two starts may reference the same actual issue (reuse): one confirmed
// tick on that issue patches every group card that names it in place —
// both cards stay truthful, and neither start receives the other's card
// as a new POST.
func TestScopeGroupCardTwoStartsSharedIssuePatchBoth(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	gA := groupWithRound("sg-A", "rndA", RoundDone)
	gB := groupWithRound("sg-B", "rndB", RoundRunning)
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957s", "om_root957", "ou_a"), h.cfg.Project, "chat957s")
	c.Root = "om_root957"
	c.DevRound = "rndB"
	c.StartGroups = []StartGroup{gA, gB}
	c.associateIssue("101", "https://issue/101", time.Unix(1700000000, 0))
	id := c.ID
	h.eng.mu.Unlock()
	h.sendScopeGroupCard(id, "om_root957", "sg-A", "ev-A")
	pa := waitChan(t, fake.cards)
	h.sendScopeGroupCard(id, "om_root957", "sg-B", "ev-B")
	pb := waitChan(t, fake.cards)

	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "方案与开发验证"}, true)
	post := waitChan(t, fake.cards) // the issue's own progress card
	if post.uuid != replyUUID(fsProgressSendKey("om_root957", "101")) {
		t.Fatalf("the shared issue's own card is one distinct message: %+v", post)
	}
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		patch := waitChan(t, fake.patches)
		if patch.root != pa.msgID && patch.root != pb.msgID {
			t.Fatalf("only the two group cards naming #101 may be patched: %+v", patch)
		}
		if seen[patch.root] {
			t.Fatalf("each group card is patched exactly once: %q", patch.root)
		}
		seen[patch.root] = true
		if !strings.Contains(patch.cardRaw, "#101 方案与开发验证") {
			t.Fatalf("both starts must show the shared issue's stage: %s", patch.cardRaw)
		}
	}
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)
}

// Acceptance (replacement/pause coordination): after the conversation
// moved on (DevRound replaced or cleared), an OLDER group whose retry
// validity changed — a newest/still-active lookup would miss it — is
// still patched: the durable all-groups diff re-renders every group and
// the version gate catches the changed retry rendering.
func TestNotifyScopeCardsInvalidatesOlderGroupRetryAfterRoundReplaced(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	gA := groupWithRound("sg-A", "rndA", RoundFailed)
	rtA := scopeRuntimeNoTicks(gA)
	h.eng.mu.Lock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, "chat957r", "om_root957", "ou_a"), h.cfg.Project, "chat957r")
	c.Root = "om_root957"
	// Group A's card was delivered while rndA was still the valid token.
	c.StartGroups = []StartGroup{gA}
	c.DevRound = "rndA"
	verOld := cardVersion(h.scopeGroupCard("om_root957", gA, "rndA", rtA))
	c.setScopeGroupCardFor("sg-A", scopeCardSlot{ID: "om_sgcard_old", Version: verOld})
	// The conversation then converged to a newer round: rndA is no longer
	// valid, and no group exists for the new token yet — the old group is
	// neither the newest nor the DevRound-bound one.
	c.DevRound = "rndB"
	h.eng.mu.Unlock()

	h.notifyScopeCardsAfterRound("chat957r", "om_root957", fsIdentity(fsChatGrp, "chat957r", "om_root957", "ou_a"))
	patch := waitChan(t, fake.patches)
	if patch.root != "om_sgcard_old" {
		t.Fatalf("the older group's card must be patched in place: %+v", patch)
	}
	if strings.Contains(patch.cardRaw, `"start"`) || strings.Contains(patch.cardRaw, "继续开工") {
		t.Fatalf("a superseded round's retry entry must be gone: %s", patch.cardRaw)
	}
	// The next unchanged round performs no write.
	h.notifyScopeCardsAfterRound("chat957r", "om_root957", fsIdentity(fsChatGrp, "chat957r", "om_root957", "ou_a"))
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)
}

// progressAttemptAge rewinds one issue's throttle clock so the next
// identical tick runs past fsProgressThrottle without sleeping.
func progressAttemptAge957(t *testing.T, h *feishuHub, convID, issue string) {
	t.Helper()
	h.eng.mu.Lock()
	if c := h.eng.st.st.Convs[convID]; c != nil {
		c.progressAttemptFor(issue).at = time.Now().Add(-fsProgressThrottle - time.Second)
	}
	h.eng.mu.Unlock()
}

// Acceptance (lifecycle fact vs delivery acknowledgment): when the
// per-issue progress card's first POST fails, the authoritative Server tick
// is still recorded as the durable fact and the start group card still
// progresses on that same tick — no group line is ever held hostage by the
// separate issue card's delivery. The per-issue card is never re-POSTed,
// and the fact plus the reserved sentinel slot survive a process reopen.
func TestScopeGroupCardProgressesWhenIssueCardFirstSendFails(t *testing.T) {
	dir := t.TempDir()
	fake := newCardFake()
	base := fake.server(t).URL
	desk := newMockDesk()
	desk.projects = []string{"demo"}
	h := newCardHubShared(t, fake, desk, dir, base)
	id, gp := scope957Conv(t, h, fake, "chat957f1")

	// The issue card's first POST fails outright (definite 500): the group
	// card still transitions to the authoritative stage on this tick.
	fake.setFail(true)
	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "方案与开发验证"}, true)
	patch := waitChan(t, fake.patches)
	if patch.root != gp.msgID {
		t.Fatalf("the group card must progress despite the issue card's failed first send: %+v", patch)
	}
	if !strings.Contains(patch.cardRaw, "#101 方案与开发验证") || strings.Contains(patch.cardRaw, "待领取") {
		t.Fatalf("the group line must show the accepted tick, not the queue state: %s", patch.cardRaw)
	}

	// The per-issue card stays dead: no later trigger ever re-POSTs it.
	fake.setFail(false)
	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "方案与开发验证"}, true)
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)

	// The accepted fact and the reserved slot are durable business state.
	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[id]
	fact := c.ProgFacts["101"]
	sentinel := c.progressCardIDFor("101")
	h.eng.mu.Unlock()
	if fact.Stage != "方案与开发验证" || sentinel != fsProgressSentinel {
		t.Fatalf("the accepted fact and the reserved slot must be recorded: fact=%+v slot=%q", fact, sentinel)
	}

	// Reopen: the fact and slot survive, and a later tick with a new stage
	// still progresses the group card while the issue card's send fails.
	h2 := newCardHubShared(t, fake, desk, dir, base)
	h2.eng.mu.Lock()
	c2 := h2.eng.st.st.Convs[id]
	fact2, slot2 := c2.ProgFacts["101"], c2.progressCardIDFor("101")
	h2.eng.mu.Unlock()
	if fact2.Stage != "方案与开发验证" || slot2 != fsProgressSentinel {
		t.Fatalf("the reopened process must keep the fact and the sentinel slot: fact=%+v slot=%q", fact2, slot2)
	}
	fake.setFail(true)
	h2.onProgress("demo", "101", protocol.ProgressSummary{Stage: "评审"}, false)
	patch = waitChan(t, fake.patches)
	if patch.root != gp.msgID || !strings.Contains(patch.cardRaw, "#101 评审") {
		t.Fatalf("the reopened group card must progress on the new tick: %+v %s", patch, patch.cardRaw)
	}
	fake.setFail(false)
	h2.eng.mu.Lock()
	fact3 := h2.eng.st.st.Convs[id].ProgFacts["101"]
	h2.eng.mu.Unlock()
	if fact3.Stage != "评审" {
		t.Fatalf("the reopened fact must hold the new accepted tick: %+v", fact3)
	}
	fake.assertNoCard(t)
}

// Acceptance (independent delivery outcomes): the issue card's PATCH
// succeeds while the group card's own update fails. The accepted fact is
// still recorded durably, an identical tick inside the throttle window
// performs no write, and the same identical tick after the throttle spacing
// recovers the group card in place on this existing trigger — version-gated,
// never a second card, and never a rewrite of the already-settled issue card.
func TestScopeGroupCardRecoversAfterOwnPatchFailureOnIdenticalTick(t *testing.T) {
	fake := newCardFake()
	h, _ := newCardHub(t, fake, t.TempDir())
	id, gp := scope957Conv(t, h, fake, "chat957f2")

	// First confirmed tick: the issue card is POSTed and the group card
	// patched to the same stage.
	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "方案与开发验证"}, true)
	waitChan(t, fake.cards) // the issue's own progress card
	waitChan(t, fake.patches)

	// Second tick: the issue card's patch succeeds, but the group card's
	// own update fails outright.
	fake.setPatchFailID(gp.msgID, true)
	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "联调"}, false)
	waitChan(t, fake.patches) // the issue card's patch (succeeded)
	failed := waitChan(t, fake.patches)
	if failed.root != gp.msgID {
		t.Fatalf("the failed write must be the group card's own update: %+v", failed)
	}

	// The failed group write never blocks the accepted fact.
	h.eng.mu.Lock()
	fact := h.eng.st.st.Convs[id].ProgFacts["101"]
	h.eng.mu.Unlock()
	if fact.Stage != "联调" {
		t.Fatalf("the accepted tick must be recorded despite the group patch failure: %+v", fact)
	}

	// An identical tick inside the throttle window performs no write at all.
	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "联调"}, false)
	fake.assertNoPatch957(t)

	// The identical tick after the throttle spacing retries the group card
	// on this existing trigger: the version gate sees the stale slot and
	// patches it in place once the failure clears — the settled issue card
	// is never rewritten, and no second card is ever posted.
	fake.setPatchFailID(gp.msgID, false)
	progressAttemptAge957(t, h, id, "101")
	h.onProgress("demo", "101", protocol.ProgressSummary{Stage: "联调"}, false)
	recovered := waitChan(t, fake.patches)
	if recovered.root != gp.msgID {
		t.Fatalf("the identical tick must recover the group card in place: %+v", recovered)
	}
	if !strings.Contains(recovered.cardRaw, "#101 联调") {
		t.Fatalf("the recovered group card must show the accepted stage: %s", recovered.cardRaw)
	}
	fake.assertNoCard(t)
	fake.assertNoPatch957(t)
}
