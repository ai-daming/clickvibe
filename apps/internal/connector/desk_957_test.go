package connector

// Connector entry/failure tests for the #957 shared durable scope
// execution: real StartDevelopment entries over an in-process fake desk
// host faithful to the #955 contract (create with temporary ignore in one
// write, request-id dedupe, fail-closed release), plus the round-trip of
// the typed scope disposition through the discuss stub.

import (
	"context"
	"errors"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// scopeHost is a fake desk: mockDesk semantics for the single-item path
// plus the #955 desk capability (DeskSubmit/DeskPrepare/DeskRelease) with
// the deterministic backend shape of the #955 acceptance fixtures.
type scopeHost struct {
	*mockDesk
	mu      sync.Mutex
	issues  map[string]p.Issue // request/issue id → issue
	byReq   map[string]string  // request id → issue id
	current p.DeskRevision
	labels  map[string][]string
	// hooks a test sets to inject failures:
	createErrOn     string // item key whose create errors (outcome unknown)
	prepareErr      error  // DeskPrepare transport error
	submitErr       error  // DeskSubmit transport error
	releaseErr      error  // DeskRelease transport error
	prepares        int
	submits         int
	ignoredRemoved  int
	conflictPrepare []p.DeskConflict
	// trackedKeys is the ordered item-key list the fake reports on
	// prepare, mirroring the accepted revision's intents.
	keep        map[string]bool
	trackedKeys []string
}

func newScopeHost() *scopeHost {
	return &scopeHost{
		mockDesk: newMockDesk(),
		issues:   map[string]p.Issue{},
		byReq:    map[string]string{},
		labels:   map[string][]string{},
	}
}

func (h *scopeHost) scope(project, series string) p.DeskScope {
	return p.DeskScope{Project: project, SeriesKey: series, Closure: "dcx-test"}
}

func (h *scopeHost) DeskSubmit(_ context.Context, req p.DeskSubmitRequest) (p.DeskSubmitResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.submits++
	if h.submitErr != nil {
		return p.DeskSubmitResult{}, h.submitErr
	}
	if req.CAS != h.current {
		return p.DeskSubmitResult{}, &p.DeskError{Revision: h.current, Conflicts: []p.DeskConflict{{Reason: p.DeskConflictStaleRevision}}}
	}
	if req.Revision <= h.current {
		return p.DeskSubmitResult{}, &p.DeskError{Revision: h.current, Conflicts: []p.DeskConflict{{Reason: p.DeskConflictStaleRevision}}}
	}
	h.current = req.Revision
	var items []p.DeskItemResult
	for _, it := range req.Items {
		items = append(items, p.DeskItemResult{Key: it.Key, State: p.DeskItemPending})
	}
	h.keep = map[string]bool{}
	h.trackedKeys = nil
	for _, it := range req.Items {
		h.keep[it.Key] = it.KeepIgnored
		h.trackedKeys = append(h.trackedKeys, it.Key)
	}
	return p.DeskSubmitResult{Revision: req.Revision, Items: items}, nil
}

func (h *scopeHost) DeskPrepare(_ context.Context, _ p.DeskScope, rev p.DeskRevision) (p.DeskPrepareResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prepares++
	if h.prepareErr != nil {
		return p.DeskPrepareResult{}, h.prepareErr
	}
	if rev == 0 {
		rev = h.current
	}
	var items []p.DeskItemResult
	for _, key := range h.trackedKeys {
		if key == h.createErrOn {
			// The create outcome is unknown: the write may or may not have
			// happened, so no state is reported for this item.
			items = append(items, p.DeskItemResult{Key: key, State: p.DeskItemUnknown})
			continue
		}
		id, ok := h.byReq[key]
		if !ok {
			id = "i-" + key
			h.issues[id] = p.Issue{ID: id, Title: "T" + key, Labels: []string{p.TemporaryIgnoreLabel, "request:" + key}}
			h.labels[id] = h.issues[id].Labels
			h.byReq[key] = id
		}
		items = append(items, p.DeskItemResult{Key: key, State: p.DeskItemCreated, IssueID: id})
	}
	return p.DeskPrepareResult{Revision: rev, Items: items, Conflicts: h.conflictPrepare}, nil
}

func (h *scopeHost) DeskRelease(_ context.Context, req p.DeskReleaseRequest) (p.DeskReleaseResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.releaseErr != nil {
		return p.DeskReleaseResult{}, h.releaseErr
	}
	var items []p.DeskItemResult
	for _, key := range req.Keys {
		id, ok := h.byReq[key]
		if !ok {
			items = append(items, p.DeskItemResult{Key: key, State: p.DeskItemCreated})
			continue
		}
		if h.keep[key] {
			items = append(items, p.DeskItemResult{Key: key, State: p.DeskItemCreated, IssueID: id, KeptIgnored: true})
			continue
		}
		iss := h.issues[id]
		iss.Labels = slices.DeleteFunc(slices.Clone(iss.Labels), func(v string) bool { return v == p.TemporaryIgnoreLabel })
		h.issues[id] = iss
		h.labels[id] = iss.Labels
		h.ignoredRemoved++
		items = append(items, p.DeskItemResult{Key: key, State: p.DeskItemReleased, IssueID: id})
	}
	return p.DeskReleaseResult{Revision: req.Revision, Items: items}, nil
}

func (h *scopeHost) ignored(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Contains(h.labels[id], p.TemporaryIgnoreLabel)
}

// startGroupsOf reads a conversation's durable start groups (test helper).
func (e *Engine) startGroupsOf(id string) []StartGroup {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[id]
	if c == nil {
		return nil
	}
	return append([]StartGroup(nil), c.StartGroups...)
}

// stubEngineDesk is stubEngine over any desk (the scope host embeds the
// mockDesk but is its own type).
func stubEngineDesk(t *testing.T, desk protocol.Desk, fn discussFunc, dataDir string) *Engine {
	t.Helper()
	cfg := Config{
		DataDir:  dataDir,
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
	}
	cfg.discussFn = fn
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	return e
}

// scopeConv builds one conversation carrying an executable two-item scope.
func scopeConv(t *testing.T, e *Engine, h *scopeHost) (*conversation, string) {
	t.Helper()
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "grp", "root", "uid"), "grp", "root")
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, _, err := e.ensureDeskClosureLocked(c); err != nil {
		t.Fatal("closure:", err)
	}
	token := "round-scope-1"
	c.ActiveScope = &ActiveScope{Round: token, Scope: dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{
		{LocalID: "alpha", RequestID: "req-alpha", Title: "甲", Body: "甲正文"},
		{LocalID: "beta", RequestID: "req-beta", Title: "乙", Body: "乙正文", DependsOn: []string{"alpha"}},
	}}}
	c.DevRound = token
	if err := e.saveLocked(); err != nil {
		t.Fatal("save:", err)
	}
	return c, token
}

