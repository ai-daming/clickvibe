package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const remoteIntakeAttachmentLimit = 20 << 20

func remoteIntakeCutover(ctx context.Context, db *store.Store) (int64, error) {
	const key = "remote-intake/cutover"
	data, err := db.LoadAction(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		data = []byte(strconv.FormatInt(time.Now().UnixMilli(), 10))
		if err := db.SaveAction(ctx, key, data); err != nil {
			return 0, err
		}
	} else if err != nil {
		return 0, err
	}
	return strconv.ParseInt(string(data), 10, 64)
}

func (a *App) submitRemoteIntake(ctx context.Context, route config.Route, msg feishu.Message, root, thread string) error {
	if msg.SenderType == "app" || msg.SenderOpenID == "" {
		return nil
	}
	if root == "" && thread != "" {
		mapped, err := a.Store.RemoteIntakeLocator(ctx, route.Bot, route.ChatID, thread, true)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		root = mapped
		// Feishu topic groups include a ThreadID on the first message.
		// When neither a parent nor an earlier topic is known, its own
		// message ID is the reply target for a newly mentioned Intake.
		if root == "" && msg.ParentID == "" && msg.MentionedBot {
			root = msg.MessageID
		}
	}
	if root == "" {
		return nil
	}
	_, err := a.Store.IntakeByThread(ctx, route.Bot, route.ChatID, root, thread)
	if err == nil {
		return nil
	} // Old Intake is history after cutover.
	if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("legacy intake lookup: %w", err)
	}
	if !route.AllowIntake {
		return nil
	}
	initial := root == msg.MessageID && msg.ParentID == ""
	if initial && (!msg.MentionedBot || (a.intakeCutoverMS > 0 && (!msg.CreatedAt.IsZero() && msg.CreatedAt.UnixMilli() < a.intakeCutoverMS))) {
		return nil
	}
	node := a.Routing[lowerRepo(route.Repo)]
	if node == nil {
		return errors.New("intake route has no owning daemon")
	}
	origin := daemonclient.IntakeOrigin{Connector: "feishu:" + route.Bot, Conversation: route.ChatID + "/" + root, Requester: msg.SenderOpenID}
	session := daemonclient.IntakeSession{}
	if !initial {
		sessions, err := node.Intakes(ctx, origin.Connector, origin.Conversation, false)
		if err != nil {
			return fmt.Errorf("read current intake: %w", err)
		}
		if len(sessions) == 0 {
			return nil
		}
		if len(sessions) != 1 || !remoteIntakeMatches(sessions[0], route, root) {
			return errors.New("intake scope does not match source topic")
		}
		session = sessions[0]
		if session.Status == "cancelled" {
			return nil
		}
		if session.Status == "completed" && !remoteSpecActive(session.SpecStatus) {
			return nil
		}
		if err := a.reportRemoteIntakeDelivery(ctx, node, session); err != nil {
			return err
		}
	}
	return a.submitRemoteIntakeMessage(ctx, node, route, root, origin, session, msg, initial)
}

