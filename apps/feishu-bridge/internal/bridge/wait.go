package bridge

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// External-wait event rendering (issue #455). The daemon owns the wait
// facts; the bridge only renders and delivers:
//
//   - task.wait_notice (once per wait episode, ≥1h accumulated) becomes one
//     no-mention text in the bound topic. This is the product-confirmed
//     exception to the "progress uses cards, human action uses text"
//     direction of issue #440: the notice is text but explicitly requires
//     no action.
//   - task.wait_needs_human / task.wait_needs_human_members become one
//     actionable text per (node, group, route): the group hash is identical
//     across daemon nodes while SSE event ids are node-local, so the
//     durable group state and every delivery identity are scoped by node
//     and route — each bound route only ever sees its own tasks and its own
//     approvers, and the mentioned handlers are exactly the people with
//     authority over the listed tasks.
//
// Delivery keeps the shared outbox semantics: stable semantic keys collapse
// replays, reconnects and restarts onto one send; uncertain outcomes park
// per the existing rules and never gate Daemon-side recovery.

// waitNoticeZone renders the Beijing wall clock the card and notice copy
// promises. It mirrors the execution card's fixed UTC+8 zone.
var waitNoticeZone = time.FixedZone("Asia/Shanghai", 8*60*60)

// waitEpisodeEndedStates are the states in which the daemon provably ended
// the wait episode: its own save path clears the episode and the wait
// overlay on merged, cancelled and reconcile. A pending informational
// notice for a task now in one of these states is historical and must not
// deliver. Active states (running/reviewing/merging) are NOT evidence the
// episode ended — a claim is an attempt, not recovery, so the notice stays
// deliverable there.
var waitEpisodeEndedStates = map[string]bool{
	stateMerged: true, stateCancelled: true, stateReconcile: true,
}

// handleWaitEvent decodes and dispatches one external-wait SSE frame. All
// three types stream verbatim from the daemon's persisted event store, so
// cursor-ordered replays are the delivery dedupe's first line of defense.
func (s *Service) handleWaitEvent(ctx context.Context, st *nodeState, ev daemonclient.Event) error {
	switch ev.Type {
	case "task.wait_notice":
		var notice daemonclient.WaitNotice
		if err := decodeEventPayload(ev.Data, &notice); err != nil {
			s.logger().Warn("malformed task.wait_notice payload dropped", "err", err)
			return nil
		}
		return s.handleWaitNotice(ctx, st, ev.ID, notice)
	case "task.wait_needs_human", "task.wait_needs_human_members":
		var group daemonclient.WaitNeedsHuman
		if err := decodeEventPayload(ev.Data, &group); err != nil {
			s.logger().Warn("malformed wait needs-human payload dropped", "event", ev.Type, "err", err)
			return nil
		}
		return s.handleWaitNeedsHuman(ctx, st, ev.ID, group)
	}
	return nil
}

