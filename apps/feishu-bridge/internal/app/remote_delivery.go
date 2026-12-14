package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// remoteIntakeNoticePrefix keeps one-shot failure/unknown notices outside
// the remote-intake takeover namespace: a failed notice row parks through
// the generic path and never queues another notice (no recursion).
const remoteIntakeNoticePrefix = "remote-intake-note:"

// remoteArtifactRetryDelay separates the single automatic retry of a
// daemon-confirmed failed artifact from its original failure.
const remoteArtifactRetryDelay = 30 * time.Second

// remoteArtifactDeliveryPending is the Daemon's pre-receipt mirror state
// for an artifact whose transport receipt has not arrived yet.
const remoteArtifactDeliveryPending = "pending"

// remoteIntakeNow is the retry clock; tests replace it to make the delay
// deterministic.
var remoteIntakeNow = func() time.Time { return time.Now() }

// deliverRemoteIntake delivers one non-root remote-intake outbox row: plain
// assistant text or a per-item artifact reply. Every row crosses exactly one
// atomically journaled dispatch gate before its single Feishu POST; a
// restarted or interrupted process settles the ambiguous outcome by
// read-only verification and never re-sends. Definite refusals and known
// failures land failed, unprovable outcomes unknown — both terminal, so a
// stuck item can neither starve the loop nor duplicate text.
func (a *App) deliverRemoteIntake(ctx context.Context, item store.Outbox, client *feishu.Client, route config.Route, p *store.OutboundPayload) {
	root := p.ReplyTo
	if root == "" || root != item.RootMessageID {
		a.logger().Error("remote intake reply has no matching topic root; left pending", "key", item.Key)
		return
	}
	ra := p.RemoteArtifact
	node := a.remoteIntakeNode(route, ra)
	if ra != nil && node == nil {
		a.logger().Error("remote artifact row does not match its daemon or repository; left pending", "key", item.Key)
		return
	}
	if !item.FirstAttemptAt.IsZero() || p.RemoteArtifactKind != "" {
		a.reconcileRemoteIntakeRow(ctx, item, route, client, p)
		return
	}
	kind, value := "text", p.Text
	if ra != nil {
		origin := &daemonclient.IntakeOrigin{Connector: "feishu:" + route.Bot, Conversation: route.ChatID + "/" + root, Requester: ra.Requester}
		data, err := node.ReadIntakeMaterialContent(ctx, ra.SessionID, origin, ra.ID, remoteIntakeAttachmentLimit)
		if err != nil {
			a.settleRemoteIntakeFailure(ctx, item, route, node, ra, "下载", err)
			return
		}
		uploaded, resource, err := client.UploadArtifact(ctx, ra.Name, ra.ContentType, data)
		if err != nil {
			a.settleRemoteIntakeFailure(ctx, item, route, node, ra, "上传", err)
			return
		}
		kind, value = uploaded, resource
	}
	beforeDispatch := func(_ context.Context) error {
		ok, err := a.Store.ClaimRemoteArtifactDispatch(ctx, item.Key, kind, value)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("remote intake dispatch already claimed")
		}
		return nil
	}
	sent, err := client.ReplyArtifact(ctx, root, item.Key, kind, value, beforeDispatch)
	if err != nil {
		if errors.Is(err, feishu.ErrArtifactRejected) {
			a.settleRemoteIntakeFailure(ctx, item, route, node, ra, "发送", err)
			return
		}
		// Ambiguous outcome: settle by read-only verification against the
		// just-written journal, never a replay.
		journaled, jp := a.journaledRemoteIntakeRow(ctx, item, p)
		if found, verified, verr := a.verifyRemoteIntakeRow(ctx, journaled, route, client, jp); verr == nil && found {
			sent = verified
		} else {
			a.settleRemoteIntakeUnknown(ctx, item, route, node, ra, err.Error())
			return
		}
	}
	a.completeRemoteIntakeRow(ctx, item, route, node, ra, sent)
}

