package connector

import "strings"

// fsRef is the shared, persistable reference to one concrete Feishu message:
// a later ordinary message, an assistant reply, or an issue card. It is the
// contract that discussion continuity, card updates, and issue evidence all
// use to point at an exact platform fact.
//
// Isolation is strict: a fsRef is only valid inside its (bot AppID, project,
// chat, topic root) scope, and for p2p chats inside the sender identity
// (Who, built by fsIdentity). A ref from one scope must never resolve in
// another bot, project, chat, topic, or p2p sender.
//
// A fsRef stores no attachment content and no credentials: Text carries only
// the already-clipped disclosable plain text (fsContent/fsText output), and
// Fact is a bounded locator such as "comment:<id>", "review:<id>" or
// "card:<template_id>", never secret material.
type fsRef struct {
	AppID   string `json:"app_id,omitempty"`  // bot that owns the message (bot isolation)
	Project string `json:"project,omitempty"` // project the message belongs to
	Chat    string `json:"chat,omitempty"`    // chat (group or p2p) open chat id
	Root    string `json:"root,omitempty"`    // topic root message id; chat anchor for p2p
	Who     string `json:"who,omitempty"`     // isolated engine identity, p2p scoped to sender
	MsgID   string `json:"msg_id,omitempty"`  // exact message or card message id
	Kind    string `json:"kind,omitempty"`    // fsRefUser, fsRefAssistant or fsRefCard
	Author  string `json:"author,omitempty"`  // user open_id, or the bot AppID for assistant/card
	Text    string `json:"text,omitempty"`    // disclosable plain text only (no attachments)
	Issue   string `json:"issue,omitempty"`   // issue number when the fact belongs to an issue
	Fact    string `json:"fact,omitempty"`    // precise issue or review fact location
}

// Reference kinds shared by ordinary messages, assistant replies and cards.
const (
	fsRefUser      = "user"
	fsRefAssistant = "assistant"
	fsRefCard      = "card"
)

// ref builds the reference of the enqueued incoming message itself. The
// scope fields mirror fsJob exactly, so the reference stays valid wherever
// the job was accepted.
func (job fsJob) ref() fsRef {
	return fsRef{
		AppID:   job.AppID,
		Project: job.Project,
		Chat:    job.Chat,
		Root:    job.Root,
		Who:     job.Who,
		MsgID:   job.MsgID,
		Kind:    fsRefUser,
		Author:  job.User,
		Text:    job.Text,
	}
}

// fsAssistantRef builds the reference of a reply the bot itself sent in the
// same scope as an incoming job.
func fsAssistantRef(job fsJob, msgID string) fsRef {
	return fsRef{
		AppID:   job.AppID,
		Project: job.Project,
		Chat:    job.Chat,
		Root:    job.Root,
		Who:     job.Who,
		MsgID:   msgID,
		Kind:    fsRefAssistant,
		Author:  job.AppID,
	}
}

// fsCardRef builds the reference of an issue card the bot posted. The card
// is anchored to an issue, and Fact may carry a more precise location (for
// example a review item id) when the card represents one specific fact.
func fsCardRef(job fsJob, msgID, issue, fact string) fsRef {
	ref := fsAssistantRef(job, msgID)
	ref.Kind = fsRefCard
	ref.Issue = issue
	ref.Fact = fact
	return ref
}

// maxFSRefs bounds the shared reference ledger: it holds recent messages,
// assistant replies and cards per bot; the oldest entries are dropped when
// the bound is exceeded, and a ref whose lookup window has already passed
// simply resolves as absent — a reply then travels without quote context.
const maxFSRefs = 1000

// recordFSRef persists one shared reference in the connector store.
//
// Lock convention: recordFSRef takes eng.mu itself (the same convention as
// the hub's other store-touching helpers), so callers must not already hold
// eng.mu. The save happens inside the same critical section, so a
// concurrent resolve never observes an uncommitted append and a restart
// cannot lose a recorded ref whose enqueue was accepted. Re-recording the
// same message (same bot + message id) upserts in place — a re-delivered
// event or a refreshed card never duplicates a ledger entry. A ref without
// a provable bot/chat/message scope is rejected, never recorded on trust.
// A failed save rolls the whole mutation back: memory, the cap trim and
// any upsert all return to the pre-call state, so the ledger never holds
// a ref that a restart would lose (a recorded ref whose enqueue was
// accepted must not survive only in memory).
func (h *feishuHub) recordFSRef(ref fsRef) error {
	if ref.AppID == "" || ref.Chat == "" || ref.MsgID == "" || ref.Kind == "" {
		return failf("feishu", "引用缺少 bot/chat/消息标识，拒绝记录")
	}
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	prev := h.eng.st.st.Refs
	refs := append([]fsRef(nil), prev...)
	for i := range refs {
		if refs[i].AppID == ref.AppID && refs[i].MsgID == ref.MsgID {
			refs[i] = ref
			h.eng.st.st.Refs = refs
			if err := h.eng.st.save(); err != nil {
				h.eng.st.st.Refs = prev
				return err
			}
			return nil
		}
	}
	refs = append(refs, ref)
	if len(refs) > maxFSRefs {
		refs = append(refs[:0], refs[len(refs)-maxFSRefs:]...)
	}
	h.eng.st.st.Refs = refs
	if err := h.eng.st.save(); err != nil {
		h.eng.st.st.Refs = prev
		return err
	}
	return nil
}

