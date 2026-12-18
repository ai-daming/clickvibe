package intake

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

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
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
	eng     *Engine
	cfg     FeishuConfig
	cli     *fsClient
	queue   chan fsJob
	secrets []string
	mu      sync.Mutex // serializes see-event + enqueue so a slot is never lost after marking
}

func newFeishuHub(eng *Engine, cfg FeishuConfig) *feishuHub {
	h := &feishuHub{
		eng:     eng,
		cfg:     cfg,
		cli:     newFSClient(cfg),
		queue:   make(chan fsJob, max(fsQueueSize, len(eng.st.st.Queue))),
		secrets: []string{cfg.AppSecret, cfg.VerificationToken},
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
	var ev fsEvent
	if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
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
// group text content ("@_user_1" style) so commands parse cleanly.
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
// replay an approval or reply after crossing this boundary.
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

// loop drains the queue sequentially, one attempt per job.
func (h *feishuHub) loop() {
	for job := range h.queue {
		if err := h.begin(job); err != nil {
			log.Printf("feishu queue: %s", errMessage(err, h.secrets))
			continue
		}
		h.process(job)
	}
}

func (h *feishuHub) process(job fsJob) {
	ctx, cancel := context.WithTimeout(context.Background(), h.eng.cfg.modelTimeout()+2*time.Minute)
	defer cancel()
	reply, files, err := h.handle(ctx, job)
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
	for i, a := range files {
		b, err := h.eng.readFile(a)
		key := "feishu-" + job.MsgID + "-material-" + strconv.Itoa(i)
		if err == nil {
			err = h.cli.sendMedia(ctx, job.Root, key, a.Name, a.ContentType, b)
		}
		if err != nil {
			notice := "附件「" + a.Name + "」未确认送达，请先核对话题。" + errMessage(err, h.secrets)
			if sendErr := h.cli.reply(ctx, job.Root, key+"-notice", notice); sendErr != nil {
				log.Printf("intake: feishu 附件结果通知失败 %s", errMessage(sendErr, h.secrets))
			}
		}
	}
}

// handle resolves one job into its reply segments. Long model drafts are
// split into complete, sequential segments so nothing is truncated before
// the user is asked to confirm.
func (h *feishuHub) handle(ctx context.Context, job fsJob) ([]string, []Attachment, error) {
	if cmd, rest := parseCommand(job.Text); cmd != "" && len(job.Resources) == 0 {
		r, err := h.command(ctx, job, cmd, rest)
		return []string{r}, nil, err
	}
	if len(job.Resources) > maxAttachments {
		return nil, nil, failf("飞书附件", "一次最多接收 %d 个附件", maxAttachments)
	}
	var files []Attachment
	left := int64(fsMaterialBytes)
	for _, ref := range job.Resources {
		if left <= 0 {
			return nil, nil, failf("飞书附件", "附件总计超过 20 MiB")
		}
		name, _, b, err := h.cli.download(ctx, job.MsgID, ref, left)
		if err != nil {
			return nil, nil, err
		}
		a, err := uploaded(name, b)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, a)
		left -= int64(len(b))
	}
	turn, err := h.eng.TalkByFeishu(ctx, FeishuRef{Chat: job.Chat, Root: job.Root}, job.Who, job.Text, files...)
	if err != nil {
		return nil, nil, err
	}
	if turn.Draft != nil {
		return fsDraftSegments(turn.Draft, fsMaxReply-fsSegBudget), turn.Attachments, nil
	}
	return []string{turn.Reply}, turn.Attachments, nil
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
			if len(d.Duplicates) > 0 {
				ids := make([]string, 0, len(d.Duplicates))
				for _, dup := range d.Duplicates {
					ids = append(ids, "#"+dup.ID)
				}
				seg += "\n相似 Issue：" + strings.Join(ids, "、") + "\n如确为同一需求请回复「沿用 v" + strconv.Itoa(d.Version) + " <issue_id>」；若仍要新建，请回复「确认新建 v" + strconv.Itoa(d.Version) + "」。"
			} else {
				seg += "\n可以继续讨论，或直接说可以开工。要按预览原文建单，可回复「确认 v" + strconv.Itoa(d.Version) + "」。"
			}
		}
		out = append(out, seg)
	}
	return out
}

