package connector

// Entry-level regression tests for the #957 start-token lifecycle and
// scoped recovery rounds (#957 F2 + scoped changed-conflict recovery):
// a completed natural start consumes its entry exactly like the explicit
// click path; ordinary follow-ups never resurrect or remint a token; the
// entry returns only through an explicitly authorized round; digest-drift
// recovery shows the cause, the no-write fact and an actionable retry
// while preserving a confirmed scope, and the legacy unscoped conflict
// keeps its 409.

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// authorizedKeptScopeFn answers every round as an explicitly authorized
// keep of the exact stored scope (the natural-language start shape).
func authorizedKeptScopeFn() discussFunc {
	return func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		var prior *dialog.ProposalScope
		if q.ProposalScope != nil {
			s := *q.ProposalScope
			prior = &s
		}
		return dialog.Response{Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: prior, Authorized: true}}, nil
	}
}

// plainKeptReadyFn answers as an ordinary cost/model follow-up that keeps
// the scope and marks the round ready (the resurrection vector).
func plainKeptReadyFn() discussFunc {
	return func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		var prior *dialog.ProposalScope
		if q.ProposalScope != nil {
			s := *q.ProposalScope
			prior = &s
		}
		return dialog.Response{Question: "本次范围不变，费用约 ¥0。", Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: prior}, Ready: true}, nil
	}
}

func TestScope957NaturalStartConsumesTokenAndFollowUpSafe(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, authorizedKeptScopeFn(), "")
	c, token := scopeConv(t, e, h)

	// The authorized talk round executes the scope and completes.
	turn, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: c.User, Text: "直接开工"})
	if err != nil {
		t.Fatalf("authorized talk: %v", err)
	}
	if turn.StartGroupID == "" {
		t.Fatalf("authorized round must carry the group id: %+v", turn)
	}
	if turn.DevRound != "" {
		t.Fatalf("completed natural start must consume the entry, got %q", turn.DevRound)
	}
	v, _ := e.Conversation(c.User, c.ID)
	if v.DevRound != "" {
		t.Fatalf("stored token not consumed: %q", v.DevRound)
	}
	if n := len(e.startGroupsOf(c.ID)); n != 1 {
		t.Fatalf("groups after natural start: %d", n)
	}

	// The stale click on the consumed token must be refused with no write.
	before := h.submits
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err == nil {
		t.Fatal("stale click after a completed natural start must be refused")
	}
	if h.submits != before {
		t.Fatal("stale click wrote a new revision")
	}

	// An ordinary follow-up (cost/model question) keeps the durable scope
	// but must not remint or expose any start token — neither through the
	// kept outcome nor through a legacy ReadyToDevelop mint.
	e.cfg.discussFn = plainKeptReadyFn()
	talk2, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: c.User, Text: "成本大概多少？"})
	if err != nil {
		t.Fatalf("follow-up talk: %v", err)
	}
	if talk2.DevRound != "" {
		t.Fatalf("ordinary follow-up must not expose a start token: %q", talk2.DevRound)
	}
	v, _ = e.Conversation(c.User, c.ID)
	if v.DevRound != "" {
		t.Fatalf("ordinary follow-up reminted the token: %q", v.DevRound)
	}
	if v.ActiveScope == nil || v.ActiveScope.Paused {
		t.Fatalf("follow-up must keep the durable scope: %+v", v.ActiveScope)
	}
	if n := len(e.startGroupsOf(c.ID)); n != 1 {
		t.Fatalf("follow-up must not execute: %d groups", n)
	}

	// A genuine next start (explicit authorization again) works and appends
	// a new group without overwriting the first.
	e.cfg.discussFn = authorizedKeptScopeFn()
	talk3, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: c.User, Text: "再开工一次"})
	if err != nil {
		t.Fatalf("genuine next start: %v", err)
	}
	if !strings.Contains(talk3.Reply, "新建 2") {
		t.Fatalf("genuine next start reply: %q", talk3.Reply)
	}
	groups := e.startGroupsOf(c.ID)
	if len(groups) != 2 {
		t.Fatalf("groups after two starts: %d", len(groups))
	}
	if groups[0].Phase != RoundDone || groups[1].Phase != RoundDone {
		t.Fatalf("both groups must be done: %+v / %+v", groups[0].Phase, groups[1].Phase)
	}
	if talk3.DevRound != "" {
		t.Fatalf("second completed start must consume its entry: %q", talk3.DevRound)
	}
}

