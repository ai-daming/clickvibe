package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// remoteSpecActiveStatuses lists the daemon spec statuses that keep a Spec
// session negotiable. Anything else — including an empty status on legacy
// sessions without a Spec phase — is terminal for the Bridge: the original
// task conversation owns the topic again.
var remoteSpecActiveStatuses = map[string]bool{
	"pending": true, "analyzing": true, "question": true,
	"blocked": true, "satisfied": true, "ready": true,
}

func remoteSpecActive(status string) bool { return remoteSpecActiveStatuses[status] }

var remoteSpecEditConfirm = regexp.MustCompile(`^确认修改 Issue 正文 (\d+)$`)

// remoteSpecPromptKey builds the dedup key for a Spec prompt notice. The
// content hash makes a notice fire only when its content actually changed.
func remoteSpecPromptKey(sessionID, kind, content string) string {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	return remoteIntakeKey(sessionID, "spec-"+kind+"/"+sum)
}

// continueRemoteSpecInbound routes an ordinary reply, quote or material
// submission on a bound topic back into the original remote Spec session
// (issue #506). It returns false when the message belongs to the original
// task bridge instead: reserved admissions, slash commands, execution-task
// topics, unknown or mismatched sessions, and sessions whose Spec phase is
// over all fall through unchanged.
func (a *App) continueRemoteSpecInbound(ctx context.Context, bot string, msg feishu.Message, binding *store.Binding, root, thread string) (bool, error) {
	if msg.SenderType == "app" || msg.SenderOpenID == "" {
		return false, nil
	}
	if strings.HasPrefix(strings.TrimSpace(msg.Text), "/") {
		return false, nil
	}
	if binding == nil || binding.TaskID != "" {
		return false, nil
	}
	if root == "" {
		root = binding.RootMessageID
	}
	if root == "" || binding.Bot != bot || binding.ChatID != msg.ChatID {
		return false, nil
	}
	watch, err := a.Store.RemoteSpecWatch(ctx, bot, msg.ChatID, root, thread)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("remote spec watch lookup: %w", err)
	}
	route, ok := a.Config.Route(bot, msg.ChatID)
	if !ok || !route.AllowIntake || !strings.EqualFold(route.Repo, watch.Repo) {
		return false, nil
	}
	node := a.Routing[lowerRepo(watch.Repo)]
	if node == nil || node.ID() != watch.NodeID || a.Routing[lowerRepo(route.Repo)] != node {
		return false, nil
	}
	if binding.DaemonNodeID != "" && binding.DaemonNodeID != node.ID() {
		return false, nil
	}
	s, err := node.GetIntake(ctx, watch.SessionID)
	if err != nil {
		var apiError *daemonclient.Error
		if errors.As(err, &apiError) && apiError.Status == http.StatusNotFound {
			_ = a.Store.DeleteRemoteSpecWatch(ctx, watch.SessionID)
			return false, nil
		}
		return false, fmt.Errorf("read remote spec session: %w", err)
	}
	if s.ID != watch.SessionID || watch.Bot != binding.Bot || watch.ChatID != binding.ChatID || watch.RootMessageID != root ||
		!remoteIntakeMatches(s, route, root) || a.Routing[lowerRepo(route.Repo)] != node ||
		s.Origin == nil || s.Origin.Requester != binding.RequesterOpenID ||
		!strings.EqualFold(s.IssueKey, binding.IssueKey) ||
		s.Status != "completed" || !remoteSpecActive(s.SpecStatus) {
		_ = a.Store.DeleteRemoteSpecWatch(ctx, watch.SessionID)
		return false, nil
	}
	origin := daemonclient.IntakeOrigin{Connector: "feishu:" + route.Bot, Conversation: route.ChatID + "/" + root, Requester: binding.RequesterOpenID}
	return true, a.submitRemoteIntakeMessage(ctx, node, route, root, origin, s, msg, false)
}