// parseCommand splits exact and prefixed commands from free text. Confirm
// commands carry an explicit draft version: 确认 v1 / 确认新建 v1 /
// 沿用 v1 <issue_id>; approvals carry the exact issue id and head.
func parseCommand(text string) (cmd, rest string) {
	t := strings.TrimSpace(text)
	switch {
	case t == "状态" || strings.EqualFold(t, "status"):
		return "状态", ""
	case strings.HasPrefix(t, "批准"):
		return "批准", strings.TrimSpace(strings.TrimPrefix(t, "批准"))
	case t == "暂停":
		return "暂停", ""
	case t == "恢复":
		return "恢复", ""
	case t == "取消":
		return "取消", ""
	case strings.HasPrefix(t, "确认新建 v"):
		return "确认新建", strings.TrimSpace(strings.TrimPrefix(t, "确认新建 v"))
	case t == "确认新建":
		return "确认新建", ""
	case strings.HasPrefix(t, "确认 v"):
		return "确认", strings.TrimSpace(strings.TrimPrefix(t, "确认 v"))
	case t == "确认":
		return "确认", ""
	case strings.HasPrefix(t, "沿用 v"):
		return "沿用", strings.TrimSpace(strings.TrimPrefix(t, "沿用 v"))
	case t == "帮助" || strings.EqualFold(t, "help"):
		return "帮助", ""
	case strings.HasPrefix(t, "答复 "), strings.HasPrefix(t, "回复 "):
		return "答复", strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(t, "答复 "), "回复 "))
	case strings.HasPrefix(t, "部分交付 "):
		return "部分交付", strings.TrimSpace(strings.TrimPrefix(t, "部分交付 "))
	}
	return "", ""
}

const fsHelp = `可用指令：
状态 — 查看工单并列出待批准候选（id + 完整 head）
答复 <内容> — 回复执行中的提问
批准 <issue_id> <完整head> — 按精确 head 批准该候选
暂停 / 恢复 / 取消 — 控制本会话工单
部分交付 <剩余项说明> — 审批人记录本轮交付与剩余项
确认 v<版本> — 确认指定草稿建单
确认新建 v<版本> — 忽略相似 Issue 强制新建
沿用 v<版本> <issue_id> — 沿用已有相似 Issue
其他文字 — 一起看代码、讨论需求。明确说可以开工后才建单，也可以先让我预览草稿`

// command executes one Feishu command against the shared engine. job.User
// is the raw open_id (whitelist / approver authority); the isolated topic
// identity fsJob.who scopes every conversation lookup.
func (h *feishuHub) command(ctx context.Context, job fsJob, cmd, rest string) (string, error) {
	switch cmd {
	case "帮助":
		return fsHelp, nil
	case "批准":
		return h.approve(ctx, job, rest)
	case "状态":
		return h.status(ctx, job)
	case "确认", "确认新建":
		return h.confirm(ctx, job, cmd == "确认新建", rest)
	case "沿用":
		return h.reuse(ctx, job, rest)
	}
	// The remaining commands act on the conversation's bound issue, belong
	// to the original proposer of this topic and are blocked on reused
	// issues owned by someone else.
	conv, ok := h.eng.ConversationByFeishu(job.Chat, job.Who)
	if !ok || conv.IssueID == "" {
		return "尚未关联 Issue，请先描述需求并完成建单。", nil
	}
	if conv.Reused {
		return "该工单由其他会话的提问者发起，你仅可查看或（作为审批人）批准，不能控制。", nil
	}
	switch cmd {
	case "答复":
		if strings.TrimSpace(rest) == "" {
			return "答复必须有正文：答复 <内容>", nil
		}
		return "已答复。", h.eng.Act(ctx, act(h.cfg.Project, conv.IssueID, "reply", rest, ""))
	case "部分交付":
		if !containsID(h.cfg.Approvers, job.User) {
			return "仅审批人可记录部分交付。", nil
		}
		if strings.TrimSpace(rest) == "" {
			return "部分交付必须说明剩余项：部分交付 <剩余项说明>", nil
		}
		return "已记录部分交付。", h.eng.Act(ctx, act(h.cfg.Project, conv.IssueID, "partial", rest, ""))
	case "暂停":
		return "已暂停。", h.eng.Act(ctx, act(h.cfg.Project, conv.IssueID, "pause", "", ""))
	case "恢复":
		return "已恢复。", h.eng.Act(ctx, act(h.cfg.Project, conv.IssueID, "resume", "", ""))
	case "取消":
		return "已取消。", h.eng.Act(ctx, act(h.cfg.Project, conv.IssueID, "cancel", "", ""))
	}
	return "", failf("feishu", "未知指令")
}