func TestScope957KeptWithoutAuthorizationNeverRebinds(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, authorizedKeptScopeFn(), "")
	c, _ := scopeConv(t, e, h)
	// Complete one start so the token is consumed.
	if _, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: c.User, Text: "开工"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	e.mu.Lock()
	roundBefore := c.ActiveScope.Round
	e.mu.Unlock()

	// A plain kept round without authorization must not rebind a fresh
	// token onto the active scope (no resurrection vector).
	e.cfg.discussFn = plainKeptReadyFn()
	if _, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: c.User, Text: "模型换成什么了？"}); err != nil {
		t.Fatalf("plain kept round: %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if c.DevRound != "" {
		t.Fatalf("plain kept round rebound a token: %q", c.DevRound)
	}
	if c.ActiveScope.Round != roundBefore {
		t.Fatal("plain kept round must not rotate the scope round")
	}
}

func TestScope957ScopedChangedConflictRecovery(t *testing.T) {
	ctx := context.Background()

	// With a prior durable scope: the kept echo preserves the scope and its
	// entry; the reply names the cause, the no-write fact and the retry.
	h := newScopeHost()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	c, token := scopeConv(t, e, h)
	stored := func() dialog.ProposalScope {
		e.mu.Lock()
		defer e.mu.Unlock()
		return c.ActiveScope.Scope
	}()
	fn := func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		echo := stored
		return dialog.Response{
			Conflict:      "changed",
			Question:      "开放工单在本轮查重快照之后发生了变化，原有的逐项查重结论已失效：本轮没有创建任何工单，也没有沿用任何工单。请在本对话发一条消息，让我重新核对你要开工的范围；如要调整范围，可以直接说明。",
			ProposalScope: &dialog.ProposalScope{Version: 0, Items: stored.Items}, // Version-0 context copy: never exposed or installed
			Scope:         &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &echo},
		}, nil
	}
	e.cfg.discussFn = fn
	turn, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: c.User, Text: "开工"})
	if err != nil {
		t.Fatalf("scoped drift recovery must not fail the round: %v", err)
	}
	if !strings.Contains(turn.Reply, "没有创建任何工单") || !strings.Contains(turn.Reply, "重新核对") {
		t.Fatalf("recovery reply must name the no-write fact and the retry: %q", turn.Reply)
	}
	v, _ := e.Conversation(c.User, c.ID)
	if v.DevRound != token {
		t.Fatalf("recovery must preserve the existing entry: %q want %q", v.DevRound, token)
	}
	if v.ActiveScope == nil || v.ActiveScope.Paused || v.ActiveScope.Scope.Version != stored.Version {
		t.Fatalf("recovery must preserve the confirmed scope: %+v", v.ActiveScope)
	}
	if len(h.issues) != 0 {
		t.Fatalf("recovery round wrote issues: %+v", h.issues)
	}

	// Without a prior scope: the reply is still delivered, nothing is
	// installed and no dead entry is minted.
	h2 := newScopeHost()
	e2 := stubEngineDesk(t, h2, func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		return dialog.Response{
			Conflict:      "changed",
			Question:      "开放工单在本轮查重快照之后发生了变化，原有的逐项查重结论已失效：本轮没有创建任何工单，也没有沿用任何工单。请在本对话发一条消息，让我重新核对你要开工的范围；如要调整范围，可以直接说明。",
			ProposalScope: &dialog.ProposalScope{Version: 0, Items: []dialog.Proposal{{LocalID: "alpha", Title: "甲", Body: "甲正文"}}},
			Scope:         nil,
		}, nil
	}, "")
	turn2, err := e2.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "做一个两步修复"})
	if err != nil {
		t.Fatalf("no-prior drift recovery: %v", err)
	}
	if !strings.Contains(turn2.Reply, "没有创建任何工单") {
		t.Fatalf("no-prior recovery reply: %q", turn2.Reply)
	}
	v2, _ := e2.Conversation("alice", turn2.ConversationID)
	if v2.ActiveScope != nil || v2.DevRound != "" {
		t.Fatalf("no-prior recovery must install nothing: %+v %q", v2.ActiveScope, v2.DevRound)
	}

	// Legacy unscoped conflict keeps the plain 409.
	h3 := newScopeHost()
	e3 := stubEngineDesk(t, h3, readyStub(false, ""), "")
	c3, _ := scopeConv(t, e3, h3)
	e3.cfg.discussFn = func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		return dialog.Response{Conflict: "changed"}, nil
	}
	if _, err := e3.Talk(ctx, TalkInput{ConversationID: c3.ID, Project: "demo", User: c3.User, Text: "开工"}); err == nil {
		t.Fatal("legacy unscoped changed conflict must keep failing")
	}
}

