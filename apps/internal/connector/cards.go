package connector

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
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
	// Round binds a pre-issue「开始开发」button to the exact discussion
	// round that showed it; a stale token is refused at run time.
	Round string `json:"round,omitempty"`
	// WaitID is the waiting instance the card showed (result.wait_id or
	// question_id, possibly empty). It is returned as the action's
	// expected_wait_id so a replaced question never consumes an old reply.
	WaitID string `json:"wait_id,omitempty"`
	// Option is the exact answer choice the card showed (#1065). It is
	// part of the signed payload, so the clicked credential — never the
	// editable form value — is the answer text. Non-empty only on reply
	// buttons of an active Lead question's option card.
	Option string `json:"option,omitempty"`
	Action string `json:"action"`
	Sig    string `json:"sig,omitempty"`
}

func (b cardBind) signed(secret string) cardBind {
	// Signing always covers the fields alone: any previous Sig (e.g. a bind
	// already signed once by h.sign before an extra field was set) is
	// cleared first, so signer and verifier marshal the same bytes.
	b.Sig = ""
	raw, _ := json.Marshal(b)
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
// resume and reply; a running issue's active Lead question offers reply only
// (its answer is bound to the displayed question); approval offers approve
// and rework reply. A body-proposal decision is signed only against a
// proposal the card carried; the digest check at run time, not the status,
// is its validity rule.
func cardAllowed(status, action string) bool {
	switch action {
	case "adopt_body", "reject_body":
		return true
	}
	switch status {
	case "needs_input", "paused":
		return action == "resume" || action == "reply"
	case "running":
		return action == "reply"
	case "approval":
		return action == "approve" || action == "reply"
	}
	return false
}

// sendActions posts one card into the original topic, only while that topic
// still is an original (non-reused) binding of this project and issue; other
// statuses and foreign projects send nothing. The "/actions" uuid key stays
// distinct from the status text send of the same logical event. The optional
// producer time orders stamped announcements; zero means unknown. It
// reports whether a card was actually delivered: false with a nil error
// means the send was skipped by a documented rule (no original topic,
// foreign project, no card for the status) — nothing reached the platform,
// so a receipt-bearing caller (#783) treats the part as not sent and a
// later reconciliation may safely retry.
//
// #1065: a persisted needs_input hold with a verified question wait carries
// no choices in the item itself; its options come from the original Lead
// question, read back through the desk's Discussion inside sendCard.
func (h *feishuHub) sendActions(ctx context.Context, root, key string, item protocol.Item, at ...time.Time) (bool, error) {
	return h.sendCard(ctx, root, key, item, questionChoices{}, at...)
}

// sendCard posts one status/action card; ch carries the active Lead
// question's answer choices (#1065) and is zero for every other card.
func (h *feishuHub) sendCard(ctx context.Context, root, key string, item protocol.Item, ch questionChoices, at ...time.Time) (bool, error) {
	// #1065: every status card — the real-time answer card and the persisted
	// needs_input hold's card alike — resolves its choices through one rule:
	// the carried choices when they belong to this exact waiting question,
	// otherwise the original Lead question read back from the Discussion for
	// a persisted hold. Other statuses keep their legacy card unchanged.
	ch = h.resolveCardChoices(ctx, item, ch)
	auditProject, auditIssue := "", ""
	if item.Project == h.cfg.Project {
		auditProject, auditIssue = item.Project, item.Issue.ID
	}
	if key == "" || !validFsID(root) {
		err := failf("feishu card", "缺少卡片发送目标")
		h.audit(auditFact{Project: auditProject, Issue: auditIssue, Entry: auditEntryCardSend,
			RequestID: key, Candidate: item.PR.Head, Outcome: auditFailed,
			Reason: errMessage(err, h.secrets), Effect: "missing send target"})
		return false, err
	}
	var stamp time.Time
	if len(at) > 0 {
		stamp = at[0]
	}
	h.eng.mu.Lock()
	conv := h.cardConvLocked("", root, item.Project, item.Issue.ID)
	var mentions []string
	marked, rolled := false, attentionSnapshot{}
	if conv != nil && item.Project == h.cfg.Project {
		mentions, marked, rolled = h.attentionCardLocked(conv, item, key, stamp)
	}
	h.eng.mu.Unlock()
	if conv == nil || item.Project != h.cfg.Project {
		reason := "no_original_topic"
		if item.Project != h.cfg.Project {
			reason = "foreign_project"
		}
		h.audit(auditFact{Project: auditProject, Issue: auditIssue, Entry: auditEntryCardSend,
			RequestID: key + "/actions", Candidate: item.PR.Head, Outcome: auditSkipped,
			Reason: reason})
		return false, nil
	}
	card, ok := h.cardQuestionPayload(item, root, ch, mentions)
	if !ok {
		if marked {
			h.rollbackAttentionSnapshot(conv.ID, rolled)
		}
		h.audit(auditFact{Project: auditProject, Issue: auditIssue, Entry: auditEntryCardSend,
			RequestID: key + "/actions", Candidate: item.PR.Head, Outcome: auditSkipped,
			Reason: "status_has_no_card", Effect: "status=" + item.Status})
		return false, nil
	}
	f := auditFact{Project: auditProject, Issue: auditIssue, Entry: auditEntryCardSend,
		RequestID: key + "/actions", Candidate: item.PR.Head,
		Version: cardVersion(card), Outcome: auditSent,
		Effect: "status=" + item.Status + " kind=action_card"}
	att := h.beginAttempt(auditAttemptMeta{Kind: "card_send", ConvID: conv.ID, Target: root,
		RequestID: key + "/actions"}, f)
	id, err := h.cli.sendCard(ctx, root, key+"/actions", card)
	f.MessageID = id
	if err != nil {
		f.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			f.Outcome = auditUnconfirmed
		}
		f.Reason = errMessage(err, h.secrets)
		if marked {
			if fsOutcomeUnknown(err) {
				f.Effect += " attention=kept"
			} else {
				f.Effect += " attention=rolled_back"
			}
		}
		h.finishAttempt(att, f)
	} else {
		h.saveActionCard(conv.ID, item.Issue.ID, id, key)
		h.finishAttempt(att, f)
		// #954 shared fsRef ledger: the card's echoed message id joins the
		// topic's reference scope, so a later message can quote this exact
		// card. Fact names the precise location the card showed (a bounded
		// wait identity when one was bound, otherwise the status label).
		fact := "status:" + item.Status
		if w := waitID(item); w != "" {
			fact = "wait:" + w
		}
		h.recordCardFSRef(conv.ID, item.Project, item.Issue.ID, id, fact, true)
	}
	if err != nil && marked && !fsOutcomeUnknown(err) {
		// Definite non-send: the message never left the process, so restore
		// the prior event/marker state and the same stall round may still
		// remind once. An unknown outcome keeps the state — the provider may
		// have delivered the mention-bearing card.
		h.rollbackAttentionSnapshot(conv.ID, rolled)
	}
	return err == nil, err
}

// recordCardFSRef appends one sent card to the shared fsRef ledger with
// the bound conversation's exact scope (bot, project, chat, topic root,
// proposer identity). disclosed marks cards whose confirmed render shows
// the issue number (status/action cards, progress cards, the confirmed
// start display) — only those are shared-topic disclosure facts (#999).
// Best effort: a ledger failure never fails the card send — the card
// itself is already delivered and audited; the skip stays in the bounded
// log. Safe on a vanished conversation.
func (h *feishuHub) recordCardFSRef(convID, project, issue, msgID, fact string, disclosed bool) {
	h.eng.mu.Lock()
	var job fsJob
	if c := h.eng.st.st.Convs[convID]; c != nil {
		job = fsJob{AppID: c.Bot, Project: project, Chat: c.Chat, Root: c.Root,
			User: c.User, Who: c.User, Kind: fsChatGrp}
	}
	h.eng.mu.Unlock()
	if job.Chat == "" {
		return
	}
	ref := fsCardRef(job, msgID, issue, fact)
	ref.Disclosed = disclosed
	if err := h.recordFSRef(ref); err != nil {
		h.logf("intake: feishu 卡片引用未记账: %s", errMessage(err, h.secrets))
	}
}

