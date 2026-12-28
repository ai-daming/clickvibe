package connector

import (
	"context"
	"log"
	"strings"
	"time"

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
// same strict scope filter as every other fsRef consumer. Caller holds e.mu.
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
		body := ref.Text
		if ref.Kind == fsRefAssistant {
			// Only the actually deliverable reply payload could have been
			// publicly confirmed; older ledger entries may carry a longer
			// original string whose tail never reached the topic (#999).
			body = fsAssistantPublicText(body)
		}
		text := clipRunes(oneLine(body), fsQuoteRunes)
		if ref.Kind == fsRefUser {
			text = e.fsSpeakerLabel(appID, chat, ref.Author) + "：" + text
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

// fsSpeakerLabel renders a display-only speaker label from the sender's
// stable platform id. The tail is always present — it is the only identity
// representation boundary logic trusts. When the hub's official member-list
// lookup can resolve a display name for this exact open_id in this exact
// chat, the name is prefixed for readability; duplicates stay
// distinguishable through the tail, unknown or departed members fall back
// to tail-only. A name is never an identity: no authorization, attribution
// or spoken-boundary decision ever reads this label's name part (#999).
func (e *Engine) fsSpeakerLabel(appID, chat, openID string) string {
	tail := "成员 ID 尾号 " + fsIDTail(openID)
	if e.fsDisplayNames == nil || appID == "" || chat == "" || openID == "" {
		return tail
	}
	if name := strings.TrimSpace(e.fsDisplayNames(appID, chat)[openID]); name != "" {
		return "成员 " + clipRunes(name, 50) + "（ID 尾号 " + fsIDTail(openID) + "）"
	}
	return tail
}

// feishuSharedIssueIDsLocked collects, in ledger order, the issue IDs the
// Connector itself confirmed disclosed to this exact topic: only
// confirmed-delivered ledger entries marked Disclosed count — success
// receipt replies and confirmed card renders that showed the issue number.
// Ordinary member or assistant chat text is never scanned, and an entry
// that merely carries the internal Issue attribution (a failed round's
// substitute reply, an unconfirmed PATCH or notice, the stage-only intake
// progress card) is quotable context, never a disclosure fact (#999).
// Caller holds e.mu.
func (e *Engine) feishuSharedIssueIDsLocked(appID, project, chat, root string) []string {
	if appID == "" || chat == "" || root == "" {
		return nil
	}
	seen := map[string]bool{}
	var ids []string
	for _, ref := range e.st.st.Refs {
		if ref.Issue == "" || seen[ref.Issue] || !ref.Disclosed {
			continue
		}
		if ref.Kind != fsRefCard && ref.Kind != fsRefAssistant {
			continue
		}
		if ref.AppID != appID || ref.Project != project || ref.Chat != chat || ref.Root != root {
			continue
		}
		seen[ref.Issue] = true
		ids = append(ids, ref.Issue)
	}
	return ids
}

// feishuSessionKeyLocked derives the shared topic session boundary from the
// conversation's persisted, bot-attributed group-topic identity. Empty for
// p2p, Web, legacy non-attributed and rootless conversations — those keep
// their own per-conversation session scope unchanged. Caller holds e.mu.
func feishuSessionKeyLocked(c *conversation) string {
	// Only GROUP-attributed conversations ride the shared topic session: a
	// P2P conversation also persists a Root (its first message id), but its
	// identity is fsIDPre+fsChatP2P and the session there stays private to
	// its single owner — deriving a shared key from Kind/Bot/Chat/Root alone
	// would leak a private session across a group boundary (#999).
	if c == nil || c.Kind != "feishu" || c.Bot == "" || c.Chat == "" || c.Root == "" ||
		!strings.HasPrefix(c.User, fsIDPre+fsChatGrp+":") {
		return ""
	}
	return strings.Join([]string{c.Bot, c.Chat, c.Root}, "\x00")
}

// markSharedTopicRebuild records that one shared-topic round's session
// generation may carry content not provably disclosed to the topic. It is
// persisted BEFORE every shared-topic round's Intake call (the session only
// starts carrying that round's output once Intake runs), and again on the
// delivery failure paths (reply send failed or stayed unconfirmed, the
// whole round failed, no segment was sent at all, intake card/fold not
// confirmed): the next round of ANY member of this topic must invalidate
// that generation (Request.SharedRebuild) instead of resuming a session
// with undisclosed content. The flag is cleared only after a round's full
// model-output reply is confirmed delivered to the topic (feishu process
// path; result-hint replies — created/reused issue receipts, drafts,
// note-relay receipts — never clear it, because they replace the round's
// actual model output). The flag is stored per TOPIC boundary, not per
// conversation — the next speaker usually writes through a different
// conversation but resumes the same shared session. P2p, Web and legacy
// conversations without a shared boundary are a no-op. Safe to call from
// reply and card paths. A persist failure is returned so the round gate can
// refuse to advance the shared session (#999); the in-memory flag is kept
// either way.
func (e *Engine) markSharedTopicRebuild(convID, reason string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[convID]
	key := feishuSessionKeyLocked(c)
	if key == "" {
		return nil
	}
	if e.st.st.SharedRebuilds == nil {
		e.st.st.SharedRebuilds = map[string]string{}
	}
	if e.st.st.SharedRebuilds[key] == "" {
		e.st.st.SharedRebuilds[key] = reason // keep the earliest cause
	}
	if err := e.st.save(); err != nil {
		log.Printf("intake: feishu 共享话题重建标记持久化失败（已保留内存标记，拒绝推进共享会话）：%v", err)
		return err
	}
	return nil
}

// clearSharedRebuildIfQuiescent drops the topic's pending-disclosure flag
// only when no conversation riding this shared boundary has a round in
// flight (#999): an in-flight round has already put (or is about to put)
// its model output into the shared native session, and that output is not
// provably disclosed until its own reply is confirmed — clearing the topic
// flag under it would let a restart resume undisclosed content. The check
// is in-memory by design: a restart ends every in-flight round, and the
// durable flag is exactly what the reopened engine then obeys.
//
// Quiescence check and deletion share ONE e.mu critical section: a
// same-topic round always sets busy under the lock before it persists its
// own mark, so a round seen as not busy here either has not marked yet
// (and re-persists its mark after this clear completes) or is seen busy
// and blocks the clear. Splitting the check from the delete across two
// acquisitions would let this clear drop exactly such a fresher mark
// (#999). A persist failure restores the flag — keeping it costs one
// redundant rebuild, losing it would let undisclosed content survive.
func (e *Engine) clearSharedRebuildIfQuiescent(convID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := feishuSessionKeyLocked(e.st.st.Convs[convID])
	if key == "" || e.st.st.SharedRebuilds == nil || e.st.st.SharedRebuilds[key] == "" {
		return
	}
	for _, c := range e.st.st.Convs {
		if c.busy && feishuSessionKeyLocked(c) == key {
			return
		}
	}
	delete(e.st.st.SharedRebuilds, key)
	if err := e.st.save(); err != nil {
		e.st.st.SharedRebuilds[key] = "重建标记清除持久化失败，保守重建一次"
		log.Printf("intake: feishu 共享话题重建标记清除持久化失败（已保留标记）：%v", err)
	}
}

// pendingSharedRebuildLocked reports a pending shared-session invalidation
// for this topic. It only peeks: the flag rides the request and is dropped
// (clearSharedRebuild) only after the round's Intake call has completed, so
// an Intake timeout, a lost response or a restart keeps the flag durable and
// the idempotent rebuild simply runs again. Caller holds e.mu.
func (e *Engine) pendingSharedRebuildLocked(key string) bool {
	return e.st.st.SharedRebuilds[key] != ""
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

// Trusted group display names (#999) -------------------------------------
//
// The only trusted source is the official group member-list API: the
// platform owns the open_id → name mapping, the bot must already be in the
// chat (same-group boundary by construction), and a member who left or is
// unresolvable simply falls back to the stable tail label. The lookup is
// display-only and bounded: names never enter authorization, speaker
// attribution, spoken boundaries or any judgable surface — bare nicknames
// stay untrusted data exactly as before.

const fsDisplayNamesTTL = 10 * time.Minute

type fsNameCache struct {
	at time.Time
	m  map[string]string
}

// refreshDisplayNames repopulates one bot+chat's member-name cache when it
// is older than the TTL. Best effort: any failure caches an empty map so
// the labels degrade to tail-only for the TTL instead of retrying per
// message. Runs outside every engine lock (the worker calls it before the
// round); the returned map is never mutated afterwards.
func (h *feishuHub) refreshDisplayNames(appID, chat string) {
	if appID == "" || chat == "" {
		return
	}
	key := appID + "\x00" + chat
	now := time.Now()
	h.namesMu.Lock()
	c, ok := h.names[key]
	fresh := ok && now.Sub(c.at) < fsDisplayNamesTTL
	h.namesMu.Unlock()
	if fresh {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	m, err := h.cli.chatMembers(ctx, chat)
	if err != nil {
		h.logf("feishu members: 群成员显示名获取失败，本轮降级为尾号标签：%s", errMessage(err, h.secrets))
		m = map[string]string{}
	}
	h.namesMu.Lock()
	if h.names == nil {
		h.names = map[string]fsNameCache{}
	}
	h.names[key] = fsNameCache{at: now, m: m}
	h.namesMu.Unlock()
}

// displayNameLookup returns the cached member-name map of one bot+chat for
// the engine's label rendering. Read-only; called under the engine lock, so
// it never performs I/O — a stale or empty cache degrades to tail-only.
func (h *feishuHub) displayNameLookup(appID, chat string) map[string]string {
	h.namesMu.Lock()
	defer h.namesMu.Unlock()
	if c, ok := h.names[appID+"\x00"+chat]; ok {
		return c.m
	}
	return nil
}