func TestScope957LookupFailureRecoveryReply(t *testing.T) {
	ctx := context.Background()
	h := newScopeHost()
	e := stubEngineDesk(t, h, func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		return dialog.Response{
			Question:      "本轮查询开放工单失败，无法核对逐项查重结论：本轮没有创建任何工单，也没有沿用任何工单。请在本对话发一条消息，让我重新核对你要开工的范围；如要调整范围，可以直接说明。",
			ProposalScope: &dialog.ProposalScope{Version: 0, Items: []dialog.Proposal{{LocalID: "alpha", Title: "甲", Body: "甲正文"}}},
			Scope:         nil,
		}, nil
	}, "")
	c, token := scopeConv(t, e, h)
	turn, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: c.User, Text: "开工"})
	if err != nil {
		t.Fatalf("lookup-failure recovery must not fail the round: %v", err)
	}
	if !strings.Contains(turn.Reply, "查询开放工单失败") || !strings.Contains(turn.Reply, "没有创建任何工单") {
		t.Fatalf("recovery reply must name the cause and the no-write fact: %q", turn.Reply)
	}
	v, _ := e.Conversation(c.User, c.ID)
	if v.DevRound != token {
		t.Fatalf("lookup failure must preserve the existing entry: %q", v.DevRound)
	}
	if len(h.issues) != 0 {
		t.Fatalf("lookup failure wrote issues: %+v", h.issues)
	}
}

// TestScope957LegacyNarrowInvalidationRetiresOldEntry: a verifier-confirmed
// legacy single-item narrowing arrives as the typed invalidation on the
// create round (#957). The Connector consumes it on the real talk entry:
// the old multi-item scope and its start entry are retired in the same
// round, so the stale「开始开发」click can no longer start the original
// work. The Intake half (real Intake handler, scripted verifier) is pinned
// by TestLegacyNarrowedWriteRetiresScopeEntry in internal/intake.
func TestScope957LegacyNarrowInvalidationRetiresOldEntry(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		return dialog.Response{
			Question: "已提交。",
			Draft:    &dialog.Draft{Version: q.NextVersion, RequestID: "req-narrow", Title: "修复登录超时", Body: "只做修复登录超时。"},
			Scope:    &dialog.ScopeOutcome{Disposition: dialog.ScopeInvalid},
		}, nil
	}, "")
	c, token := scopeConv(t, e, h)

	turn, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: c.User, Text: "这次明确只建修复登录超时，运维区先不做"})
	if err != nil {
		t.Fatalf("narrowing round: %v", err)
	}
	if turn.Draft == nil {
		t.Fatalf("the narrowed single-item write must still carry its draft: %+v", turn)
	}
	v, _ := e.Conversation(c.User, c.ID)
	if v.ActiveScope != nil || v.DevRound != "" {
		t.Fatalf("verified narrowing must retire the old scope and entry: %+v %q", v.ActiveScope, v.DevRound)
	}

	// The stale click on the retired entry cannot start the original work.
	before := h.submits
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err == nil {
		t.Fatal("the retired multi-item entry must be refused")
	}
	if h.submits != before {
		t.Fatal("the retired entry wrote a revision")
	}
}
