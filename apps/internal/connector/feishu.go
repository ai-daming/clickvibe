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
	// outbound server notice chunk. Feishu only honours the dedup uuid for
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
	Text           string
}

type feishuHub struct {
	eng      *Engine
	cfg      FeishuConfig
	cli      *fsClient
	queue    chan fsJob
	secrets  []string
	delivery sync.Mutex // preserve the order of replies and Team events
	mu       sync.Mutex // serializes see-event + enqueue so a slot is never lost after marking

	// Pre-issue intake progress card. intakeMu orders every card write
	// (scheduled flush, in-round patch, terminal fold) against the others;
	// the knobs only exist so tests can shrink the waits.
	intakeMu       sync.Mutex
	intakeThrottle time.Duration
	foldRetries    int
	foldBackoff    time.Duration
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
	}
	if d, ok := eng.desk.(interface {
		OnIssueMessageDeferred(func(protocol.Item, protocol.Comment))
	}); ok {
		d.OnIssueMessageDeferred(h.notifyIssue)
	} else {
		eng.desk.OnIssueMessage(h.notifyIssue)
	}
	// Frozen optional interface: a desk may expose progress ticks. The
	// Server serializes ticks per issue and invokes the callback outside
	// every lock; the connector only registers h.onProgress for it.
	if p, ok := eng.desk.(interface {
		OnProgress(func(project, issue string, summary protocol.ProgressSummary, started bool))
	}); ok {
		p.OnProgress(h.onProgress)
	}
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
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "webhook 请求体必须为 application/json"})
		return
	}
	var raw json.RawMessage
	if json.NewDecoder(r.Body).Decode(&raw) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "事件不是有效 JSON"})
		return
	}
	if h.cardWebhook(w, raw) {
		return
	}
	var ev fsEvent
	if json.Unmarshal(raw, &ev) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "事件不是有效 JSON"})
		return
	}
	// URL verification: answer only when the configured token matches.
	if ev.Type == "url_verification" {
		if ev.Token == "" || ev.Token != h.cfg.VerificationToken {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "verification_token 校验失败"})
			return
		}
		writeJSON(w, 200, map[string]string{"challenge": ev.Challenge})
		return
	}
	if ev.Header == nil || ev.Header.Token != h.cfg.VerificationToken {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "verification_token 校验失败"})
		return
	}
	if ev.Header.EventType != fsEventBase {
		// Out of scope: acknowledge so the platform stops redelivering.
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if ev.Event == nil || ev.Event.Sender == nil || ev.Event.Sender.SenderID == nil || ev.Event.Message == nil {
		// Malformed envelope: acknowledge so the platform stops redelivering.
		writeJSON(w, 200, map[string]any{"ok": true, "malformed": true})
		return
	}
	m := ev.Event.Message
	// Only real users act; app and unknown sender types are acknowledged and
	// dropped (anti self-loop).
	if ev.Event.Sender.SenderType != fsUserPre {
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if m.MessageID == "" || m.ChatID == "" || (m.ChatType != fsChatP2P && m.ChatType != fsChatGrp) {
		writeJSON(w, 200, map[string]any{"ok": true, "malformed": true})
		return
	}
	openID := strings.TrimSpace(ev.Event.Sender.SenderID.OpenID)
	if openID == "" {
		// Empty SenderID is malformed; never act on it.
		writeJSON(w, 200, map[string]any{"ok": true, "malformed": true})
		return
	}
	if !h.allowedUser(openID) {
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
		Chat:  m.ChatID,
		Root:  root,
		User:  openID,
		Who:   fsIdentity(m.ChatType, m.ChatID, root, openID),
		Kind:  m.ChatType,
		MsgID: m.MessageID,
		Text:  text, Resources: resources,
	}
	first, err := h.enqueue(job, eventID)
	if err != nil {
		log.Printf("intake: feishu admission: %s", errMessage(err, h.secrets))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "事件队列暂时不可用，请稍后重试"})
		return
	}
	if !first {
		writeJSON(w, 200, map[string]any{"ok": true, "dedup": true})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// Persist before acknowledging either transport. A full queue must not consume the dedup key.
func (h *feishuHub) enqueue(job fsJob, eventID string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.queue) >= cap(h.queue) {
		return false, fmt.Errorf("feishu queue full")
	}
	first, err := h.eng.accept(&job, eventID, fsDedupMid+job.MsgID)
	if err == nil && first {
		h.queue <- job
	}
	return first, err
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
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	for _, job := range h.eng.st.st.Queue {
		if job.Project == h.cfg.Project && job.AppID == h.cfg.AppID && h.allowedUser(job.User) && (h.cfg.socketChat == "" || h.cfg.socketChat == job.Chat) {
			h.queue <- job
		}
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
				log.Printf("feishu queue: %s", errMessage(err, h.secrets))
			} else {
				h.process(job)
			}
			done <- keyOf(job)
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
	ctx, cancel := context.WithTimeout(context.Background(), h.eng.cfg.timeout()+2*time.Minute)
	defer cancel()
	turn, attFailed, err := h.handle(ctx, job)
	h.delivery.Lock()
	defer h.delivery.Unlock()
	reply := []string{turn.Reply}
	if turn.Draft != nil && turn.Item == nil {
		reply = fsDraftSegments(turn.Draft, fsMaxReply-fsSegBudget)
	}
	if err != nil {
		reply = []string{"处理失败：" + errMessage(err, h.secrets)}
	}
	for i, part := range reply {
		if part == "" {
			continue
		}
		key := "feishu-" + job.MsgID
		if i > 0 {
			key += "-" + strconv.Itoa(i)
		}
		if err := h.cli.reply(ctx, job.Root, key, part); err != nil {
			log.Printf("intake: feishu 分段 %d 发送失败，后续分段不再发送：%s", i+1, errMessage(err, h.secrets))
			break
		}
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
		if err := h.cli.reply(ctx, job.Root, "feishu-"+job.MsgID+"-att-fail", notice); err != nil {
			log.Printf("intake: feishu 附件失败通知发送失败：%s", errMessage(err, h.secrets))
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
		h.actions(ctx, root, "feishu-"+job.MsgID, *turn.Item)
	}
	// A converged discussion round adds the round-bound「开始开发」card;
	// the token on it is the only one the engine will still accept.
	if err == nil && turn.Item == nil && turn.DevRound != "" {
		root := job.Root
		if job.Kind == fsChatP2P {
			h.eng.mu.Lock()
			if c := h.eng.st.st.Convs[turn.ConversationID]; c != nil {
				root = c.Root
			}
			h.eng.mu.Unlock()
		}
		if _, err := h.cli.sendCard(ctx, root, "feishu-"+job.MsgID+"-start", h.startCard(root, turn.DevRound)); err != nil {
			log.Printf("intake: feishu 开始开发卡片发送失败：%s", errMessage(err, h.secrets))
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
				err = h.cli.sendMedia(ctx, job.Root, key, a.Name, a.ContentType, b)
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
			key := "feishu-" + job.MsgID + "-material-fail-" + strconv.Itoa(i)
			notice := "附件「" + f.a.Name + "」未确认送达，请先核对话题。" + errMessage(f.err, h.secrets)
			if sendErr := h.cli.reply(ctx, job.Root, key+"-notice", notice); sendErr != nil {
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
		return Turn{}, nil, failf("飞书附件", "一次最多接收 %d 个附件", maxAttachments)
	}
	var files []Attachment
	var failed []string
	left := int64(fsMaterialBytes)
	for i, ref := range job.Resources {
		if left <= 0 {
			failed = append(failed, fmt.Sprintf("- 第 %d 件「%s」：附件总计超过 20 MiB，未接收", i+1, fsAttFailName(ref.Name)))
			continue
		}
		name, _, b, err := h.cli.download(ctx, job.MsgID, ref, left)
		if err != nil {
			failed = append(failed, fmt.Sprintf("- 第 %d 件「%s」：下载失败（%s）", i+1, fsAttFailName(ref.Name), errMessage(err, h.secrets)))
			continue
		}
		a, err := uploaded(name, b)
		if err != nil {
			failed = append(failed, fmt.Sprintf("- 第 %d 件「%s」：内容校验失败（%s）", i+1, fsAttFailName(ref.Name), errMessage(err, h.secrets)))
			continue
		}
		files = append(files, a)
		left -= int64(len(b))
	}
	if len(files) == 0 && len(failed) > 0 && strings.TrimSpace(job.Text) == "" {
		return Turn{}, failed, failf("飞书附件", "全部 %d 个附件均未接收成功，消息未进入讨论；请逐件重发", len(job.Resources))
	}
	turn, err := h.eng.TalkByFeishu(ctx, FeishuRef{Chat: job.Chat, Root: job.Root, OpenID: job.User}, job.Who, job.Text, files...)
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
