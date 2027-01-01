package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// mentionRe matches the @-mention placeholders Feishu embeds in text content.
var mentionRe = regexp.MustCompile(`@_user_\d+`)

const (
	fsEventBase       = "im.message.receive_v1"
	fsQueueSize       = 256
	fsMaxContentRunes = 8000
	fsSegBudget       = 1100 // reply budget reserved for the draft header/confirmation lines (covers very long titles)
)

// fsChatType distinguishes p2p (one bound conversation per chat) from group
// (one conversation per topic root and sender).
const (
	fsChatP2P  = "p2p"
	fsChatGrp  = "group"
	fsUserPre  = "user"
	fsIDPre    = "feishu:"
	fsDedupMid = "mid:"
	// fsDedupOut prefixes the persisted intent of one already-attempted
	// outbound topic reply chunk. Feishu only honours the dedup uuid for
	// one hour, while a terminal re-check or a repeated state callback may
	// re-emit the same stable RequestID long after that window: the
	// persisted record is what keeps the topic free of duplicate replies.
	fsDedupOut = "out:"
)

// fsEvent mirrors the strict subset of the Feishu event/v2 envelope this
// package consumes. Unknown fields are ignored.
type fsEvent struct {
	Schema    string `json:"schema"`
	Type      string `json:"type"` // url_verification
	Challenge string `json:"challenge"`
	Token     string `json:"token"`
	Header    *struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
		Token     string `json:"token"`
		TenantKey string `json:"tenant_key"`
	} `json:"header"`
	Event *struct {
		Sender *struct {
			SenderID *struct {
				OpenID string `json:"open_id"`
			} `json:"sender_id"`
			SenderType string `json:"sender_type"`
		} `json:"sender"`
		Message *struct {
			MessageID   string `json:"message_id"`
			RootID      string `json:"root_id"`
			ParentID    string `json:"parent_id"`
			ChatID      string `json:"chat_id"`
			ChatType    string `json:"chat_type"`
			MessageType string `json:"message_type"`
			Content     string `json:"content"`
		} `json:"message"`
	} `json:"event"`
}

// fsIdentity is the isolated engine user for one (chat type, chat, topic,
// sender). The raw open_id stays separate for whitelist and approver checks.
func fsIdentity(chatType, chat, root, openID string) string {
	if chatType == fsChatP2P {
		// p2p chats have no topics: one continuous conversation that can be
		// continued and later reopened through the same identity.
		return fsIDPre + fsChatP2P + ":" + chat + ":" + openID
	}
	return fsIDPre + fsChatGrp + ":" + chat + ":" + root + ":" + openID
}

// fsJob is one unit of asynchronous Feishu work: the webhook answers fast,
// the worker runs the (possibly slow) model or desk call and replies in the
// original thread.
type fsJob struct {
	Resources      []fsResource `json:"resources,omitempty"`
	AppID, Project string
	Chat           string
	Root           string // topic root message id used for replies
	User           string // sender open_id (whitelist / approver checks)
	Who            string // isolated engine identity feishu:<type>:<chat>:<root>:<user>
	Kind           string // p2p or group
	MsgID          string
	// ParentID is the exact quoted message id (parent_id) of the incoming
	// message when it replies to another message; empty otherwise. It is
	// kept verbatim so later discussion turns can resolve the precise
	// referenced fact inside the same isolated scope.
	ParentID string `json:"parent_id,omitempty"`
	// EventID is the raw platform webhook/socket event correlation accepted
	// with the queue entry; restart can supplement the received audit fact.
	EventID string `json:"event_id,omitempty"`
	Text    string
}

type feishuHub struct {
	eng      *Engine
	cfg      FeishuConfig
	cli      *fsClient
	queue    chan fsJob
	secrets  []string
	logf     func(string, ...any) // per-hub log sink; the global logger stays untouched for parallel tests
	delivery sync.Mutex           // preserve the order of replies and Team events
	mu       sync.Mutex           // serializes see-event + enqueue so a slot is never lost after marking

	// inflight counts accepted events a worker has not finished yet
	// (queued, processing, or already replied but still inside the
	// post-send ledger writes) plus dispatched card-action callbacks
	// until runCardAction has returned. idle() reports when it drains, so
	// a caller can observe the real worker drain instead of the last
	// reply the provider happened to receive.
	inflight atomic.Int64
	// idleMu guards idleCh, the wake channel for WaitFeishuDrained: every
	// inflight transition closes the current channel so a waiter blocks
	// on the real completion instead of polling with sleeps.
	idleMu sync.Mutex
	idleCh chan struct{}

	// Pre-issue intake progress card. intakeMu orders every card write
	// (scheduled flush, in-round patch, terminal fold) against the others;
	// the knobs only exist so tests can shrink the waits.
	intakeMu       sync.Mutex
	intakeThrottle time.Duration
	foldRetries    int
	foldBackoff    time.Duration

	// Trusted display-name cache (#999): per bot+chat, refreshed from the
	// official member-list API outside every engine lock (a worker calls
	// refreshDisplayNames before the round), read-only under e.mu by the
	// engine's label rendering. A failed refresh caches an empty map for
	// the TTL: the lookup degrades to tail-only labels instead of
	// hammering a refusing API on every message. Display only — never an
	// authorization input.
	namesMu sync.Mutex
	names   map[string]fsNameCache

	// #958 delivery-summary send serialization: one mutex per stable send
	// key so two concurrent dispatches of the same settled group take
	// turns locally — the late entrant re-reads the confirmed slot under
	// the engine lock and exits without a second POST. The provider's
	// uuid dedup stays the fallback for restart-time unknown outcomes.
	deliverySerialMu sync.Mutex
	deliverySerials  map[string]*sync.Mutex
}