// remoteSpecOfficialInput upgrades an ordinary message input to a formal
// action only under the daemon's own gates: the original requester, an
// action the daemon currently offers, an exact command, no attachments,
// no mentions of others and no quote of an older message. A proposal whose
// latest tracked attachments are not verifiably delivered never upgrades:
// an explicit confirmation must not become consent for unseen material.
// Everything else stays kind=message for the daemon to judge — the Bridge
// never guesses consent. consumed=false means only a hint was queued and
// nothing was forwarded.
func (a *App) remoteSpecOfficialInput(ctx context.Context, route config.Route, root string, s daemonclient.IntakeSession, msg feishu.Message, attachments []daemonclient.IntakeAttachment) (daemonclient.IntakeInput, bool, error) {
	input := daemonclient.IntakeInput{ID: msg.MessageID, Kind: "message", Actor: msg.SenderOpenID, Text: msg.Text, Attachments: attachments, ParentMessageID: remoteIntakeParentEvidence(msg.ParentID, root)}
	if !msg.CreatedAt.IsZero() {
		input.SentAt = msg.CreatedAt.UnixMilli()
	}
	requester := ""
	if s.Origin != nil {
		requester = s.Origin.Requester
	}
	if len(attachments) > 0 || msg.MentionsOthers || msg.ParentID != "" && msg.ParentID != root || msg.SenderOpenID != requester {
		return input, true, nil
	}
	text := strings.TrimSpace(msg.Text)
	confirm := text == "确认只建单" && slices.Contains(s.Actions, "confirm")
	var match []string
	if slices.Contains(s.Actions, "approve_issue_edit") {
		match = remoteSpecEditConfirm.FindStringSubmatch(text)
	}
	if !confirm && match == nil {
		return input, true, nil
	}
	if latestSpecProposalUndelivered(s) {
		err := a.queueRemoteIntakeText(ctx, remoteIntakeKey(s.ID, "spec-attach-gate"), route.Bot, route.ChatID, root, "最新的附件尚未确认送达，暂时不能执行确认；请等待附件送达或核实后再试。")
		return input, false, err
	}
	if confirm {
		input.Kind, input.CreateOnly, input.Revision = "confirm", true, s.Revision
		return input, true, nil
	}
	version, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil || version <= 0 || version != s.Revision {
		hint := "当前可确认的正文版本是 " + strconv.FormatInt(s.Revision, 10) + "，请回复「确认修改 Issue 正文 " + strconv.FormatInt(s.Revision, 10) + "」。"
		err = a.queueRemoteIntakeText(ctx, remoteIntakeKey(s.ID, "spec-edit-hint/"+match[1]), route.Bot, route.ChatID, root, hint)
		return input, false, err
	}
	input.Kind, input.Revision = "approve_issue_edit", s.Revision
	return input, true, nil
}

// latestSpecProposalUndelivered reports whether the latest assistant
// message that tracks artifact delivery still holds an attachment the
// platform has not confirmed, or a delivered marker without its platform
// message id.
func latestSpecProposalUndelivered(s daemonclient.IntakeSession) bool {
	for i := len(s.Messages) - 1; i >= 0; i-- {
		m := s.Messages[i]
		if m.Role != "assistant" {
			continue
		}
		tracked := false
		for _, att := range m.Attachments {
			if att.DeliveryState != "" {
				tracked = true
				break
			}
		}
		if !tracked {
			continue
		}
		for _, att := range m.Attachments {
			if att.DeliveryState != "delivered" || att.DeliveredMessageID == "" {
				return true
			}
		}
		return false
	}
	return false
}

// syncRemoteSpecWatch keeps the durable watch aligned with the session's
// Spec phase: a completed session with an active Spec phase is registered
// before any binding so a restart can still reach it; sessions still
// covered by the active intake listing are left alone and terminal Spec
// phases drop the watch. Sessions without a Spec phase never touch the
// table.
func (a *App) syncRemoteSpecWatch(ctx context.Context, node *daemonclient.Client, route config.Route, root string, s daemonclient.IntakeSession) error {
	if s.Origin == nil || s.SpecStatus == "" {
		return nil
	}
	if !remoteSpecActive(s.SpecStatus) {
		return a.Store.DeleteRemoteSpecWatch(ctx, s.ID)
	}
	if s.Status != "completed" {
		return nil
	}
	thread, err := a.Store.RemoteIntakeLocator(ctx, route.Bot, route.ChatID, root, false)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		thread = ""
	}
	return a.Store.UpsertRemoteSpecWatch(ctx, store.RemoteSpecWatch{
		SessionID: s.ID, NodeID: node.ID(), Bot: route.Bot, ChatID: route.ChatID,
		RootMessageID: root, ThreadID: thread, Repo: route.Repo,
		Requester: s.Origin.Requester, IssueKey: s.IssueKey,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	})
}

