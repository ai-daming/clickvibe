package connector

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// Cards give one bound topic an explicit entry point for needs_input, paused
// and approval; every button carries an HMAC-signed cardBind, so a callback
// is trusted only when it came from this app and still points at its topic.
const (
	fsCardEvent     = "card.action.trigger"
	fsCardTimeout   = 45 * time.Second // bounded async desk work per callback
	fsNoticeTimeout = 10 * time.Second // independent budget so a timed-out main op still notifies
	fsCardForm      = "card_form"      // form container; the input inside is named "feedback"
)

// cardBind is the signed payload inside every card button: no secret, no
// user id, and never the form feedback text. Digest binds a body-proposal
// decision to the exact proposal version the card showed.
type cardBind struct {
	App     string `json:"app"`
	Project string `json:"project"`
	Issue   string `json:"issue"`
	Root    string `json:"root"`
	Status  string `json:"status"`
	Head    string `json:"head,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Action  string `json:"action"`
	Sig     string `json:"sig,omitempty"`
}

func (b cardBind) signed(secret string) cardBind {
	raw, _ := json.Marshal(b) // Sig is omitted while empty, so it signs the fields alone
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	b.Sig = hex.EncodeToString(mac.Sum(nil))
	return b
}

func (b cardBind) verify(secret string) bool {
	sig := b.Sig
	b.Sig = ""
	return hmac.Equal([]byte(sig), []byte(b.signed(secret).Sig))
}

// cardAllowed fixes the status/action pairing: needs_input and paused offer
// resume and reply, approval offers approve and rework reply. A body-proposal
// decision is signed only against a proposal the card carried; the digest
// check at run time, not the status, is its validity rule.
func cardAllowed(status, action string) bool {
	switch action {
	case "adopt_body", "reject_body":
		return true
	}
	switch status {
	case "needs_input", "paused":
		return action == "resume" || action == "reply"
	case "approval":
		return action == "approve" || action == "reply"
	}
	return false
}

// sendActions posts one card into the original topic, only while that topic
// still is an original (non-reused) binding of this project and issue; other
// statuses and foreign projects send nothing. The "/actions" uuid key stays
// distinct from the status text send of the same logical event.
func (h *feishuHub) sendActions(ctx context.Context, root, key string, item protocol.Item) error {
	if key == "" || !validFsID(root) {
		return failf("feishu card", "缺少卡片发送目标")
	}
	card, ok := h.cardPayload(item, root)
	if !ok || item.Project != h.cfg.Project {
		return nil
	}
	h.eng.mu.Lock()
	owner := h.cardOwnerLocked("", root, item.Project, item.Issue.ID)
	h.eng.mu.Unlock()
	if owner == "" {
		return nil
	}
	_, err := h.cli.sendCard(ctx, root, key+"/actions", card)
	return err
}

// cardOwnerLocked returns the owner identity of the original (non-reused)
// feishu conversation bound to a topic, or "" when nothing matches; chat ""
// matches any chat (send path). The caller must already hold h.eng.mu.
func (h *feishuHub) cardOwnerLocked(chat, root, project, issue string) string {
	if c := h.cardConvLocked(chat, root, project, issue); c != nil {
		return c.User
	}
	return ""
}

// cardConvLocked returns the original (non-reused) feishu conversation bound
// to a topic, or nil when nothing matches; chat "" matches any chat (send
// path). The caller must already hold h.eng.mu.
func (h *feishuHub) cardConvLocked(chat, root, project, issue string) *conversation {
	for _, c := range h.eng.st.st.Convs {
		if c.Kind == "feishu" && (chat == "" || c.Chat == chat) && c.Root == root && !c.Reused &&
			c.Project == project && c.IssueID == issue && (h.cfg.socketChat == "" || h.cfg.socketChat == c.Chat) {
			return c
		}
	}
	return nil
}

func (h *feishuHub) sign(item protocol.Item, root, action string) cardBind {
	return cardBind{App: h.cfg.AppID, Project: item.Project, Issue: item.Issue.ID,
		Root: root, Status: item.Status, Head: item.PR.Head, Action: action}.signed(h.cfg.AppSecret)
}

// cardPayload renders one card JSON 2.0 document, or reports that the item's
// status needs no card. It carries only the issue number, the candidate head
// for approvals, the signed actions and the Web Console fallback note. An
// open body proposal replaces the regular card: the proposer must see the
// proposed title and body with the reason, and decide explicitly.
func (h *feishuHub) cardPayload(item protocol.Item, root string) (map[string]any, bool) {
	if item.Proposal != nil {
		return h.proposalCard(item, root), true
	}
	switch item.Status {
	case "needs_input", "paused":
	case "approval":
		if item.PR.Head == "" || item.PR.Merged || item.PR.Closed {
			return nil, false
		}
	default:
		return nil, false
	}
	color, title, ph, sub := "orange", "等待你的输入", "补充答复，让开发继续", "提交补充并继续"
	primary, primaryLabel := h.sign(item, root, "resume"), "恢复执行"
	if item.Status == "paused" {
		title, color = "已暂停", "grey"
	}
	if item.Status == "approval" {
		color, title, ph, sub = "green", "等待批准合并", "输入需要返工的补充要求", "提交补充要求返工"
		primary, primaryLabel = h.sign(item, root, "approve"), "批准当前候选"
	}
	line := "#" + item.Issue.ID
	if item.Status == "approval" {
		line += " 候选 " + clipRunes(item.PR.Head, 64)
	}
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": line + " " + title},
			"template": color,
		},
		"body": map[string]any{"elements": []any{
			cardButton("primary_btn", primaryLabel, primary, false),
			map[string]any{"tag": "form", "name": fsCardForm, "elements": []any{
				map[string]any{"tag": "input", "name": "feedback",
					"placeholder": map[string]any{"tag": "plain_text", "content": ph}},
				cardButton("submit_feedback", sub, h.sign(item, root, "reply"), true),
			}},
			map[string]any{"tag": "markdown", "content": "若卡片未启用，请到 Web Console 这张工单操作。"},
		}},
	}, true
}

// proposalCard renders the body-proposal decision card below the full
// before/after message the Server announces: reason, proposed title and a
// short excerpt, with two signed decision buttons bound to the proposal
// token. There is no reply form here — ordinary words never decide, and a
// running item takes no card form.
func (h *feishuHub) proposalCard(item protocol.Item, root string) map[string]any {
	prop := item.Proposal
	var md []string
	if prop.Reason != "" {
		md = append(md, "原因："+clipRunes(prop.Reason, 600))
	}
	md = append(md,
		"提议标题："+clipRunes(prop.Title, 150),
		"提议正文（完整修改前后见上方消息）：\n"+clipRunes(prop.Body, 1200),
		"只有下方按钮会确认或拒绝；普通回复不构成确认。")
	sign := func(action string) cardBind {
		return cardBind{App: h.cfg.AppID, Project: item.Project, Issue: item.Issue.ID,
			Root: root, Status: item.Status, Digest: prop.ID, Action: action}.signed(h.cfg.AppSecret)
	}
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "#" + item.Issue.ID + " 正文修改提案"},
			"template": "orange",
		},
		"body": map[string]any{"elements": []any{
			map[string]any{"tag": "markdown", "content": strings.Join(md, "\n\n")},
			map[string]any{"tag": "action_group", "elements": []any{
				cardButton("adopt_body_btn", "采纳修改", sign("adopt_body"), false),
				cardButton("reject_body_btn", "拒绝修改", sign("reject_body"), false),
			}},
			map[string]any{"tag": "markdown", "content": "若卡片未启用，请到 Web Console 这张工单操作。"},
		}},
	}
}

// cardButton renders one button; a form submit button sets form_action_type.
func cardButton(name, label string, v cardBind, formSubmit bool) map[string]any {
	b := map[string]any{
		"tag": "button", "name": name,
		"text":      map[string]any{"tag": "plain_text", "content": label},
		"behaviors": []any{map[string]any{"type": "callback", "value": v}},
	}
	if formSubmit {
		b["form_action_type"] = "submit"
	}
	return b
}

// parseCardAction extracts the signed bind and the form feedback text.
func parseCardAction(v, form map[string]interface{}) (cardBind, string) {
	str := func(m map[string]interface{}, k string) string {
		if m == nil {
			return ""
		}
		s, _ := m[k].(string)
		return strings.TrimSpace(s)
	}
	if v == nil {
		return cardBind{}, ""
	}
	b := cardBind{App: str(v, "app"), Project: str(v, "project"), Issue: str(v, "issue"), Root: str(v, "root"),
		Status: str(v, "status"), Head: str(v, "head"), Digest: str(v, "digest"), Action: str(v, "action"), Sig: str(v, "sig")}
	text := ""
	if b.Action == "reply" {
		text = str(form, "feedback")
	}
	return b, text
}

func cardToast(kind, content string) *larkcallback.CardActionTriggerResponse {
	return &larkcallback.CardActionTriggerResponse{Toast: &larkcallback.Toast{Type: kind, Content: clipRunes(content, 120)}}
}

// reject returns the refusal reason for one parsed callback, or "" when the
// caller may proceed: signed integrity, status/action pairing, form content,
// and the same original-topic binding for every action (approve additionally
// needs the group approval list; resume and reply the original proposer).
func (h *feishuHub) reject(openID, chat string, b cardBind, text string) string {
	if !b.verify(h.cfg.AppSecret) || b.App != h.cfg.AppID || b.Project != h.cfg.Project || b.Issue == "" ||
		!validFsID(b.Root) || !cardAllowed(b.Status, b.Action) || b.Action == "reply" && b.Status == "approval" && b.Head == "" {
		return "卡片数据校验失败，请使用最新卡片"
	}
	if !h.allowedUser(openID) {
		return "未授权用户，禁止操作"
	}
	owner := h.cardConvLocked(chat, b.Root, b.Project, b.Issue)
	if b.Action == "approve" {
		if !containsID(h.cfg.Approvers, openID) {
			return "仅本群审批名单中的成员可以批准"
		}
		if owner == nil {
			return "仅原提出人可在原绑定话题中执行该操作"
		}
		return ""
	}
	if b.Action == "reply" && validateConversationInput(b.Project, text, nil) != nil {
		return "请输入补充内容后再提交"
	}
	if owner == nil {
		return "仅原提出人可在原绑定话题中执行该操作"
	}
	// An auto-created root has no original proposer: any allowed group
	// member (checked above) may reply or resume there.
	if !owner.Auto && owner.User != fsIdentity(fsChatGrp, chat, b.Root, openID) && owner.User != fsIdentity(fsChatP2P, chat, b.Root, openID) {
		return "仅原提出人可在原绑定话题中执行该操作"
	}
	return ""
}

// handleCardAction answers one card.action.trigger callback: bounded parsing
// and prechecks plus dedup run inline; the desk read and the action run
// asynchronously under a fixed bound and replace the original card.
func (h *feishuHub) handleCardAction(ev *larkcallback.CardActionTriggerEvent) *larkcallback.CardActionTriggerResponse {
	if ev == nil || ev.EventV2Base == nil || ev.EventV2Base.Header == nil || ev.Event == nil ||
		ev.Event.Action == nil || ev.Event.Operator == nil || ev.Event.Context == nil {
		return cardToast("error", "卡片回调内容不完整")
	}
	hd := ev.EventV2Base.Header
	if hd.AppID == "" || hd.AppID != h.cfg.AppID || hd.EventType != fsCardEvent || hd.EventID == "" {
		return cardToast("error", "卡片回调头校验失败")
	}
	openID, chat, msgID := strings.TrimSpace(ev.Event.Operator.OpenID), ev.Event.Context.OpenChatID, ev.Event.Context.OpenMessageID
	if openID == "" || chat == "" || msgID == "" || !validFsID(msgID) {
		return cardToast("error", "卡片回调缺少操作者或会话")
	}
	if h.cfg.socketChat != "" && chat != h.cfg.socketChat {
		return cardToast("error", "当前群未绑定工单操作")
	}
	// The platform reply budget is three seconds: refuse instead of queueing
	// behind a request that holds the engine lock for a long time.
	if !h.eng.mu.TryLock() {
		return cardToast("error", "正在处理其他请求，请稍后重试")
	}
	defer h.eng.mu.Unlock()
	b, text := parseCardAction(ev.Event.Action.Value, ev.Event.Action.FormValue)
	if msg := h.reject(openID, chat, b, text); msg != "" {
		return cardToast("error", msg)
	}
	// One logical click: both keys are consumed before the toast, so platform
	// redelivery and any replay reusing the same card can never execute twice.
	first, err := h.eng.acceptLocked(nil, hd.EventID, fsDedupMid+msgID)
	if err != nil {
		log.Printf("intake: card dedup persist: %s", errMessage(err, h.secrets))
		return cardToast("error", "卡片回调暂时无法处理，请稍后重试")
	}
	if !first {
		return cardToast("error", "该卡片操作已提交过，请勿重复提交")
	}
	resp := cardToast("success", "已受理，正在校验工单状态并执行")
	resp.Card = &larkcallback.Card{Type: "raw", Data: processingCard(b)}
	go h.runCardAction(b, text, hd.EventID, msgID)
	return resp
}

// runCardAction re-reads the item, refuses a stale card, and only then
// performs one explicit desk action with the expected status bound; the
// server re-checks both at write time. All outcomes update the same card.
func (h *feishuHub) runCardAction(b cardBind, text, eventID, msgID string) {
	ctx, cancel := context.WithTimeout(context.Background(), fsCardTimeout)
	defer cancel()
	fail := func(title, body string) {
		h.updateCard(b, msgID, eventID, cardResult{title: title, body: body + " " + cardGuidance, color: "red"})
	}
	item, err := h.eng.desk.Item(ctx, b.Project, b.Issue)
	if err != nil {
		fail("#"+b.Issue+" 操作未执行", "读取工单失败，"+errMessage(err, h.secrets))
		return
	}
	// A body-proposal decision is bound to the exact proposal token the card
	// showed; the desk re-checks proposer rules and the token inside its lock
	// at write time. It applies even on a closed issue — the honest refusal.
	if b.Action == "adopt_body" || b.Action == "reject_body" {
		if item.Proposal == nil || item.Proposal.ID == "" || item.Proposal.ID != b.Digest {
			fail("#"+b.Issue+" 操作未执行", "提案已处理或有更新，请使用最新卡片。")
			return
		}
		a := protocol.Action{Project: b.Project, Issue: b.Issue, RequestID: "card-" + eventID, Action: b.Action, Digest: b.Digest}
		if actErr := h.eng.desk.Act(ctx, a); actErr != nil {
			fail("#"+b.Issue+" 操作失败", errMessage(causef("操作", h.eng.secrets, actErr), h.secrets))
			return
		}
		done := "已确认采纳正文修改"
		if b.Action == "reject_body" {
			done = "已拒绝正文修改提案"
		}
		h.updateCard(b, msgID, eventID, cardResult{title: "#" + b.Issue + " " + done, body: "请在原话题查看后续进展。", color: "green"})
		return
	}
	if item.Issue.Closed {
		fail("#"+b.Issue+" 操作未执行", "工单已关闭。")
		return
	}
	if item.Status != b.Status {
		fail("#"+b.Issue+" 操作未执行", "工单当前为"+statusText(item.Status)+"，请通过最新状态对应的入口操作。")
		return
	}
	a := protocol.Action{Project: b.Project, Issue: b.Issue, RequestID: "card-" + eventID, ExpectedStatus: b.Status, Action: b.Action, Text: text}
	// An approval candidate is acted on only at the exact signed head, for
	// both the approve and the rework reply; older candidates carry no head.
	if b.Status == "approval" {
		if checkCandidate(item) != nil || item.PR.Head != b.Head {
			fail("#"+b.Issue+" 操作未执行", "候选已更新，请以最新卡片或 Web 工单操作为准。")
			return
		}
		a.Head = b.Head
	}
	if b.Action == "approve" {
		// The same approval can finish after CI, even across a restart.
		a.RequestID = msgID
	}
	actErr := h.eng.Act(ctx, a)
	if b.Action == "approve" {
		// Serialize the readback and patch with any deferred CI result.
		h.delivery.Lock()
		defer h.delivery.Unlock()
		it, readErr := h.eng.desk.Item(ctx, b.Project, b.Issue)
		h.updateCard(b, msgID, eventID, h.approvalResult(b, it, actErr, readErr))
		return
	}
	if actErr != nil {
		fail("#"+b.Issue+" 操作失败", errMessage(actErr, h.secrets))
		return
	}
	done := "已提交恢复请求"
	if b.Action == "reply" {
		done = "已提交补充要求"
		if b.Status == "approval" {
			done += "，申请返工"
		}
	}
	h.updateCard(b, msgID, eventID, cardResult{title: "#" + b.Issue + " " + done, body: "请在原话题查看后续进展。", color: "green"})
}

// cardNotice reports one outcome in the original topic under its own timeout.
func (h *feishuHub) cardNotice(root, eventID, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	if err := h.cli.reply(ctx, root, "cardres-"+eventID, text); err != nil {
		log.Printf("intake: card result notice: %s", errMessage(err, h.secrets))
	}
}

// cardWebhook verifies one raw webhook body and handles card.action.trigger
// callbacks; it returns false for anything else so the caller keeps the path.
func (h *feishuHub) cardWebhook(w http.ResponseWriter, raw []byte) bool {
	var probe struct {
		Header *struct {
			EventType string `json:"event_type"`
			AppID     string `json:"app_id"`
			Token     string `json:"token"`
		} `json:"header"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil || probe.Header == nil || probe.Header.EventType != fsCardEvent {
		return false
	}
	if h.cfg.VerificationToken == "" || probe.Header.Token == "" || probe.Header.Token != h.cfg.VerificationToken ||
		probe.Header.AppID == "" || probe.Header.AppID != h.cfg.AppID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "卡片回调校验失败"})
		return true
	}
	var ev larkcallback.CardActionTriggerEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		writeJSON(w, http.StatusOK, cardToast("error", "卡片回调内容不完整"))
		return true
	}
	writeJSON(w, http.StatusOK, h.handleCardAction(&ev))
	return true
}
