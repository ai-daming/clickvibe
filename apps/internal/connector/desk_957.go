package connector

// Shared durable Desk execution for the #957 active scope (#957): the
// Connector itself drives the existing Desk submit/prepare/release chain
// of #955 over the conversation's own closure, and records one durable
// per-start StartGroup receipt per start. Everything authoritative reuses
// the #955 vocabulary — exact issue IDs, protocol.DeskItemState, the
// monotonic DeskRevision — and the same durable hooks (openDeskSeries,
// recordDeskItems, guardDeskRelease), so no parallel status vocabulary or
// write path exists.
//
// Fact-first: an accepted submit is recorded (openDeskSeries) before any
// prepare; per-item facts are written only from confirmed prepare/release
// results; an uncertain write outcome stays explicit (item state unknown /
// group Running with a bounded reason) and is reconciled by facts through
// DeskPrepare with revision 0 — never re-written under a fresh intent.
// A retry click on a still-Running group therefore resumes reconciliation
// instead of submitting a second revision for the same items, so an
// interrupted start never duplicates issues. A second start of the same
// conversation (a fresh authorized round) appends its own group: earlier
// groups are never overwritten, and withdrawn items of an older revision
// keep their ignore label and are never released.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskOps is the in-process desk capability (#955): the Server's desk shell
// behind the intakeapi callback endpoints. Calling it directly with the
// conversation's own trusted scope is exactly what the HTTP shell builds —
// project, connector-owned series key and the scoped nonsecret digest — so
// the trust boundary is unchanged while the Connector gains an execution
// entry that does not depend on a model round.
type deskOps interface {
	DeskSubmit(context.Context, p.DeskSubmitRequest) (p.DeskSubmitResult, error)
	DeskPrepare(context.Context, p.DeskScope, p.DeskRevision) (p.DeskPrepareResult, error)
	DeskRelease(context.Context, p.DeskReleaseRequest) (p.DeskReleaseResult, error)
}

func (e *Engine) deskOps() deskOps {
	ops, _ := e.desk.(deskOps)
	return ops
}

// scopeStartUnavailable is the fixed refusal when the desk capability is
// absent (a Desk without the #955 wave): the scope cannot execute, no
// authorization is consumed and nothing is written.
var errScopeStartUnavailable = failStatus(503, "start", "建单能力暂不可用，请稍后再试")

// startScope runs one authorized start of the conversation's active scope
// (#957). Entered and returned with e.mu held; external desk calls run
// outside the lock. The round token has already been verified by the
// caller (StartDevelopment) or minted by the authorized round (roundLocked),
// so the scope here is exactly the durable authorized scope.
func (e *Engine) startScope(ctx context.Context, c *conversation, user string) (Turn, error) {
	ops := e.deskOps()
	if ops == nil {
		return Turn{}, errScopeStartUnavailable
	}
	round := c.ActiveScope.Round
	scope := c.ActiveScope.Scope
	if err := scope.Validate(); err != nil {
		return Turn{}, failStatus(409, "start", "当前范围不完整，请继续讨论后重新开工")
	}
	// Every item needs its Intake-materialized create idempotency key: it is
	// what makes a replayed or resumed write adopt the same issue instead of
	// creating a second one. A scope missing it is refused, never truncated.
	for _, it := range scope.Items {
		if it.RequestID == "" {
			return Turn{}, failStatus(409, "start", "提案缺少幂等标识，请继续讨论后重新获取开工入口")
		}
	}
	// A still-running group of the current revision is resumed, never
	// resubmitted: the interrupted start reconciles its facts and continues.
	// Only the same authorized round resumes its own group; a newer
	// authorized round (scope adjusted or re-confirmed) submits a new
	// revision, and the superseded items are withdrawn by facts.
	if g := latestStartGroup(c.StartGroups); g != nil && g.Revision == c.DeskRev && g.Phase == RoundRunning && g.Round == round {
		return e.resumeScopeGroup(ctx, ops, c, user, g.ID)
	}
	return e.submitScope(ctx, ops, c, user, round, scope)
}