func groupState(t *testing.T, e *Engine, id string) StartGroup {
	t.Helper()
	groups := e.startGroupsOf(id)
	if len(groups) == 0 {
		t.Fatal("no start groups")
	}
	return groups[len(groups)-1]
}

func TestScope957StartTwoItemsEndToEnd(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	c, token := scopeConv(t, e, h)
	turn, err := e.StartDevelopment(ctx, c.User, c.ID, token, "")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !strings.Contains(turn.Reply, "新建 2") || !strings.Contains(turn.Reply, "已放行 2") {
		t.Fatalf("reply lacks facts: %q", turn.Reply)
	}
	g := groupState(t, e, c.ID)
	if g.Phase != RoundDone || g.CountCreated() != 2 || g.CountReleased() != 2 {
		t.Fatalf("group: %+v", g)
	}
	if g.Items[0].IssueID == "" || g.Items[1].IssueID == "" || g.Items[1].DependsOn[0] != "alpha" {
		t.Fatalf("item facts: %+v", g.Items)
	}
	// Temporary ignore removed on both, dependency order respected.
	if h.ignored(g.Items[0].IssueID) || h.ignored(g.Items[1].IssueID) {
		t.Fatal("ignore labels not removed")
	}
	if h.prepares != 1 || h.submits != 1 {
		t.Fatalf("unexpected desk traffic: submits=%d prepares=%d", h.submits, h.prepares)
	}
	// The token is consumed; a stale replay is refused without any write.
	if v, _ := e.Conversation(c.User, c.ID); v.DevRound != "" {
		t.Fatalf("token not consumed: %q", v.DevRound)
	}
	before := h.submits
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err == nil {
		t.Fatal("stale token must be refused")
	}
	if h.submits != before {
		t.Fatal("stale token start wrote")
	}
	// ConvView projects the durable receipt.
	v, err := e.Conversation(c.User, c.ID)
	if err != nil || len(v.StartGroups) != 1 || v.StartGroups[0].Phase != RoundDone {
		t.Fatalf("view: %+v %v", v.StartGroups, err)
	}
	if v.ActiveScope == nil || v.ActiveScope.Round != token {
		t.Fatalf("active scope not projected: %+v", v.ActiveScope)
	}
}