// bindStartCardFSRef re-binds the pre-issue「开始开发」card's ledger ref to
// the confirmed created issue (#954). disclosed marks whether the issue
// identity was confirmed displayed to the topic by the very evidence this
// call carries (a confirmed display PATCH or the confirmed topic notice
// naming the issue, or a confirmed same-card progress render with the
// issue's own card title) — only then does the entry count as a shared
// disclosure fact (#999); quoting semantics are unaffected. Evidence used — never a display PATCH
// alone: the card itself was confirmed sent before the issue existed (its
// send recorded a card ref with fact "start" and no issue), and the
// engine's own claim (claimStartProgressLocked, persisted with the binding)
// proves this exact message is the issue's progress slot. Only such an
// exact, same-scope pre-issue ref is re-bound: the upsert keeps the precise
// reference and the start fact in place, never touches another card's
// attribution, and stays silent when no provable pre-issue ref exists (a
// card whose ref was already re-bound, or one whose send was never
// confirmed). The pre-issue check, the slot re-check and the write-back
// happen in one critical section, so a concurrent re-attribution of this
// message can never be overwritten between check and write; a failed save
// rolls the ledger back, reusing the standing store mechanism. A failed or
// unknown display PATCH never records anything here — binding speaks about
// the confirmed pre-issue card, not about any unconfirmed write. Best
// effort like every ledger write.
func (h *feishuHub) bindStartCardFSRef(convID, project, issue, msgID string, disclosed bool) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := h.eng.st.st.Convs[convID]
	if c == nil || c.progressCardIDFor(issue) != msgID {
		// No provable same-card slot claim: this message is not (or no
		// longer) the issue's progress slot, so nothing may be re-bound.
		return
	}
	idx := -1
	for i, r := range h.eng.st.st.Refs {
		if r.AppID == c.Bot && r.MsgID == msgID && r.Kind == fsRefCard &&
			r.Issue == "" && r.Fact == "start" &&
			r.Chat == c.Chat && r.Root == c.Root && r.Project == project {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	ref := fsCardRef(fsJob{AppID: c.Bot, Project: project, Chat: c.Chat, Root: c.Root,
		User: c.User, Who: c.User, Kind: fsChatGrp}, msgID, issue, "start")
	ref.Disclosed = disclosed
	prev := h.eng.st.st.Refs
	refs := append([]fsRef(nil), prev...)
	refs[idx] = ref
	h.eng.st.st.Refs = refs
	if err := h.eng.st.save(); err != nil {
		h.eng.st.st.Refs = prev
		h.logf("intake: feishu 开工卡片引用未重绑: %s", errMessage(err, h.secrets))
	}
}

// saveActionCard records the just-echoed action-card message id on the
// bound conversation under the sending issue's own slot, so a later Web
// Console action folds exactly that issue's card (#954): a second issue's
// card in the same topic never takes over the first issue's slot. The
// in-memory value is kept even when the persist fails: the process can
// still patch the card it just sent.
func (h *feishuHub) saveActionCard(convID, issue, msgID, key string) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := h.eng.st.st.Convs[convID]
	if c == nil {
		return
	}
	c.setActionCardFor(issue, msgID, key)
	if err := h.eng.st.save(); err != nil {
		h.logf("intake: feishu 操作卡消息号未持久化: %s", errMessage(err, h.secrets))
	}
}

// cardConvLocked returns the original (non-reused) feishu conversation bound
// to a topic, or nil when nothing matches; chat "" matches any chat (send
// path). The caller must already hold h.eng.mu. On an opted-in channel
// (#952) the issue may be any association of the conversation, and a reused
// binding still matches, so progress, attention and completion cards for a
// second associated issue reach the same original topic with that exact
// issue bound in the card; the legacy filters stay in force otherwise.
func (h *feishuHub) cardConvLocked(chat, root, project, issue string) *conversation {
	for _, c := range h.eng.st.st.Convs {
		// An empty issue matches only an unbound conversation (start cards).
		boundTo := c.IssueID == "" && issue == ""
		if issue != "" {
			boundTo = c.hasIssue(issue)
		}
		if c.Kind == "feishu" && (chat == "" || c.Chat == chat) && c.Root == root &&
			c.Project == project && h.eng.fsBotMatch(c) &&
			(h.cfg.socketChat == "" || h.cfg.socketChat == c.Chat) && boundTo {
			return c
		}
	}
	return nil
}

// startConvLocked locates the proposer's discussion conversation for one
// topic; the caller holds h.eng.mu.
func (h *feishuHub) startConvLocked(chat, root, openID string) *conversation {
	user := fsIdentity(fsChatGrp, chat, root, openID)
	for _, c := range h.eng.st.st.Convs {
		if c.Kind != "feishu" || c.Root != root || c.Project != h.cfg.Project || !h.eng.fsBotMatch(c) ||
			(c.User != user && c.User != fsIdentity(fsChatP2P, chat, root, openID)) {
			continue
		}
		return c
	}
	return nil
}

// waitID is the waiting instance identity an item's card showed and its
// buttons bind: an active Lead question's QuestionID while running, otherwise
// the confirmed result's wait identity when present and the active Lead
// question otherwise. An empty result means the item carries neither, and
// the bind carries the empty string — an empty identity is distinct from an
// unbound card.
func waitID(item protocol.Item) string {
	if item.Status == "running" && item.QuestionID != "" {
		return item.QuestionID
	}
	if item.Result != nil && item.Result.WaitID != "" {
		return item.Result.WaitID
	}
	return item.QuestionID
}

func (h *feishuHub) sign(item protocol.Item, root, action string) cardBind {
	return cardBind{App: h.cfg.AppID, Project: item.Project, Issue: item.Issue.ID,
		Root: root, Status: item.Status, Head: item.PR.Head, WaitID: waitID(item),
		Action: action}.signed(h.cfg.AppSecret)
}

// cardPayload renders one card JSON 2.0 document, or reports that the item's
// status needs no card. Approval cards include the candidate's decision facts.
// The signed actions and the Web Console fallback note remain available. An
// open body proposal replaces the regular card: the proposer must see the
// proposed title and body with the reason, and decide explicitly. mentions,
// when non-empty, adds one markdown element of deduplicated <at> tags so a
// human-intervention state raises Feishu's native attention; no valid target
// renders no tag at all.
// resultView maps one confirmed result fact to the card's wording. The
// returned question is the verified question text when the kind is a real
// question; a failure or a no-change conclusion never yields one, so their
// cards cannot invent a business question.
func resultView(item protocol.Item) (color, title, fact, ph, sub string) {
	activeQuestion := item.Status == "running" && item.QuestionID != ""
	switch {
	case activeQuestion && (item.Result == nil || item.Result.Kind == ""):
		// A running issue's active Lead question: the notification carries
		// the verified question text, and the card asks for its explicit
		// answer without inventing a resume action.
		color, title, ph, sub = "orange", "需要你的答复", "输入答复", "提交答复并继续"
		fact = item.Detail
	case item.Result == nil || item.Result.Kind == "":
		// Legacy items keep their optional feedback control. Detail alone
		// cannot establish a question.
		color, title, ph, sub = "orange", "待核实", "补充说明", "补充说明并恢复"
		if item.Status == "paused" {
			title, color = "已暂停", "grey"
		}
	case item.Result.HasQuestion():
		// A real question: show it and what answering does.
		color, title = "orange", "需要你的答复"
		fact = "问题：" + item.Result.Question
		ph, sub = "输入答复", "提交答复并继续"
	case item.Result.Kind == protocol.ResultNeedsInput:
		title, _ = item.HandbackText()
		color = "orange"
		if item.Status == "paused" {
			title, color = "已暂停", "grey"
		}
		if activeQuestion {
			title, ph, sub = "需要你的答复", "输入答复", "提交答复并继续"
		}
		fact = item.Result.Detail
	case item.Result.Kind == protocol.ResultFailed:
		// A technical failure: verifiable stage/cause, recovery ops only.
		color, title = "red", "执行失败"
		fact = item.Result.Detail
	case item.Result.Kind == protocol.ResultNoChanges:
		// No change needed: the conclusion and its basis.
		color, title = "grey", "无需改动"
		fact = item.Result.Detail
	}
	return
}

func (h *feishuHub) cardPayload(item protocol.Item, root string, mentions ...[]string) (map[string]any, bool) {
	return h.cardQuestionPayload(item, root, questionChoices{}, mentions...)
}