// submitRemoteIntakeMessage is the one submission pipeline shared by first
// contact, unbound follow-ups and bound Spec sessions: it reports the
// unsupported-format notice, uploads the message's materials, upgrades an
// exact command into a formal action the daemon currently offers, forwards
// the input and mirrors the resulting session back into the topic. Material
// bytes are uploaded up front and scoped by the topic origin (follow-ups
// use the session's original requester); create/submit payloads carry only
// material ids.
func (a *App) submitRemoteIntakeMessage(ctx context.Context, node *daemonclient.Client, route config.Route, root string, origin daemonclient.IntakeOrigin, s daemonclient.IntakeSession, msg feishu.Message, initial bool) error {
	if msg.Unsupported {
		return a.queueRemoteIntakeText(ctx, remoteIntakeKey("unsupported", msg.MessageID), route.Bot, route.ChatID, root, "暂时不支持这种消息格式，请用文字、截图或文件描述你的需求。")
	}
	materialOrigin := &origin
	createKey := ""
	if initial {
		createKey = msg.MessageID
	} else if s.Origin != nil {
		materialOrigin = s.Origin
	}
	attachments, phase, err := a.uploadRemoteIntakeMaterials(ctx, node, route, msg, materialOrigin, s.ID, createKey)
	switch {
	case errors.Is(err, feishu.ErrAttachmentTooLarge):
		return a.queueRemoteIntakeText(ctx, remoteIntakeKey("oversize", msg.MessageID), route.Bot, route.ChatID, root, "附件超过大小限制，请缩小后重新发送。")
	case err != nil:
		text := "附件" + materialPhaseLabel(phase) + "失败（" + remoteIntakeCauseLine(err.Error()) + "）。请缩小或重新发送该附件。"
		return a.queueRemoteIntakeText(ctx, remoteIntakeKey("material-failure/"+msg.MessageID, phase), route.Bot, route.ChatID, root, text)
	}
	if strings.TrimSpace(msg.Text) == "" && len(attachments) == 0 {
		return nil
	}
	input, consumed, err := a.remoteSpecOfficialInput(ctx, route, root, s, msg, attachments)
	if err != nil {
		return err
	}
	if !consumed {
		return nil
	}
	var session daemonclient.IntakeSession
	if initial {
		session, err = node.CreateIntake(ctx, route.Repo, &origin, input)
	} else {
		session, err = node.SubmitIntake(ctx, s.ID, input)
	}
	if err != nil {
		var apiError *daemonclient.Error
		if errors.As(err, &apiError) && (apiError.Status == http.StatusBadRequest || apiError.Status == http.StatusForbidden || apiError.Status == http.StatusConflict) {
			return a.queueRemoteIntakeText(ctx, remoteIntakeKey("rejected", msg.MessageID), route.Bot, route.ChatID, root, "需求未接受（"+apiError.Message+"）。请查看最近的范围和可用操作后继续。")
		}
		return fmt.Errorf("forward intake input: %w", err)
	}
	if err := a.Store.EnqueueMessageReceipt(ctx, route.Bot, route.ChatID, msg.MessageID); err != nil {
		return err
	}
	if initial {
		if err := a.queueRemoteIntakeText(ctx, remoteIntakeKey(session.ID, "opening"), route.Bot, route.ChatID, root, "收到！可以继续用文字、截图或文件补充需求。"); err != nil {
			return err
		}
	}
	return a.syncRemoteIntake(ctx, node, route, root, session)
}

// materialPhaseLabel renders the failed phase for the human-facing notice.
func materialPhaseLabel(phase string) string {
	if phase == "upload" {
		return "上传"
	}
	return "下载"
}

// uploadRemoteIntakeMaterials downloads every resource of msg and uploads
// its original bytes to the Daemon exactly once, per item, before the input
// is forwarded. Each item uses a stable operation key derived from the bot,
// the message id and the resource key, so a re-handled message reconciles by
// operation lookup instead of re-sending bytes. The first message of a topic
// uploads standalone with create_key = its own message id; follow-ups upload
// into the existing session under the session's original origin. The
// returned attachments carry only id/name/content_type — bytes never ride
// the intake payloads. phase is "download" or "upload" so failures are
// reported at the exact step that failed.
func (a *App) uploadRemoteIntakeMaterials(ctx context.Context, node *daemonclient.Client, route config.Route, msg feishu.Message, origin *daemonclient.IntakeOrigin, sessionID, createKey string) ([]daemonclient.IntakeAttachment, string, error) {
	if len(msg.Resources) == 0 {
		return nil, "", nil
	}
	client := a.Bots[route.Bot]
	if client == nil {
		return nil, "download", errors.New("intake attachment bot unavailable")
	}
	dir, err := os.MkdirTemp("", "clickvibe-feishu-intake-")
	if err != nil {
		return nil, "download", errors.New("create private attachment directory")
	}
	defer os.RemoveAll(dir)
	remaining := int64(remoteIntakeAttachmentLimit)
	if configLimit := int64(a.Config.MaxAttachmentMB) << 20; configLimit > 0 && configLimit < remaining {
		remaining = configLimit
	}
	var result []daemonclient.IntakeAttachment
	for _, resource := range msg.Resources {
		if remaining <= 0 {
			return nil, "download", feishu.ErrAttachmentTooLarge
		}
		att, err := client.Download(ctx, msg.MessageID, resource, dir, remaining)
		if err != nil {
			return nil, "download", err
		}
		b, err := os.ReadFile(att.Path)
		if err != nil {
			return nil, "download", errors.New("read downloaded intake attachment")
		}
		if int64(len(b)) > remaining {
			return nil, "download", feishu.ErrAttachmentTooLarge
		}
		remaining -= int64(len(b))
		// safeFilename prefixes a 12-hex digest for on-disk uniqueness; the
		// Daemon records the display name without that disk prefix.
		displayName := att.Name
		if len(displayName) > 13 && displayName[12] == '-' {
			displayName = displayName[13:]
		}
		contentType := att.ContentType
		if contentType == "" {
			contentType = http.DetectContentType(b)
		}
		operation := route.Bot + ":" + msg.MessageID + ":" + resource.Key
		var view daemonclient.MaterialView
		if createKey != "" {
			view, err = node.UploadIntakeMaterial(ctx, origin, route.Repo, createKey, operation, displayName, contentType, b)
		} else {
			view, err = node.UploadSessionMaterial(ctx, sessionID, origin, operation, displayName, contentType, b)
		}
		if err != nil {
			return nil, "upload", err
		}
		result = append(result, daemonclient.IntakeAttachment{ID: view.ID, Name: displayName, ContentType: contentType})
	}
	return result, "", nil
}