func TestScope957SecondItemFailureThenResume(t *testing.T) {
	h := newScopeHost()
	h.createErrOn = "beta" // the second, dependent item fails; outcome unknown
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	c, token := scopeConv(t, e, h)
	turn, err := e.StartDevelopment(ctx, c.User, c.ID, token, "")
	if err != nil {
		t.Fatalf("first start must keep the confirmed result visible: %v", err)
	}
	if !strings.Contains(turn.Reply, "新建 1") {
		t.Fatalf("reply must report partial facts, got %q", turn.Reply)
	}
	g := groupState(t, e, c.ID)
	if g.Phase != RoundRunning || g.CountCreated() != 1 || g.CountReleased() != 0 {
		t.Fatalf("interrupted group: %+v", g)
	}
	// The created item keeps its ignore label; nothing is released.
	if !h.ignored(g.Items[0].IssueID) {
		t.Fatal("created item must stay ignored on interruption")
	}
	// The token stays valid for the resume click; the resume reconciles by
	// facts and never resubmits.
	submits := h.submits
	h.createErrOn = ""
	turn2, err := e.StartDevelopment(ctx, c.User, c.ID, token, "")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if h.submits != submits {
		t.Fatal("resume resubmitted the revision")
	}
	g = groupState(t, e, c.ID)
	if g.Phase != RoundDone || g.CountReleased() != 2 {
		t.Fatalf("resumed group: %+v", g)
	}
	// No duplicates: the recovered beta adopts the same request id.
	if len(h.byReq) != 2 {
		t.Fatalf("duplicated creation: %v", h.byReq)
	}
	if strings.Contains(turn2.Reply, "待建 2") {
		t.Fatalf("resume reply must reflect recovered facts: %q", turn2.Reply)
	}
}

func TestScope957UnknownReceiptStaysExplicit(t *testing.T) {
	h := newScopeHost()
	h.prepareErr = errors.New("callback lost")
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	c, token := scopeConv(t, e, h)
	turn, err := e.StartDevelopment(ctx, c.User, c.ID, token, "")
	if err != nil {
		// The submit was accepted and durably recorded (openDeskSeries);
		// the uncertain prepare is reported as facts + recovery, not as a
		// failed start that erases the authorization.
		t.Fatalf("unknown receipt must not erase the accepted start: %v", err)
	}
	if !strings.Contains(turn.Reply, "建单核对未确认") {
		t.Fatalf("reply must name the unknown phase: %q", turn.Reply)
	}
	g := groupState(t, e, c.ID)
	if g.Phase != RoundRunning || g.Reason == "" || g.CountCreated() != 0 {
		t.Fatalf("group after unknown receipt: %+v", g)
	}
	// A restart-and-retry reconciles the facts (prepare revision 0).
	h.prepareErr = nil
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err != nil {
		t.Fatalf("reconcile retry: %v", err)
	}
	g = groupState(t, e, c.ID)
	if g.Phase != RoundDone || g.CountCreated() != 2 || g.CountReleased() != 2 {
		t.Fatalf("reconciled group: %+v", g)
	}
	if h.prepares != 2 || h.submits != 1 {
		t.Fatalf("traffic: submits=%d prepares=%d", h.submits, h.prepares)
	}
}