// handleWaitNotice renders the once-per-episode informational notice
// (task.wait_notice) into the bound topic. Delivery identity is the
// episode's first failure instant at full RFC3339Nano precision plus the
// daemon node id, so replays, reconnects and restarts collapse onto one row
// while a genuinely new episode — or another node's episode — notices
// again. The row journals the exact episode identity; the enqueue-side gate
// compares it against the daemon's live episode projection, and the
// dispatch-side gate re-compares it immediately before the first outbound
// send. A read failure never holds the SSE cursor: the durable row and its
// dispatch gate take responsibility.
func (s *Service) handleWaitNotice(ctx context.Context, st *nodeState, evID string, notice daemonclient.WaitNotice) error {
	if !validEventID(evID) || notice.TaskID == "" || notice.FirstFailedAt.IsZero() {
		return nil // malformed frames carry no notification
	}
	node := st.client.ID()
	binding, err := s.Store.BindingByDaemonTask(ctx, node, notice.TaskID)
	if isNotFound(err) {
		return nil // unbound task has no topic to inform
	}
	if err != nil {
		return err
	}
	if binding.TaskID != notice.TaskID {
		return nil // superseded binding: the current task owns the topic
	}
	route, ok := s.Config.Route(binding.Bot, binding.ChatID)
	if !ok || !strings.EqualFold(strings.TrimSpace(route.Repo), repoOfIssueKey(binding.IssueKey)) {
		s.logger().Warn("wait notice has no matching route; skipping", "issue_key", binding.IssueKey)
		return nil
	}
	journal := store.WaitNoticeJournal{
		NodeID:           node,
		TaskID:           notice.TaskID,
		IssueKey:         binding.IssueKey,
		EpisodeStartedAt: notice.FirstFailedAt.UTC().Format(time.RFC3339Nano),
	}
	// Enqueue-side freshness gate (issue #455 release hardening). The
	// authoritative evidence is the daemon's live episode projection; an
	// older daemon falls back to terminal states and the parked overlay
	// identity. A failed or missing task, a terminal/reconcile state, an
	// ended episode and a different episode identity all suppress here;
	// anything undecided still enqueues — the durable row re-checks right
	// before its first send, so a transient read failure never blocks the
	// stream and never needs to hold the cursor.
	detail, readErr := s.boundedTaskDetail(ctx, st.client, notice.TaskID)
	switch {
	case readErr != nil && isMissingTask(readErr):
		return nil // the task is gone; nothing left to inform
	case readErr != nil:
		// Undecided evidence: the durable row and its dispatch gate take
		// responsibility, so a repeated read failure never holds the cursor.
		s.logger().Warn("wait notice enqueue gate undecided; row stays responsible",
			"issue_key", binding.IssueKey, "phase", "wait-notice:enqueue",
			"cause", st.client.ErrorSummary(readErr))
	case !sameIssueKey(detail.IssueKey, binding.IssueKey):
		s.logger().Info("wait notice suppressed; live read names another issue",
			"issue_key", binding.IssueKey, "task_id", notice.TaskID)
		return nil
	case waitNoticeStale(detail, journal.EpisodeStartedAt):
		s.logger().Info("stale wait notice suppressed at enqueue",
			"issue_key", binding.IssueKey, "task_id", notice.TaskID)
		return nil
	}
	// The payload link derives from the binding, never from a possibly
	// failed live read.
	number := bindingIssueNumber(binding.IssueKey)
	payload := composeOutbound(waitNoticeText(number, notice, s.now()),
		issueURL(daemonclient.Task{
			Repo: repoOfIssueKey(binding.IssueKey), IssueKey: binding.IssueKey,
			IssueNumber: issueNumberOf(binding.IssueKey),
		}), nil)
	payload.WaitNotice = &journal
	item := s.notification(binding, daemonclient.Task{IssueKey: binding.IssueKey},
		outboxKey("wait-notice", binding.IssueKey, node, notice.TaskID,
			strconv.FormatInt(notice.FirstFailedAt.UnixNano(), 10)),
		payload)
	_, err = s.Store.EnqueueOutbox(ctx, item)
	return err
}

// waitNoticeStale classifies one live task detail against the notice's
// exact episode identity (RFC3339Nano strings). It reports stale only on
// evidence; an older daemon without contradicting evidence stays fresh and
// the compatibility limit is documented on the type.
func waitNoticeStale(detail *daemonclient.TaskDetail, episodeStartedAt string) bool {
	if waitEpisodeEndedStates[detail.State] {
		return true
	}
	first, live, known := detail.WaitEpisodeIdentity()
	if known {
		if !live {
			return true // the daemon knows no live episode anymore
		}
		return first.UTC().Format(time.RFC3339Nano) != episodeStartedAt
	}
	// Older daemon fallback: the parked overlay is the only identity
	// evidence. An active attempt (no overlay) cannot be distinguished from
	// a recovered task — disclosed compatibility limit.
	if overlay := detail.ExternalWait; overlay != nil {
		return overlay.FirstFailedAt.UTC().Format(time.RFC3339Nano) != episodeStartedAt
	}
	return false
}

// boundedTaskDetail is the single bounded pure read both wait gates share.
func (s *Service) boundedTaskDetail(ctx context.Context, client *daemonclient.Client, taskID string) (*daemonclient.TaskDetail, error) {
	readCtx, cancel := context.WithTimeout(ctx, recoveryReadTimeout)
	defer cancel()
	detail, err := client.Task(readCtx, taskID)
	if err != nil {
		return nil, err
	}
	return &detail, nil
}