// submitScope authorizes the exact scope as one new desk revision and runs
// prepare → release. CAS on the durable current revision fences concurrent
// submitters; a stale-revision refusal means an earlier submit of this
// revision (or another writer) is already the accepted fact, so the reply
// recovers through reconciliation instead of rewriting.
func (e *Engine) submitScope(ctx context.Context, ops deskOps, c *conversation, user, round string, scope dialog.ProposalScope) (Turn, error) {
	rev := c.DeskRev + 1
	cas := c.DeskRev
	scopeArg := p.DeskScope{Project: c.Project, SeriesKey: deskSeriesKey(c), Closure: deskClosureDigest(c.Project, c.DeskClosure)}
	e.mu.Unlock()
	res, err := ops.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scopeArg, Revision: rev, CAS: cas, Items: scopeIntents(scope)})
	e.mu.Lock()
	if err != nil {
		var derr *p.DeskError
		if errors.As(err, &derr) && hasConflict(derr, p.DeskConflictStaleRevision) {
			// Another submit of this revision is the accepted fact: recover
			// through the Server's authoritative current revision instead of
			// rewriting. If it is exactly our revision, adopt it.
			return e.adoptOrRecoverScope(ctx, ops, c, user, round, rev)
		}
		if errors.As(err, &derr) {
			// Pre-write validation conflict: nothing was written, no
			// authorization consumed, retry stays available.
			return Turn{}, failStatus(409, "start", "本次开工被拒绝（"+derr.Error()+"）：未创建任何工单，可调整后重试")
		}
		return Turn{}, failStatus(502, "start", "开工授权未确认：未确认是否已受理，可再次点击开工核对，不会重复建单")
	}
	// The submit is confirmed. Record the durable revision provenance
	// before any prepare, then append the group receipt.
	if err := e.openDeskSeriesLocked(c, res.Revision); err != nil {
		return Turn{}, failStatus(503, "store", "开工授权已受理但未能落盘，可再次点击开工恢复；不会重复建单")
	}
	rev = res.Revision
	// Withdrawal is derived from the accepted scope itself: every prior
	// group item whose key the new revision drops is withdrawn by fact,
	// whether the Server echoed a withdrawal flag or not (#957).
	contained := make(map[string]bool, len(scope.Items))
	for _, it := range scope.Items {
		contained[it.LocalID] = true
	}
	e.markWithdrawnLocked(c, contained)
	g := StartGroup{ID: "sg-" + rand.Text(), Round: round, Revision: rev, Phase: RoundRunning, UpdatedAt: e.st.now()}
	for _, it := range scope.Items {
		g.Items = append(g.Items, ScopeItemOutcome{
			LocalID: it.LocalID, Key: it.LocalID, Title: it.Title, State: p.DeskItemPending,
			DependsOn: append([]string(nil), it.DependsOn...),
		})
	}
	c.StartGroups = append(c.StartGroups, g)
	if err := e.saveLocked(); err != nil {
		c.StartGroups = c.StartGroups[:len(c.StartGroups)-1]
		// The authorization itself is durable (openDeskSeries); the group
		// receipt is rebuilt from facts by the next resume.
		return Turn{}, failStatus(503, "store", "开工已受理但回执未能落盘，可再次点击开工恢复；不会重复建单")
	}
	return e.prepareScopeGroup(ctx, ops, c, user, g.ID)
}

// resumeScopeGroup reconciles a still-running group through facts
// (DeskPrepare revision 0 is the Server's recover-current entry) and then
// releases everything ready. Never resubmits.
func (e *Engine) resumeScopeGroup(ctx context.Context, ops deskOps, c *conversation, user, groupID string) (Turn, error) {
	return e.prepareScopeGroup(ctx, ops, c, user, groupID)
}