func TestScope957WithdrawalKeepsIgnoreNeverReleases(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	c, token := scopeConv(t, e, h)
	// First start creates both, but release is interrupted: beta stays ignored.
	h.releaseErr = errors.New("release lost")
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err != nil {
		t.Fatalf("start with lost release: %v", err)
	}
	g := groupState(t, e, c.ID)
	beta := g.Items[1].IssueID
	if beta == "" || !h.ignored(beta) {
		t.Fatalf("beta must stay ignored: %+v ignored=%v", g.Items[1], h.ignored(beta))
	}
	// The scope is adjusted: beta is dropped, alpha stays. A replacement
	// round mints a fresh token and re-binds the scope.
	e.mu.Lock()
	c.DevRound = ""
	c.ActiveScope = &ActiveScope{Round: "round-scope-2", Scope: dialog.ProposalScope{Version: 2, Items: []dialog.Proposal{
		{LocalID: "alpha", RequestID: "req-alpha", Title: "甲", Body: "甲正文"},
	}}}
	c.DevRound = "round-scope-2"
	e.mu.Unlock()
	h.releaseErr = nil
	turn, err := e.StartDevelopment(ctx, c.User, c.ID, "round-scope-2", "")
	if err != nil {
		t.Fatalf("adjusted start: %v", err)
	}
	// The withdrawn beta keeps its ignore label and is never released.
	if !h.ignored(beta) {
		t.Fatal("withdrawn item was released")
	}
	if !strings.Contains(turn.Reply, "新建 1") || strings.Contains(turn.Reply, "已放行 2") {
		t.Fatalf("adjusted reply: %q", turn.Reply)
	}
	// The prior group receipt is preserved, its beta item now withdrawn.
	e.mu.Lock()
	groups := slices.Clone(c.StartGroups)
	e.mu.Unlock()
	if len(groups) != 2 {
		t.Fatalf("groups: %+v", groups)
	}
	first := groups[0]
	betaOut := first.Items[1]
	if !betaOut.Withdrawn || betaOut.IssueID != beta {
		t.Fatalf("withdrawal receipt: %+v", betaOut)
	}
	if first.CountReleased() != 0 {
		t.Fatalf("withdrawn item counted as released: %+v", first)
	}
}

func TestScope957TwoStartsAppend(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	c, token := scopeConv(t, e, h)
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err != nil {
		t.Fatalf("first start: %v", err)
	}
	first := groupState(t, e, c.ID)
	// A fresh authorized round starts again over the same conversation.
	e.mu.Lock()
	c.DevRound = "round-again"
	c.ActiveScope.Round = "round-again"
	e.mu.Unlock()
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, "round-again", ""); err != nil {
		t.Fatalf("second start: %v", err)
	}
	second := groupState(t, e, c.ID)
	if second.ID == first.ID {
		t.Fatal("second start overwrote the first group")
	}
	e.mu.Lock()
	n := len(c.StartGroups)
	e.mu.Unlock()
	if n != 2 {
		t.Fatalf("start groups: %d", n)
	}
	// Both revisions durably recorded; the second reused the same request
	// ids so the backend holds exactly two issues, not four.
	if len(h.byReq) != 2 {
		t.Fatalf("duplicated issues: %v", h.byReq)
	}
}

func TestScope957NoDeskCapabilityRefusedCleanly(t *testing.T) {
	// A desk without the #955 wave: mockDesk satisfies protocol.Desk but
	// not deskOps, so the type assertion must fail and the scope cannot
	// execute. The refusal is the fixed unavailable diagnostic, nothing is
	// written and the token stays valid.
	desk := newMockDesk()
	e := stubEngineDesk(t, desk, readyStub(false, ""), "")
	ctx := context.Background()
	c, token := scopeConv(t, e, nil)
	_, err := e.StartDevelopment(ctx, c.User, c.ID, token, "")
	if err == nil || !strings.Contains(err.Error(), "建单能力暂不可用") {
		t.Fatalf("expected unavailable refusal, got %v", err)
	}
	e.mu.Lock()
	n := len(c.StartGroups)
	e.mu.Unlock()
	if n != 0 {
		t.Fatalf("groups written despite refusal: %d", n)
	}
}