func newFeishuHub(eng *Engine, cfg FeishuConfig) *feishuHub {
	h := &feishuHub{
		eng:            eng,
		cfg:            cfg,
		cli:            newFSClient(cfg),
		queue:          make(chan fsJob, max(fsQueueSize, len(eng.st.st.Queue))),
		intakeThrottle: fsIntakeThrottle,
		foldRetries:    fsIntakeFoldRetries,
		foldBackoff:    fsIntakeFoldBackoff,
		secrets:        []string{cfg.AppSecret, cfg.VerificationToken},
		logf:           log.Printf,
		names:          map[string]fsNameCache{},
	}
	// The engine renders speaker labels through this hub's trusted lookup.
	// Single-hub deployments own the field; a second hub would simply
	// replace it — every hub serves its own bot's chats through the same
	// appID-keyed lookup contract.
	eng.fsDisplayNames = h.displayNameLookup
	if d, ok := eng.desk.(interface {
		OnIssueMessageDeferred(func(protocol.Item, protocol.Comment))
	}); ok {
		d.OnIssueMessageDeferred(h.notifyIssue)
	} else {
		eng.desk.OnIssueMessage(h.notifyIssue)
	}
	// Frozen optional interface (#783): a desk may expose the receipt-bearing
	// approval-notice subscription. The Server routes owed approval notices
	// here alone — never also through the ordinary subscription — and the
	// callback returns one NoticeReceipt bound to the stable notification
	// identifier, so the Server settles its persisted id from the receipt's
	// class. The callback performs network I/O, so the Server must register
	// it as a deferred sink outside every project lock.
	if r, ok := eng.desk.(interface {
		OnApprovalNotice(func(protocol.Item, protocol.Comment) protocol.NoticeReceipt)
	}); ok {
		r.OnApprovalNotice(h.notifyApproval)
	}
	// #1085: the hub delivers the Server's deduped runtime capability alert
	// to the project's bound group chat. A desk without the subscription
	// keeps today's behaviour; the subscription declares the project it
	// serves so an unrelated project is never routed to this channel, and
	// the callback reports a NoticeReceipt-style outcome class (confirmed /
	// not_sent / unknown) so the Server's durable dedup arms only on a
	// confirmed send and never blindly retries an unknown outcome.
	if r, ok := eng.desk.(interface {
		OnRuntimeAlert(serves func(project string) bool, send func(ctx context.Context, project, requestID, text string) protocol.NoticeReceiptStatus)
	}); ok {
		r.OnRuntimeAlert(h.servesRuntimeAlert, h.notifyRuntimeAlert)
	}
	// Frozen optional interface: a desk may expose progress ticks. The
	// Server serializes ticks per issue and invokes the callback outside
	// every lock; the connector only registers h.onProgress for it.
	if p, ok := eng.desk.(interface {
		OnProgress(func(project, issue string, summary protocol.ProgressSummary, started bool))
	}); ok {
		p.OnProgress(h.onProgress)
	}
	// #958: the Feishu hub is the delivery-summary consumer for every
	// original topic its settlement engine settles.
	eng.AddDeliveryNotifier(h)
	h.recoverAuditAttempts()
	if cfg.socketChat == "" {
		h.restore()
		go h.loop()
	}
	return h
}