// approve checks the approvers list, then requires the caller to name the
// issue and the exact, complete current candidate head. Nothing is picked
// automatically: a wrong or stale head is rejected with the actual pending
// candidates listed so the approver can copy one verbatim.
func (h *feishuHub) approve(ctx context.Context, job fsJob, rest string) (string, error) {
	if !containsID(h.cfg.Approvers, job.User) {
		return "", failStatus(403, "approve", "当前用户不在审批人名单中，禁止批准")
	}
	fields := strings.Fields(rest)
	if len(fields) != 2 {
		list, err := h.pendingApprovalText(ctx)
		if err != nil {
			return "", err
		}
		return "用法：批准 <issue_id> <完整head>\n当前待批准：\n" + list, nil
	}
	issueID, head := fields[0], fields[1]
	item, err := h.eng.ResolveApprove(ctx, h.cfg.Project, issueID)
	if err != nil {
		return "", err
	}
	if head != item.PR.Head {
		return "", failStatus(409, "approve", "head 与当前候选不一致；请使用「状态」查看完整 head 后原样重试")
	}
	if err := h.eng.Act(ctx, act(h.cfg.Project, issueID, "approve", "", item.PR.Head)); err != nil {
		return "", err
	}
	return "已批准候选 #" + issueID + " " + item.PR.Head + "。", nil
}

// pendingApprovalText renders every pending approval candidate as
// "#<id> <full head>", independent of any conversation binding.
func (h *feishuHub) pendingApprovalText(ctx context.Context) (string, error) {
	items, err := h.eng.items(ctx, h.cfg.Project)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, it := range items {
		if it.Status == "approval" && !it.PR.Merged && !it.PR.Closed && it.PR.Head != "" {
			lines = append(lines, "#"+it.Issue.ID+" "+it.PR.Head)
		}
	}
	if len(lines) == 0 {
		return "（无）", nil
	}
	return strings.Join(lines, "\n"), nil
}

// status reports the bound issue (or a project summary when unbound) and
// always appends the pending approval candidates with their full heads,
// even when the sender is not a bound approver.
func (h *feishuHub) status(ctx context.Context, job fsJob) (string, error) {
	var b strings.Builder
	bound := false
	if conv, ok := h.eng.ConversationByFeishu(job.Chat, job.Who); ok && conv.IssueID != "" {
		item, found, err := h.eng.itemOf(ctx, h.cfg.Project, conv.IssueID)
		if err != nil {
			return "", err
		}
		if found {
			bound = true
			issue := item.Issue
			if issue.URL != "" {
				fmt.Fprintf(&b, "#%s [%s] %s\n%s\n", issue.ID, statusText(item.Status), clipRunes(issue.Title, 80), issue.URL)
			} else {
				fmt.Fprintf(&b, "#%s [%s] %s\n", issue.ID, statusText(item.Status), clipRunes(issue.Title, 80))
			}
			if item.PR.Branch != "" {
				prState := "候选"
				if item.PR.Merged {
					prState = "已合入"
				} else if item.PR.Closed {
					prState = "已关闭"
				}
				fmt.Fprintf(&b, "PR（%s）：%s → head %s\n", prState, item.PR.Branch, item.PR.Head)
			}
			if item.Detail != "" {
				fmt.Fprintf(&b, "%s\n", clipRunes(item.Detail, 300))
			}
		}
	}
	if !bound {
		summary, err := h.eng.StatusSummary(ctx, h.cfg.Project)
		if err != nil {
			return "", err
		}
		b.WriteString(summary)
		b.WriteString("\n")
	}
	pending, err := h.pendingApprovalText(ctx)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "待批准候选（批准 <issue_id> <完整head>）：\n%s", pending)
	return strings.TrimSpace(b.String()), nil
}