func remoteIntakeKey(session, id string) string {
	return store.RemoteIntakeReplyPrefix + fmt.Sprintf("%x", sha256.Sum256([]byte(session+"\x00"+id)))
}

// remoteIntakeParentEvidence forwards the Feishu parent id as platform-side
// quote evidence for the Daemon. An ordinary thread reply answers the routed
// topic root itself, so a parent equal to the routed root is normalized to
// empty: the topic root must never be misread as quoting an earlier message.
// Only a distinct quote target travels as evidence, which lets the Daemon
// tell a reply to the freshly delivered scope apart from a quote of an old
// message. Feishu events without a parent stay free of invented evidence.
func remoteIntakeParentEvidence(parent, root string) string {
	if parent == root {
		return ""
	}
	return parent
}
func remoteIntakeMatches(s daemonclient.IntakeSession, route config.Route, root string) bool {
	return s.ID != "" && s.Origin != nil && s.Origin.Connector == "feishu:"+route.Bot && s.Origin.Conversation == route.ChatID+"/"+root && strings.EqualFold(s.Repo, route.Repo)
}
func (a *App) queueRemoteIntakeText(ctx context.Context, key, bot, chat, root, text string) error {
	p, err := json.Marshal(store.OutboundPayload{Text: text, ReplyTo: root})
	if err != nil {
		return err
	}
	_, err = a.Store.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: bot, ChatID: chat, RootMessageID: root, Payload: p})
	return err
}