// prepareScopeGroup reconciles the group's revision (0 = recover-current,
// so a restarted engine needs no remembered revision), merges every
// confirmed item fact, and releases the ready items.
func (e *Engine) prepareScopeGroup(ctx context.Context, ops deskOps, c *conversation, user, groupID string) (Turn, error) {
	g := startGroupByID(c.StartGroups, groupID)
	if g == nil {
		return Turn{}, failStatus(409, "start", "开工回执不存在")
	}
	scopeArg := p.DeskScope{Project: c.Project, SeriesKey: deskSeriesKey(c), Closure: deskClosureDigest(c.Project, c.DeskClosure)}
	e.mu.Unlock()
	res, err := ops.DeskPrepare(ctx, scopeArg, 0)
	e.mu.Lock()
	if err != nil {
		// Unknown outcome: keep every prior confirmed fact, name the
		// affected phase and the recovery, and keep the group running.
		e.scopeGroupReasonLocked(c, groupID, "建单核对未确认，已确认的结果保持不变；可再次点击开工或继续追问恢复")
		_ = e.saveLocked()
		// Recoverable unknown outcome: the start stays accepted (facts +
		// bounded reason), never surfaced as a failed start that would
		// erase the authorization.
		return e.scopeGroupTurn(c, groupID, nil)
	}
	e.mergeScopeFactsLocked(c, groupID, res.Items)
	e.scopeGroupClearReasonLocked(c, groupID)
	// Any item whose create outcome is still unknown holds the whole
	// release: releasing a confirmed sibling while another item may or may
	// not exist would report a half-known group as runnable. The resume
	// reconciles the unknown first, then releases everything ready.
	g = startGroupByID(c.StartGroups, groupID)
	for _, it := range g.Items {
		if !it.Withdrawn && it.State == p.DeskItemUnknown {
			e.scopeGroupReasonLocked(c, groupID, "第"+it.Key+"项创建结果未确认，若缺少忽略标签可能被领取，请核对后再点击开工继续")
			_ = e.saveLocked()
			return e.scopeGroupTurn(c, groupID, nil)
		}
	}
	// Conflicts are pre-write or blocked-item findings: record them as the
	// group's bounded reason and stop; created facts stay untouched.
	if len(res.Conflicts) > 0 {
		e.scopeGroupReasonLocked(c, groupID, "第"+conflictKeys(res.Conflicts)+"项受阻（"+res.Conflicts[0].Reason+"）：已建工单保持忽略，其余未放行；请继续讨论调整范围")
		e.scopeGroupPhaseLocked(c, groupID, RoundFailed)
		_ = e.saveLocked()
		return e.scopeGroupTurn(c, groupID, nil)
	}
	if err := e.saveLocked(); err != nil {
		return e.scopeGroupTurn(c, groupID, failStatus(503, "store", "工单事实已确认但回执落盘失败，可再次点击开工恢复"))
	}
	return e.releaseScopeGroup(ctx, ops, c, user, groupID)
}

// releaseScopeGroup releases the created items whose dependencies are
// ready. The server stops on the first uncertain removal. The guard
// refuses a release whose associations are not durably recorded.
func (e *Engine) releaseScopeGroup(ctx context.Context, ops deskOps, c *conversation, user, groupID string) (Turn, error) {
	g := startGroupByID(c.StartGroups, groupID)
	keys := readyReleaseKeys(*g)
	if len(keys) == 0 {
		done := e.finalizeScopeGroupLocked(c, groupID)
		if err := e.saveLocked(); err != nil {
			return e.scopeGroupTurn(c, groupID, failStatus(503, "store", "开工结果已确认但回执落盘失败，可再次点击开工恢复"))
		}
		if done {
			// The Done transition is durable: the delivery settle pass runs
			// on its own goroutine (#958), so an issue already closed before
			// the group finished settles now, not at the next restart.
			e.settleOnGroupDone(c.ID)
		}
		return e.scopeGroupTurn(c, groupID, nil)
	}
	assoc, err := e.guardDeskReleaseLocked(c, g.Revision, keys)
	if err != nil {
		// A failed association save can never become a release: reconcile
		// through prepare, then release again.
		e.scopeGroupReasonLocked(c, groupID, "放行被拒（关联未落盘）：可再次点击开工恢复，原编号不变")
		_ = e.saveLocked()
		return e.scopeGroupTurn(c, groupID, nil)
	}
	scopeArg := p.DeskScope{Project: c.Project, SeriesKey: deskSeriesKey(c), Closure: deskClosureDigest(c.Project, c.DeskClosure)}
	e.mu.Unlock()
	res, err := ops.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scopeArg, Revision: g.Revision, Keys: keys, Associations: assoc})
	e.mu.Lock()
	if err != nil {
		e.scopeGroupReasonLocked(c, groupID, "放行结果未确认，部分工单可能已经放行，请再次点击开工核对")
		_ = e.saveLocked()
		// Recoverable unknown outcome: the start stays accepted (facts +
		// bounded reason), never surfaced as a failed start that would
		// erase the authorization.
		return e.scopeGroupTurn(c, groupID, nil)
	}
	e.mergeScopeFactsLocked(c, groupID, res.Items)
	for _, r := range res.Items {
		if len(r.Warnings) > 0 && r.State != p.DeskItemReleased && r.State != p.DeskItemReused {
			reason := "放行未完成，请再次点击开工核对标签和依赖状态"
			if strings.HasPrefix(r.Warnings[0], "工单依赖未确认") {
				reason = "工单依赖未确认，本次未摘除忽略标签，请核对依赖后再次点击开工"
			}
			e.scopeGroupReasonLocked(c, groupID, reason)
			break
		}
	}
	done := e.finalizeScopeGroupLocked(c, groupID)
	if err := e.saveLocked(); err != nil {
		return e.scopeGroupTurn(c, groupID, failStatus(503, "store", "放行已确认但回执落盘失败，可再次点击开工恢复"))
	}
	if done {
		// The Done transition is durable: the delivery settle pass runs on
		// its own goroutine (#958).
		e.settleOnGroupDone(c.ID)
	}
	return e.scopeGroupTurn(c, groupID, nil)
}