// waitNoticeText renders the informational notice: issue number, elapsed
// wait, attempts, next attempt and the explicit no-action sentence. A nil
// NextAttemptAt means an attempt is in flight — the truthful rendering says
// so instead of inventing a schedule.
func waitNoticeText(number string, notice daemonclient.WaitNotice, now time.Time) string {
	elapsed := now.Sub(notice.FirstFailedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	next := "下次尝试：当前尝试进行中，暂无计划时间。"
	if notice.NextAttemptAt != nil && !notice.NextAttemptAt.IsZero() {
		next = "下次尝试：" + notice.NextAttemptAt.In(waitNoticeZone).Format("15:04") + "（北京时间）。"
	}
	return fmt.Sprintf("⏳ Issue #%s 已自动等待 %s（第 %d 次尝试）。\n原因：%s\n%s\n不需要操作，恢复后自动继续。",
		number, waitDurationText(elapsed), notice.Attempts,
		waitCauseText(notice.Reason), next)
}

// waitDurationText renders an elapsed wait in human units (minutes below an
// hour, hours and minutes above).
func waitDurationText(d time.Duration) string {
	minutes := int(d / time.Minute)
	if minutes < 60 {
		return fmt.Sprintf("%d 分钟", max(minutes, 0))
	}
	if minutes%60 == 0 {
		return fmt.Sprintf("%d 小时", minutes/60)
	}
	return fmt.Sprintf("%d 小时 %d 分钟", minutes/60, minutes%60)
}

// handleWaitNeedsHuman consumes both needs-human group event types. State
// and delivery identities are scoped by daemon node (the group hash is
// identical across nodes, event ids are node-local). The payload always
// carries the FULL current membership; a monotonic per-group event anchor
// makes replays and out-of-order deliveries inert, and one notice row per
// (node, group, route) is re-rendered only while it never dispatched.
func (s *Service) handleWaitNeedsHuman(ctx context.Context, st *nodeState, evID string, group daemonclient.WaitNeedsHuman) error {
	if !validEventID(evID) || group.Group == "" || group.Class == "" || group.Cause == "" {
		return nil // malformed frames carry no notification
	}
	node := st.client.ID()
	// Monotonic per-group anchor: SSE event ids are node-local decimals, so
	// the numeric comparison is well-defined. An equal or older id is a
	// replay or an out-of-order delivery — a disband replay must not cancel
	// a live group and a creation replay must not regress membership.
	if eventID, err := strconv.ParseInt(evID, 10, 64); err == nil {
		if prior, err := s.Store.WaitCauseGroup(ctx, waitGroupStateKey(node, group.Group)); err == nil &&
			prior.LastEvent != "" {
			if lastID, err := strconv.ParseInt(prior.LastEvent, 10, 64); err == nil && eventID <= lastID {
				return nil
			}
		} else if err != nil && !isNotFound(err) {
			return err
		}
	}
	prior, err := s.Store.WaitCauseGroup(ctx, waitGroupStateKey(node, group.Group))
	if err != nil && !isNotFound(err) {
		return err
	}
	// The notice identity is the first event the bridge treated as the
	// group's creation: the daemon's creation event when it was consumed,
	// otherwise the first members event that revealed an unknown group (a
	// bridge that joined mid-episode). Replays and restarts reuse it.
	creation := ""
	if prior != nil {
		creation = prior.CreationEvent
	}
	if creation == "" {
		creation = evID
	}
	members := make([]store.WaitGroupMember, 0, len(group.Members))
	for _, member := range group.Members {
		if member.TaskID != "" {
			members = append(members, store.WaitGroupMember{TaskID: member.TaskID, Phase: member.Phase, Reason: member.Reason})
		}
	}

	// Disband: the daemon deleted the group (empty membership event). A
	// notice that never dispatched has nothing left to announce; a
	// delivered one cannot be unsent (documented Feishu limitation), and
	// the group is forgotten so a genuine later re-creation notices again.
	if len(members) == 0 {
		var keys []string
		if prior != nil {
			keys = prior.NoticeKeys
		}
		if cancelled, err := s.Store.CancelPendingOutboxRows(ctx, keys); err != nil {
			return err
		} else if len(cancelled) > 0 {
			s.logger().Info("wait cause group disbanded before notice dispatch; rows cancelled",
				"group", group.Group, "keys", len(cancelled))
		}
		return s.Store.DeleteWaitCauseGroup(ctx, waitGroupStateKey(node, group.Group))
	}

	// Scope the members by bound route: each route sees only its own tasks.
	scopes, err := s.waitGroupScopes(ctx, st, group, members)
	if err != nil {
		return err
	}
	var noticeKeys []string
	for _, scope := range scopes {
		key := waitGroupNoticeKey(node, group.Group, creation, scope.bot, scope.chat)
		item := s.waitGroupNoticeItem(scope, group, key)
		if _, err := s.Store.EnqueueOutbox(ctx, item); err != nil {
			return err
		}
		noticeKeys = append(noticeKeys, key)
		// Respect the one-notice contract under membership churn: a row
		// that never dispatched re-renders from the authoritative full
		// membership; once a dispatch began the payload is immutable.
		if existing, err := s.Store.OutboxItem(ctx, key); err == nil {
			if updated, ok := s.rebuildWaitGroupPayload(existing, scope, group, key); ok {
				if _, err := s.Store.UpdatePendingOutboxPayload(ctx, key, updated); err != nil {
					return err
				}
			}
		} else if !isNotFound(err) {
			return err
		}
	}
	// Routes that lost every member before dispatch have their pending row
	// cancelled; delivered rows stay (documented limitation).
	var stale []string
	if prior != nil {
		for _, key := range prior.NoticeKeys {
			if !slicesContains(noticeKeys, key) {
				stale = append(stale, key)
			}
		}
	}
	if len(stale) > 0 {
		if _, err := s.Store.CancelPendingOutboxRows(ctx, stale); err != nil {
			return err
		}
	}
	_, err = s.Store.SaveWaitCauseGroup(ctx, store.WaitCauseGroup{
		GroupKey: waitGroupStateKey(node, group.Group), Class: group.Class, Cause: group.Cause,
		Members: members, CreationEvent: creation, NoticeKeys: noticeKeys, LastEvent: evID,
	})
	return err
}

// waitGroupStateKey scopes the durable group state by daemon node: the
// group hash is a SHA of the cause and identical across nodes, while event
// ids and memberships are node-local.
func waitGroupStateKey(node, group string) string {
	return node + "\x00" + group
}

// waitGroupNoticeKey scopes the delivery identity by node, group, the
// creation event that first announced it, and the route.
func waitGroupNoticeKey(node, group, creation, bot, chat string) string {
	return outboxKey("wait-group", node, group, creation, bot, chat)
}

// waitGroupScope is one route's view of a cause group: only this route's
// members, rendered into this route's topic with this route's approvers.
type waitGroupScope struct {
	bot, chat, root, thread string
	route                   config.Route
	issueNumbers            []string
}

// waitGroupScopes resolves the bound route of every member and groups the
// members' issue numbers per (bot, chat). Members without a live binding on
// this node have no topic and are silently skipped: nothing is rendered for
// them anywhere, so no route ever sees another route's task.
func (s *Service) waitGroupScopes(ctx context.Context, st *nodeState, group daemonclient.WaitNeedsHuman, members []store.WaitGroupMember) ([]waitGroupScope, error) {
	byRoute := map[string]*waitGroupScope{}
	var order []string
	for _, member := range members {
		binding, err := s.Store.BindingByDaemonTask(ctx, st.client.ID(), member.TaskID)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if binding.TaskID != member.TaskID || binding.RootMessageID == "" {
			continue
		}
		route, ok := s.Config.Route(binding.Bot, binding.ChatID)
		if !ok || !strings.EqualFold(strings.TrimSpace(route.Repo), repoOfIssueKey(binding.IssueKey)) {
			continue
		}
		scopeKey := binding.Bot + "\x00" + binding.ChatID
		scope, ok := byRoute[scopeKey]
		if !ok {
			scope = &waitGroupScope{
				bot: binding.Bot, chat: binding.ChatID,
				root: binding.RootMessageID, thread: binding.ThreadID, route: route,
			}
			byRoute[scopeKey] = scope
			order = append(order, scopeKey)
		}
		scope.issueNumbers = append(scope.issueNumbers, "#"+bindingIssueNumber(binding.IssueKey))
	}
	sort.Strings(order) // deterministic row set independent of map order
	scopes := make([]waitGroupScope, 0, len(order))
	for _, key := range order {
		scopes = append(scopes, *byRoute[key])
	}
	return scopes, nil
}

// waitGroupNoticeItem builds the single actionable notice for one route:
// what to fix (plain-language cause), the impacted tasks, the no-resume
// sentence and the route's own approvers as the only native mentions. A
// route without configured approvers degrades to an unmentioned notice —
// no invented audience. The routing columns pin the ORIGINAL topic; later
// membership events only re-render the payload of a never-dispatched row.
func (s *Service) waitGroupNoticeItem(scope waitGroupScope, group daemonclient.WaitNeedsHuman, key string) store.Outbox {
	body := fmt.Sprintf("⚠️ 外部依赖需要人工处理：%s。\n受影响任务：%s（共 %d 个）。\n修复后任务会在下次尝试自动继续，无需恢复指令。",
		waitNeedsHumanCauseText(group.Cause),
		strings.Join(scope.issueNumbers, "、"), len(scope.issueNumbers))
	payload := composeOutbound(body, "", feishuValidMentions(scope.route.MergeApprovers))
	return store.Outbox{
		Key: key, Bot: scope.bot, ChatID: scope.chat, ThreadID: scope.thread,
		RootMessageID: scope.root, Payload: encodeWaitPayload(payload),
	}
}

// rebuildWaitGroupPayload re-renders a pending notice row's payload from the
// current authoritative membership. It reports ok=false when the rendered
// text is unchanged, so identical replays never touch the row.
func (s *Service) rebuildWaitGroupPayload(existing store.Outbox, scope waitGroupScope, group daemonclient.WaitNeedsHuman, key string) ([]byte, bool) {
	fresh := s.waitGroupNoticeItem(scope, group, key)
	if equalBytes(existing.Payload, fresh.Payload) {
		return nil, false
	}
	return fresh.Payload, true
}

// waitNeedsHumanCauseText maps the daemon's normalized, single-line cause
// key to plain language. Unknown keys render the bounded raw key so the
// notice always says something true.
func waitNeedsHumanCauseText(cause string) string {
	key, repo, hasRepo := strings.Cut(strings.TrimSpace(cause), ":")
	switch key {
	case "proxy-auth":
		return "代理认证失败，需要更新代理凭据"
	case "certificate":
		return "TLS 证书校验失败，需要更新或信任相应证书"
	case "permission":
		if hasRepo {
			return "访问权限不足，需要开通 " + repo + " 的访问权限"
		}
		return "访问权限不足，需要开通相应权限"
	case "credential":
		if hasRepo {
			return "仓库独立凭据失效，需要更新 " + repo + " 的凭据配置"
		}
		return "共享凭据失效，需要更新 Git/GitHub 凭据配置"
	case "needs-human":
		if hasRepo {
			return repo + " 的外部依赖配置需要人工修复"
		}
		return "外部依赖配置需要人工修复"
	default:
		return waitCauseText(cause)
	}
}

// waitCauseText bounds and flattens a daemon-provided cause for one display
// line. The daemon already redacts and bounds its wait causes; the bridge
// applies the same shape defensively so any payload stays safe.
func waitCauseText(cause string) string {
	line := oneLine(strings.TrimSpace(cause), 160)
	if line == "" {
		return "（原因未提供）"
	}
	return line
}

// bindingIssueNumber returns the issue number part of an owner/repo#N key.
func bindingIssueNumber(issueKey string) string {
	_, number, _ := strings.Cut(issueKey, "#")
	return strings.TrimSpace(number)
}

// issueNumberOf parses the numeric issue number of an issue key, 0 when
// malformed (the link renderer falls back to the issue key path).
func issueNumberOf(issueKey string) int {
	number, _ := strconv.Atoi(bindingIssueNumber(issueKey))
	return number
}

// feishuValidMentions keeps only well-formed open ids; empty result means no
// mention at all, never a placeholder audience.
func feishuValidMentions(ids []string) []string {
	return mentionList(ids...)
}

func slicesContains(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func equalBytes(a, b []byte) bool {
	return string(a) == string(b)
}

func encodeWaitPayload(payload store.OutboundPayload) []byte {
	encoded, err := encodePayload(payload)
	if err != nil {
		return []byte("{}")
	}
	return encoded
}