func TestScope957RoundTripKeptKeepsToken(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{{LocalID: "alpha", RequestID: "req-a", Title: "甲", Body: "甲正文"}}}
	var token string
	fn := func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		return dialog.Response{Ready: true, Question: "范围已经清楚了。", Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &scope}}, nil
	}
	e := stubEngineDesk(t, h, fn, "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "做一个修复"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if turn.DevRound == "" {
		t.Fatal("no start token minted")
	}
	token = turn.DevRound
	// An ordinary follow-up (cost question) keeps the scope and the token.
	turn2, err := e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "成本大概多少？"})
	if err != nil {
		t.Fatalf("follow-up: %v", err)
	}
	v, _ := e.Conversation("alice", turn.ConversationID)
	if v.ActiveScope == nil || v.ActiveScope.Round != token || v.DevRound != token {
		t.Fatalf("ordinary follow-up lost the start entry: %+v %q", v.ActiveScope, v.DevRound)
	}
	if !v.ActiveScope.Paused == false && v.ActiveScope.Paused {
		t.Fatal("kept must not pause")
	}
	// The kept entry still starts: the scope executes directly.
	if _, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, token, ""); err != nil {
		t.Fatalf("start after follow-up: %v", err)
	}
	_ = turn2
}

func TestScope957KeptWithModifiedScopeRefused(t *testing.T) {
	// A kept round whose payload differs from the stored scope is refused
	// (同名不同目标不放行): the stored scope stays, nothing executes.
	h := newScopeHost()
	ctx := context.Background()
	stored := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{{LocalID: "alpha", RequestID: "req-a", Title: "甲", Body: "甲正文"}}}
	stray := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{{LocalID: "alpha", RequestID: "req-a", Title: "甲", Body: "改了的正文"}}}
	calls := 0
	fn := func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		calls++
		if calls == 1 {
			return dialog.Response{Ready: true, Question: "。", Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &stored}}, nil
		}
		// A stray model scope result on an ordinary follow-up.
		return dialog.Response{Question: "已了解。", Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &stray}}, nil
	}
	e := stubEngineDesk(t, h, fn, "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "做一个修复"})
	if err != nil {
		t.Fatalf("first talk: %v", err)
	}
	token := turn.DevRound
	_, err = e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "顺便问下进度"})
	if err == nil || !strings.Contains(err.Error(), "范围回执与当前范围不一致") {
		t.Fatalf("modified kept payload must be refused: %v", err)
	}
	v, _ := e.Conversation("alice", turn.ConversationID)
	if v.ActiveScope == nil || v.ActiveScope.Scope.Items[0].Body != "甲正文" || v.DevRound != token {
		t.Fatalf("stored scope altered: %+v %q", v.ActiveScope, v.DevRound)
	}
}

func TestScope957ReplacePauseInvalidate(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	v1 := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{{LocalID: "alpha", RequestID: "req-a", Title: "甲", Body: "甲正文"}}}
	v2 := dialog.ProposalScope{Version: 2, Items: []dialog.Proposal{{LocalID: "alpha", RequestID: "req-a", Title: "甲改", Body: "甲正文改"}}}
	steps := []dialog.ScopeOutcome{
		{Disposition: dialog.ScopeReplaced, Scope: &v1},
		{Disposition: dialog.ScopeReplaced, Scope: &v2},
		{Disposition: dialog.ScopePaused, Scope: &v2},
		{Disposition: dialog.ScopeInvalid},
	}
	call := 0
	fn := func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		out := steps[call]
		call++
		return dialog.Response{Question: "。", Scope: &out}, nil
	}
	e := stubEngineDesk(t, h, fn, "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "第一轮"})
	if err != nil {
		t.Fatalf("talk1: %v", err)
	}
	if turn.DevRound == "" {
		t.Fatal("replace must mint a token")
	}
	old := turn.DevRound
	turn, err = e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "改成另一版"})
	if err != nil {
		t.Fatalf("talk2: %v", err)
	}
	v, _ := e.Conversation("alice", turn.ConversationID)
	if v.ActiveScope == nil || v.ActiveScope.Scope.Items[0].Title != "甲改" || v.DevRound == old {
		t.Fatalf("replacement: %+v old=%q new=%q", v.ActiveScope, old, v.DevRound)
	}
	// The old token is expired; the new one works.
	if _, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, old, ""); err == nil {
		t.Fatal("old token must be expired after replacement")
	}
	// Pause: token cleared, scope stays.
	if _, err := e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "先缓一缓"}); err != nil {
		t.Fatalf("talk3: %v", err)
	}
	v, _ = e.Conversation("alice", turn.ConversationID)
	if v.ActiveScope == nil || !v.ActiveScope.Paused || v.DevRound != "" {
		t.Fatalf("paused: %+v %q", v.ActiveScope, v.DevRound)
	}
	if _, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, v.DevRound, ""); err == nil {
		t.Fatal("paused scope must not start")
	}
	// Invalidate: everything cleared.
	if _, err := e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "作废吧"}); err != nil {
		t.Fatalf("talk4: %v", err)
	}
	v, _ = e.Conversation("alice", turn.ConversationID)
	if v.ActiveScope != nil || v.DevRound != "" {
		t.Fatalf("invalidated: %+v %q", v.ActiveScope, v.DevRound)
	}
}