// adoptOrRecoverScope answers a stale-revision submit refusal: reconcile
// the Server's authoritative current revision. When it is exactly the
// revision this start intended, adopt it as this group's accepted submit
// (the earlier attempt's outcome was unknown); otherwise report the
// conflict without any write.
func (e *Engine) adoptOrRecoverScope(ctx context.Context, ops deskOps, c *conversation, user, round string, rev p.DeskRevision) (Turn, error) {
	scopeArg := p.DeskScope{Project: c.Project, SeriesKey: deskSeriesKey(c), Closure: deskClosureDigest(c.Project, c.DeskClosure)}
	e.mu.Unlock()
	res, err := ops.DeskPrepare(ctx, scopeArg, 0)
	e.mu.Lock()
	if err != nil {
		return Turn{}, failStatus(502, "start", "开工授权未确认：可再次点击开工核对，不会重复建单")
	}
	if res.Revision != rev {
		return Turn{}, failStatus(409, "start", "已有更新的开工授权，本次未执行；请以最新范围继续")
	}
	if g := latestStartGroup(c.StartGroups); g != nil && g.Revision == res.Revision && g.Phase == RoundRunning {
		return e.prepareScopeGroup(ctx, ops, c, user, g.ID)
	}
	// Adopt: record provenance and the group, then continue as a resume.
	if err := e.openDeskSeriesLocked(c, res.Revision); err != nil {
		return Turn{}, failStatus(503, "store", "开工授权已受理但未能落盘，可再次点击开工恢复；不会重复建单")
	}
	g := StartGroup{ID: "sg-" + rand.Text(), Round: round, Revision: res.Revision, Phase: RoundRunning, UpdatedAt: e.st.now()}
	for _, it := range res.Items {
		g.Items = append(g.Items, ScopeItemOutcome{
			LocalID: it.Key, Key: it.Key, State: it.State, IssueID: it.IssueID,
			Withdrawn: it.Withdrawn,
		})
	}
	c.StartGroups = append(c.StartGroups, g)
	if err := e.saveLocked(); err != nil {
		c.StartGroups = c.StartGroups[:len(c.StartGroups)-1]
		return Turn{}, failStatus(503, "store", "开工已受理但回执未能落盘，可再次点击开工恢复；不会重复建单")
	}
	return e.releaseScopeGroup(ctx, ops, c, user, g.ID)
}

// mergeScopeFactsLocked merges one confirmed prepare/release result into
// the durable DeskItems mapping and the named group's item outcomes. The
// group item keeps its proposal-local identity and DependsOn; missing
// facts stay explicit (the item keeps its previous sparse state).
func (e *Engine) mergeScopeFactsLocked(c *conversation, groupID string, items []p.DeskItemResult) {
	if len(items) > 0 {
		if err := e.recordDeskItemsNoLock(c, items); err != nil {
			// The association save failure must never look like a release:
			// the affected stage is named and the release stays refused.
			e.scopeGroupReasonLocked(c, groupID, "关联保存失败（阶段 record）：可再次点击开工恢复原编号关联")
		}
	}
	g := startGroupByID(c.StartGroups, groupID)
	if g == nil {
		return
	}
	for _, r := range items {
		for i := range g.Items {
			if g.Items[i].Key == r.Key {
				g.Items[i].State = r.State
				g.Items[i].KeptIgnored = r.KeptIgnored
				if r.IssueID != "" {
					g.Items[i].IssueID = r.IssueID
				}
				g.Items[i].Reused = r.State == p.DeskItemReused
				g.Items[i].Withdrawn = r.Withdrawn
			}
		}
	}
	g.UpdatedAt = e.st.now()
}