// ServeHTTP validates one webhook call. It answers within the platform's
// time budget: only bounded parsing, dedup and enqueue happen inline.
func (h *feishuHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ct := r.Header.Get("Content-Type")
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "application/json") {
		h.audit(auditFact{Entry: auditEntryWebhook, Outcome: auditRejected,
			Reason: "webhook 请求体必须为 application/json"})
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "webhook 请求体必须为 application/json"})
		return
	}
	var raw json.RawMessage
	if json.NewDecoder(r.Body).Decode(&raw) != nil {
		h.audit(auditFact{Entry: auditEntryWebhook, Outcome: auditIgnored, Reason: "事件不是有效 JSON"})
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "事件不是有效 JSON"})
		return
	}
	if h.cardWebhook(w, raw) {
		return
	}
	var ev fsEvent
	if json.Unmarshal(raw, &ev) != nil {
		h.audit(auditFact{Entry: auditEntryWebhook, Outcome: auditIgnored, Reason: "事件不是有效 JSON"})
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "事件不是有效 JSON"})
		return
	}
	// URL verification: answer only when the configured token matches.
	if ev.Type == "url_verification" {
		if ev.Token == "" || ev.Token != h.cfg.VerificationToken {
			h.audit(auditFact{Entry: auditEntryWebhook, Outcome: auditRejected,
				Reason: "verification_token 校验失败"})
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "verification_token 校验失败"})
			return
		}
		writeJSON(w, 200, map[string]string{"challenge": ev.Challenge})
		return
	}
	if ev.Header == nil || ev.Header.Token != h.cfg.VerificationToken {
		h.audit(auditFact{Entry: auditEntryWebhook, Outcome: auditRejected,
			Reason: "verification_token 校验失败"})
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "verification_token 校验失败"})
		return
	}
	// The event is authenticated for this hub's configured project; any
	// refusal below records that known project, never a guessed issue.
	project := h.cfg.Project
	if ev.Header.EventType != fsEventBase {
		// Out of scope: acknowledge so the platform stops redelivering.
		h.audit(auditFact{Project: project, Entry: auditEntryWebhook, Outcome: auditIgnored,
			RequestID: strings.TrimSpace(ev.Header.EventID), Reason: "unsupported_event_type"})
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if ev.Event == nil || ev.Event.Sender == nil || ev.Event.Sender.SenderID == nil || ev.Event.Message == nil {
		// Malformed envelope: acknowledge so the platform stops redelivering.
		h.audit(auditFact{Project: project, Entry: auditEntryWebhook, Outcome: auditIgnored,
			RequestID: strings.TrimSpace(ev.Header.EventID), Reason: "malformed_envelope"})
		writeJSON(w, 200, map[string]any{"ok": true, "malformed": true})
		return
	}
	m := ev.Event.Message
	openID := strings.TrimSpace(ev.Event.Sender.SenderID.OpenID)
	// Only real users act; app and unknown sender types are acknowledged and
	// dropped (anti self-loop).
	if ev.Event.Sender.SenderType != fsUserPre {
		h.audit(auditFact{Project: project, Entry: auditEntryWebhook, Outcome: auditIgnored,
			Actor: feishuActor(openID), RequestID: strings.TrimSpace(ev.Header.EventID),
			MessageID: m.MessageID, Reason: "non_user_sender"})
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if m.MessageID == "" || m.ChatID == "" || (m.ChatType != fsChatP2P && m.ChatType != fsChatGrp) {
		h.audit(auditFact{Project: project, Entry: auditEntryWebhook, Outcome: auditIgnored,
			Actor: feishuActor(openID), RequestID: strings.TrimSpace(ev.Header.EventID),
			MessageID: m.MessageID, Reason: "malformed_message"})
		writeJSON(w, 200, map[string]any{"ok": true, "malformed": true})
		return
	}
	if openID == "" {
		// Empty SenderID is malformed; never act on it.
		h.audit(auditFact{Project: project, Entry: auditEntryWebhook, Outcome: auditIgnored,
			RequestID: strings.TrimSpace(ev.Header.EventID), MessageID: m.MessageID,
			Reason: "malformed_sender_id"})
		writeJSON(w, 200, map[string]any{"ok": true, "malformed": true})
		return
	}
	if !h.allowedUser(openID) {
		h.audit(auditFact{Project: project, Entry: auditEntryWebhook, Outcome: auditRejected,
			Actor: feishuActor(openID), RequestID: strings.TrimSpace(ev.Header.EventID),
			MessageID: m.MessageID, Reason: "未授权用户，禁止操作"})
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "未授权用户，禁止操作"})
		return
	}
	eventID := strings.TrimSpace(ev.Header.EventID)
	if eventID == "" {
		eventID = m.MessageID
	}
	text, resources := fsContent(m.MessageType, m.Content)
	root := strings.TrimSpace(m.RootID)
	if root == "" {
		root = m.MessageID // the first message anchors the topic
	}
	job := fsJob{AppID: h.cfg.AppID, Project: h.cfg.Project,
		Chat:     m.ChatID,
		Root:     root,
		User:     openID,
		Who:      fsIdentity(m.ChatType, m.ChatID, root, openID),
		Kind:     m.ChatType,
		MsgID:    m.MessageID,
		ParentID: strings.TrimSpace(m.ParentID),
		Text:     text, Resources: resources,
	}
	first, err := h.enqueue(job, eventID)
	if err != nil {
		h.audit(auditFact{Project: project, Entry: auditEntryWebhook, Outcome: auditFailed,
			Actor: feishuActor(openID), RequestID: eventID, MessageID: m.MessageID,
			Reason: errMessage(err, h.secrets)})
		h.logf("intake: feishu admission: %s", errMessage(err, h.secrets))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "事件队列暂时不可用，请稍后重试"})
		return
	}
	if !first {
		h.audit(auditFact{Project: project, Entry: auditEntryWebhook, Outcome: auditDedup,
			Actor: feishuActor(openID), RequestID: eventID, MessageID: m.MessageID,
			Reason: "event_or_message_already_seen"})
		writeJSON(w, 200, map[string]any{"ok": true, "dedup": true})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// Persist before acknowledging either transport. A full queue must not consume the dedup key.
// The received audit fact is written atomically with the queue entry and
// delivered before the worker can begin, so an interruption before the
// Server audit call still leaves a recoverable received fact.
func (h *feishuHub) enqueue(job fsJob, eventID string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.queue) >= cap(h.queue) {
		return false, fmt.Errorf("feishu queue full")
	}
	job.EventID = eventID
	enq := auditFact{Project: job.Project, Entry: auditEntryWebhook, Outcome: auditEnqueued,
		Actor: feishuActor(job.User), RequestID: eventID, MessageID: job.MsgID,
		Effect: "chat=" + job.Chat + " root=" + job.Root}
	enqEv := enq.event(h.now())
	first, err := h.eng.acceptWithAudit(&job, []protocol.Event{enqEv}, eventID, fsDedupMid+job.MsgID)
	if err == nil && first {
		h.auditEvent(enqEv)
		h.eng.clearAuditInbox(enqEv.ID)
		h.inflightAdd(1)
		h.queue <- job
	}
	return first, err
}

func (h *feishuHub) inflightAdd(delta int64) {
	h.inflight.Add(delta)
	h.idleMu.Lock()
	if h.idleCh != nil {
		close(h.idleCh)
		h.idleCh = nil
	}
	h.idleMu.Unlock()
}