func TestScope957NaturalLanguageAuthorizedStarts(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{{LocalID: "alpha", RequestID: "req-a", Title: "甲", Body: "甲正文"}}}
	fn := func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		return dialog.Response{Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &scope, Authorized: true}}, nil
	}
	e := stubEngineDesk(t, h, fn, "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "就按这个直接开工"})
	if err != nil {
		t.Fatalf("authorized talk: %v", err)
	}
	if !strings.Contains(turn.Reply, "新建 1") || !strings.Contains(turn.Reply, "已放行 1") {
		t.Fatalf("authorized reply: %q", turn.Reply)
	}
	g := groupState(t, e, turn.ConversationID)
	if g.Phase != RoundDone {
		t.Fatalf("group: %+v", g)
	}
	// Exactly one group appended for the one authorized start.
	n := len(e.startGroupsOf(turn.ConversationID))
	if n != 1 {
		t.Fatalf("groups: %d", n)
	}
}

// TestScope957JointDupFillKeptShape verifies the joint Intake handoff shape
// for duplicate resolution (#957): a submission that only fills an
// undecided duplicate decision covers the prior scope, so Intake's
// authorized handoff classifies it as ScopeKept while still handing a
// freshly materialized scope object (new version, decision filled). The
// Connector contract (locked with intake-scope) accepts a Kept payload only
// byte-exact or nil — a differing Kept payload is refused with the stored
// scope untouched, so this exact shape must come from Intake as Replaced.
// This test pins the Connector side of that contract.
func TestScope957JointDupFillKeptShape(t *testing.T) {
	h := newScopeHost()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	c, _ := scopeConv(t, e, h)
	e.mu.Lock()
	defer e.mu.Unlock()
	turn := Turn{}
	stored := c.ActiveScope.Scope
	filled := stored // same items, version bumped and one decision filled: Intake's materialized handoff
	filled.Version = 2
	filled.Items[0].Decision = dialog.ProposalDecisionNew
	err := applyScopeOutcomeLocked(c, &turn, &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &filled, Authorized: true})
	if err == nil {
		t.Fatal("a Kept payload differing from the stored scope must be refused (contract: Intake emits Replaced for it)")
	}
	if c.ActiveScope.Scope.Version != stored.Version || c.ActiveScope.Scope.Items[0].Decision != stored.Items[0].Decision {
		t.Fatalf("stored scope must stay untouched: %+v", c.ActiveScope.Scope)
	}
	// The same object byte-exact with authorization executes the keep path
	// without error and keeps the stored scope.
	ok := stored
	if err := applyScopeOutcomeLocked(c, &turn, &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &ok, Authorized: true}); err != nil {
		t.Fatalf("byte-exact Kept+Authorized must be accepted: %v", err)
	}
}

func TestDeskKeptIgnoredReceipt(t *testing.T) {
	h := newScopeHost()
	e := stubEngineDesk(t, h, readyStub(false, ""), "")
	c, token := scopeConv(t, e, h)
	c.ActiveScope.Scope.Items[1].KeepIgnored = true
	turn, err := e.StartDevelopment(t.Context(), c.User, c.ID, token, "")
	if err != nil {
		t.Fatal(err)
	}
	g := groupState(t, e, c.ID)
	if g.Phase != RoundDone || g.CountReleased() != 1 || !h.ignored(g.Items[1].IssueID) || !strings.Contains(turn.Reply, "保留忽略") {
		t.Fatalf("%+v %s", g, turn.Reply)
	}
}
