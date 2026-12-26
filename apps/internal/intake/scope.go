package intake

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// scopeGroupPendingReply is the deterministic refusal for an authorized
// start on a multi-item scope (#956): the group execution channel does not
// exist yet, so nothing is written, only the first item is never executed,
// and no success receipt is produced. The confirmed scope stays available
// as a preview for a capable caller.
const scopeGroupPendingReply = "整组建单的执行通道尚未开通：本次范围共 %d 项，系统没有创建任何工单，也没有只执行第一项。已确认的范围与各项重复处理决定已保留；你可以先确认预览内容，等整组开工能力上线后再执行。"

// scopeGroupConfirmRefusal is the same refusal when a capable caller
// confirms a multi-item preview: confirmation is not a group write yet.
const scopeGroupConfirmRefusal = "整组建单的执行通道尚未开通：本次范围共 %d 项，确认没有创建任何工单，也没有只执行第一项。范围与各项决定已保留，未丢失任何内容。"

// scopeChangedReply is the safe recovery feedback when the live open-issue
// set no longer matches the snapshot a scope was judged against.
const scopeChangedReply = "开放工单在本轮查重快照之后发生了变化，原有的逐项查重结论已失效：本轮没有创建任何工单，也没有沿用任何工单。请重新核对后再次提交，各项内容没有丢失。"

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
func (m *modelRunner) scopeTurn(ctx context.Context, desk *intakeapi.Client, q dialog.Request, actions *chatActions, out modelOutput, result *dialog.Response) error {
	scope := out.Scope
	if err := scope.Validate(); err != nil {
		return failStatus(422, "model", "提交的范围不完整: %v", err)
	}
	if out.ScopeReady {
		// cv_ready-attached scope: agreed-scope context behind the Start
		// entry. Duplicate candidates are still checked against the prepared
		// snapshot when one exists; a context scope never writes.
		result.Question = strings.TrimSpace(out.Question)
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
		return err
	}
	if issueDigest(items) != snap.Digest {
		// The open set moved after preparation: the per-item comparison has
		// no verified basis, so nothing is created or reused silently.
		result.Conflict = "changed"
		result.Question = scopeChangedReply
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
		result.Question = strings.TrimSpace(out.Question)
		result.ProposalScope = materializeScope(scope, q.NextVersion, snap.Digest)
		return nil
	}
	if len(scope.Items) > 1 {
		// No group writes in #956, no partial execution of the first item,
		// and no success receipt. The scope stays available as a preview.
		result.Question = fmt.Sprintf(scopeGroupPendingReply, len(scope.Items))
		result.ProposalScope = materializeScope(scope, q.NextVersion, snap.Digest)
		return nil
	}
	// Single-item authorized create: the existing one-issue path unchanged.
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
	// Only an explicit per-item decision replaces the ack round-trip; an
	// undecided duplicate still needs the caller's ack like the legacy path.
	if item.Decision == dialog.ProposalDecisionNew {
		for _, dup := range d.Duplicates {
			q.Ack = append(q.Ack, dup.ID)
		}
	}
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
	items, err := desk.Items(ctx, q.Project)
	if err != nil {
		return err
	}
	if s.IssueDigest != "" && issueDigest(items) != s.IssueDigest {
		result.Conflict = "changed"
		result.Question = scopeChangedReply
		return nil
	}
	if len(s.Items) == 1 {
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
		if d.RequestID == "" {
			d.RequestID = rand.Text()
		}
		if item.Decision == dialog.ProposalDecisionNew {
			for _, dup := range validated {
				q.Ack = append(q.Ack, dup.ID)
			}
		}
		result.Draft = d
		return m.confirm(ctx, desk, q, items, result)
	}
	result.Question = fmt.Sprintf(scopeGroupConfirmRefusal, len(s.Items))
	return nil
}