// fsQuoteRunes bounds the quoted excerpt surfaced to the discussion: the
// annotation must stay a bounded, single-purpose context line, never a
// re-delivery of the whole original message.
const fsQuoteRunes = 200

// quoteContext resolves the job's quoted message (parent_id) into one
// bounded annotation line the discussion sees ahead of the sender's own
// words. Resolution stays inside the strict fsRef scope: a quote of another
// topic, another private chat, another sender's private message, another
// bot or an unknown id is never revealed — the annotation then says only
// that the quote is out of the quotable range, never its content. Quoting
// carries context, never authority: the annotation names the author and the
// disclosable fact, and grants no start-work power, no association and no
// access to attachments.
func (h *feishuHub) quoteContext(job fsJob) string {
	if job.ParentID != "" {
		return h.quoteByID(job)
	}
	// No explicit quote: a same-topic follow-up continues the recent shared
	// context when one exists in the ledger. Only a bounded excerpt of the
	// last few same-topic messages travels with the turn — never the whole
	// conversation, never another topic's content and never attachments.
	refs := h.recentFSRefs(job, fsQuoteRecentMax)
	if len(refs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(refs))
	for _, ref := range refs {
		author := ""
		switch ref.Kind {
		case fsRefUser:
			author = "同话题成员（ID 尾号 " + fsIDTail(ref.Author) + "）"
			if ref.Author == job.User {
				author = "你自己"
			}
		case fsRefAssistant:
			author = "助手"
		default:
			continue
		}
		if ref.Text == "" {
			parts = append(parts, author+"：（无文字内容）")
			continue
		}
		parts = append(parts, author+"："+clipRunes(oneLine(ref.Text), fsQuoteRunes))
	}
	if len(parts) == 0 {
		return ""
	}
	return "[接话上下文（同话题最近消息）] " + strings.Join(parts, "；")
}

// fsQuoteRecentMax bounds how many recent same-topic messages a follow-up
// without an explicit quote carries as context. It must comfortably exceed
// a burst of several members interjecting in turn: with a two-entry window
// a member who says "按李四刚才的建议继续" after three or more people spoke
// loses the referenced message, so the discussion continues without its
// context basis (#999). The window stays bounded: each entry is a clipped,
// tail-labelled excerpt, and anything older resolves only through an
// explicit quote while its ref is still in the ledger window.
const fsQuoteRecentMax = 20

// quoteByID resolves one explicit parent_id quote into a single bounded,
// author-named annotation line. Resolution stays inside the strict fsRef
// scope: a quote of another topic, another private chat, another sender's
// private message, another bot or an unknown id is never revealed — the
// annotation then says only that the quote is out of the quotable range,
// never its content. Quoting carries context, never authority: the
// annotation names the author and the disclosable fact, and grants no
// start-work power, no association and no access to attachments.
func (h *feishuHub) quoteByID(job fsJob) string {
	ref, ok := h.resolveFSRef(job, job.ParentID)
	if !ok {
		return "[引用：所引用的消息不在当前可引用范围（其他话题、他人私聊或已超出记录窗口），仅按本条文字理解]"
	}
	switch ref.Kind {
	// The annotation replaces the previous generic "同一话题成员" label
	// with a stable per-sender tail so two speakers in one topic stay
	// distinguishable.
	case fsRefUser:
		who := "同话题成员（ID 尾号 " + fsIDTail(ref.Author) + "）"
		if ref.Author == job.User {
			who = "你自己"
		}
		if ref.Text == "" {
			return "[引用" + who + "之前的消息（无文字内容）]"
		}
		return "[引用" + who + "之前的消息：" + clipRunes(oneLine(ref.Text), fsQuoteRunes) + "]"
	case fsRefAssistant:
		if ref.Text == "" {
			return "[引用助手的回复]"
		}
		return "[引用助手的回复：" + clipRunes(oneLine(ref.Text), fsQuoteRunes) + "]"
	case fsRefCard:
		fact := ""
		if ref.Fact != "" {
			fact = "，位置 " + ref.Fact
		}
		// An unbound card is rendered by its confirmed type alone: only the
		// "start" fact is the start-work entry; a pre-issue draft card keeps
		// its accurate round locator; anything else stays generic. The
		// locator is bounded either way — never a token, identity or old
		// issue guess.
		if ref.Issue == "" {
			switch {
			case ref.Fact == "start":
				return "[引用开工入口卡片（尚未绑定工单）" + fact + "]"
			case fsRoundFact(ref.Fact):
				return "[引用建单前草稿卡片（尚未绑定工单）" + fact + "]"
			default:
				return "[引用尚未绑定工单的卡片" + fact + "]"
			}
		}
		return "[引用工单 #" + ref.Issue + " 的卡片" + fact + "]"
	}
	return ""
}