// waitIdle blocks until the hub has fully drained. Callers stop admitting
// new events before waiting (normal test teardown).
func (h *feishuHub) waitIdle(ctx context.Context) error {
	for {
		h.idleMu.Lock()
		if h.inflight.Load() == 0 && len(h.queue) == 0 {
			h.idleMu.Unlock()
			return nil
		}
		if h.idleCh == nil {
			h.idleCh = make(chan struct{})
		}
		ch := h.idleCh
		h.idleMu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// idle reports whether every accepted event has fully finished: nothing is
// queued, and no worker is still inside begin/process — including the
// post-send reference-ledger writes that happen after the last reply the
// provider already confirmed. A restored (replay) entry counts like a
// fresh one. It is a point-in-time observation: the dispatch loop may
// accept a new event immediately after, so callers poll it for a quiet
// moment and never treat one true as permanent.
func (h *feishuHub) idle() bool {
	return h.inflight.Load() == 0 && len(h.queue) == 0
}

// FeishuDrained reports whether the Feishu hub has fully drained: nothing
// queued and no worker still inside begin/process — including the post-send
// reference-ledger store saves that happen after the provider already
// confirmed the reply. True when the Feishu channel is disabled. Like
// idle, it is a point-in-time observation: a caller that must hold the
// drained state (test cleanup before a data-directory removal) polls it
// and only acts once no new events can arrive anymore.
func (h *Handler) FeishuDrained() bool {
	return h.feishu == nil || h.feishu.idle()
}

// WaitFeishuDrained blocks until the Feishu hub's queue, workers and
// dispatched card-action callbacks have all finished, including their
// trailing store and audit writes. It is the blocking, wake-channel form of
// FeishuDrained for callers that must hold the drained state before
// cleanup; true when the Feishu channel is disabled.
func (h *Handler) WaitFeishuDrained(ctx context.Context) error {
	if h.feishu == nil {
		return nil
	}
	return h.feishu.waitIdle(ctx)
}

func (h *feishuHub) allowedUser(openID string) bool {
	return (h.cfg.socketChat != "" && openID != "") || containsID(h.cfg.AllowedUsers, openID)
}

// fsStripMention removes the leading @-bot placeholders Feishu embeds in
// group text content ("@_user_1" style) before the model sees the text.
func fsStripMention(text string) string {
	return strings.TrimLeft(strings.TrimSpace(mentionRe.ReplaceAllString(text, "")), " \t:：")
}

// fsText extracts plain text from a text message; other kinds return "".
func fsText(kind, content string) string {
	if kind != "text" {
		return ""
	}
	var obj struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(content), &obj); err != nil {
		return ""
	}
	text := fsStripMention(obj.Text)
	if len([]rune(text)) > fsMaxContentRunes {
		text = clipRunes(text, fsMaxContentRunes)
	}
	return text
}

// Persist the message together with its deduplication keys before ACK.
// Restore only work that has never begun, under the original project and bot.
func (h *feishuHub) restore() {
	var jobs []fsJob
	h.eng.mu.Lock()
	for _, job := range h.eng.st.st.Queue {
		if job.Project == h.cfg.Project && job.AppID == h.cfg.AppID && h.allowedUser(job.User) && (h.cfg.socketChat == "" || h.cfg.socketChat == job.Chat) {
			h.inflightAdd(1)
			h.queue <- job
			jobs = append(jobs, job)
		}
	}
	h.eng.mu.Unlock()
	for _, job := range jobs {
		if job.EventID == "" {
			continue
		}
		h.audit(auditFact{Project: job.Project, Entry: auditEntryWebhook, Outcome: auditEnqueued,
			Actor: feishuActor(job.User), RequestID: job.EventID, MessageID: job.MsgID,
			Effect: "chat=" + job.Chat + " root=" + job.Root})
	}
}

// Once execution begins its effects could be uncertain. Never automatically
// replay a creation or reply after crossing this boundary.
func (h *feishuHub) begin(job fsJob) error {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	st := &h.eng.st.st
	for idx, pending := range st.Queue {
		if pending.AppID == job.AppID && pending.Project == job.Project && pending.MsgID == job.MsgID {
			prev := st.Queue
			st.Queue = append(prev[:idx:idx], prev[idx+1:]...)
			if e := h.eng.st.save(); e != nil {
				st.Queue = prev
				return e
			}
			return nil
		}
	}
	return failf("queue", "找不到已接收的消息")
}

// Preserve FIFO for every topic (including different senders), without
// waiting for a slow discussion in another topic. Queued work stays durable
// until it actually starts. A private chat uses one key across all roots.
func (h *feishuHub) loop() {
	type topic struct{ chat, root string }
	keyOf := func(job fsJob) topic {
		if job.Kind == fsChatP2P {
			return topic{job.Chat, job.Who}
		}
		return topic{job.Chat, job.Root}
	}
	pending := map[topic][]fsJob{}
	done := make(chan topic)
	// Keep model concurrency bounded as before. A second worker serves
	// already bound topics, including when all discussion calls time out.
	discussions := make(chan fsJob, 2*fsQueueSize)
	issues := make(chan fsJob, 2*fsQueueSize)
	worker := func(jobs <-chan fsJob) {
		for job := range jobs {
			if err := h.begin(job); err != nil {
				h.logf("feishu queue: %s", errMessage(err, h.secrets))
			} else {
				h.process(job)
			}
			done <- keyOf(job)
			// Only after the dispatch loop accepted the completion: an
			// idle() observed before this could miss a follow-up job the
			// dispatch is about to start for the same topic.
			h.inflightAdd(-1)
		}
	}
	go worker(discussions)
	go worker(issues)
	start := func(job fsJob) {
		h.eng.mu.Lock()
		bound := h.eng.topicBinding(job.Chat, job.Root, job.Who) != nil
		h.eng.mu.Unlock()
		if bound {
			issues <- job
		} else {
			discussions <- job
		}
	}
	for {
		select {
		case job := <-h.queue:
			key := keyOf(job)
			if _, active := pending[key]; active {
				pending[key] = append(pending[key], job)
			} else {
				pending[key] = nil
				start(job)
			}
		case key := <-done:
			jobs := pending[key]
			if len(jobs) == 0 {
				delete(pending, key)
			} else {
				pending[key] = jobs[1:]
				start(jobs[0])
			}
		}
	}
}

func (h *feishuHub) process(job fsJob) {
	// #1144: the dedicated auto topic skips every demand-session side
	// write: its round never quotes or is quoted in a demand session and
	// never reconciles the demand topic's start-entry card. Explicit
	// commands and the reply/receipt machinery below keep their own
	// semantics.
	h.eng.mu.Lock()
	auto := h.eng.autoTopicBinding(job.Chat, job.Root) != nil
	h.eng.mu.Unlock()
	if !auto {
		// The accepted message itself becomes quotable before the round runs,
		// so a later turn in the same scope can reference this exact message.
		h.recordUserRef(job)
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.eng.cfg.timeout()+2*time.Minute)
	defer cancel()
	if isFeishuArchiveCommand(job.Text) {
		h.processArchiveCommand(ctx, job)
		return
	}
	turn, attFailed, err := h.handle(ctx, job)
	if !auto {
		// #957/#1142: after the round, the demand topic's own discussion
		// artifact is reconciled: a superseded「开始开发」entry card is
		// invalidated. Execution-time cards no longer live in the demand
		// topic — each released item's progress gathers on its dedicated auto
		// topic, and a button-click start patches its clicked card through
		// runStartAction instead.
		h.notifyScopeCardsAfterRound(job.Chat, job.Root, job.Who)
	}
	h.delivery.Lock()
	defer h.delivery.Unlock()
	routeProject, routeIssue, routeCandidate := job.Project, "", ""
	if turn.Item != nil && turn.Item.Issue.ID != "" {
		if turn.Item.Project != "" {
			routeProject = turn.Item.Project
		}
		routeIssue, routeCandidate = turn.Item.Issue.ID, turn.Item.PR.Head
	}
	routeOutcome := auditDiscussion
	if err != nil {
		routeOutcome = auditFailed
	} else if routeIssue != "" {
		routeOutcome = auditRouted
	}
	routeEffect := "root=" + job.Root
	if turn.ConversationID != "" {
		routeEffect += " conversation=" + turn.ConversationID
	}
	routeReason := ""
	if err != nil {
		routeReason = errMessage(err, h.secrets)
	}
	h.audit(auditFact{Project: routeProject, Issue: routeIssue, Entry: auditEntryRoute,
		Actor: feishuActor(job.User), MessageID: job.MsgID, Candidate: routeCandidate,
		Outcome: routeOutcome, Reason: routeReason, Effect: routeEffect})

	// A failed round's model output never reaches the topic through the
	// ordinary reply (it is replaced by the bounded failure notice): the
	// shared native session generation must not carry it to the next
	// member's resume (#999). markSharedTopicRebuild no-ops for non-shared
	// conversations.
	if err != nil {
		_ = h.eng.markSharedTopicRebuild(turn.ConversationID, "共享话题轮次失败，模型输出未随回复送达")
	}
	reply := []string{turn.Reply}
	if turn.Draft != nil && turn.Item == nil {
		reply = fsDraftSegments(turn.Draft, fsMaxReply-fsSegBudget)
	}
	if err != nil {
		reply = []string{"处理失败：" + errMessage(err, h.secrets)}
	}
	confirmed := 0
	segs := 0
	for _, part := range reply {
		if part != "" {
			segs++
		}
	}
	// Only a round whose complete raw model output is exactly the payload
	// the provider confirmed sent may drop the shared-topic rebuild flag.
	// fullModelSent requires no transport truncation: the reply transport
	// clips at fsMaxReply, so a longer raw model reply leaves its tail
	// undisclosed in the native session and must keep the flag. ledgerOK
	// requires the confirmed public text to be durably recorded: if the
	// ledger save fails, the next round cannot safely rebuild from it and
	// must conservatively invalidate the generation instead of resuming.
	fullModelSent := false
	ledgerOK := true
	for i, part := range reply {
		if part == "" {
			continue
		}
		key := "feishu-" + job.MsgID
		if i > 0 {
			key += "-" + strconv.Itoa(i)
		}
		sent := fsReplyText(part)
		f := auditFact{Project: routeProject, Issue: routeIssue, Entry: auditEntryReply,
			RequestID: key, Candidate: routeCandidate, Outcome: auditSent,
			Effect: "segment " + strconv.Itoa(i+1) + "/" + strconv.Itoa(len(reply))}
		att := h.beginAttempt(auditAttemptMeta{Kind: "reply", Target: job.Root, RequestID: key}, f)
		id, sendErr := h.cli.replyReceipt(ctx, job.Root, key, sent)
		f.MessageID = id
		if sendErr != nil {
			f.Outcome = auditFailed
			if fsOutcomeUnknown(sendErr) {
				f.Outcome = auditUnconfirmed
			}
			f.Reason = errMessage(sendErr, h.secrets)
			f.Effect += "; later segments not sent"
			h.finishAttempt(att, f)
			// The reply (or its remaining segments) is not provably
			// disclosed to the topic, so a shared-topic native session
			// must not carry this round's output to the next member's
			// resume: flag the shared generation for rebuild (#999).
			_ = h.eng.markSharedTopicRebuild(turn.ConversationID, "共享话题回复未确认送达")
			h.logf("intake: feishu 分段 %d 发送失败，后续分段不再发送：%s", i+1, errMessage(sendErr, h.secrets))
			break
		}
		h.finishAttempt(att, f)
		confirmed++
		if err == nil && turn.ModelReply && len(reply) == 1 && i == 0 &&
			part == turn.Question && sent == part && len(turn.Attachments) == 0 {
			fullModelSent = true
		}
		// A provider-confirmed reply is quotable context for later turns.
		// When this round created or bound an issue (turn.Item) and the
		// round itself succeeded, the reply is the topic's system receipt
		// for exactly that issue: the structured issue id joins the ledger
		// entry, so disclosed-binding facts stay precise and never derive
		// from chat text (#999 review fix). A failed round's reply is the
		// bounded failure notice — it names no issue, and turn.Item may
		// still be set (a known created issue whose binding persist failed,
		// #954) — so it never joins the ledger with an issue: the topic has
		// not been shown the identity, and an internally known binding is
		// not a disclosed fact (#999). The ledger stores only the exact
		// payload actually sent, never an unsent truncated tail.
		receipt := routeIssue
		if err != nil {
			receipt = ""
		}
		if lerr := h.recordReplyRef(job, id, sent, receipt); lerr != nil {
			ledgerOK = false
			h.logf("intake: feishu 引用记录保存失败（回复已送达，后续引用该回复可能不可见）：%s", errMessage(lerr, h.secrets))
		}
	}
	if confirmed == 0 {
		// Not a single reply segment was confirmed sent (empty reply,
		// dropped before any send, or the failure notice itself lost): the
		// model output of this shared round was never disclosed anywhere,
		// so the session generation must not keep it (#999).
		_ = h.eng.markSharedTopicRebuild(turn.ConversationID, "共享话题回复没有任何分段确认送达")
	} else if err == nil && fullModelSent && confirmed == segs && segs == 1 && ledgerOK && len(turn.Attachments) == 0 {
		// Every segment confirmed delivered, the exact raw model output was
		// sent without truncation, the durable ledger recorded that exact
		// public text, and no attachment is outstanding: the shared native
		// session's content is now fully public to the topic, so the
		// pending-disclosure flag persisted before the Intake call is
		// dropped (#999). Rounds whose reply is replaced (system guard,
		// clarification, draft/created/reused/note receipt), truncated by
		// the transport, unconfirmed or missing a ledger entry never clear
		// here: the next round rebuilds the generation from confirmed
		// public ledger content instead of resuming undisclosed output.
		// The clear is also skipped while another same-topic round is in
		// flight, so one member's confirmed reply can never drop another
		// member's still-undisclosed fact. A persist failure restores the
		// flag (one redundant rebuild) instead of losing the fact; a
		// restart between this confirmation and the clear is the same safe
		// direction.
		h.eng.clearSharedRebuildIfQuiescent(turn.ConversationID)
	}
	// Per-item download failures never silence the round: every failed
	// attachment is named (redacted) with its stage so the user can resend
	// exactly that item; the successfully received ones stay usable. Only
	// a successfully processed round promises "the rest was received"; a
	// failed round already reports its own failure.
	if err == nil && len(attFailed) > 0 {
		if len(attFailed) > fsAttFailNames {
			attFailed = append(attFailed[:fsAttFailNames], fmt.Sprintf("- …另有 %d 件同样失败", len(attFailed)-fsAttFailNames))
		}
		notice := "部分附件接收失败，其余内容已按收到处理；请单独重发失败的那几件：\n" + strings.Join(attFailed, "\n")
		key := "feishu-" + job.MsgID + "-att-fail"
		nf := auditFact{Project: routeProject, Issue: routeIssue, Entry: auditEntryReply,
			RequestID: key, Candidate: routeCandidate, Outcome: auditSent,
			Effect: "partial attachment receive failure notice"}
		att := h.beginAttempt(auditAttemptMeta{Kind: "reply", Target: job.Root, RequestID: key}, nf)
		id, sendErr := h.cli.replyReceipt(ctx, job.Root, key, notice)
		nf.MessageID = id
		if sendErr != nil {
			nf.Outcome = auditFailed
			if fsOutcomeUnknown(sendErr) {
				nf.Outcome = auditUnconfirmed
			}
			nf.Reason = errMessage(sendErr, h.secrets)
			h.finishAttempt(att, nf)
			log.Printf("intake: feishu 附件失败通知发送失败：%s", errMessage(sendErr, h.secrets))
		} else {
			h.finishAttempt(att, nf)
		}
	}
	if err == nil && turn.Item != nil && turn.Reply != "" {
		root := job.Root
		if job.Kind == fsChatP2P {
			h.eng.mu.Lock()
			if c := h.eng.st.st.Convs[turn.ConversationID]; c != nil {
				root = c.Root
			}
			h.eng.mu.Unlock()
		}
		// #1065: the refreshed card resolves the persisted question's choices
		// itself (sendCard → resolveCardChoices): choices re-offer only while
		// the same needs_input hold is still current — an answered hold reads
		// back moved on and keeps the legacy free-input card.
		h.actions(ctx, root, "feishu-"+job.MsgID, *turn.Item)
	}
	// A converged discussion round adds the round-bound「开始开发」card;
	// the token on it is the only one the engine will still accept.
	if err == nil && turn.Item == nil && turn.DevRound != "" {
		root := job.Root
		h.eng.mu.Lock()
		var as *ActiveScope
		if c := h.eng.st.st.Convs[turn.ConversationID]; c != nil {
			if job.Kind == fsChatP2P {
				root = c.Root
			}
			// #957: the start card renders the conversation's durable exact
			// scope — the same fact the authorization and the execution use.
			as = c.ActiveScope
		}
		h.eng.mu.Unlock()
		// The stable round-bound key: the provider's uuid dedup collapses any
		// replayed delivery of this same round onto the already delivered
		// card, so an ordinary follow-up or a recovered round can never
		// produce a second active entry for one round (#957).
		key := "feishu-start-" + turn.DevRound
		card := h.scopeStartCard(root, turn.DevRound, as)
		f := auditFact{Project: routeProject, Entry: auditEntryStartCard, RequestID: key,
			Version: cardVersion(card), Outcome: auditSent,
			Effect: "round=" + turn.DevRound}
		att := h.beginAttempt(auditAttemptMeta{Kind: "card_send", ConvID: turn.ConversationID, Target: root, RequestID: key}, f)
		id, sendErr := h.cli.sendCard(ctx, root, key, card)
		f.MessageID = id
		if sendErr != nil {
			f.Outcome = auditFailed
			if fsOutcomeUnknown(sendErr) {
				f.Outcome = auditUnconfirmed
			}
			f.Reason = errMessage(sendErr, h.secrets)
			h.finishAttempt(att, f)
			h.logf("intake: feishu 开始开发卡片发送失败：%s", errMessage(sendErr, h.secrets))
		} else {
			h.finishAttempt(att, f)
			// Record the confirmed card slot (#957): reconcileScopeCards uses
			// it to invalidate this exact card in place exactly once when a
			// later round replaces or clears its round token.
			h.eng.mu.Lock()
			if c := h.eng.st.st.Convs[turn.ConversationID]; c != nil {
				c.StartCard = &startCardSlot{Round: turn.DevRound, ID: id, Version: cardVersion(card)}
				if err := h.eng.st.save(); err != nil {
					// Best effort: the in-memory slot keeps the invalidate-once
					// bookkeeping for this process; the audit fact above stays
					// the delivery evidence.
					h.logf("intake: feishu 开始开发卡片槽位未持久化: %s", errMessage(err, h.secrets))
				}
			}
			h.eng.mu.Unlock()
			// #954 shared fsRef ledger: the echoed start card joins the
			// topic's reference scope. The card is pre-issue — its click
			// creates the round's issue, so any existing association is
			// only a guess: record it with no issue and the bounded fact
			// "start" (never the round token itself). The confirmed
			// success callback later re-binds this exact ref to the
			// actually created issue. Best effort: a ledger failure never
			// fails the delivered card.
			h.recordCardFSRef(turn.ConversationID, routeProject, "", id, "start", false)
		}
	}
	// Deliver each part separately and record the per-part fact first: a
	// consent (confirm/reuse) on this draft must not pass while any key
	// attachment is unconfirmed in the original topic, even after a restart.
	if len(turn.Attachments) > 0 {
		delivered := map[string]bool{}
		type failedAtt struct {
			a   Attachment
			err error
		}
		var failed []failedAtt
		for i, a := range turn.Attachments {
			b, err := h.eng.readFile(a)
			key := "feishu-" + job.MsgID + "-material-" + strconv.Itoa(i)
			if err == nil {
				f := auditFact{Project: routeProject, Issue: routeIssue, Entry: auditEntryMediaOut,
					RequestID: key, Candidate: routeCandidate, Outcome: auditSent,
					Effect: "material=" + a.ID}
				att := h.beginAttempt(auditAttemptMeta{Kind: "media_send", ConvID: turn.ConversationID,
					Target: job.Root, RequestID: key, MaterialID: a.ID}, f)
				var uploadKey, msgID string
				uploadKey, msgID, err = h.cli.sendMediaReceipt(ctx, job.Root, key, a.Name, a.ContentType, b)
				f.MessageID = msgID
				f.Effect = "material=" + a.ID + " upload=" + uploadKey
				if err != nil {
					f.Outcome = auditFailed
					if fsOutcomeUnknown(err) {
						f.Outcome = auditUnconfirmed
					}
					f.Reason = errMessage(err, h.secrets)
				}
				h.finishAttempt(att, f)
			} else {
				h.audit(auditFact{Project: routeProject, Issue: routeIssue, Entry: auditEntryMediaOut,
					RequestID: key, Candidate: routeCandidate, Outcome: auditFailed,
					Reason: "读取附件失败: " + errMessage(err, h.secrets),
					Effect: "material=" + a.ID})
			}
			if a.ID != "" {
				delivered[a.ID] = err == nil
			}
			if err != nil {
				failed = append(failed, failedAtt{a: a, err: err})
			}
		}
		if err := h.eng.SetDelivery(turn.ConversationID, delivered); err != nil {
			log.Printf("intake: feishu 分项投递事实未持久化 %s", errMessage(err, h.secrets))
		}
		for i, f := range failed {
			key := "feishu-" + job.MsgID + "-material-" + strconv.Itoa(i)
			notice := "附件「" + fsAttFailName(f.a.Name) + "」未确认送达，请先核对话题。" + errMessage(f.err, h.secrets)
			fact := auditFact{Project: routeProject, Issue: routeIssue, Entry: auditEntryMediaNotice,
				RequestID: key + "-notice", Candidate: routeCandidate,
				Outcome: auditSent, Effect: "media unconfirmed notice"}
			att := h.beginAttempt(auditAttemptMeta{Kind: "media_send_notice", ConvID: turn.ConversationID,
				Target: job.Root, RequestID: key + "-notice"}, fact)
			noticeID, sendErr := h.cli.replyReceipt(ctx, job.Root, key+"-notice", notice)
			fact.MessageID = noticeID
			if sendErr != nil {
				fact.Outcome = auditFailed
				if fsOutcomeUnknown(sendErr) {
					fact.Outcome = auditUnconfirmed
				}
				fact.Reason = errMessage(sendErr, h.secrets)
			}
			h.finishAttempt(att, fact)
			if sendErr != nil {
				log.Printf("intake: feishu 附件结果通知失败 %s", errMessage(sendErr, h.secrets))
			}
		}
	}
}

// fsAttFailNames bounds how many per-attachment failures one reply lists,
// so a pathological message cannot flood the topic.
const fsAttFailNames = 5

// fsAttFailName renders one redacted attachment display name for a failure
// notice: path components and control characters stripped, bounded length.
func fsAttFailName(name string) string {
	name = fsSanitizeName(name)
	r := []rune(name)
	if len(r) > 40 {
		name = string(r[:37]) + "…"
	}
	if name == "" {
		name = "（无文件名）"
	}
	return name
}

// handle downloads the message's attachments one by one. A failed download
// or a downloaded item whose content fails validation names its item in
// attFailed and does not abort the rest: the successfully downloaded
// attachments and the text still run their round, and the caller reports
// every failed item. Only when nothing at all was received does the whole
// job fail.
func (h *feishuHub) handle(ctx context.Context, job fsJob) (Turn, []string, error) {
	if len(job.Resources) > maxAttachments {
		err := failf("飞书附件", "一次最多接收 %d 个附件", maxAttachments)
		h.audit(auditFact{Project: job.Project, Entry: auditEntryMediaIn,
			Actor: feishuActor(job.User), MessageID: job.MsgID, Outcome: auditRejected,
			Reason: errMessage(err, h.secrets), Effect: "resources=" + strconv.Itoa(len(job.Resources))})
		return Turn{}, nil, err
	}
	var files []Attachment
	var failed []string
	left := int64(fsMaterialBytes)
	for i, ref := range job.Resources {
		if left <= 0 {
			err := failf("飞书附件", "附件总计超过 20 MiB")
			h.audit(auditFact{Project: job.Project, Entry: auditEntryMediaIn,
				Actor: feishuActor(job.User), MessageID: job.MsgID, Outcome: auditRejected,
				Reason: errMessage(err, h.secrets), Effect: "kind=" + ref.Kind + " key=" + ref.Key})
			failed = append(failed, fmt.Sprintf("- 第 %d 件「%s」：附件总计超过 20 MiB，未接收", i+1, fsAttFailName(ref.Name)))
			continue
		}
		name, _, b, err := h.cli.download(ctx, job.MsgID, ref, left)
		if err != nil {
			h.audit(auditFact{Project: job.Project, Entry: auditEntryMediaIn,
				Actor: feishuActor(job.User), MessageID: job.MsgID, Outcome: auditFailed,
				Reason: errMessage(err, h.secrets), Effect: "kind=" + ref.Kind + " key=" + ref.Key})
			failed = append(failed, fmt.Sprintf("- 第 %d 件「%s」：下载失败（%s）", i+1, fsAttFailName(ref.Name), errMessage(err, h.secrets)))
			continue
		}
		a, err := uploaded(name, b)
		if err != nil {
			h.audit(auditFact{Project: job.Project, Entry: auditEntryMediaIn,
				Actor: feishuActor(job.User), MessageID: job.MsgID, Outcome: auditFailed,
				Reason: errMessage(err, h.secrets), Effect: "kind=" + ref.Kind + " key=" + ref.Key})
			failed = append(failed, fmt.Sprintf("- 第 %d 件「%s」：内容校验失败（%s）", i+1, fsAttFailName(ref.Name), errMessage(err, h.secrets)))
			continue
		}
		h.audit(auditFact{Project: job.Project, Entry: auditEntryMediaIn,
			Actor: feishuActor(job.User), MessageID: job.MsgID, Outcome: auditReceived,
			Effect: "kind=" + ref.Kind + " key=" + ref.Key + " material=" + a.ID})
		files = append(files, a)
		left -= int64(len(b))
	}
	if len(files) == 0 && len(failed) > 0 && strings.TrimSpace(job.Text) == "" {
		return Turn{}, failed, failf("飞书附件", "全部 %d 个附件均未接收成功，消息未进入讨论；请逐件重发", len(job.Resources))
	}
	// The quote annotation travels separately from the sender's own words:
	// the original text alone keeps its validation and legacy comment
	// semantics; only a discussion round carries the resolved quote context.
	h.eng.mu.Lock()
	auto := h.eng.autoTopicBinding(job.Chat, job.Root) != nil
	h.eng.mu.Unlock()
	// The trusted display-name cache is refreshed outside every engine lock
	// before the round reads it; a failure degrades to tail-only labels.
	// The dedicated auto topic runs no quote annotation and no demand
	// session, so its round never reads the cache.
	if !auto && jobRoundSharedTopic(job) {
		h.refreshDisplayNames(job.AppID, job.Chat)
	}
	// #1144: the topic kind is decided from the persisted, bot-owned
	// binding before any demand-session or quote machinery runs. A message
	// inside the issue's dedicated auto topic goes straight to the Server
	// desk as one issue comment; every other topic keeps its Intake
	// discussion round, quote annotation included.
	ref := FeishuRef{Chat: job.Chat, Root: job.Root, OpenID: job.User, MsgID: job.MsgID}
	var turn Turn
	var err error
	if auto {
		turn, err = h.eng.TalkByFeishuIssue(ctx, ref, job.Who, job.Text, files...)
	} else {
		ref.Quote = h.quoteContext(job)
		turn, err = h.eng.TalkByFeishu(ctx, ref, job.Who, job.Text, files...)
	}
	return turn, failed, err
}

// fsDraftSegments renders one draft into 1..n complete text segments, each
// within limit runes; the whole body is always shown.
func fsDraftSegments(d *DraftView, limit int) []string {
	if limit < 200 {
		limit = 200
	}
	head := fmt.Sprintf("【草稿 v%d】\n标题：%s\n正文：\n", d.Version, d.Title)
	body := []rune(d.Body)
	n := (len(body) + limit - 1) / limit
	if n < 1 {
		n = 1
	}
	var out []string
	for i := 0; i < n; i++ {
		start := i * limit
		end := start + limit
		if end > len(body) {
			end = len(body)
		}
		seg := head
		if n > 1 {
			seg = fmt.Sprintf("【草稿 v%d（%d/%d）】\n标题：%s\n正文：\n", d.Version, i+1, n, d.Title)
		}
		seg += string(body[start:end])
		if i == n-1 {
			seg += dialog.DraftHint(d)
		}
		out = append(out, seg)
	}
	return out
}

func issueRef(rec confirmRecord) string {
	if rec.URL != "" {
		return "#" + rec.IssueID + " " + rec.URL
	}
	return "#" + rec.IssueID
}

func containsID(list []string, id string) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}
