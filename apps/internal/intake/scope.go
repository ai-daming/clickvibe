package intake

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// scopeChannelRefusal is the truthful refusal for a multi-item scope at an
// incapable entry, both as the tool result and as the terminal round
// output: nothing took effect, nothing is written, and the turn cannot
// fall back to a reduced piece of the group.
const scopeChannelRefusal = "当前渠道不支持整组提案：本次整组提交没有生效，系统没有创建任何工单，也不能改为只提交其中一项或一张；请继续以文字讨论，或让提出人使用支持整组的入口。"

// scopeExtraRefusal is the deterministic refusal when a submission carries
// items beyond the prior agreed scope: a click or an unverified message
// never authorizes an expanded item set.
const scopeExtraRefusal = "当前提交包含了已商定范围之外的新内容：系统没有创建任何工单，也没有沿用任何工单，原范围已原样保留。只有当前消息明确同意调整范围并经独立核对后，才会执行调整。"

// scopeGroupPendingReply is the deterministic refusal for an authorized
// start on a multi-item scope by a caller without the proposal-scope
// capability: nothing is written, only the first item is never executed,
// and no success receipt is produced.
const scopeGroupPendingReply = "整组建单的执行通道尚未开通：本次范围共 %d 项，系统没有创建任何工单，也没有只执行第一项。已确认的范围与各项重复处理决定已保留；你可以先确认预览内容，等整组开工能力上线后再执行。"

// scopeChangedReply is the safe recovery feedback when the live open-issue
// set no longer matches the snapshot a scope was judged against: the whole
// scope and its content survive, only the per-item duplicate conclusions
// need rechecking.
const scopeChangedReply = "开放工单在本轮查重快照之后发生了变化，原有的逐项查重结论已失效：本轮没有创建任何工单，也没有沿用任何工单。请在本对话发一条消息，让我重新核对你要开工的范围；如要调整范围，可以直接说明。"

// scopeItemsFailedReply is the safe recovery feedback when the open-issue

// scopePreviewReply is the deterministic fallback reply for a verified
// preview round whose model closing reply is empty (#957): the proposal
// scope itself is the complete item list, so the round stays usable with
// no fabricated content.
const scopePreviewReply = "已整理好本次开工范围，请查看提案。"

// scopeItemsFailedReply is the safe recovery feedback when the open-issue
// lookup itself fails after a scope submission: nothing is written, the
// scope and its content survive, and the duplicate conclusions are exactly
// what still needs verification.
const scopeItemsFailedReply = "本轮查询开放工单失败，无法核对逐项查重结论：本轮没有创建任何工单，也没有沿用任何工单。请在本对话发一条消息，让我重新核对你要开工的范围；如要调整范围，可以直接说明。"

// scopeShrinkRefusal is the deterministic refusal for any single create or
// reuse that would drop items from a pending agreed scope without an
// explicitly verified narrowing. It never suggests splitting the group
// authorization into individual writes.
const scopeShrinkRefusal = "本次已商定的范围共 %d 项，当前提交只覆盖其中一部分：系统没有创建任何工单，也没有沿用任何工单，完整范围已原样保留。要继续，请重新通过 items 一次性提交完整范围；只有当前消息明确提出只做其中某项并经独立核对后，才会执行那一项。"

// contextScope returns a discussion-context copy of a scope (version 0):
// it round-trips content and decisions for recovery but is never
// confirmable and materializes nothing.
func contextScope(s *dialog.ProposalScope) *dialog.ProposalScope {
	if s == nil {
		return nil
	}
	return &dialog.ProposalScope{Version: 0, Items: append([]dialog.Proposal(nil), s.Items...)}
}

