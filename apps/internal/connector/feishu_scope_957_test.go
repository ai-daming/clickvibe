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
	raw := cardText957(t, h.scopeGroupCard("om_root957", group957(), "rnd957"))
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
	raw := cardText957(t, h.scopeGroupCard("om_root957", group957(), ""))
	if strings.Contains(raw, `"start"`) {
		t.Fatalf("no valid token, no recovery button: %s", raw)
	}
	if !strings.Contains(raw, "新的「开始开发」入口") {
		t.Fatalf("card must name the real recovery flow: %s", raw)
	}
	done := group957()
	done.Phase = RoundDone
	done.Reason = ""
	raw = cardText957(t, h.scopeGroupCard("om_root957", done, "rnd957"))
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
	raw := cardText957(t, h.scopeGroupCard("om_root957", g, "rnd957"))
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

	h.sendScopeGroupCard(id, "om_root957", "ev957")
	p := waitChan(t, fake.cards)
	want := replyUUID(fsScopeGroupSendKey("om_root957", "sg-957"))
	if p.uuid != want {
		t.Fatalf("group card send key must be stable: got %q want %q", p.uuid, want)
	}
	if !strings.Contains(p.cardRaw, "#101") || !strings.Contains(p.cardRaw, "中断原因") {
		t.Fatalf("delivered card must carry the durable group facts: %s", p.cardRaw)
	}
	// A replayed/recovered call rides the same stable key again; the
	// provider dedups it to the already delivered card.
	h.sendScopeGroupCard(id, "om_root957", "ev957")
	p2 := waitChan(t, fake.cards)
	if p2.uuid != want {
		t.Fatalf("recovery send must reuse the stable key: got %q", p2.uuid)
	}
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
	h.sendScopeGroupCard(id, "om_root957", "ev957")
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
	h.sendScopeGroupCard(id, "om_root957", "ev957")
	fake.assertNoCard(t)
	// Recover the send under the same stable key after the failure clears.
	fake.setFail(false)
	h.sendScopeGroupCard(id, "om_root957", "ev957")
	p := waitChan(t, fake.cards)
	if p.uuid != replyUUID(fsScopeGroupSendKey("om_root957", "sg-957")) {
		t.Fatalf("recovery must keep the stable key: %q", p.uuid)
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
	h.notifyNewScopeGroupCard("chat957d", "om_root957", fsIdentity(fsChatGrp, "chat957d", "om_root957", "ou_a"), "")
	fake.assertNoCard(t)

	// The natural-language start appends the conversation's first durable
	// start group: its own progress card goes out, no previous card needed.
	h.eng.mu.Lock()
	c.StartGroups = []StartGroup{group957()}
	h.eng.mu.Unlock()
	h.notifyNewScopeGroupCard("chat957d", "om_root957", fsIdentity(fsChatGrp, "chat957d", "om_root957", "ou_a"), "")
	p := waitChan(t, fake.cards)
	if p.uuid != replyUUID(fsScopeGroupSendKey("om_root957", "sg-957")) {
		t.Fatalf("first NL start must send its own card under the stable key: %q", p.uuid)
	}
	if !strings.Contains(p.cardRaw, "#101") || !strings.Contains(p.cardRaw, "已建 3") {
		t.Fatalf("card must show the actual group receipts: %s", p.cardRaw)
	}

	// A later follow-up on the same group must not re-deliver the card.
	h.notifyNewScopeGroupCard("chat957d", "om_root957", fsIdentity(fsChatGrp, "chat957d", "om_root957", "ou_a"), "sg-957")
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

	// The per-start progress card goes out before the clicked card patch.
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
