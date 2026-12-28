package connector

import (
	"log"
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
	// the shared session's bootstrap transcript. It comfortably exceeds a
	// burst of interleaved speakers, so a topic that outgrew the retired
	// per-request follow-up window still bootstraps the shared session with
	// the fuller ledger (#999).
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
		msgs = append(msgs, dialog.Message{
			ID:   ref.MsgID,
			Role: ref.Kind, // fsRefUser → "user", fsRefAssistant → "assistant"
			Text: text,
		})
	}
	// Bound by entries first, then by total size; both keep the newest.
	// The entry slice must recompute the rune total afterwards: a stale
	// total that still counts sliced-off entries would over-drop live ones.
	if len(msgs) > fsSharedMemoryMax {
		msgs = msgs[len(msgs)-fsSharedMemoryMax:]
	}
	total := 0
	for _, m := range msgs {
		total += len([]rune(m.Text))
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

// markSharedTopicRebuild records that one shared-topic round's reply failed
// or stayed unconfirmed on the platform: the model's own output of that
// round is not provably disclosed to the topic, so the next round for this
// conversation must invalidate the shared native session generation
// (Request.SharedRebuild) instead of resuming a session that still carries
// the undisclosed output. P2p, Web and legacy conversations without a
// shared boundary are a no-op. Safe to call from the reply path; the flag
// is consumed by exactly one later round.
func (e *Engine) markSharedTopicRebuild(convID, reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[convID]
	if c == nil || feishuSessionKeyLocked(c) == "" || c.SharedRebuild != "" {
		return
	}
	c.SharedRebuild = reason
	if err := e.st.save(); err != nil {
		log.Printf("intake: feishu 共享话题重建标记持久化失败（已保留内存标记）：%v", err)
	}
}

// consumeSharedRebuildLocked picks up a pending shared-session invalidation
// for this round and clears the persisted flag: exactly one request carries
// it. Caller holds e.mu.
func (e *Engine) consumeSharedRebuildLocked(c *conversation) bool {
	if c == nil || c.SharedRebuild == "" {
		return false
	}
	rebuild := c.SharedRebuild
	c.SharedRebuild = ""
	if err := e.st.save(); err != nil {
		log.Printf("intake: feishu 共享话题重建标记清除失败（本轮仍携带标记）：%v", err)
		c.SharedRebuild = rebuild
	}
	return true
}

// sharedTopicSession reports whether the job's conversation rides a shared
// group-topic native session (#999). The caller (quoteContext) uses it to
// skip the bounded recent-window annotation: the SharedMemory transcript of
// the same ledger already carries that history with speaker tails, so the
// window would only duplicate it.
func (h *feishuHub) sharedTopicSession(job fsJob) bool {
	return jobRoundSharedTopic(job)
}

// jobRoundSharedTopic reports whether this webhook job's round will ride a
// shared group-topic session: every accepted group job with app, chat and
// topic root lands in (or continues) a bot-attributed conversation whose
// feishuSessionKeyLocked derives exactly from these three values, and the
// quote annotation is assembled before that conversation lookup runs — so
// the check must come from the job itself, never from the (possibly not
// yet created) conversation state. Legacy unattributed conversations are
// never continued by a fresh bot message: a proceeding group round is
// always shared-boundary.
func jobRoundSharedTopic(job fsJob) bool {
	return job.Kind == fsChatGrp && job.AppID != "" && job.Chat != "" && job.Root != ""
}