// finalizeScopeGroupLocked moves a finished group to its terminal phase.
// Done when every non-withdrawn item reached created/reused AND released
// (a reused item adopts an existing issue and needs no label removal);
// otherwise it stays running with a bounded reason. The returned flag
// reports that this call moved the group to its RoundDone terminal phase
// — the shared completion transition every start entry reaches — so the
// caller can schedule the delivery settle right after its save (#958).
func (e *Engine) finalizeScopeGroupLocked(c *conversation, groupID string) bool {
	g := startGroupByID(c.StartGroups, groupID)
	if g == nil {
		return false
	}
	done, allReleased := true, true
	for _, it := range g.Items {
		if it.Withdrawn {
			continue
		}
		if it.IssueID == "" || (it.State != p.DeskItemCreated && it.State != p.DeskItemReused && it.State != p.DeskItemReleased) {
			done = false
			continue
		}
		if it.State != p.DeskItemReleased && (it.Reused || it.KeptIgnored) {
			continue
		}
		if it.State != p.DeskItemReleased {
			allReleased = false
		}
	}
	if done && allReleased {
		becameDone := g.Phase != RoundDone
		g.Phase = RoundDone
		g.Reason = ""
		// #957: the authorization is consumed at the shared completion
		// transition, before the caller's first persistence of Done — a
		// restart can then never reload a Done group with a still-live start
		// token that a retry click would execute as a new group. Only this
		// group's own round is consumed; a partial or interrupted group
		// keeps the token for the resume click.
		if c.ActiveScope != nil && g.Round == c.ActiveScope.Round && c.DevRound == g.Round {
			c.DevRound = ""
		}
		return becameDone
	}
	g.UpdatedAt = e.st.now()
	return false
}

// scopeGroupReasonLocked records the group's bounded stop reason.
func (e *Engine) scopeGroupReasonLocked(c *conversation, groupID, reason string) {
	if g := startGroupByID(c.StartGroups, groupID); g != nil {
		g.Reason = reason
		g.UpdatedAt = e.st.now()
	}
}

// scopeGroupPhaseLocked sets the group's overall phase.
func (e *Engine) scopeGroupPhaseLocked(c *conversation, groupID, phase string) {
	if g := startGroupByID(c.StartGroups, groupID); g != nil {
		g.Phase = phase
		g.UpdatedAt = e.st.now()
	}
}

func (e *Engine) scopeGroupClearReasonLocked(c *conversation, groupID string) {
	if g := startGroupByID(c.StartGroups, groupID); g != nil {
		g.Reason = ""
		g.UpdatedAt = e.st.now()
	}
}

// scopeGroupTurn renders the group's user-facing fact report: actual
// created/reused and released counts, the pending items, the bounded stop
// reason and the recovery. It never claims an unconfirmed write.
func (e *Engine) scopeGroupTurn(c *conversation, groupID string, err error) (Turn, error) {
	g := startGroupByID(c.StartGroups, groupID)
	_ = e.saveLocked()
	turn := Turn{ConversationID: c.ID, Reply: scopeGroupReply(*g), StartGroupID: groupID}
	return turn, err
}