// scopeProceeds reports whether a write may proceed against a prior agreed
// scope: the submission must carry every prior item, or the current user
// message must explicitly narrow the scope (checked by the existing
// independent verifier). An authenticated click grants the carried scope
// only and can never narrow it implicitly.
func (m *modelRunner) scopeProceeds(ctx context.Context, text string, submitted, prior *dialog.ProposalScope, clicked bool) (bool, error) {
	if prior == nil || submitted == nil {
		return true, nil
	}
	matched, extra := scopeDelta(submitted, prior)
	mismatch := slices.Contains(matched, -1) || slices.Contains(extra, true)
	if !mismatch {
		return true, nil
	}
	if clicked {
		// An authenticated click grants the carried scope only: it can
		// neither drop items nor authorize an expanded item set.
		return false, nil
	}
	return m.authorized(ctx, text, submitted, prior)
}

// scopeDelta compares a submission against the prior agreed scope with one
// consistent, order-independent bijective matching (#956): matched[i] is
// the submitted index covering prior item i (−1 when the prior item is
// dropped), and extra[j] marks submitted items that cover no prior item.
// Titles only match unambiguously through the bipartite matching, so
// colliding titles can never let one submitted item stand in for two prior
// items.
func scopeDelta(submitted, prior *dialog.ProposalScope) (matched []int, extra []bool) {
	return scopeMatch(submitted, prior, scopeItemCovers)
}

// scopeIdentityDelta is the same bijective matching on identity alone
// (local ID or verbatim title, ignoring content), used to classify a
// refused submission: same-name items whose content diverged must be named
// as divergence, not as a dropped or added item.
func scopeIdentityDelta(submitted, prior *dialog.ProposalScope) (matched []int, extra []bool) {
	return scopeMatch(submitted, prior, scopeItemIdentity)
}

// scopeMatch runs the bijective matching with one covering predicate.
func scopeMatch(submitted, prior *dialog.ProposalScope, covers func(cur, prior dialog.Proposal) bool) (matched []int, extra []bool) {
	n, m := len(prior.Items), len(submitted.Items)
	matched = make([]int, n)
	owner := make([]int, m)
	for j := range owner {
		owner[j] = -1
	}
	var assign func(i int, seen []bool) bool
	assign = func(i int, seen []bool) bool {
		for j := 0; j < m; j++ {
			if seen[j] || !covers(submitted.Items[j], prior.Items[i]) {
				continue
			}
			seen[j] = true
			if owner[j] < 0 || assign(owner[j], seen) {
				owner[j] = i
				matched[i] = j
				return true
			}
		}
		return false
	}
	for i := range prior.Items {
		matched[i] = -1
		assign(i, make([]bool, m))
	}
	extra = make([]bool, m)
	for j, o := range owner {
		extra[j] = o < 0
	}
	return matched, extra
}

// scopeSameItems reports whether two scopes agree item by item under the
// same order-independent bijective coverage the guard uses, with every
// matched pair recording the same durable duplicate decision (#957 joint
// contract). An identical whole-scope resubmission is a kept round, never
// a replacement; a submission that fills an undecided duplicate decision
// is a replacement carrying the new exact scope.
func scopeSameItems(a, b *dialog.ProposalScope) bool {
	if a == nil || b == nil {
		return a == b
	}
	matched, extra := scopeDelta(a, b)
	if containsInt(matched, -1) || containsBool(extra, true) {
		return false
	}
	for i, j := range matched {
		if !scopeItemExact(a.Items[j], b.Items[i]) {
			return false
		}
	}
	return true
}

// scopeItemIdentity reports whether a submitted item carries a prior item's
// identity: an exact local ID match, or the prior title kept verbatim.
func scopeItemIdentity(cur, prior dialog.Proposal) bool {
	return (prior.LocalID != "" && cur.LocalID == prior.LocalID) ||
		(prior.Title != "" && cur.Title == prior.Title)
}