// cardQuestionPayload renders the card JSON with the question's answer
// choices bound in (#1065); a zero questionChoices keeps the legacy shape.
func (h *feishuHub) cardQuestionPayload(item protocol.Item, root string, ch questionChoices, mentions ...[]string) (map[string]any, bool) {
	var ids []string
	if len(mentions) > 0 {
		ids = mentions[0]
	}
	if item.Proposal != nil {
		return h.proposalCard(item, root, ids), true
	}
	switch item.Status {
	case "needs_input", "paused":
	case "running":
		if item.QuestionID == "" {
			return nil, false
		}
	case "approval":
		if item.PR.Head == "" || item.PR.Merged || item.PR.Closed {
			return nil, false
		}
	default:
		return nil, false
	}
	if item.WaitKind != "" {
		// A persisted automatic wait never renders as a card that asks the
		// user anything; its progress travels the status/notice channel.
		return nil, false
	}
	color, title, fact, ph, sub := resultView(item)
	var primary cardBind
	primaryLabel := ""
	if item.Status != "running" {
		primary, primaryLabel = h.sign(item, root, "resume"), "恢复执行"
	}
	if item.Status == "approval" {
		color, title, ph, sub = "green", "等待批准合并", "输入需要返工的补充要求", "提交补充要求返工"
		primary, primaryLabel = h.sign(item, root, "approve"), "批准当前候选"
	}
	// The visible header names the trusted project field (the same value
	// the signed payload carries) next to the issue number, so a multi-issue
	// group topic can tell two tickets apart without opening the payload.
	line := item.Project + " #" + item.Issue.ID
	if item.Project == "" {
		line = "#" + item.Issue.ID
	}
	if item.Status == "approval" {
		line += " 候选 " + clipRunes(item.PR.Head, 64)
	}
	var elements []any
	if item.Status == "approval" {
		elements = h.approvalCardDetails(item)
	} else if fact != "" {
		elements = append(elements, map[string]any{"tag": "markdown", "content": clipRunes(fact, 900)})
	}
	if item.Status != "running" {
		elements = append(elements, cardButton("primary_btn", primaryLabel, primary, false))
	}
	// #1065: an active Lead question with explicit choices renders each
	// choice as one signed one-click button bound to the exact shown
	// question (wait_id = question_id); the recommended choice is marked.
	// Each bind is signed AFTER every field is set, so the callback verifies
	// the complete credential. The label keeps the complete option text and
	// the button name is unique by its stable index. The free-input form
	// below stays — clicking never removes the fallback.
	for i, o := range ch.forQuestion(item) {
		recommended := o == ch.Recommend
		bind := h.sign(item, root, "reply")
		bind.Option = o
		bind = bind.signed(h.cfg.AppSecret)
		elements = append(elements, cardButton(optionButtonName(i, recommended), optionLabel(o, recommended), bind, false))
	}
	// Web destinations: the Web Console note stays plain text — the
	// connector holds no configured Console URL, so no Console link is
	// invented. The item's own issue URL (the host's issue page) is
	// re-validated with the shared SafeLink check (same as progress
	// links) and rendered under an explicit host label; an invalid value
	// renders no link at all.
	guide := "若卡片未启用，请到 Web Console 这张工单操作。"
	if item.Status == "running" {
		guide = "若卡片未启用，请到 Web Console 这张工单答复。"
	}
	if u := protocol.SafeLink(item.Issue.URL); u != "" {
		elements = append(elements, map[string]any{"tag": "markdown",
			"content": "[工单页面](" + u + ")"})
	}
	if sub != "" {
		elements = append(elements,
			map[string]any{"tag": "form", "name": fsCardForm, "elements": []any{
				map[string]any{"tag": "input", "name": "feedback",
					"placeholder": map[string]any{"tag": "plain_text", "content": ph}},
				cardButton("submit_feedback", sub, h.sign(item, root, "reply"), true),
			}})
	}
	elements = append(elements, map[string]any{"tag": "markdown", "content": guide})
	m := mentionMarkup(ids)
	if m != "" {
		elements = append(elements, map[string]any{"tag": "markdown", "content": m})
	}
	body := map[string]any{"elements": elements}
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": line + " " + title},
			"template": color,
		},
		"body": body,
	}
	if item.Status == "approval" && m != "" {
		// The summary and PR link have fixed bounds. An unusually large
		// approver list must still leave an actionable card.
		if raw, _ := json.Marshal(card); len(raw) > fsProgressCardBytes {
			body["elements"] = elements[:len(elements)-1]
		}
	}
	return card, true
}

// proposalCard renders the body-proposal decision card below the full
// before/after message the Server announces: reason, proposed title and a
// short excerpt, with two signed decision buttons bound to the proposal
// token. There is no reply form here — ordinary words never decide, and a
// running item takes no card form.
func (h *feishuHub) proposalCard(item protocol.Item, root string, mentions ...[]string) map[string]any {
	var ids []string
	if len(mentions) > 0 {
		ids = mentions[0]
	}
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
	// Same visible project field as the regular card: the proposal is also
	// one ticket among several in a busy group topic.
	title := item.Project + " #" + item.Issue.ID + " 正文修改提案"
	if item.Project == "" {
		title = "#" + item.Issue.ID + " 正文修改提案"
	}
	// Same destinations as the regular card: the plain Web Console note
	// stays, and the validated issue URL renders under its explicit host
	// label only.
	guide := "若卡片未启用，请到 Web Console 这张工单操作。"
	elements := []any{
		map[string]any{"tag": "markdown", "content": strings.Join(md, "\n\n")},
		// Our card contract: signed buttons go directly into body.elements,
		// exactly like the delivered actionCard layout.
		cardButton("adopt_body_btn", "采纳修改", sign("adopt_body"), false),
		cardButton("reject_body_btn", "拒绝修改", sign("reject_body"), false),
		map[string]any{"tag": "markdown", "content": guide},
	}
	if u := protocol.SafeLink(item.Issue.URL); u != "" {
		elements = append(elements, map[string]any{"tag": "markdown",
			"content": "[工单页面](" + u + ")"})
	}
	if m := mentionMarkup(ids); m != "" {
		elements = append(elements, map[string]any{"tag": "markdown", "content": m})
	}
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": title},
			"template": "orange",
		},
		"body": map[string]any{"elements": elements},
	}
}

// startCard renders the discussion-converged「开始开发」card: a short human
// summary line and one signed button bound to the exact round token. There
// is no form — only the original proposer's click authorizes the create.
func (h *feishuHub) startCard(root, round string) map[string]any {
	return h.scopeStartCard(root, round, nil)
}

// scopeStartCard renders the「开始开发」card. When the round carries a
// durable multi-item ActiveScope (#957), the card shows the exact current
// proposal count, every item's local identity, title, duplicate-reuse
// target and proposal-local dependencies, plus exactly one authorized
// action: the same round-bound「开始开发」button, so the display, the
// authorization and the execution all read one ProposalScope. A paused
// scope renders its recoverable state without a button. A nil scope keeps
// the legacy single-item lightweight card unchanged.
func (h *feishuHub) scopeStartCard(root, round string, as *ActiveScope) map[string]any {
	desc := "需求范围看起来已经清楚了。点击下方按钮，我会整理当前讨论并创建 Issue 开始开发；若继续补充需求，此按钮即失效。"
	md := []string{desc}
	template := "green"
	if as != nil && len(as.Scope.Items) > 0 {
		if as.Paused {
			template = "grey"
			md = []string{"本次范围已按你的要求暂缓，开工入口已失效；继续讨论或明确恢复后会有新的开工入口。"}
		}
		lines := []string{"**本次范围共 " + strconv.Itoa(len(as.Scope.Items)) + " 项工单：**"}
		for _, p := range as.Scope.Items {
			line := "- " + clipRunes(p.Title, 80)
			if p.Decision == dialog.ProposalDecisionReuse {
				line += "（沿用 #" + clipRunes(strings.TrimPrefix(p.Reuse, "#"), 40) + "）"
			}
			if len(p.DependsOn) > 0 {
				line += "｜依赖：" + clipRunes(strings.Join(p.DependsOn, "、"), 120)
			}
			lines = append(lines, line)
		}
		md = append(md, strings.Join(lines, "\n"))
	}
	bind := cardBind{App: h.cfg.AppID, Project: h.cfg.Project, Root: root, Round: round, Action: "start"}.signed(h.cfg.AppSecret)
	buttons := []any{}
	if as == nil || !as.Paused {
		buttons = append(buttons, cardButton("start_dev_btn", "开始开发", bind, false))
	}
	buttons = append(buttons, map[string]any{"tag": "markdown", "content": "若卡片未启用，请到 Web Console 该会话操作。"})
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "需求讨论已收敛"},
			"template": template,
		},
		"body": map[string]any{"elements": append([]any{map[string]any{"tag": "markdown", "content": strings.Join(md, "\n\n")}}, buttons...)},
	}
}