// scopeGroupReply renders one bounded fact line set for a start group.
func scopeGroupReply(g StartGroup) string {
	created, reused, released, pending := 0, 0, 0, 0
	var held []string
	for _, it := range g.Items {
		if it.Withdrawn {
			continue
		}
		// The dimensions are independent, not exclusive: a released item
		// is still a confirmed create (its actual issue number), so it
		// counts in both 新建 and 已放行 (#957 receipts are the fact
		// source).
		if it.KeptIgnored {
			held = append(held, "#"+it.IssueID)
		}
		if it.IssueID != "" {
			if it.Reused || it.State == p.DeskItemReused {
				reused++
			} else {
				created++
			}
		}
		if it.State == p.DeskItemReleased {
			released++
			continue
		}
		if it.IssueID == "" {
			pending++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "本次开工共 %d 项：新建 %d、沿用 %d、已放行 %d", len(g.Items)-countWithdrawn(g.Items), created, reused, released)
	if pending > 0 {
		fmt.Fprintf(&b, "、待建 %d", pending)
	}
	b.WriteString("。")
	switch g.Phase {
	case RoundDone:
		if len(held) > 0 {
			fmt.Fprintf(&b, "已按要求保留忽略：%s。", strings.Join(held, "、"))
		} else {
			b.WriteString("全部就绪，已移除临时忽略，可正常领取。")
		}
	default:
		if g.Reason != "" {
			b.WriteString(g.Reason)
		} else {
			b.WriteString("其余项目仍在继续，可再次点击开工查看进度。")
		}
	}
	return b.String()
}

// markWithdrawnLocked flags the still-running groups' not-yet-created
// items whose keys the newly accepted revision no longer contains
// (`contained` holds the new scope's item keys). Withdrawal is scoped to
// facts that can still change (#958): a finished group's receipt is
// historical fact and a released item is already delivered, so neither is
// ever re-flagged — LocalIDs repeat across starts, and an unrestricted key
// scan misflagged unrelated historical groups and overwrote other starts'
// released items while they were still executing. Already created items
// of a still-running group keep the #957 rule: dropped items stay flagged
// so their ignore label is never removed by a later release.
func (e *Engine) markWithdrawnLocked(c *conversation, contained map[string]bool) {
	for gi := range c.StartGroups {
		g := &c.StartGroups[gi]
		if g.Phase != RoundRunning {
			continue
		}
		for i := range g.Items {
			it := &g.Items[i]
			if contained[it.Key] || it.Withdrawn || it.State == p.DeskItemReleased {
				continue
			}
			it.Withdrawn = true
			g.UpdatedAt = e.st.now()
		}
	}
}

// recordDeskItemsNoLock is recordDeskItems for a caller that already holds
// e.mu (direct in-process desk execution holds the engine lock around
// fact merges; the HTTP callback path enters it without the lock).
func (e *Engine) recordDeskItemsNoLock(c *conversation, items []p.DeskItemResult) error {
	old := c.DeskItems
	next := make(map[string]deskLink, len(old)+len(items))
	for k, v := range old {
		next[k] = v
	}
	rev := c.DeskRev
	for _, it := range items {
		if it.Key == "" || it.Withdrawn {
			continue
		}
		cur, ok := next[it.Key]
		if !ok || rev > cur.Revision {
			next[it.Key] = deskLink{Revision: rev, IssueID: it.IssueID, Released: it.State == p.DeskItemReleased}
			continue
		}
		if rev < cur.Revision {
			continue
		}
		if it.IssueID != "" && cur.IssueID == "" {
			cur.IssueID = it.IssueID
		}
		if it.State == p.DeskItemReleased && !cur.Released {
			cur.Released = true
		}
		next[it.Key] = cur
	}
	c.DeskItems = next
	if err := e.saveLocked(); err != nil {
		c.DeskItems = old
		return err
	}
	return nil
}

// scopeIntents builds the immutable per-item intents of one revision from
// the exact authorized scope.
func scopeIntents(scope dialog.ProposalScope) []p.DeskItemIntent {
	items := make([]p.DeskItemIntent, 0, len(scope.Items))
	for _, it := range scope.Items {
		intent := p.DeskItemIntent{
			Key:         it.LocalID,
			KeepIgnored: it.KeepIgnored,
			Kind:        p.DeskItemNew,
			Title:       it.Title,
			Body:        it.Body,
			DependsOn:   append([]string(nil), it.DependsOn...),
			RequestID:   it.RequestID,
		}
		if it.Decision == dialog.ProposalDecisionReuse {
			intent.Kind = p.DeskItemReuse
			intent.ReuseIssueID = it.Reuse
			intent.Title, intent.Body = "", ""
		}
		items = append(items, intent)
	}
	return items
}

// readyReleaseKeys lists the group's created items that are not yet
// released and not withdrawn. Reused items adopt an existing issue and
// never carry the ignore label, so they need no release.
func readyReleaseKeys(g StartGroup) []string {
	var keys []string
	for _, it := range g.Items {
		if !it.Withdrawn && it.State == p.DeskItemCreated && it.IssueID != "" {
			keys = append(keys, it.Key)
		}
	}
	return keys
}

func startGroupByID(groups []StartGroup, id string) *StartGroup {
	for i := range groups {
		if groups[i].ID == id {
			return &groups[i]
		}
	}
	return nil
}

func latestStartGroup(groups []StartGroup) *StartGroup {
	if len(groups) == 0 {
		return nil
	}
	return &groups[len(groups)-1]
}

func countWithdrawn(items []ScopeItemOutcome) int {
	n := 0
	for _, it := range items {
		if it.Withdrawn {
			n++
		}
	}
	return n
}

func hasConflict(derr *p.DeskError, reason string) bool {
	for _, c := range derr.Conflicts {
		if c.Reason == reason {
			return true
		}
	}
	return false
}

// conflictKeys renders at most three affected keys into a bounded reason.
func conflictKeys(conflicts []p.DeskConflict) string {
	var names []string
	for _, c := range conflicts {
		if c.Key != "" {
			names = append(names, c.Key)
		}
		if len(names) == 3 {
			break
		}
	}
	if len(names) == 0 {
		return ""
	}
	return strings.Join(names, "、")
}