// scopeItemCovers reports whether a submitted item can stand for one prior
// item (#957): one-to-one identity (exact local ID or verbatim prior
// title) plus agreement of everything that decides what would be written —
// the body, the dependency set, and an already recorded duplicate decision
// or reuse target. A renamed item keeps coverage through its unchanged
// local ID and body; a same-name item whose body, dependencies or reuse
// target diverged never covers the prior item and can only proceed as an
// explicitly verified scope adjustment. Filling in a decision on a
// previously undecided item is never divergence: answering the duplicate
// clarification reopens only the unresolved items.
func scopeItemCovers(cur, prior dialog.Proposal) bool {
	if !scopeItemIdentity(cur, prior) {
		return false
	}
	if strings.TrimSpace(cur.Body) != strings.TrimSpace(prior.Body) {
		return false
	}
	if cur.KeepIgnored != prior.KeepIgnored || !sameDependencySet(cur.DependsOn, prior.DependsOn) {
		return false
	}
	if prior.Decision == dialog.ProposalDecisionReuse && cur.Reuse != prior.Reuse {
		return false
	}
	if prior.Decision != "" && cur.Decision != prior.Decision {
		return false
	}
	return true
}

// scopeItemExact reports whether a submitted item records the same durable
// duplicate decision as the stored prior item (#957 joint contract). Full
// coverage already pins body, dependencies and an already recorded
// decision; what coverage still allows is exactly the decision-fill on a
// previously undecided item — and that fill changes what would be written,
// so it is never exact: the handoff of such a submission is a replacement
// carrying the new exact scope, because the Connector accepts a kept
// payload only byte-exact or nil. A synonymous rename through the local ID
// stays exact: it changes display only, and the kept round hands the exact
// stored scope.
func scopeItemExact(cur, prior dialog.Proposal) bool {
	return cur.Decision == prior.Decision && cur.Reuse == prior.Reuse
}

// sameDependencySet compares dependency references order-independently.
func sameDependencySet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// guardScopeWrite applies the complete-scope constraint before anything
// actionable: a submission that would drop or add items against a pending
// agreed scope without an explicitly verified adjustment is refused with no
// write and the pending scope preserved. It reports whether the write may
// proceed and whether it proceeds only through the verifier-granted
// explicit narrowing (#957): a narrowed legacy single write must retire the
// old multi-item scope and its start entry, so the caller attaches the
// typed invalidation.
func (m *modelRunner) guardScopeWrite(ctx context.Context, text string, submitted, prior *dialog.ProposalScope, actions *chatActions, result *dialog.Response) (ok, narrowed bool, err error) {
	ok, err = m.scopeProceeds(ctx, text, submitted, prior, actions.authorized)
	if err != nil {
		return false, false, err
	}
	if ok {
		matched, extra := scopeDelta(submitted, prior)
		narrowed = (slices.Contains(matched, -1) || slices.Contains(extra, true)) && !actions.authorized
		return true, narrowed, nil
	}
	matched, extra := scopeIdentityDelta(submitted, prior)
	switch {
	case slices.Contains(matched, -1):
		result.Question = fmt.Sprintf(scopeShrinkRefusal, len(prior.Items))
	case slices.Contains(extra, true):
		result.Question = scopeExtraRefusal
	default:
		// Every prior item was identified one-to-one but at least one
		// diverged in content: the refusal names the divergence instead of
		// pretending an item was dropped or added.
		result.Question = scopeDivergedRefusal
	}
	result.ProposalScope = contextScope(prior)
	if actions.scopeCapable {
		if actions.authorized {
			// A click grants only the carried scope; the exact stored scope
			// and its start entry stay executable, so the user can retry the
			// start without re-discussing.
			result.Scope = keptOutcome(prior)
		} else {
			// The message attempted a change without explicit verified
			// authorization: the old start entry must not survive it.
			result.Scope = invalidatedOutcome()
		}
	}
	return false, false, nil
}

// scopeDuplicateIDs returns an item's duplicate candidate IDs.
func scopeDuplicateIDs(p dialog.Proposal) []string {
	var ids []string
	for _, dup := range p.Duplicates {
		ids = append(ids, dup.ID)
	}
	return ids
}