func (a *App) runRemoteIntake(drain, op context.Context) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for drain.Err() == nil {
		a.pollRemoteIntake(op)
		select {
		case <-drain.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}
func (a *App) pollRemoteIntake(ctx context.Context) {
	seen := map[string]bool{}
	active := map[string]bool{}
	for _, route := range a.Config.Routes {
		node := a.Routing[lowerRepo(route.Repo)]
		if node == nil || !route.AllowIntake {
			continue
		}
		connector := "feishu:" + route.Bot
		key := node.ID() + "\x00" + connector
		if seen[key] {
			continue
		}
		seen[key] = true
		sessions, err := node.Intakes(ctx, connector, "", true)
		if err != nil {
			if ctx.Err() == nil {
				a.logger().Warn("poll intake", "phase", "飞书需求状态同步", "cause", store.RootReactionPersistenceCause(err))
			}
			continue
		}
		for _, s := range sessions {
			if s.Origin == nil || s.Origin.Connector != connector {
				continue
			}
			chat, root, ok := strings.Cut(s.Origin.Conversation, "/")
			if !ok || chat == "" || root == "" || strings.Contains(root, "/") {
				continue
			}
			target, ok := a.Config.Route(route.Bot, chat)
			if !ok || !remoteIntakeMatches(s, target, root) || a.Routing[lowerRepo(target.Repo)] != node {
				continue
			}
			if err := a.syncRemoteIntake(ctx, node, target, root, s); err != nil && ctx.Err() == nil {
				a.logger().Warn("sync intake", "phase", "飞书需求状态同步", "cause", store.RootReactionPersistenceCause(err))
			}
			active[s.ID] = true
		}
	}
	a.pollRemoteSpecWatches(ctx, active)
	a.flushRemoteArtifactReceipts(ctx)
}

func (a *App) syncRemoteIntake(ctx context.Context, node *daemonclient.Client, route config.Route, root string, s daemonclient.IntakeSession) error {
	if !remoteIntakeMatches(s, route, root) {
		return errors.New("intake response does not match source topic")
	}
	for _, m := range s.Messages {
		if m.Role != "assistant" || m.ID == "" || strings.TrimSpace(m.Text) == "" {
			continue
		}
		if m.ID == s.DeliveryID && !feishu.FitsPlainOutgoingBudget(m.Text) {
			return errors.New("intake approval prompt exceeds Feishu delivery budget")
		}
		if err := a.queueRemoteIntakeText(ctx, remoteIntakeKey(s.ID, m.ID), route.Bot, route.ChatID, root, m.Text); err != nil {
			return err
		}
	}
	if err := a.enqueueRemoteIntakeArtifacts(ctx, node, route, root, s); err != nil {
		return err
	}
	if err := a.syncRemoteSpecWatch(ctx, node, route, root, s); err != nil {
		return fmt.Errorf("remote spec watch: %w", err)
	}
	if err := a.syncRemoteSpecPrompts(ctx, route, root, s); err != nil {
		return fmt.Errorf("remote spec prompt: %w", err)
	}
	if err := a.reportRemoteIntakeDelivery(ctx, node, s); err != nil {
		return err
	}
	switch s.Status {
	case "retrying", "paused", "write_unknown":
		note := remoteIntakeStatusNote(s)
		if s.Error != "" {
			note += " " + remoteIntakeCauseLine(s.Error)
		}
		return a.queueRemoteIntakeText(ctx, remoteIntakeKey(s.ID, "status/"+s.Status+"/"+strconv.FormatInt(s.Revision, 10)), route.Bot, route.ChatID, root, note)
	case "completed":
		specBoundKey := ""
		if s.SpecStatus != "" {
			specBoundKey = "remote-spec/bound/" + s.ID
			if _, err := a.Store.LoadAction(ctx, specBoundKey); err == nil {
				return nil
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		repo, number, ok := strings.Cut(s.IssueKey, "#")
		n, err := strconv.Atoi(number)
		if !ok || err != nil || n < 1 || !strings.EqualFold(repo, route.Repo) {
			return errors.New("completed intake issue does not match source repository")
		}
		issueURL := "https://github.com/" + repo + "/issues/" + strconv.Itoa(n)
		text := "需求已关联 Issue：" + issueURL
		if s.CreateOnly {
			text = "需求已建单，尚未启动执行：" + issueURL
		}
		data, err := json.Marshal(store.OutboundPayload{Text: text, ReplyTo: root})
		if err != nil {
			return err
		}
		thread, err := a.Store.RemoteIntakeLocator(ctx, route.Bot, route.ChatID, root, false)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		b := store.Binding{IssueKey: s.IssueKey, DaemonNodeID: node.ID(), Bot: route.Bot, ChatID: route.ChatID, RootMessageID: root, ThreadID: thread, RequesterOpenID: s.Origin.Requester}
		item := store.Outbox{Key: remoteIntakeKey(s.ID, "result"), Bot: route.Bot, ChatID: route.ChatID, RootMessageID: root, IssueKey: s.IssueKey, Payload: data}
		if err := a.Store.BindRemoteIntake(ctx, b, item); err != nil {
			if s.IssueReused && errors.Is(err, store.ErrConflict) {
				return a.reportRemoteIntakeBindingConflict(ctx, node, s, b, err)
			}
			return err
		}
		_, err = node.SubmitIntake(ctx, s.ID, daemonclient.IntakeInput{ID: remoteIntakeKey(s.ID, "bound"), Kind: "bound", Actor: s.Origin.Requester})
		if err != nil {
			return err
		}
		if specBoundKey != "" {
			if err := a.Store.SaveAction(ctx, specBoundKey, []byte(strconv.FormatInt(s.Revision, 10))); err != nil {
				return fmt.Errorf("mark remote spec bound: %w", err)
			}
		}
		return nil
	}
	return nil
}

// enqueueRemoteIntakeArtifacts queues one independent outbox row per
// assistant attachment (issue #506), even when its message has no text.
// Rows carry only artifact metadata — bytes are read from the daemon at
// dispatch time. Items the Daemon already reports delivered are never
// re-sent; unknown items are only verified upstream and never re-enqueued.
func (a *App) enqueueRemoteIntakeArtifacts(ctx context.Context, node *daemonclient.Client, route config.Route, root string, s daemonclient.IntakeSession) error {
	if s.Origin == nil {
		return nil
	}
	for _, m := range s.Messages {
		if m.Role != "assistant" {
			continue
		}
		for _, att := range m.Attachments {
			if att.ID == "" || att.DeliveryState == "delivered" || att.DeliveryState == "unknown" {
				continue
			}
			payload, err := json.Marshal(store.OutboundPayload{
				ReplyTo: root,
				RemoteArtifact: &store.RemoteArtifact{
					SessionID: s.ID, NodeID: node.ID(), Repo: s.Repo,
					Requester: s.Origin.Requester, ID: att.ID, Name: att.Name, ContentType: att.ContentType,
				},
			})
			if err != nil {
				return err
			}
			if _, err := a.Store.EnqueueOutbox(ctx, store.Outbox{Key: remoteIntakeKey(s.ID, "artifact/"+att.ID), Bot: route.Bot, ChatID: route.ChatID, RootMessageID: root, Payload: payload}); err != nil {
				return err
			}
		}
	}
	return nil
}

// Only a verified issue-to-topic conflict can reopen an approved reuse. A
// missing lookup result or same-topic metadata conflict is not sufficient.
func (a *App) reportRemoteIntakeBindingConflict(ctx context.Context, node *daemonclient.Client, s daemonclient.IntakeSession, wanted store.Binding, bindErr error) error {
	bound, err := a.Store.BindingByIssue(ctx, wanted.IssueKey)
	if errors.Is(err, store.ErrNotFound) {
		return bindErr
	}
	if err != nil {
		return fmt.Errorf("verify existing Issue topic: %w", err)
	}
	if bound.Bot == wanted.Bot && bound.ChatID == wanted.ChatID && (bound.RootMessageID == "" || bound.RootMessageID == wanted.RootMessageID) {
		return bindErr
	}
	_, err = node.SubmitIntake(ctx, s.ID, daemonclient.IntakeInput{
		ID:       remoteIntakeKey(s.ID, "binding-conflict/"+s.IssueKey+"/"+strconv.FormatInt(s.Revision, 10)),
		Kind:     "binding_conflict",
		Actor:    s.Origin.Requester,
		Revision: s.Revision,
	})
	return err
}

func (a *App) reportRemoteIntakeDelivery(ctx context.Context, node *daemonclient.Client, s daemonclient.IntakeSession) error {
	if s.DeliveryID == "" || s.Origin == nil {
		return nil
	}
	item, err := a.Store.OutboxItem(ctx, remoteIntakeKey(s.ID, s.DeliveryID))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if item.Status != store.OutboxSent || strings.TrimSpace(item.MessageID) == "" {
		return nil
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		return err
	}
	if payload.RemoteIntakeSentAt <= 0 {
		return nil
	}
	chat, root, ok := strings.Cut(s.Origin.Conversation, "/")
	if !ok || item.ChatID != chat || s.Origin.Connector != "feishu:"+item.Bot || item.RootMessageID != root || payload.ReplyTo != root {
		return errors.New("intake delivery receipt scope mismatch")
	}
	for _, m := range s.Messages {
		if m.ID == s.DeliveryID && m.Role == "assistant" && m.Text == payload.Text {
			_, err = node.SubmitIntake(ctx, s.ID, daemonclient.IntakeInput{ID: remoteIntakeKey(s.ID, "delivered/"+s.DeliveryID), Kind: "delivered", Actor: s.Origin.Requester, DeliveryID: s.DeliveryID, DeliveredMessageID: item.MessageID, SentAt: payload.RemoteIntakeSentAt})
			return err
		}
	}
	return errors.New("intake delivery receipt does not match the prompt")
}

// remoteIntakeStatusNote renders the user-facing notice for a stuck intake
// session. It offers only actions the Daemon reports as valid for the current
// state: write_unknown asks for administrator verification only — no user
// reply can authorize a replay of an effect with unknown outcome — and
// retrying promises nothing beyond the Daemon's scheduled safe retry.
func remoteIntakeStatusNote(s daemonclient.IntakeSession) string {
	switch s.Status {
	case "retrying":
		return "遇到临时故障，稍后自动重试。"
	case "paused":
		if slices.Contains(s.Actions, "resume") {
			return "处理已暂停，故障修复后可回复「继续处理」。"
		}
		return "处理已暂停。"
	case "write_unknown":
		return "请联系管理员核对，避免重复写入。"
	}
	return ""
}

// remoteIntakeCauseBudget bounds a daemon-supplied diagnostic line before it
// is embedded into a Feishu notice.
const remoteIntakeCauseBudget = 240

// remoteIntakeCauseLine keeps the actual failure phase and diagnostic the
// Daemon stored on the session readable at the Bridge boundary. The Daemon
// already redacts and bounds session errors, but the Bridge defends against
// an unsanitized value anyway: control and format runes become spaces,
// credential patterns are redacted, and the result folds into one bounded
// line. A remote cause like "TLS handshake timeout" therefore survives
// verbatim; the local persistence classifier (RootReactionPersistenceCause)
// would wrongly degrade any daemon text to "unknown persistence failure".
func remoteIntakeCauseLine(text string) string {
	flat := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, text)
	return bridge.SanitizeSummary(flat, remoteIntakeCauseBudget)
}
