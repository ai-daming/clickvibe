package connector

import (
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// Shared Feishu group-topic session memory (#999) ------------------------
//
// A group topic (bot, chat, topic root) shares one durable native CLI
// session across its members: the session keys on the topic boundary, so a
// member who says "按李四刚才的建议继续" after many interjections still
// sits in a session that remembers every earlier same-topic turn — beyond
// any bounded per-request window. The session's memory is built only from
// provably disclosable material: the same-topic entries of the fsRef
// ledger (member messages and group-visible assistant replies, both already
// text-clipped at record time). Personal archives, drafts, attachments and
// todos stay private per member and never enter the shared session; the
// intake takes this transcript only as the bootstrap of a new or rebuilt
// shared session and never reads a member's private archive on these
// rounds.

const (
	// fsSharedMemoryMax bounds how many recent same-topic entries travel as
	// the shared session's bootstrap transcript. It comfortably exceeds the
	// per-request follow-up annotation window (fsQuoteRecentMax): a topic
	// with more interleaved speakers than the window still bootstraps the
	// shared session with the fuller ledger.
	fsSharedMemoryMax = 120
	// fsSharedMemoryRunes bounds the transcript's total size; the newest
	// entries win when the ledger exceeds it.
	fsSharedMemoryRunes = 40000
)

// feishuSharedMemoryLocked renders the disclosable shared transcript of one
// group topic in ledger order (oldest first), each user entry labelled with
// the speaker's stable tail so members stay distinguishable in the shared
// memory. Cards, other topics, p2p refs and other bots are excluded — the
// same strict scope filter as recentFSRefs. Caller holds e.mu.
func (e *Engine) feishuSharedMemoryLocked(appID, project, chat, root string) []dialog.Message {
	if appID == "" || chat == "" || root == "" {
		return nil
	}
	msgs := make([]dialog.Message, 0, fsSharedMemoryMax)
	total := 0
	for _, ref := range e.st.st.Refs {
		if ref.MsgID == "" || ref.AppID != appID || ref.Chat != chat || ref.Project != project || ref.Root != root {
			continue
		}
		if ref.Kind != fsRefUser && ref.Kind != fsRefAssistant {
			continue
		}
		if ref.Text == "" {
			continue
		}
		text := clipRunes(oneLine(ref.Text), fsQuoteRunes)
		if ref.Kind == fsRefUser {
			text = "成员 ID 尾号 " + fsIDTail(ref.Author) + "：" + text
		}
		total += len([]rune(text))
		msgs = append(msgs, dialog.Message{
			ID:   ref.MsgID,
			Role: ref.Kind, // fsRefUser → "user", fsRefAssistant → "assistant"
			Text: text,
		})
	}
	// Bound by entries first, then by total size; both keep the newest.
	if len(msgs) > fsSharedMemoryMax {
		msgs = msgs[len(msgs)-fsSharedMemoryMax:]
	}
	for total > fsSharedMemoryRunes && len(msgs) > 0 {
		total -= len([]rune(msgs[0].Text))
		msgs = msgs[1:]
	}
	if len(msgs) == 0 {
		return nil
	}
	return msgs
}

// feishuSessionKeyLocked derives the shared topic session boundary from the
// conversation's persisted, bot-attributed group-topic identity. Empty for
// p2p, Web, legacy non-attributed and rootless conversations — those keep
// their own per-conversation session scope unchanged. Caller holds e.mu.
func feishuSessionKeyLocked(c *conversation) string {
	if c == nil || c.Kind != "feishu" || c.Bot == "" || c.Chat == "" || c.Root == "" {
		return ""
	}
	return strings.Join([]string{c.Bot, c.Chat, c.Root}, "\x00")
}