// validateScopeDuplicates validates every item's duplicate candidates
// against the current open-issue list and rewrites them with verified
// titles. One bad, closed or cross-project reference blocks the whole
// submission: a scope never shrinks silently.
func validateScopeDuplicates(scope *dialog.ProposalScope, items []protocol.Item) error {
	for i := range scope.Items {
		validated, err := validateDuplicates(items, scopeDuplicateIDs(scope.Items[i]))
		if err != nil {
			return fmt.Errorf("提案 %q 的查重候选无效: %w", scope.Items[i].LocalID, err)
		}
		scope.Items[i].Duplicates = validated
	}
	return nil
}

// undecidedScopeItems returns the items that have candidates but no explicit
// reuse/new decision: they need concentrated clarification before anything
// is created, while already decided items are preserved.
func undecidedScopeItems(scope *dialog.ProposalScope) []dialog.Proposal {
	var out []dialog.Proposal
	for _, it := range scope.Items {
		if it.Decision == "" && len(it.Duplicates) > 0 {
			out = append(out, it)
		}
	}
	return out
}

// scopeClarification aggregates the undecided per-item duplicates into one
// clarification message and states what is already decided and preserved.
func scopeClarification(scope *dialog.ProposalScope) string {
	var b strings.Builder
	b.WriteString("本次范围有多项，以下各项存在相似开放工单，请逐项决定沿用还是新建：\n")
	for _, it := range undecidedScopeItems(scope) {
		b.WriteString("- " + dialog.ClipRunes(it.Title, 80) + "：")
		var parts []string
		for _, dup := range it.Duplicates {
			parts = append(parts, "#"+dup.ID+" "+dialog.ClipRunes(dup.Title, 40))
		}
		b.WriteString(strings.Join(parts, "、") + "\n")
	}
	decided := 0
	for _, it := range scope.Items {
		if it.Decision != "" {
			decided++
		}
	}
	if decided > 0 {
		fmt.Fprintf(&b, "已确定的 %d 项及其内容已保留，不受影响。\n", decided)
	}
	b.WriteString("其余各项内容已保留；逐项决定后即可继续。")
	return b.String()
}

// materializeScope fills a model scope into a confirmable preview: version,
// snapshot digest and per-item request idempotency keys. RequestID is a
// create idempotency key, never an issue number or creation receipt.
func materializeScope(s *dialog.ProposalScope, version int, digest string) *dialog.ProposalScope {
	out := &dialog.ProposalScope{Version: version, IssueDigest: digest, Items: append([]dialog.Proposal(nil), s.Items...)}
	for i := range out.Items {
		out.Items[i].RequestID = rand.Text()
	}
	return out
}