// confirm confirms one explicitly named draft version of this topic's
// conversation; when similar issues were flagged, only the explicit
// 「确认新建 v<n>」 choice is accepted.
func (h *feishuHub) confirm(ctx context.Context, job fsJob, explicitNew bool, rest string) (string, error) {
	conv, ok := h.eng.ConversationByFeishu(job.Chat, job.Who)
	if !ok || len(conv.Drafts) == 0 {
		return "当前没有可确认的草稿，请先描述需求。", nil
	}
	version, perr := strconv.Atoi(strings.TrimSpace(rest))
	if perr != nil || version <= 0 {
		return "请明示草稿版本，可用版本：" + fsVersions(conv) + "（如「确认 v1」）", nil
	}
	var d *draft
	for i := range conv.Drafts {
		if conv.Drafts[i].Version == version {
			d = &conv.Drafts[i]
		}
	}
	if d == nil {
		return "草稿 v" + strconv.Itoa(version) + " 不存在，可用版本：" + fsVersions(conv), nil
	}
	if rec, done := conv.Confirms[version]; done && rec.IssueID != "" {
		return "该草稿已建单：" + issueRef(rec), nil
	}
	if len(d.Duplicates) > 0 && !explicitNew {
		ids := make([]string, 0, len(d.Duplicates))
		for _, dup := range d.Duplicates {
			ids = append(ids, "#"+dup.ID)
		}
		return "发现相似 Issue " + strings.Join(ids, "、") + "；如确为同一需求请回复「沿用 v" + strconv.Itoa(version) + " <issue_id>」，若仍要新建请回复「确认新建 v" + strconv.Itoa(version) + "」。", nil
	}
	var ack []string
	for _, dup := range d.Duplicates {
		ack = append(ack, dup.ID)
	}
	issue, err := h.eng.Confirm(ctx, job.Who, conv.ID, version, ack)
	if err != nil {
		return "", err
	}
	return "已建单：" + issueRef(confirmRecord{IssueID: issue.ID, URL: issue.URL}), nil
}

// reuse maps one draft version onto an existing similar issue via the
// engine. The result marks the conversation as reused, so the reuser can
// follow it but never control someone else's issue.
func (h *feishuHub) reuse(ctx context.Context, job fsJob, rest string) (string, error) {
	conv, ok := h.eng.ConversationByFeishu(job.Chat, job.Who)
	if !ok || len(conv.Drafts) == 0 {
		return "当前没有草稿，请先描述需求。", nil
	}
	fields := strings.Fields(rest)
	if len(fields) != 2 {
		return "用法：沿用 v<版本> <issue_id>", nil
	}
	version, perr := strconv.Atoi(strings.TrimPrefix(fields[0], "v"))
	if perr != nil || version <= 0 {
		return "请明示草稿版本，可用版本：" + fsVersions(conv), nil
	}
	var d *draft
	for i := range conv.Drafts {
		if conv.Drafts[i].Version == version {
			d = &conv.Drafts[i]
		}
	}
	if d == nil {
		return "草稿 v" + strconv.Itoa(version) + " 不存在，可用版本：" + fsVersions(conv), nil
	}
	issueID := strings.TrimPrefix(fields[1], "#")
	known := false
	for _, dup := range d.Duplicates {
		if dup.ID == issueID {
			known = true
		}
	}
	if !known {
		return "issue_id 必须从相似 Issue 中选择：沿用 v" + strconv.Itoa(version) + " <issue_id>", nil
	}
	issue, err := h.eng.Reuse(ctx, job.Who, conv.ID, version, issueID)
	if err != nil {
		return "", err
	}
	return "已沿用 #" + issue.ID + "，后续可在本话题跟踪；该单归属原提问者，你不能控制。", nil
}

// fsVersions lists the draft versions available in a conversation view.
func fsVersions(conv *ConvView) string {
	vs := make([]string, 0, len(conv.Drafts))
	for _, d := range conv.Drafts {
		vs = append(vs, "v"+strconv.Itoa(d.Version))
	}
	return strings.Join(vs, "、")
}

func issueRef(rec confirmRecord) string {
	if rec.URL != "" {
		return "#" + rec.IssueID + " " + rec.URL
	}
	return "#" + rec.IssueID
}

func act(project, issue, action, text, head string) protocol.Action {
	return protocol.Action{
		Project: project, Issue: issue, Action: action, Text: text, Head: head,
	}
}

func containsID(list []string, id string) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}