// journaledRemoteIntakeRow re-reads the row the dispatch gate just wrote so
// verification queries the claimed kind/resource instead of the stale
// pre-dispatch payload; on any read failure it falls back to the originals.
func (a *App) journaledRemoteIntakeRow(ctx context.Context, item store.Outbox, p *store.OutboundPayload) (store.Outbox, *store.OutboundPayload) {
	fresh, err := a.Store.OutboxItem(ctx, item.Key)
	if err != nil {
		return item, p
	}
	var fp store.OutboundPayload
	if json.Unmarshal(fresh.Payload, &fp) != nil {
		return item, p
	}
	return fresh, &fp
}

// remoteIntakeNode resolves the owning daemon client for an artifact row.
func (a *App) remoteIntakeNode(route config.Route, ra *store.RemoteArtifact) *daemonclient.Client {
	if ra == nil {
		return nil
	}
	node := a.Routing[lowerRepo(route.Repo)]
	if node == nil || node.ID() != ra.NodeID || !strings.EqualFold(route.Repo, ra.Repo) {
		return nil
	}
	return node
}

// reconcileRemoteIntakeRow settles a claimed row whose outcome this process
// does not know (restart, lost response, old first attempt without journal).
// Read-only verification is the only path to delivered; without unique
// evidence the row parks unknown once.
func (a *App) reconcileRemoteIntakeRow(ctx context.Context, item store.Outbox, route config.Route, client *feishu.Client, p *store.OutboundPayload) {
	found, sent, err := a.verifyRemoteIntakeRow(ctx, item, route, client, p)
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("remote intake verification read failed; kept pending", "key", item.Key, "cause", err.Error())
		}
		return
	}
	if !found {
		a.settleRemoteIntakeUnknown(ctx, item, route, a.remoteIntakeNode(route, p.RemoteArtifact), p.RemoteArtifact, "发送结果未确认")
		return
	}
	a.completeRemoteIntakeRow(ctx, item, route, a.remoteIntakeNode(route, p.RemoteArtifact), p.RemoteArtifact, sent)
}

// verifyRemoteIntakeRow read-only checks whether the claimed dispatch
// actually landed. Only a unique, exact match counts as evidence. A claim
// without a journal cannot be verified for an artifact; a legacy text claim
// falls back to the payload text.
func (a *App) verifyRemoteIntakeRow(ctx context.Context, item store.Outbox, route config.Route, client *feishu.Client, p *store.OutboundPayload) (bool, feishu.SentMessage, error) {
	kind, value := p.RemoteArtifactKind, p.RemoteArtifactResource
	if kind == "" {
		if p.RemoteArtifact != nil {
			return false, feishu.SentMessage{}, nil
		}
		kind, value = "text", p.Text
	}
	since := item.FirstAttemptAt
	if since.IsZero() {
		since = item.CreatedAt
	}
	sent, found, err := client.FindArtifactReply(ctx, route.ChatID, item.RootMessageID, item.ThreadID, kind, value, since.UnixMilli())
	return found, sent, err
}

func (a *App) completeRemoteIntakeRow(ctx context.Context, item store.Outbox, route config.Route, node *daemonclient.Client, ra *store.RemoteArtifact, sent feishu.SentMessage) {
	receipt := ""
	if ra != nil {
		receipt = store.RemoteArtifactDelivered
	}
	if err := a.Store.CompleteRemoteIntakeArtifactReply(ctx, item.Key, sent.MessageID, sent.ThreadID, sent.SentAtMS, receipt); err != nil && ctx.Err() == nil {
		a.logger().Error("complete remote intake reply failed", "key", item.Key, "cause", store.RootReactionPersistenceCause(err))
		return
	}
	if ra != nil {
		a.reportRemoteArtifactReceipt(ctx, node, ra, store.RemoteArtifactDelivered, sent.MessageID, item.Key)
	}
}