// fsRoundFact reports whether the fact is a bounded pre-issue draft-card
// locator: "round:" followed by digits only. It gates the draft-card quote
// label so a similar-looking fact cannot masquerade as a round.
func fsRoundFact(fact string) bool {
	rest, ok := strings.CutPrefix(fact, "round:")
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// fsIDTail renders a stable, bounded speaker label from the sender's
// platform id: the last few characters. It distinguishes speakers of one
// topic without disclosing the full open_id or any profile data.
func fsIDTail(id string) string {
	r := []rune(id)
	if len(r) > 4 {
		r = r[len(r)-4:]
	}
	if len(r) == 0 {
		return "未知"
	}
	return string(r)
}

// recentFSRefs returns up to limit recent refs of the job's strict scope in
// ledger order (oldest first among the returned window), excluding the
// incoming message itself. Only quotable conversation kinds (user and
// assistant messages) count toward the window: issue cards are filtered
// before truncation, so newly recorded cards can never squeeze the last
// visible conversation out of a bounded follow-up context. The same isolation rules as resolveFSRef apply:
// group refs need the same non-empty topic root, p2p refs the same sender
// identity under any later root of the same chat. Unknown scope never
// matches.
func (h *feishuHub) recentFSRefs(job fsJob, limit int) []fsRef {
	if job.AppID == "" || job.Chat == "" {
		return nil
	}
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	var out []fsRef
	for _, ref := range h.eng.st.st.Refs {
		if ref.MsgID == "" || ref.MsgID == job.MsgID || ref.AppID != job.AppID ||
			ref.Chat != job.Chat || ref.Project != job.Project {
			continue
		}
		if ref.Kind != fsRefUser && ref.Kind != fsRefAssistant {
			continue
		}
		if job.Kind == fsChatP2P {
			if job.Who == "" || ref.Who != job.Who {
				continue
			}
		} else if ref.Root == "" || ref.Root != job.Root {
			continue
		}
		out = append(out, ref)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// recordUserRef persists the reference of one accepted incoming message so
// later turns can quote it. The round never fails on ledger trouble: the
// save failure is logged with its bounded cause and the discussion continues;
// a lost entry only means later quotes of that message resolve as absent.
func (h *feishuHub) recordUserRef(job fsJob) {
	if err := h.recordFSRef(job.ref()); err != nil {
		h.logf("intake: feishu 引用记录保存失败（本轮继续，后续引用该消息可能不可见）：%s", errMessage(err, h.secrets))
	}
}

// recordReplyRef persists the reference of one reply the bot actually sent
// (provider confirmed the message id). Same best-effort convention as
// recordUserRef.
func (h *feishuHub) recordReplyRef(job fsJob, msgID, text string) {
	if msgID == "" {
		return
	}
	ref := fsAssistantRef(job, msgID)
	ref.Text = clipRunes(text, fsMaxContentRunes)
	if err := h.recordFSRef(ref); err != nil {
		h.logf("intake: feishu 引用记录保存失败（回复已送达，后续引用该回复可能不可见）：%s", errMessage(err, h.secrets))
	}
}

// resolveFSRef resolves one exact referenced message id inside the job's
// scope. The lookup never widens: only the same bot, project, chat and —
// in a group — the same topic root resolve, and an empty topic root never
// matches (empty or unprovable scope is never relaxed). Group refs are
// public inside their topic: a different sender in the same topic may
// resolve them. A p2p ref resolves only for the same real sender identity
// (Who) but under any later message root of the same chat, so a private
// discussion can keep quoting earlier content. Unknown ids resolve as
// absent, never as a guess.
func (h *feishuHub) resolveFSRef(job fsJob, msgID string) (fsRef, bool) {
	if msgID == "" || job.AppID == "" || job.Chat == "" {
		return fsRef{}, false
	}
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	for _, ref := range h.eng.st.st.Refs {
		if ref.MsgID != msgID || ref.AppID != job.AppID ||
			ref.Chat != job.Chat || ref.Project != job.Project {
			continue
		}
		if job.Kind == fsChatP2P {
			if job.Who == "" || ref.Who != job.Who {
				continue
			}
			return ref, true
		}
		if ref.Root == "" || ref.Root != job.Root {
			continue
		}
		return ref, true
	}
	return fsRef{}, false
}