// scopeTurn handles a round whose accepted submission is a complete
// proposal scope (#956). It never writes a group: only a single-item
// authorized create follows the existing one-issue write path; multi-item
// scopes are previewed, clarified per item, or refused with the truthful
// pending message.
func (m *modelRunner) scopeTurn(ctx context.Context, desk *intakeapi.Client, q dialog.Request, text string, actions *chatActions, out modelOutput, result *dialog.Response) error {
	scope := out.Scope
	if err := scope.Validate(); err != nil {
		return failStatus(422, "model", "提交的范围不完整: %v", err)
	}
	// The whole-scope constraint applies at one pre-exposure boundary
	// (#956): the cv_ready context, the items preview, the duplicate
	// clarification and the immediate write all come after it, so no single
	// item of a carried group can escape as an independently confirmable
	// output, and every refusal preserves the prior group.
	if actions.pendingScope != nil {
		ok, _, gerr := m.guardScopeWrite(ctx, text, scope, actions.pendingScope, actions, result)
		if gerr != nil {
			return gerr
		}
		if !ok {
			return nil
		}
	}
	if out.ScopeReady {
		// cv_ready-attached scope: agreed-scope context behind the Start
		// entry. Duplicate candidates are still checked against the prepared
		// snapshot when one exists; a context scope never writes.
		// A deterministic fallback keeps the round usable even when the model
		// emits an empty final reply after the tool round (#957); a supplied
		// model reply is kept verbatim. Only scope rounds get this fallback —
		// arbitrary empty responses keep failing closed.
		result.Question = strings.TrimSpace(out.Question)
		if result.Question == "" {
			result.Question = scopePreviewReply
		}
		result.Ready = out.Ready
		if snap := actions.issues.snapshot(); snap != nil {
			if err := validateScopeDuplicates(scope, snap.Items); err != nil {
				return err
			}
		} else {
			for _, it := range scope.Items {
				if len(it.Duplicates) > 0 {
					return failStatus(422, "model", "模型未调用 cv_prepare_issue，无查重快照依据，已阻止携带查重候选的范围")
				}
			}
		}
		result.ProposalScope = scope
		return nil
	}
	// Submissions require this round's prepared contract snapshot.
	snap := actions.issues.snapshot()
	if snap == nil {
		return failStatus(422, "model", "模型未调用 cv_prepare_issue 获取契约与查重快照，已阻止提交")
	}
	items, err := desk.Items(ctx, q.Project)
	if err != nil {
		// A failed lookup leaves the per-item duplicate conclusions
		// unverified: nothing is written, and the whole scope with its
		// content survives as recoverable context.
		result.Question = scopeItemsFailedReply
		result.ProposalScope = contextScope(scope)
		result.Scope = recoveryKept(actions.pendingScope)
		return nil
	}
	if issueDigest(items) != snap.Digest {
		// The open set moved after preparation: the per-item comparison has
		// no verified basis, so nothing is created or reused silently.
		result.Conflict = "changed"
		result.Question = scopeChangedReply
		result.ProposalScope = contextScope(scope)
		result.Scope = recoveryKept(actions.pendingScope)
		return nil
	}
	if err := validateScopeDuplicates(scope, items); err != nil {
		return err
	}
	if pending := undecidedScopeItems(scope); len(pending) > 0 {
		// Concentrated clarification: undecided duplicates are asked once,
		// already decided items and confirmed content are preserved in the
		// materialized preview.
		result.Question = scopeClarification(scope)
		result.ProposalScope = materializeScope(scope, q.NextVersion, snap.Digest)
		return nil
	}
	if !out.Create {
		// Verified preview: keep the model's closing reply when supplied,
		// otherwise fall back to the deterministic minimal preview line so
		// the round stays usable end-to-end (#957). The scope itself is the
		// only item list; no content is fabricated here.
		if q := strings.TrimSpace(out.Question); q != "" {
			result.Question = q
		} else {
			result.Question = scopePreviewReply
		}
		result.ProposalScope = materializeScope(scope, q.NextVersion, snap.Digest)
		return nil
	}
	if len(scope.Items) > 1 || scope.Items[0].KeepIgnored {
		mat := materializeScope(scope, q.NextVersion, snap.Digest)
		if !actions.scopeCapable {
			// Incapable caller: truthful refusal, no group write, no partial
			// execution of the first item, no success receipt (#956).
			result.Question = fmt.Sprintf(scopeGroupPendingReply, len(scope.Items))
			result.ProposalScope = mat
			return nil
		}
		// Capable trusted caller (#957): the complete authorized scope is
		// handed off for group execution. This is a typed authorization
		// handoff, never a creation receipt — the Connector records actual
		// outcomes in its own durable start groups, and no per-item write
		// happens on the Intake side. A kept handoff carries the exact stored
		// scope byte for byte (the Connector accepts a kept payload only
		// byte-exact or nil); a replacement — for example a duplicate
		// decision just filled in on a previously undecided item — carries
		// the freshly materialized new scope instead.
		result.ProposalScope = mat
		if disposition := scopeDispositionOf(scope, actions.pendingScope); disposition == dialog.ScopeKept {
			result.Scope = authorizedOutcome(disposition, actions.pendingScope)
		} else {
			result.Scope = authorizedOutcome(disposition, mat)
		}
		return nil
	}
	// Single-item authorized create: the existing one-issue path unchanged.
	// The whole-scope constraint was already enforced at the pre-exposure
	// boundary above.
	item := scope.Items[0]
	if item.Decision == dialog.ProposalDecisionReuse {
		if _, err := validateDuplicates(items, []string{item.Reuse}); err != nil {
			return err
		}
		result.Reuse = item.Reuse
		return nil
	}
	d := &draft{
		Version:     q.NextVersion,
		RequestID:   rand.Text(),
		Title:       strings.TrimSpace(item.Title),
		Body:        strings.TrimSpace(item.Body),
		At:          time.Now(),
		IssueDigest: snap.Digest,
		Duplicates:  item.Duplicates,
	}
	// A model-recorded "new" decision never replaces the caller's ack: the
	// duplicates round-trip stays exactly like the legacy path.
	result.Draft = d
	return m.confirm(ctx, desk, q, items, result)
}