// scopeStartCardExpired renders the read-only replacement for an expired
// previous round's「开始开发」card (#957): the round token it carried is no
// longer the conversation's valid one (replaced, cleared by a newer
// message, or consumed elsewhere), so the card must not keep offering a
// dead button. The bounded copy names the real recovery path — the next
// converged entry in the topic or the Web Console.
func (h *feishuHub) scopeStartCardExpired() map[string]any {
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "开始开发（入口已失效）"},
			"template": "grey",
		},
		"body": map[string]any{"elements": []any{map[string]any{"tag": "markdown",
			"content": "此开工入口已失效：本次范围已被新的讨论取代、暂缓或已执行。请在本话题继续发送消息，讨论收敛后会收到新的「开始开发」入口；也可到 Web Console 该会话操作。"}},
		},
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
		Status: str(v, "status"), Head: str(v, "head"), Digest: str(v, "digest"), Round: str(v, "round"),
		WaitID: str(v, "wait_id"), Option: str(v, "option"), Action: str(v, "action"), Sig: str(v, "sig")}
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
	if !b.verify(h.cfg.AppSecret) || b.App != h.cfg.AppID || b.Project != h.cfg.Project ||
		!validFsID(b.Root) || b.Action == "" {
		return "卡片数据校验失败，请使用最新卡片"
	}
	// A start button is pre-issue: it carries a round token instead of an
	// issue number and status, and only the original proposer may click it.
	if b.Action == "start" {
		if b.Issue != "" || b.Status != "" || b.Head != "" || b.Digest != "" || b.Round == "" {
			return "卡片数据校验失败，请使用最新卡片"
		}
	} else if b.Issue == "" || !cardAllowed(b.Status, b.Action) ||
		b.Action == "reply" && b.Status == "approval" && b.Head == "" {
		return "卡片数据校验失败，请使用最新卡片"
	}
	// An option bind is the question card's own credential: it must name the
	// exact waiting question it was rendered for and nothing else (#1065) —
	// a running Team's active Lead question or a persisted needs_input hold.
	if b.Option != "" && (b.Action != "reply" || (b.Status != "running" && b.Status != "needs_input") || b.WaitID == "") {
		return "卡片数据校验失败，请使用最新卡片"
	}
	if !h.allowedUser(openID) {
		return "未授权用户，禁止操作"
	}
	owner := h.cardConvLocked(chat, b.Root, b.Project, b.Issue)
	if b.Action == "start" {
		// A start button binds a round token instead of an issue: the
		// conversation is located by topic and proposer. On an opted-in
		// channel an already-bound conversation may start again (#952); the
		// legacy filter stays in force otherwise.
		owner = h.startConvLocked(chat, b.Root, openID)
	} else if b.Action == "approve" {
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

// cardBindVersion is the seen version token a signed card bind carries when
// it is not already the candidate head: a body proposal's digest or a start
// round. An approval's seen head stays in Event.Candidate, never duplicated.
func cardBindVersion(b cardBind) string {
	if b.Digest != "" {
		return b.Digest
	}
	if b.Action == "start" && b.Round != "" {
		return b.Round
	}
	return ""
}

// cardRequestID is the correlation identity shared with the Server action:
// approve uses the clicked card message id (so the persisted approval receipt
// updates the same card), every other action binds its callback event id.
func cardRequestID(b cardBind, eventID, msgID string) string {
	if b.Action == "approve" {
		return msgID
	}
	return "card-" + eventID
}

// handleCardAction answers one card.action.trigger callback: bounded parsing
// and prechecks plus dedup run inline; the desk read and the action run
// asynchronously under a fixed bound and replace the original card.
func (h *feishuHub) handleCardAction(ev *larkcallback.CardActionTriggerEvent) *larkcallback.CardActionTriggerResponse {
	if ev == nil || ev.EventV2Base == nil || ev.EventV2Base.Header == nil || ev.Event == nil ||
		ev.Event.Action == nil || ev.Event.Operator == nil || ev.Event.Context == nil {
		h.audit(auditFact{Entry: auditEntryCardCallback, Outcome: auditRejected,
			Reason: "卡片回调内容不完整"})
		return cardToast("error", "卡片回调内容不完整")
	}
	hd := ev.EventV2Base.Header
	if hd.AppID == "" || hd.AppID != h.cfg.AppID || hd.EventType != fsCardEvent || hd.EventID == "" {
		h.audit(auditFact{Entry: auditEntryCardCallback, Outcome: auditRejected,
			Reason: "卡片回调头校验失败"})
		return cardToast("error", "卡片回调头校验失败")
	}
	openID, chat, msgID := strings.TrimSpace(ev.Event.Operator.OpenID), ev.Event.Context.OpenChatID, ev.Event.Context.OpenMessageID
	if openID == "" || chat == "" || msgID == "" || !validFsID(msgID) {
		h.audit(auditFact{Entry: auditEntryCardCallback, Outcome: auditRejected,
			Actor: feishuActor(openID), RequestID: hd.EventID, MessageID: msgID,
			Reason: "卡片回调缺少操作者或会话"})
		return cardToast("error", "卡片回调缺少操作者或会话")
	}
	if h.cfg.socketChat != "" && chat != h.cfg.socketChat {
		h.audit(auditFact{Entry: auditEntryCardCallback, Outcome: auditRejected,
			Actor: feishuActor(openID), RequestID: hd.EventID, MessageID: msgID,
			Reason: "当前群未绑定工单操作", Effect: "chat=" + chat})
		return cardToast("error", "当前群未绑定工单操作")
	}
	// The platform reply budget is three seconds: refuse instead of queueing
	// behind a request that holds the engine lock for a long time.
	if !h.eng.mu.TryLock() {
		h.audit(auditFact{Entry: auditEntryCardCallback, Outcome: auditRejected,
			Actor: feishuActor(openID), RequestID: hd.EventID, MessageID: msgID,
			Reason: "正在处理其他请求，请稍后重试"})
		return cardToast("error", "正在处理其他请求，请稍后重试")
	}
	defer h.eng.mu.Unlock()
	b, text := parseCardAction(ev.Event.Action.Value, ev.Event.Action.FormValue)
	// An option click (#1065) answers with the exact signed choice, never
	// the editable form value; the same content guards still apply.
	if b.Action == "reply" && strings.TrimSpace(b.Option) != "" {
		text = strings.TrimSpace(b.Option)
	}
	if msg := h.reject(openID, chat, b, text); msg != "" {
		f := auditFact{Entry: auditEntryCardCallback, Outcome: auditRejected,
			Actor: feishuActor(openID), RequestID: hd.EventID, MessageID: msgID,
			Reason: msg}
		if b.verify(h.cfg.AppSecret) && b.App == h.cfg.AppID && b.Project == h.cfg.Project && validFsID(b.Root) {
			f.Project, f.Issue, f.Candidate = b.Project, b.Issue, b.Head
			f.Version = cardBindVersion(b)
			f.Effect = "action=" + b.Action
		} else {
			f.Effect = "unverified card bind"
		}
		h.audit(f)
		return cardToast("error", msg)
	}
	requestID := cardRequestID(b, hd.EventID, msgID)
	callbackAudit := auditFact{Project: b.Project, Issue: b.Issue, Entry: auditEntryCardCallback,
		Actor: feishuActor(openID), RequestID: requestID, MessageID: msgID,
		Candidate: b.Head, Version: cardBindVersion(b), Effect: "action=" + b.Action}
	// One logical click: both keys are consumed before the toast, so platform
	// redelivery and any replay reusing the same card can never execute twice.
	// A body-proposal click keys on the card plus the exact proposal token:
	// the persistent progress card outlives one proposal, so a later,
	// different proposal shown on the same card must stay clickable while a
	// repeated click on the same proposal is still refused. The accepted
	// audit fact is persisted atomically with the dedup receipt so an
	// interruption before the Server audit call can supplement it.
	dedupKey := fsDedupMid + msgID
	if b.Digest != "" {
		dedupKey += "\x00" + b.Digest
	}
	accepted := callbackAudit
	accepted.Outcome = auditAccepted
	acceptedEv := accepted.event(h.now())
	first, err := h.eng.acceptLockedAudit(nil, []protocol.Event{acceptedEv}, hd.EventID, dedupKey)
	if err != nil {
		h.audit(func() auditFact {
			f := callbackAudit
			f.Outcome, f.Reason = auditFailed, errMessage(err, h.secrets)
			return f
		}())
		h.logf("intake: card dedup persist: %s", errMessage(err, h.secrets))
		return cardToast("error", "卡片回调暂时无法处理，请稍后重试")
	}
	if !first {
		h.audit(func() auditFact {
			f := callbackAudit
			f.Outcome, f.Reason = auditDedup, "该卡片操作已提交过"
			return f
		}())
		return cardToast("error", "该卡片操作已提交过，请勿重复提交")
	}
	h.audit(accepted)
	h.eng.clearAuditInboxLocked(acceptedEv.ID)
	// The shared progress card is one persistent card written only by the
	// authoritative onProgress render. A callback on it never returns a raw
	// replacement card — that would overwrite the newest shared content for
	// every viewer — and never patches it from the callback path; the
	// acceptance toast plus the original-topic receipt below carry the
	// outcome. Independent action cards keep their original contract: the
	// raw processing card replaces the clicked card in place.
	sharedCard := false
	for _, c := range h.eng.st.st.Convs {
		if c.Kind == "feishu" && c.Root == b.Root && c.IssueID == b.Issue && c.ProgressCardID == msgID {
			sharedCard = true
			break
		}
	}
	resp := cardToast("success", "已受理，正在校验工单状态并执行")
	if sharedCard {
		// The shared progress card answers with the acceptance toast only, so
		// the response audit records exactly what was returned — the toast —
		// and never a processing card that was not, and no card version that
		// Feishu never received.
		resp = cardToast("success", "已受理，正在校验工单状态并执行；结果将在原话题回复")
		h.audit(auditFact{Project: b.Project, Issue: b.Issue, Entry: auditEntryCardResponse,
			Actor: feishuActor(openID), RequestID: requestID, MessageID: msgID,
			Candidate: b.Head, Outcome: auditReturned,
			Effect: "callback response acceptance toast"})
	} else {
		response := processingCard(b)
		resp.Card = &larkcallback.Card{Type: "raw", Data: response}
		h.audit(auditFact{Project: b.Project, Issue: b.Issue, Entry: auditEntryCardResponse,
			Actor: feishuActor(openID), RequestID: requestID, MessageID: msgID,
			Candidate: b.Head, Version: cardVersion(response), Outcome: auditReturned,
			Effect: "callback response processing card"})
	}
	// The card-action goroutine runs independently of the message workers
	// and keeps writing into the store (reference ledger, audits, saves)
	// after the toast the caller already received. Register it in inflight
	// before dispatch and release it only once runCardAction has returned,
	// so idle() also covers the callback path's trailing writes.
	h.inflight.Add(1)
	go func() {
		defer h.inflight.Add(-1)
		h.runCardAction(b, text, hd.EventID, msgID, openID, chat)
	}()
	return resp
}

// runCardAction re-reads the item, refuses a stale card, and only then
// performs one explicit desk action with the expected status bound; the
// server re-checks both at write time. Independent-card outcomes replace
// the clicked card in place; shared-progress-card outcomes go to the
// original topic as a receipt (sharedNotice), never onto the shared card.
func (h *feishuHub) runCardAction(b cardBind, text, eventID, msgID, openID, chat string) {
	ctx, cancel := context.WithTimeout(context.Background(), fsCardTimeout)
	defer cancel()
	if b.Action == "start" {
		h.runStartAction(b, openID, chat, ctx, msgID, eventID)
		return
	}
	shared := h.isProgressCard(b.Root, b.Issue, msgID)
	base := auditFact{Project: b.Project, Issue: b.Issue, Entry: auditEntryCardAction,
		Actor: feishuActor(openID), RequestID: cardRequestID(b, eventID, msgID),
		MessageID: msgID, Candidate: b.Head, Version: cardBindVersion(b),
		Effect: "action=" + b.Action}
	report := func(outcome, reason, effect string) {
		f := base
		f.Outcome, f.Reason = outcome, reason
		if effect != "" {
			f.Effect = "action=" + b.Action + " " + effect
		}
		h.audit(f)
	}
	fail := func(title, body string) {
		if shared {
			h.sharedNotice(b, eventID, title, body)
			return
		}
		h.updateCard(b, msgID, eventID, cardResult{title: title, body: body + " " + cardGuidance, color: "red"})
	}
	// The card entry supplies its authenticated actor/message provenance;
	// refusals before desk.Act are still one manual operation and are
	// persisted through the required AuditPreserver.
	cardAction := func() protocol.Action {
		req := "card-" + eventID
		if b.Action == "approve" {
			req = msgID
		}
		return protocol.Action{Project: b.Project, Issue: b.Issue, Action: b.Action, Text: text,
			Head: b.Head, Digest: b.Digest, RequestID: req, MessageID: msgID,
			Source: "feishu", Actor: "feishu:" + openID}
	}
	auditRefuse := func(reason, effect string) {
		a := cardAction()
		h.eng.recordManualAudit(ctx, manualAuditEvent(a, "rejected", reason, effect))
	}
	item, err := h.eng.desk.Item(ctx, b.Project, b.Issue)
	if err != nil {
		a := cardAction()
		h.eng.recordManualAudit(ctx, manualAuditEvent(a, "failed", errMessage(err, h.eng.secrets), "读取工单失败，操作未执行"))
		report(auditFailed, errMessage(err, h.secrets), "read item failed")
		fail("#"+b.Issue+" 操作未执行", "读取工单失败，"+errMessage(err, h.secrets))
		return
	}
	// A body-proposal decision is bound to the exact proposal token the card
	// showed; the desk re-checks proposer rules and the token inside its lock
	// at write time. It applies even on a closed issue — the honest refusal.
	// The shared progress card is written only by the authoritative
	// onProgress render: the committed decision triggers the Server's
	// progress tick, which re-renders the card without the decided proposal.
	// Every outcome of a shared-card decision — stale proposal, read
	// failure, act failure and success alike — reaches the original topic as
	// a receipt through the existing card_result notice/audit mechanism;
	// nothing is ever patched over the shared card from this path.
	if b.Action == "adopt_body" || b.Action == "reject_body" {
		if item.Proposal == nil || item.Proposal.ID == "" || item.Proposal.ID != b.Digest {
			effect := "当前没有待确认提案"
			if item.Proposal != nil && item.Proposal.ID != "" {
				effect = "当前提案 " + item.Proposal.ID
			}
			auditRefuse("提案已处理或有更新，请使用最新卡片。", effect)
			report(auditRejected, "提案已处理或有更新，请使用最新卡片。", "proposal stale")
			fail("#"+b.Issue+" 操作未执行", "提案已处理或有更新，请使用最新卡片。")
			return
		}
		a := cardAction()
		if actErr := h.eng.desk.Act(ctx, a); actErr != nil {
			// A write-time conflict (proposal already handled or replaced while
			// this card acted) is the same known refusal the pre-checks above
			// answer: keep the exact card wording instead of a generic failure.
			if errors.Is(actErr, protocol.ErrBodyConflict) {
				word, why := "提案已处理或有更新，请使用最新卡片。", "proposal stale at write time"
				if errors.Is(actErr, protocol.ErrBodyApplying) {
					// Keep the meaningful reason: the write is still in flight,
					// so the card must not claim the proposal is gone.
					word, why = "正文修改正在写入，请先核对写入结果。", "proposal applying at write time"
				}
				report(auditRejected, word, why)
				fail("#"+b.Issue+" 操作未执行", word)
				return
			}
			report(auditFailed, errMessage(causef("操作", h.eng.secrets, actErr), h.secrets), "proposal decision failed")
			fail("#"+b.Issue+" 操作失败", errMessage(causef("操作", h.eng.secrets, actErr), h.secrets))
			return
		}
		done := "已确认采纳正文修改"
		if b.Action == "reject_body" {
			done = "已拒绝正文修改提案"
		}
		report(auditAccepted, "", done)
		if shared {
			// The receipt must match the read-back truth per action: only an
			// adoption updates the body; a rejection leaves it unchanged, so
			// its receipt never claims the update.
			body := "正文已按提案更新，请在原话题查看后续进展。"
			if b.Action == "reject_body" {
				body = "正文保持不变，请在原话题查看后续进展。"
			}
			h.sharedNotice(b, eventID, "#"+b.Issue+" "+done, body)
			return
		}
		h.updateCard(b, msgID, eventID, cardResult{title: "#" + b.Issue + " " + done, body: "请在原话题查看后续进展。", color: "green"})
		return
	}
	if item.Issue.Closed {
		auditRefuse("工单已关闭。", "操作未执行，工单已关闭")
		report(auditRejected, "工单已关闭。", "issue closed")
		fail("#"+b.Issue+" 操作未执行", "工单已关闭。")
		return
	}
	if item.Status != b.Status {
		reason := "工单当前为" + statusText(item.Status) + "，请通过最新状态对应的入口操作。"
		auditRefuse(reason, "当前状态 "+item.Status+"；操作未执行")
		report(auditRejected, reason, "status changed")
		fail("#"+b.Issue+" 操作未执行", reason)
		return
	}
	a := cardAction()
	a.ExpectedStatus = b.Status
	// Return the waiting instance the card showed as expected_wait_id — an
	// explicit value or the empty string the card carried, so a reply can
	// never be applied to a replaced question. The server re-checks it.
	if (b.Action == "resume" || b.Action == "reply") && b.Status != "approval" {
		w := b.WaitID
		a.ExpectedWaitID = &w
	}
	// An option click carries its signed question credential (#1065): the
	// answer binds to the exact question the card showed, so the Server's
	// option guard verifies membership against that question — and rejects
	// an expired or already-answered one with a clear refusal.
	if b.Action == "reply" && strings.TrimSpace(b.Option) != "" {
		a.QuestionID = b.WaitID
	}
	// An approval candidate is acted on only at the exact signed head, for
	// both the approve and the rework reply; older candidates carry no head.
	if b.Status == "approval" {
		if checkCandidate(item) != nil || item.PR.Head != b.Head {
			effect := "当前没有可审批候选"
			if item.PR.Head != "" {
				effect = "当前候选 " + item.PR.Head
			}
			auditRefuse("候选已更新，请以最新卡片或 Web 工单操作为准。", effect)
			report(auditRejected, "候选已更新，请以最新卡片或 Web 工单操作为准。", "candidate changed")
			fail("#"+b.Issue+" 操作未执行", "候选已更新，请以最新卡片或 Web 工单操作为准。")
			return
		}
		a.Head = b.Head
	}
	actErr := h.eng.Act(ctx, a)
	if b.Action == "approve" {
		// Serialize the readback and patch with any deferred CI result.
		h.delivery.Lock()
		defer h.delivery.Unlock()
		it, readErr := h.eng.desk.Item(ctx, b.Project, b.Issue)
		result := h.approvalResult(b, it, actErr, readErr)
		same := readErr == nil && b.Head != "" && it.PR.Head == b.Head
		outcome, reason := auditAccepted, ""
		// #1106: the immediate callback's readback can already observe the
		// same closed-and-merged terminal state the deferred Server receipt
		// will later deliver. That state takes the same durable attempt claim
		// on the origin mid:<msgID> record and the same stable
		// "finish-<msgID>" fallback identity, so whichever path arrives first
		// patches and (if needed) falls back exactly once and the other is
		// suppressed by the claim — never two fallback notices with different
		// IDs for one card. A merged-but-not-yet-closed readback keeps the
		// ordinary best-effort updateCard semantics.
		terminal := same && terminalApprovalReceipt(it)
		switch {
		case same && it.PR.Merged:
			outcome = auditConfirmed
			if actErr != nil {
				reason = errMessage(actErr, h.secrets)
			}
		case actErr != nil:
			outcome, reason = auditFailed, errMessage(actErr, h.secrets)
		case readErr != nil:
			outcome, reason = auditUnconfirmed, errMessage(readErr, h.secrets)
		case !same:
			outcome, reason = auditRejected, "候选已更新"
		}
		report(outcome, reason, result.title+" "+result.body)
		if terminal {
			h.updateTerminalReceiptCard(b, msgID, "finish-"+msgID, result)
		} else {
			h.updateCard(b, msgID, eventID, result)
		}
		return
	}
	if actErr != nil {
		if b.Action == "reply" {
			// Follow Engine.Act's sentinel mapping. A 503 unknown outcome is
			// never a definite failure: tell the operator to verify on the
			// Web ticket instead of resubmitting, and record it as
			// unconfirmed. Only an explicit refusal (409 reply conflict) may
			// assert the reply was not written. A free-input reply's other
			// failures are plain write failures: the reply was not sent and
			// the operator may retry. An option click (#1065) reports 未写入
			// only on that explicit refusal; any other failure of a signed
			// choice stays unconfirmed (待核实) — never a definite claim.
			option := strings.TrimSpace(b.Option) != ""
			var pe *phaseErr
			if errors.As(actErr, &pe) {
				if pe.Status == 503 {
					report(auditUnconfirmed, errMessage(actErr, h.secrets), "reply result unknown")
					fail("#"+b.Issue+" 答复待核实", "答复写入结果未确认，请勿重复提交；请前往 Web Console 这张工单核对原问题。"+errMessage(actErr, h.secrets))
					return
				}
				if pe.Status == 409 {
					reply := errMessage(actErr, h.secrets)
					report(auditFailed, reply, "reply refused, not sent")
					fail("#"+b.Issue+" 答复未发送", replyFailureText(reply, option))
					return
				}
			}
			reply := errMessage(actErr, h.secrets)
			if !option {
				report(auditFailed, reply, "reply not sent")
				fail("#"+b.Issue+" 答复未发送", replyFailureText(reply, false))
				return
			}
			report(auditUnconfirmed, reply, "reply result unknown")
			fail("#"+b.Issue+" 答复待核实", "答复写入结果未确认，请勿重复提交；请前往 Web Console 这张工单核对原问题。"+reply)
			return
		}
		report(auditFailed, errMessage(actErr, h.secrets), "desk action failed")
		fail("#"+b.Issue+" 操作失败", errMessage(actErr, h.secrets))
		return
	}
	done := "已提交恢复请求"
	if b.Action == "reply" {
		done = "已提交补充要求"
		switch b.Status {
		case "approval":
			done += "，申请返工"
		case "running", "needs_input":
			done = "已提交答复"
		}
	}
	report(auditAccepted, "", done)
	// The completed answer replaces the clicked card; an option answer names
	// the chosen choice on the receipt.
	body := "请在原话题查看后续进展。"
	if b.Action == "reply" && b.Status == "needs_input" && strings.TrimSpace(b.Option) != "" {
		done = "已提交所选答复：" + clipRunes(strings.TrimSpace(b.Option), 60)
	}
	h.updateCard(b, msgID, eventID, cardResult{title: "#" + b.Issue + " " + done, body: body, color: "green"})
}

// isProgressCard reports whether msgID is the shared progress card of the
// bound original topic for this issue. The callback thread only; it reads
// the store under the engine lock and never mutates it.
func (h *feishuHub) isProgressCard(root, issue, msgID string) bool {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	for _, c := range h.eng.st.st.Convs {
		if c.Kind == "feishu" && c.Root == root && c.IssueID == issue && c.ProgressCardID == msgID {
			return true
		}
	}
	return false
}

// sharedNotice reports one shared-progress-card decision outcome in the
// original topic as a plain receipt, reusing the card_result notice and its
// audit trail: the shared card itself is written only by the authoritative
// onProgress render — never patched from the callback path, never replaced
// by a result card — so the card a viewer sees always matches the Server's
// last authoritative tick, and a failed receipt send is audited on its own
// without ever being reported as the decision's outcome.
func (h *feishuHub) sharedNotice(b cardBind, eventID, title, body string) {
	base := auditFact{Project: b.Project, Issue: b.Issue, Entry: auditEntryCardNotice,
		RequestID: "cardres-" + eventID, Candidate: b.Head, Version: cardBindVersion(b),
		Outcome: auditSent, Effect: "shared card decision receipt action=" + cardRequestID(b, eventID, "")}
	att := h.beginAttempt(auditAttemptMeta{Kind: "card_notice", Target: b.Root,
		RequestID: "cardres-" + eventID}, base)
	id, err := h.cardNotice(b.Root, eventID, title+"。"+body)
	base.MessageID = id
	if err != nil {
		base.Outcome = auditFailed
		if fsOutcomeUnknown(err) {
			base.Outcome = auditUnconfirmed
		}
		base.Reason = errMessage(err, h.secrets)
	}
	h.finishAttempt(att, base)
}

// runStartAction executes one explicitly authorized「开始开发」click: it
// re-locates the still-unbound discussion conversation for the original
// proposer and delegates to the engine, which re-checks the proposer, the
// round token and every create guard inside its lock.
func (h *feishuHub) runStartAction(b cardBind, openID, chat string, ctx context.Context, msgID, eventID string) {
	base := auditFact{Project: b.Project, Entry: auditEntryCardAction, Actor: feishuActor(openID),
		RequestID: cardRequestID(b, eventID, msgID), MessageID: msgID, Version: b.Round,
		Effect: "action=start"}
	report := func(outcome, reason, effect string) {
		f := base
		f.Outcome, f.Reason = outcome, reason
		if effect != "" {
			f.Effect += " " + effect
		}
		h.audit(f)
	}
	fail := func(title, body string) {
		// No issue was created, so the ticket-progress guidance would
		// mislead. The original card's buttons are already replaced and its
		// message id is consumed by dedup, so the only real recovery is the
		// existing flow: continue the conversation in the original topic and
		// click a fresh「开始开发」entry on a newly delivered card.
		h.updateCard(b, msgID, eventID, cardResult{title: title,
			body:  body + " 本次未创建 Issue，工单无变化；本卡片的按钮已失效，请在本话题继续发送消息，讨论收敛后会收到新的「开始开发」入口。",
			color: "red"})
	}
	user := fsIdentity(fsChatGrp, chat, b.Root, openID)
	h.eng.mu.Lock()
	id, owner := "", ""
	for _, c := range h.eng.st.st.Convs {
		if c.Kind != "feishu" || c.Root != b.Root || c.Project != h.cfg.Project ||
			!h.eng.fsBotMatch(c) ||
			(c.User != user && c.User != fsIdentity(fsChatP2P, chat, b.Root, openID)) {
			continue
		}
		if c.DevRound != "" && c.DevRound == b.Round {
			id, owner = c.ID, c.User
			break
		}
		if id == "" {
			id, owner = c.ID, c.User
		}
	}
	// The clicked card's message id travels with the start request itself
	// (StartDevelopment's card argument); the engine records it only after
	// the round token is verified, so an unauthenticated selection here
	// never writes shared staging (#954).
	h.eng.mu.Unlock()
	if id == "" {
		report(auditRejected, "未找到仍有效的需求讨论会话，请继续发送消息后再试。", "discussion missing")
		fail("开工入口未执行", "未找到仍有效的需求讨论会话，请继续发送消息后再试。")
		return
	}
	// The contract round runs the model: it needs the discussion budget,
	// not the short desk-action one.
	long, cancel := context.WithTimeout(context.Background(), h.eng.cfg.timeout()+2*time.Minute)
	defer cancel()
	turn, err := h.eng.StartDevelopment(long, owner, id, b.Round, msgID)
	// The clicked card was this round's recorded「开始开发」slot card; the
	// round is now consumed and the card itself is patched to its result
	// below, so the slot must not later trigger a second (expired) patch
	// over that result (#957).
	h.eng.mu.Lock()
	if c := h.eng.st.st.Convs[id]; c != nil && c.StartCard != nil && c.StartCard.Round == b.Round {
		c.StartCard = nil
		if serr := h.eng.st.save(); serr != nil {
			h.logf("intake: feishu 开工入口槽位清除未持久化: %s", errMessage(serr, h.secrets))
		}
	}
	h.eng.mu.Unlock()
	// #957: the stable per-start progress card for the durable group this
	// exact round authorized goes out regardless of the round's outcome:
	// a partial or interrupted group reports its actual created/released
	// counts, reason and recovery entry before the clicked card is patched.
	// The group is resolved by the clicked card's own round token — never
	// the conversation-wide newest group — so a stale or legacy callback can
	// only ever deliver its own start's receipts. The stable group key keeps
	// exactly one card per group across restarts and replayed callbacks
	// (patch-on-changed-receipt); a failed send never blocks the display
	// path and rebuilds through the existing delivery recovery.
	if g, ok := h.scopeGroupForRound(id, b.Round); ok {
		h.sendScopeGroupCard(id, b.Root, g.ID, eventID)
	}
	if err != nil {
		report(auditFailed, errMessage(err, h.secrets), "start development failed")
		if turn.Item != nil {
			// The round failed after the issue bound (e.g. the binding persist):
			// the known result is reported as such — the issue exists, the
			// progress slot stays claimed for this clicked card, and the topic
			// fallback notice of the patch below repeats the known result —
			// never a claim that nothing was created (#954). The display claim
			// runs first (an atomic yield-or-write decision under the lock):
			// a display whose write right was taken by an expired progress
			// render yields outright, the hold closes right after, and the
			// hold only closes after the dispatched display PATCH has returned
			// otherwise — so the start display can never land behind (and
			// overwrite) a same-card progress write. No compensation write
			// exists.
			if !h.claimStartCardWrite(id, turn.Item.Issue.ID) {
				// Yielded display: the persistent slot claim and the confirmed
				// pre-issue card send are the evidence for the re-bind itself
				// (#954 attribution) — the ledger ref is re-bound to the known
				// issue regardless of the notice. The topic notice that names
				// the issue is only the disclosure evidence (#999): the entry
				// counts as disclosed only when that notice is confirmed
				// delivered; a lost or unconfirmed notice keeps the ref
				// attributed but undisclosed.
				h.settleProgressHold(id, turn.Item.Issue.ID)
				_, nerr := h.cardNotice(b.Root, eventID, "已建单 #"+turn.Item.Issue.ID+"，开工展示让位于进展卡片："+
					clipRunes(errMessage(err, h.secrets), 200)+" 进度将继续更新在本卡片。")
				h.bindStartCardFSRef(id, b.Project, turn.Item.Issue.ID, msgID, nerr == nil)
				return
			}
			if outcome := h.updateCard(b, msgID, eventID, cardResult{title: "已建单 #" + turn.Item.Issue.ID + "，开工展示未完成",
				body:  errMessage(err, h.secrets) + " 工单已创建且进度将继续更新在本卡片；请到工单页面核对接下来的进展。",
				color: "orange"}); outcome == auditConfirmed {
				// The confirmed known-issue display re-binds the pre-issue
				// card ref to the real issue (#954); a failed or unknown
				// PATCH records nothing here.
				h.bindStartCardFSRef(id, b.Project, turn.Item.Issue.ID, msgID, true)
			}
			h.settleProgressHold(id, turn.Item.Issue.ID)
			return
		}
		// No issue was returned bound to this round — but that alone does not
		// prove none was created: a dispatched create whose outcome stayed
		// unknown keeps its durable Pending journal (#954), and a multi-item
		// start keeps its per-item durable receipts in the round's start group
		// (#957). Only a journal-free, receipt-free failure may claim that
		// nothing was created. A partial group always shows its actual
		// created/released counts and points at the progress card already
		// delivered above — never the misleading "nothing created" claim.
		h.eng.mu.Lock()
		createUnverified := false
		if c := h.eng.st.st.Convs[id]; c != nil {
			createUnverified = c.Pending != nil
		}
		h.eng.mu.Unlock()
		if createUnverified {
			report(auditFailed, errMessage(err, h.secrets), "start development failed; create outcome unverified")
			// The result card replaces the whole original card, so this card
			// carries no buttons any more and its message id is consumed by
			// dedup: the recovery hint must name an operation that actually
			// exists — continuing the conversation in the topic, whose next
			// start entry reconciles the journalled request (#954).
			h.updateCard(b, msgID, eventID, cardResult{title: "开工未完成，建单结果未核实",
				body:  errMessage(err, h.secrets) + " 此前提交的建单可能已创建工单，也可能没有，正在按原请求核对：请到工单页面核对；本卡片的按钮已失效，请在本话题继续发送消息，后续「开始开发」入口会先核对原请求，不会重复建单。",
				color: "orange"})
			return
		}
		// #957: a partial start group's confirmed receipts are facts — the
		// clicked card reports the actual counts of the group this exact
		// round authorized (never another start's receipts) instead of
		// claiming that nothing was created; the full per-item receipt is
		// the「开工进度」card sent above.
		g, hasGroup := h.scopeGroupForRound(id, b.Round)
		// #957: the exact round's durable terminal fact is read before any
		// partial handling. A stale click on a completed round's retired card
		// lands here with an expiry error, but the group is RoundDone with
		// confirmed creates: the truthful receipt is「开工完成」with the
		// actual counts and no resume hint — never a partial-failure card
		// that tells the user to resume work that is already complete. The
		// refusal itself is audited with the error cause.
		if hasGroup && g.Phase == RoundDone {
			report(auditFailed, errMessage(err, h.secrets),
				"start entry refused; round already completed created="+strconv.Itoa(g.CountCreated())+" released="+strconv.Itoa(g.CountReleased()))
			h.updateCard(b, msgID, eventID, cardResult{title: "开工完成",
				body: "本次开工共 " + strconv.Itoa(len(g.Items)) + " 项：实际已建 " + strconv.Itoa(g.CountCreated()) +
					" 项、已放行 " + strconv.Itoa(g.CountReleased()) + " 项，逐项回执见「开工进度」卡片；各工单的后续进展在各自的进展卡片中更新。本卡片按钮已失效。",
				color: "green"})
			return
		}
		if hasGroup && g.HasConfirmedCreates() {
			report(auditFailed, errMessage(err, h.secrets),
				"start development failed; partial receipts preserved created="+strconv.Itoa(g.CountCreated())+" released="+strconv.Itoa(g.CountReleased()))
			h.updateCard(b, msgID, eventID, cardResult{title: "开工部分完成",
				body: "本次开工实际已建 " + strconv.Itoa(g.CountCreated()) + " 项、已放行 " + strconv.Itoa(g.CountReleased()) +
					" 项，已确认的结果保持不变；未完成事项的中断原因：" + clipRunes(g.Reason, 200) +
					" 完整逐项回执见上方「开工进度」卡片；请在本话题继续发送消息，新的「开始开发」入口会按未完成事项继续，不会重复建单。",
				color: "orange"})
			return
		}
		fail("开工入口未执行", errMessage(err, h.secrets))
		return
	}
	if turn.Item != nil {
		f := base
		f.Issue = turn.Item.Issue.ID
		f.Outcome, f.Effect = auditAccepted, "action=start created #"+turn.Item.Issue.ID
		h.audit(f)
		// The progress slot was already claimed for this clicked card when the
		// issue was bound (Engine.StartDevelopment), so progress ticks PATCH
		// this exact message even while this display patch is in flight or
		// after a failed or unknown one: an update failure only restores the
		// display via the fallback notice and never produces a second card
		// (#954). The confirmed patch alone re-binds the pre-issue ledger ref
		// to the real issue — that attribution stays tied to the confirmed
		// display, as before.
		// If the hold budget expired while this display was still undelivered
		// and progress claimed the card's write right, the display yields to
		// that render: the start result is reported by the topic notice
		// instead of a display write that could land on top of newer
		// progress (#954). Otherwise the claim grants the write and the
		// hold only closes after this PATCH returns.
		if !h.claimStartCardWrite(id, turn.Item.Issue.ID) {
			// Yielded display: the binding evidence is the confirmed issue
			// (turn.Item), the pre-issue card ref recorded at the confirmed
			// send, and this exact message's persistent slot claim — never a
			// display PATCH (none went out) and never the progress write's
			// own outcome, which may still fail or stay unknown (#954). The
			// re-bind carries only the slot evidence (#954 attribution); the
			// notice is the disclosure evidence (#999) — Disclosed waits for
			// its confirmed delivery, a lost notice stays undisclosed.
			h.settleProgressHold(id, turn.Item.Issue.ID)
			_, nerr := h.cardNotice(b.Root, eventID, "已建单 #"+turn.Item.Issue.ID+"，开始开发；开工展示让位于进展卡片，进度将继续更新在本卡片。")
			h.bindStartCardFSRef(id, b.Project, turn.Item.Issue.ID, msgID, nerr == nil)
			return
		}
		outcome := h.updateCard(b, msgID, eventID, cardResult{title: "已建单 #" + turn.Item.Issue.ID + "，开始开发",
			body: clipRunes(turn.Reply, 600), color: "green"})
		if outcome == auditConfirmed {
			h.recordCardFSRef(id, b.Project, turn.Item.Issue.ID, msgID, "start", true)
		}
		h.settleProgressHold(id, turn.Item.Issue.ID)
		return
	}
	// The create was refused by an existing guard (duplicates awaiting
	// confirmation, already-bound issue): the reply carries the next step.
	// Even here the display never contradicts durable receipts, and it binds
	// to the group this exact round authorized (#957). A completed group is
	// authoritative for success as well as error: a multi-item start whose
	// per-item facts live only in the group receipt (Turn.Item nil) is a
	// success and must never be reported as「尚未创建 Issue」. A partial
	// group shows its actual counts; an unresolved-only refusal (duplicates
	// awaiting confirmation, no confirmed receipt of its own) keeps the
	// legacy wording.
	rejected := "尚未创建 Issue"
	g, hasGroup := h.scopeGroupForRound(id, b.Round)
	switch {
	case hasGroup && g.Phase == RoundDone:
		f := base
		f.Outcome, f.Effect = auditAccepted,
			"action=start group done created="+strconv.Itoa(g.CountCreated())+" released="+strconv.Itoa(g.CountReleased())
		h.audit(f)
		h.updateCard(b, msgID, eventID, cardResult{title: "开工完成",
			body: "本次开工共 " + strconv.Itoa(len(g.Items)) + " 项：实际已建 " + strconv.Itoa(g.CountCreated()) +
				" 项、已放行 " + strconv.Itoa(g.CountReleased()) + " 项，逐项回执见「开工进度」卡片；各工单的后续进展在各自的进展卡片中更新。",
			color: "green"})
		return
	case hasGroup && g.HasConfirmedCreates():
		rejected = "部分结果已确认：已建 " + strconv.Itoa(g.CountCreated()) + " 项、已放行 " +
			strconv.Itoa(g.CountReleased()) + " 项，逐项回执见「开工进度」卡片；剩余事项未创建 Issue"
	}
	report(auditRejected, clipRunes(turn.Reply, 400), "create refused")
	h.updateCard(b, msgID, eventID, cardResult{title: rejected, body: clipRunes(turn.Reply, 900), color: "orange"})
}

// cardNotice reports one outcome in the original topic under its own timeout
// and returns the platform reply receipt (message id) for the audit trail.
func (h *feishuHub) cardNotice(root, eventID, text string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	id, err := h.cli.replyReceipt(ctx, root, "cardres-"+eventID, text)
	if err != nil {
		h.logf("intake: card result notice: %s", errMessage(err, h.secrets))
	}
	return id, err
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
		h.audit(auditFact{Entry: auditEntryCardCallback, Outcome: auditRejected,
			Reason: "卡片回调校验失败"})
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "卡片回调校验失败"})
		return true
	}
	var ev larkcallback.CardActionTriggerEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		h.audit(auditFact{Entry: auditEntryCardCallback, Outcome: auditIgnored,
			Reason: "卡片回调内容不完整"})
		writeJSON(w, http.StatusOK, cardToast("error", "卡片回调内容不完整"))
		return true
	}
	writeJSON(w, http.StatusOK, h.handleCardAction(&ev))
	return true
}