// settleRemoteIntakeFailure records a definitely refused or known-unsent
// row as failed, tells the requester once in the original topic and reports
// the receipt.
func (a *App) settleRemoteIntakeFailure(ctx context.Context, item store.Outbox, route config.Route, node *daemonclient.Client, ra *store.RemoteArtifact, phase string, cause error) {
	if err := a.Store.FailRemoteArtifact(ctx, item.Key, store.RemoteArtifactFailed); err != nil && ctx.Err() == nil {
		a.logger().Error("fail remote intake row failed", "key", item.Key, "cause", store.RootReactionPersistenceCause(err))
		return
	}
	if ra != nil {
		a.notifyRemoteIntakeItem(ctx, item, route, phase+"失败（"+remoteIntakeCauseLine(cause.Error())+"）。系统将自动重试一次，若仍失败请联系管理员。")
	} else {
		a.notifyRemoteIntakeItem(ctx, item, route, phase+"失败（"+remoteIntakeCauseLine(cause.Error())+"）。请联系管理员核实。")
	}
	if ra != nil {
		a.reportRemoteArtifactReceipt(ctx, node, ra, store.RemoteArtifactFailed, "", item.Key)
	}
}

// settleRemoteIntakeUnknown records an outcome read-only verification could
// not prove as terminal unknown, with one bounded notice and receipt.
func (a *App) settleRemoteIntakeUnknown(ctx context.Context, item store.Outbox, route config.Route, node *daemonclient.Client, ra *store.RemoteArtifact, cause string) {
	if err := a.Store.FailRemoteArtifact(ctx, item.Key, store.RemoteArtifactUnknown); err != nil && ctx.Err() == nil {
		a.logger().Error("park remote intake row failed", "key", item.Key, "cause", store.RootReactionPersistenceCause(err))
		return
	}
	a.notifyRemoteIntakeItem(ctx, item, route, "发送结果未确认（"+remoteIntakeCauseLine(cause)+"）。请联系管理员核对，避免重复发送。")
	if ra != nil {
		a.reportRemoteArtifactReceipt(ctx, node, ra, store.RemoteArtifactUnknown, "", item.Key)
	}
}

// notifyRemoteIntakeItem queues exactly one notice row in the original
// topic. Notice rows carry no recursion: their own failure parks silently.
func (a *App) notifyRemoteIntakeItem(ctx context.Context, item store.Outbox, route config.Route, text string) {
	key := remoteIntakeNoticePrefix + fmt.Sprintf("%x", sha256.Sum256([]byte(item.Key)))
	payload, err := json.Marshal(store.OutboundPayload{Text: text, ReplyTo: item.RootMessageID, RemoteIntakeNotice: true})
	if err != nil {
		return
	}
	if _, err := a.Store.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: route.Bot, ChatID: route.ChatID, RootMessageID: item.RootMessageID, Payload: payload}); err != nil && ctx.Err() == nil {
		a.logger().Warn("queue remote intake notice", "key", key, "cause", store.RootReactionPersistenceCause(err))
	}
}

// reportRemoteArtifactReceipt submits the per-item transport receipt to the
// Daemon. The stable id carries the state, so a replay after restart is
// deduplicated upstream; a failed submit keeps the durable marker unreported
// for the flush loop, which never touches Feishu.
func (a *App) reportRemoteArtifactReceipt(ctx context.Context, node *daemonclient.Client, ra *store.RemoteArtifact, state, messageID, rowKey string) {
	if node == nil || ra == nil {
		return
	}
	input := daemonclient.IntakeInput{
		ID: rowKey + "/receipt/" + state, Kind: "artifact_receipt",
		ArtifactID: ra.ID, DeliveryState: state, DeliveredMessageID: messageID, Actor: ra.Requester,
	}
	if _, err := node.SubmitIntake(ctx, ra.SessionID, input); err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("artifact receipt submit failed; kept for later report", "key", rowKey, "artifact", ra.ID, "state", state, "cause", err.Error())
		}
		return
	}
	if err := a.Store.MarkRemoteArtifactReceiptReported(ctx, rowKey); err != nil && ctx.Err() == nil {
		a.logger().Warn("artifact receipt reported flag failed", "key", rowKey, "cause", store.RootReactionPersistenceCause(err))
	}
}