// confirmScope handles a capable caller's confirm round carrying a versioned
// proposal scope. Single-item scopes reuse the legacy confirm path; a group
// confirmation is refused without writes and without a success receipt —
// never reduced to its first item.
func (m *modelRunner) confirmScope(ctx context.Context, desk *intakeapi.Client, q dialog.Request, result *dialog.Response) error {
	s := q.ProposalScope
	if err := s.Validate(); err != nil {
		return failStatus(422, "model", "提交的范围不完整: %v", err)
	}
	// Only a caller that declared the proposal-scope transport capability
	// may confirm a scope at all; a legacy confirm round with a scope blob
	// is rejected before anything is judged.
	if !q.SupportsProposalScope() {
		return failStatus(422, "model", "当前渠道不支持整组提案，已拒绝确认")
	}
	// Confirmation is bound to the exact displayed preview: a version-0
	// context or a missing snapshot digest is never confirmable, and no
	// fallback fabricates either.
	if s.Version < 1 || s.IssueDigest == "" {
		return failStatus(422, "model", "确认缺少展示时的版本或查重快照，无法核对所见内容，已拒绝")
	}
	for i := range s.Items {
		if s.Items[i].RequestID == "" {
			return failStatus(422, "model", "提案 %q 缺少展示时的逐项请求键，已拒绝", s.Items[i].LocalID)
		}
	}
	items, err := desk.Items(ctx, q.Project)
	if err != nil {
		// A failed lookup leaves the duplicate conclusions unverified: the
		// confirmed scope and its content survive as recoverable context.
		result.Question = scopeItemsFailedReply
		result.ProposalScope = contextScope(s)
		result.Scope = recoveryKept(s)
		return nil
	}
	if issueDigest(items) != s.IssueDigest {
		result.Conflict = "changed"
		result.Question = scopeChangedReply
		result.ProposalScope = contextScope(s)
		result.Scope = recoveryKept(s)
		return nil
	}
	if len(s.Items) == 1 && !s.Items[0].KeepIgnored {
		item := s.Items[0]
		if item.Decision == dialog.ProposalDecisionReuse {
			if _, err := validateDuplicates(items, []string{item.Reuse}); err != nil {
				return err
			}
			result.Reuse = item.Reuse
			return nil
		}
		validated, err := validateDuplicates(items, scopeDuplicateIDs(item))
		if err != nil {
			return err
		}
		d := &draft{
			Version:     q.NextVersion,
			RequestID:   item.RequestID,
			Title:       strings.TrimSpace(item.Title),
			Body:        strings.TrimSpace(item.Body),
			At:          time.Now(),
			IssueDigest: issueDigest(items),
			Duplicates:  validated,
		}
		// A model-recorded "new" decision never replaces the caller's ack.
		result.Draft = d
		return m.confirm(ctx, desk, q, items, result)
	}
	// Capable trusted caller (#957): confirming the displayed complete
	// group hands the exact confirmed scope to the Connector for execution.
	// This is an authorization handoff, never a creation receipt.
	result.Scope = authorizedOutcome(dialog.ScopeKept, s)
	return nil
}