// syncRemoteSpecPrompts mirrors the daemon's Spec summary and question into
// the original topic. Each notice fires only when its content changed, the
// question is asked only while the daemon reports spec_status=question, and
// a question the latest assistant message already contains is never doubled.
func (a *App) syncRemoteSpecPrompts(ctx context.Context, route config.Route, root string, s daemonclient.IntakeSession) error {
	if s.Origin == nil {
		return nil
	}
	if s.SpecSummary != "" {
		if err := a.queueRemoteIntakeText(ctx, remoteSpecPromptKey(s.ID, "summary", s.SpecSummary), route.Bot, route.ChatID, root, "需求小结："+s.SpecSummary); err != nil {
			return err
		}
	}
	if s.SpecStatus == "question" && s.SpecQuestion != "" && !assistantMessageContains(s, s.SpecQuestion) {
		if err := a.queueRemoteIntakeText(ctx, remoteSpecPromptKey(s.ID, "question", s.SpecQuestion), route.Bot, route.ChatID, root, "需求追问："+s.SpecQuestion); err != nil {
			return err
		}
	}
	if !slices.Contains(s.Actions, "approve_issue_edit") || s.Revision <= 0 {
		return nil
	}
	edit := "确认修改 Issue 正文 " + strconv.FormatInt(s.Revision, 10)
	if assistantMessageContains(s, edit) {
		return nil
	}
	return a.queueRemoteIntakeText(ctx, remoteIntakeKey(s.ID, "spec-edit-confirm/"+strconv.FormatInt(s.Revision, 10)), route.Bot, route.ChatID, root, edit)
}

func assistantMessageContains(s daemonclient.IntakeSession, text string) bool {
	for i := len(s.Messages) - 1; i >= 0; i-- {
		if s.Messages[i].Role == "assistant" && strings.Contains(s.Messages[i].Text, text) {
			return true
		}
	}
	return false
}

// pollRemoteSpecWatches revisits every durable Spec watch the active intake
// listing did not already cover. GetIntake verifies the session still matches
// its topic; cancelled or admitted sessions and finished Spec phases drop
// the watch, so the original task conversation regains the topic.
func (a *App) pollRemoteSpecWatches(ctx context.Context, active map[string]bool) {
	watches, err := a.Store.RemoteSpecWatches(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("list remote spec watches", "phase", "飞书需求状态同步", "cause", store.RootReactionPersistenceCause(err))
		}
		return
	}
	for _, w := range watches {
		if ctx.Err() != nil {
			return
		}
		if active[w.SessionID] {
			continue
		}
		node := a.Routing[lowerRepo(w.Repo)]
		if node == nil || node.ID() != w.NodeID {
			continue
		}
		route, ok := a.Config.Route(w.Bot, w.ChatID)
		if !ok || !route.AllowIntake || !strings.EqualFold(route.Repo, w.Repo) || a.Routing[lowerRepo(route.Repo)] != node {
			continue
		}
		s, err := node.GetIntake(ctx, w.SessionID)
		if err != nil {
			if ctx.Err() == nil {
				a.logger().Warn("poll remote spec watch", "phase", "飞书需求状态同步", "cause", store.RootReactionPersistenceCause(err))
			}
			continue
		}
		requester := ""
		if s.Origin != nil {
			requester = s.Origin.Requester
		}
		if s.ID != w.SessionID || !remoteIntakeMatches(s, route, w.RootMessageID) ||
			!strings.EqualFold(s.IssueKey, w.IssueKey) || requester != w.Requester {
			_ = a.Store.DeleteRemoteSpecWatch(ctx, w.SessionID)
			continue
		}
		if s.Status == "cancelled" || s.Status == "admitted" || !remoteSpecActive(s.SpecStatus) {
			_ = a.Store.DeleteRemoteSpecWatch(ctx, w.SessionID)
			continue
		}
		if err := a.syncRemoteIntake(ctx, node, route, w.RootMessageID, s); err != nil && ctx.Err() == nil {
			a.logger().Warn("sync remote spec watch", "phase", "飞书需求状态同步", "cause", store.RootReactionPersistenceCause(err))
		}
	}
}