// flushRemoteArtifactReceipts re-reports durable per-item receipts that
// could not reach the Daemon earlier (restart, submit outage), then re-arms
// daemon-confirmed failed artifacts for their single delayed retry. An
// uncertain submit outcome is first reconciled against the session read;
// Feishu is only ever called through the outbox loop.
func (a *App) flushRemoteArtifactReceipts(ctx context.Context) {
	items, err := a.Store.ListRemoteArtifactReceipts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("list remote artifact receipts", "cause", store.RootReactionPersistenceCause(err))
		}
		return
	}
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		var p store.OutboundPayload
		if json.Unmarshal(item.Payload, &p) != nil || p.RemoteArtifact == nil || p.RemoteArtifactReceipt == "" {
			continue
		}
		node := a.Nodes[p.RemoteArtifact.NodeID]
		if node == nil {
			continue
		}
		switch a.reconcileRemoteArtifactReceipt(ctx, node, &item, &p) {
		case receiptMirrored:
			if err := a.Store.MarkRemoteArtifactReceiptReported(ctx, item.Key); err != nil && ctx.Err() == nil {
				a.logger().Warn("artifact receipt reported flag failed", "key", item.Key, "cause", store.RootReactionPersistenceCause(err))
			}
		case receiptMissing:
			a.reportRemoteArtifactReceipt(ctx, node, p.RemoteArtifact, p.RemoteArtifactReceipt, item.MessageID, item.Key)
		}
	}
	a.retryFailedRemoteArtifacts(ctx)
}

// receiptMirror is what a session read proves about one row's receipt:
// mirrored states are marked reported, only a confirmed missing state is
// re-reported; read failures, missing sessions or artifacts and conflicts
// never write, so an older failure can never overwrite a newer success.
type receiptMirror int

const (
	receiptAbsent receiptMirror = iota
	receiptMirrored
	receiptMissing
	receiptConflict
)

// reconcileRemoteArtifactReceipt reads the owning session once and reports
// how the Daemon's mirror relates to this row's durable receipt.
func (a *App) reconcileRemoteArtifactReceipt(ctx context.Context, node *daemonclient.Client, item *store.Outbox, p *store.OutboundPayload) receiptMirror {
	ra := p.RemoteArtifact
	sessions, err := node.Intakes(ctx, "feishu:"+item.Bot, item.ChatID+"/"+item.RootMessageID, false)
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("artifact receipt reconciliation read failed; kept unreported", "key", item.Key, "cause", err.Error())
		}
		return receiptAbsent
	}
	att := a.matchRemoteArtifactAttachment(node, sessions, item.Bot, item.ChatID, item.RootMessageID, ra)
	if att == nil {
		return receiptAbsent
	}
	if att.DeliveryState == "" || att.DeliveryState == remoteArtifactDeliveryPending {
		return receiptMissing
	}
	if att.DeliveryState != p.RemoteArtifactReceipt {
		if att.DeliveryState == store.RemoteArtifactFailed && p.RemoteArtifactRetries == 1 &&
			(p.RemoteArtifactReceipt == store.RemoteArtifactDelivered || p.RemoteArtifactReceipt == store.RemoteArtifactUnknown) {
			return receiptMissing
		}
		if ctx.Err() == nil {
			a.logger().Warn("artifact receipt conflict; kept unreported", "key", item.Key, "artifact", ra.ID, "local", p.RemoteArtifactReceipt, "remote", att.DeliveryState)
		}
		return receiptConflict
	}
	if att.DeliveryState == store.RemoteArtifactDelivered && att.DeliveredMessageID != item.MessageID {
		if ctx.Err() == nil {
			a.logger().Warn("artifact delivered id conflict; kept unreported", "key", item.Key, "artifact", ra.ID)
		}
		return receiptConflict
	}
	return receiptMirrored
}

// matchRemoteArtifactAttachment resolves the bridge's own route for the
// row's topic, verifies the candidate node owns that repository and the
// session, requester, repository and an assistant message carry the
// artifact, and returns the mirrored attachment; any mismatch yields nil,
// so the intake list filter alone never satisfies a check.
func (a *App) matchRemoteArtifactAttachment(node *daemonclient.Client, sessions []daemonclient.IntakeSession, bot, chat, root string, ra *store.RemoteArtifact) *daemonclient.IntakeAttachment {
	if node == nil || ra == nil {
		return nil
	}
	route, ok := a.Config.Route(bot, chat)
	if !ok || !route.AllowIntake || a.Routing[lowerRepo(route.Repo)] != node || node.ID() != ra.NodeID {
		return nil
	}
	for i := range sessions {
		s := &sessions[i]
		if s.ID != ra.SessionID || s.Origin == nil || s.Origin.Requester != ra.Requester ||
			!strings.EqualFold(s.Repo, ra.Repo) || !remoteIntakeMatches(*s, route, root) {
			continue
		}
		for j := range s.Messages {
			m := &s.Messages[j]
			if m.Role != "assistant" {
				continue
			}
			for k := range m.Attachments {
				if m.Attachments[k].ID == ra.ID {
					return &m.Attachments[k]
				}
			}
		}
	}
	return nil
}

// retryFailedRemoteArtifacts re-arms each daemon-confirmed failed artifact
// row once, after the retry delay, for exactly one automatic resend through
// the ordinary outbox loop; the persisted retry count stops every later
// round, including after a restart.
func (a *App) retryFailedRemoteArtifacts(ctx context.Context) {
	items, err := a.Store.ListRetryableFailedRemoteArtifacts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("list retryable failed remote artifacts", "cause", store.RootReactionPersistenceCause(err))
		}
		return
	}
	now := remoteIntakeNow().UnixMilli()
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		var p store.OutboundPayload
		if json.Unmarshal(item.Payload, &p) != nil || p.RemoteArtifact == nil || p.RemoteArtifactReceipt != store.RemoteArtifactFailed {
			continue
		}
		if p.RemoteArtifactRetryNotBeforeMS == 0 {
			if err := a.Store.ScheduleRemoteArtifactRetry(ctx, item.Key, now+remoteArtifactRetryDelay.Milliseconds()); err != nil && ctx.Err() == nil {
				a.logger().Warn("schedule remote artifact retry", "key", item.Key, "cause", store.RootReactionPersistenceCause(err))
			}
			continue
		}
		if now < p.RemoteArtifactRetryNotBeforeMS || !a.daemonConfirmsArtifactFailed(ctx, item.Bot, item.ChatID, item.RootMessageID, p.RemoteArtifact) {
			continue
		}
		armed, err := a.Store.RetryFailedRemoteArtifact(ctx, item.Key)
		if err != nil && ctx.Err() == nil {
			a.logger().Warn("re-arm remote artifact retry", "key", item.Key, "cause", store.RootReactionPersistenceCause(err))
		}
		if armed && ctx.Err() == nil {
			a.logger().Info("re-armed confirmed failed remote artifact for its single retry", "key", item.Key, "artifact", p.RemoteArtifact.ID)
		}
	}
}

// daemonConfirmsArtifactFailed reports whether the owning daemon session,
// matched on bot, topic, repository, requester and the artifact itself,
// mirrors the artifact's transport failure.
func (a *App) daemonConfirmsArtifactFailed(ctx context.Context, bot, chat, root string, ra *store.RemoteArtifact) bool {
	node := a.Nodes[ra.NodeID]
	if node == nil {
		return false
	}
	sessions, err := node.Intakes(ctx, "feishu:"+bot, chat+"/"+root, false)
	if err != nil {
		return false
	}
	att := a.matchRemoteArtifactAttachment(node, sessions, bot, chat, root, ra)
	return att != nil && att.DeliveryState == store.RemoteArtifactFailed
}
