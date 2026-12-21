package connector

import (
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Attention mentions: when an issue reaches a state that needs a human —
// a needs_input or paused hold, an approval waiting on the configured
// approvers, or a Lead question waiting for an answer — the notice in the
// original topic carries native <at> mentions so Feishu's own mechanics
// subscribe the responsible person to the topic and raise the external
// conversation-list alert. Ordinary progress, automatic backoff waits and
// terminal states stay silent — the progress card is patched in place and
// never mentions anyone.
//
// A topic keeps an unbounded durable ledger of processed source identities
// (key + newest producer stamp). No historical event is ever evicted: an old
// replay must remain recognizable even after a restart, when the provider's
// one-hour uuid dedup has expired. The source identities are the existing
// protocol identifiers: server announcement RequestID (hash of lease label
// and event name; repeated labels are allowed, a strictly newer producer
// stamp makes them a new round), deferred receipt Comment.ID, Lead question
// RequestID, and the caller-supplied card key. Producer time (Comment.At)
// orders stamped events; receive order never does.
//
// Before any mention-bearing POST the round marker and event record persist
// (sentinel discipline). A persistence failure fails closed: the ordinary
// notice still goes out without mentions, so at-most-once can never silently
// become process-local. A definite non-send rolls the event and marker back
// so the same round may still remind once; an unknown outcome keeps them so a
// retry can never double-deliver; any confirmed delivered chunk keeps them so
// partial success never re-mentions.

// fsAttentionKey is one processed source event: its delivery key (identity)
// and the newest producer stamp (Comment.At, unix nanos; 0 unknown) it was
// processed with.
type fsAttentionKey struct {
	Key string `json:"key"`
	At  int64  `json:"at,omitempty"` // unix nanos; 0 unknown
}

// attentionSnapshot captures the mutable attention state for rollback on a
// failed persistence or a definitely rejected send.
type attentionSnapshot struct {
	attention   string
	attentionAt string
	stamp       int64
	keys        []fsAttentionKey
}

func unixNano(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UnixNano()
}

func (c *conversation) attentionSnapshotLocked() attentionSnapshot {
	return attentionSnapshot{
		attention:   c.Attention,
		attentionAt: c.AttentionAt,
		stamp:       c.AttentionStamp,
		keys:        append([]fsAttentionKey(nil), c.AttentionKeys...),
	}
}

func (c *conversation) restoreAttentionLocked(s attentionSnapshot) {
	c.Attention = s.attention
	c.AttentionAt = s.attentionAt
	c.AttentionStamp = s.stamp
	c.AttentionKeys = append([]fsAttentionKey(nil), s.keys...)
}

// attentionLookupLocked returns the ledger entry for key. The caller holds
// eng.mu.
func (c *conversation) attentionLookupLocked(key string) (*fsAttentionKey, bool) {
	if key == "" {
		return nil, false
	}
	for i := range c.AttentionKeys {
		if c.AttentionKeys[i].Key == key {
			return &c.AttentionKeys[i], true
		}
	}
	return nil, false
}

// attentionFloorLocked is the newest producer stamp this topic has ever
// delivered. Producer order — never callback arrival — ranks announcements
// against it. The caller holds eng.mu.
func (c *conversation) attentionFloorLocked() int64 {
	floor := c.AttentionStamp
	for i := range c.AttentionKeys {
		if c.AttentionKeys[i].At > floor {
			floor = c.AttentionKeys[i].At
		}
	}
	return floor
}

// attentionReplayLocked reports whether (key, at) is a redelivery of an
// announcement this topic already processed: the same key with a stamp that
// is not strictly newer. Whatever round token the callback carries, a replay
// stays silent and can never mark or retire a round. The caller holds eng.mu.
func (c *conversation) attentionReplayLocked(key string, at int64) bool {
	e, ok := c.attentionLookupLocked(key)
	return ok && at <= e.At
}

// attentionFreshLocked reports whether (key, at) is a genuinely new source
// event rather than a replay or an unseen callback the producer emitted
// before stamps this topic already delivered. A stamp of zero means unknown
// (a Lead question currently carries none); unknown never orders against a
// known floor. The caller holds eng.mu.
func (c *conversation) attentionFreshLocked(key string, at int64) bool {
	if key == "" || c.attentionReplayLocked(key, at) {
		return false
	}
	if at > 0 && at <= c.attentionFloorLocked() {
		return false
	}
	return true
}

// attentionRecordLocked records a processed source event and widens the
// producer floor. Entries are never evicted: a bounded ring would forget old
// unstamped events (Lead asks) and let a replay re-mention after restart.
// The caller holds eng.mu.
func (c *conversation) attentionRecordLocked(key string, at int64) {
	if key == "" {
		return
	}
	if e, ok := c.attentionLookupLocked(key); ok {
		if at > e.At {
			e.At = at
		}
	} else {
		c.AttentionKeys = append(c.AttentionKeys, fsAttentionKey{Key: key, At: at})
	}
	if at > c.AttentionStamp {
		c.AttentionStamp = at
	}
}

// fsOpenIDRe matches the Feishu open_id identifier format. Only ids that
// exactly match this format become native <at> markup; arbitrary strings
// — "auto", "all", chat ids, prose, markup — never render as a mention.
var fsOpenIDRe = regexp.MustCompile(`^ou_[0-9a-zA-Z]{32}$`)

// fsValidMentionOpenID reports whether id is a well-formed Feishu open_id,
// safe both as a real mention target and as a literal inside an <at> tag.
func fsValidMentionOpenID(s string) bool { return fsOpenIDRe.MatchString(s) }

// dedupeMentionIDs keeps only valid, order-preserved unique open_ids.
func dedupeMentionIDs(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if !fsValidMentionOpenID(id) || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// mentionMarkup renders the deduplicated <at> tags joined by spaces; an
// empty target list renders nothing, so no incomplete tag can reach a card.
func mentionMarkup(ids []string) string {
	var tags []string
	for _, id := range dedupeMentionIDs(ids) {
		tags = append(tags, "<at id="+id+"></at>")
	}
	return strings.Join(tags, " ")
}

// mentionTextMarkup renders the deduplicated mentions in the text-message
// form a topic reply carries.
func mentionTextMarkup(ids []string) string {
	var tags []string
	for _, id := range dedupeMentionIDs(ids) {
		tags = append(tags, `<at user_id="`+id+`"></at>`)
	}
	return strings.Join(tags, " ")
}

// fsProposerOpenID extracts the open_id from a bound conversation's identity
// (feishu:<type>:<chat>[:<root>]:<open_id>); non-Feishu identities such as
// the auto-root user render as themselves and fail the validity check.
func fsProposerOpenID(user string) string {
	return user[strings.LastIndexByte(user, ':')+1:]
}

// attentionToken names the human-intervention round a state notice opens:
// the candidate head for an approval — a new candidate is a new round — and
// the hold's own notice key for needs_input and paused, so two holds of the
// same kind stay two rounds and one hold stays one round across restarts.
// Any other status, a headless approval that renders no card, and a hold
// notice without a delivery key need no attention.
func attentionToken(item protocol.Item, notice string) string {
	switch item.Status {
	case "approval":
		if item.PR.Head == "" || item.PR.Merged || item.PR.Closed {
			return ""
		}
		return "approval:" + item.PR.Head
	case "needs_input", "paused":
		if notice == "" {
			return ""
		}
		return item.Status + ":" + notice
	}
	return ""
}

// attentionIDs picks the mention targets for one intervention round: the
// original proposer for a hold and for a Lead question — the person who
// must answer — falling back to the configured approvers when there is no
// proposer (auto-created topics, foreign identities); the approvers
// directly for an approval. An empty result means no valid target and the
// notice goes out without any <at> tag.
func (h *feishuHub) attentionIDs(status string, conv *conversation) []string {
	switch status {
	case "needs_input", "paused", "question":
		if conv != nil && !conv.Auto {
			if id := fsProposerOpenID(conv.User); fsValidMentionOpenID(id) {
				return []string{id}
			}
		}
		return dedupeMentionIDs(h.cfg.Approvers)
	case "approval":
		return dedupeMentionIDs(h.cfg.Approvers)
	}
	return nil
}

// sameAttentionRound reports whether a fresh state notice belongs to the
// still-open round: a continuous hold of the same status, or the same
// approval candidate. A fresh event key is still recorded by the caller so
// its replay stays silent, but it must not re-mention the open round.
func sameAttentionRound(active string, item protocol.Item, tok string) bool {
	if active == "" || tok == "" {
		return false
	}
	switch item.Status {
	case "needs_input", "paused":
		return strings.HasPrefix(active, item.Status+":")
	case "approval":
		return active == tok
	}
	return false
}

// attentionCardLocked marks one state-card round, at most once per round per
// conversation. It returns the mention targets, whether a mention was marked,
// and the pre-mutation snapshot for rollback on a definite non-send. The
// caller holds eng.mu; marked is false when the event is a replay, stale,
// targetless or could not be persisted (fail closed).
func (h *feishuHub) attentionCardLocked(conv *conversation, item protocol.Item, notice string, at time.Time) (ids []string, marked bool, prev attentionSnapshot) {
	tok := attentionToken(item, notice)
	if tok == "" || conv == nil {
		return nil, false, attentionSnapshot{}
	}
	stamp := unixNano(at)
	if !conv.attentionFreshLocked(notice, stamp) {
		return nil, false, attentionSnapshot{}
	}
	ids = h.attentionIDs(item.Status, conv)
	if len(ids) == 0 {
		return nil, false, attentionSnapshot{}
	}
	prev = conv.attentionSnapshotLocked()
	if conv.Attention != "" && sameAttentionRound(conv.Attention, item, tok) {
		// The same continuous round: remember the fresh source key so its
		// replay stays silent, but keep the original marker and mention
		// nobody again.
		conv.attentionRecordLocked(notice, stamp)
		if err := h.eng.st.save(); err != nil {
			conv.restoreAttentionLocked(prev)
			log.Printf("intake: feishu 人工介入提醒事件未持久化，本轮不重复@: %s", errMessage(err, h.secrets))
		}
		return nil, false, attentionSnapshot{}
	}
	conv.attentionRecordLocked(notice, stamp)
	conv.Attention = tok
	conv.AttentionAt = notice
	if err := h.eng.st.save(); err != nil {
		// Fail closed: without a durable marker a restart would re-mention
		// the same round. The notice still goes out, silently, so the
		// ordinary status text and its actions are never lost.
		conv.restoreAttentionLocked(prev)
		log.Printf("intake: feishu 人工介入提醒记录未持久化，本轮不携带@: %s", errMessage(err, h.secrets))
		return nil, false, attentionSnapshot{}
	}
	return ids, true, prev
}

// attentionOnceLocked is the compatibility wrapper returning targets and
// whether a reminder was marked. The caller holds eng.mu.
func (h *feishuHub) attentionOnceLocked(conv *conversation, item protocol.Item, notice string, at ...time.Time) (ids []string, marked bool) {
	var stamp time.Time
	if len(at) > 0 {
		stamp = at[0]
	}
	ids, marked, _ = h.attentionCardLocked(conv, item, notice, stamp)
	return ids, marked
}

// attentionAskLocked marks one Lead-question round — the question id is its
// token — and returns the mention targets, the conversation id, the token
// and the pre-mutation snapshot for rollback. An empty token means nothing
// to remind: no bound conversation, an already processed/stale question, no
// valid target, or a marker that failed to persist (fail closed; the ask
// text still delivers). The caller holds no lock.
func (h *feishuHub) attentionAskLocked(root, project, issue, qid string) (ids []string, convID, tok string) {
	ids, convID, tok, _, _ = h.attentionAskWithSnapshotLocked(root, project, issue, qid)
	return ids, convID, tok
}

// attentionAskWithSnapshotLocked is attentionAskLocked plus the pre-mutation
// snapshot, used to roll back an ask whose mention-bearing reply was
// definitely rejected and whose plain fallback delivered nothing.
func (h *feishuHub) attentionAskWithSnapshotLocked(root, project, issue, qid string) (ids []string, convID, tok string, prev attentionSnapshot, ok bool) {
	conv := h.cardConvLocked("", root, project, issue)
	tok = "question:" + qid
	if qid == "" || conv == nil || !conv.attentionFreshLocked(qid, 0) {
		return nil, "", "", attentionSnapshot{}, false
	}
	ids = h.attentionIDs("question", conv)
	if len(ids) == 0 {
		return nil, "", "", attentionSnapshot{}, false
	}
	prev = conv.attentionSnapshotLocked()
	conv.attentionRecordLocked(qid, 0)
	conv.Attention = tok
	conv.AttentionAt = qid
	if err := h.eng.st.save(); err != nil {
		conv.restoreAttentionLocked(prev)
		log.Printf("intake: feishu 人工介入提醒记录未持久化，本轮不携带@: %s", errMessage(err, h.secrets))
		return nil, "", "", attentionSnapshot{}, false
	}
	return ids, conv.ID, tok, prev, true
}

// rollbackAttention undoes the reminder marker after a definite non-send:
// the message never left the process, so the same stall round may still
// remind once. The caller holds no lock.
func (h *feishuHub) rollbackAttention(convID, tok string) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	if c := h.eng.st.st.Convs[convID]; c != nil && c.Attention == tok {
		c.Attention, c.AttentionAt = "", ""
		if err := h.eng.st.save(); err != nil {
			log.Printf("intake: feishu 人工介入提醒回退未持久化: %s", errMessage(err, h.secrets))
		}
	}
}

// rollbackAttentionSnapshot restores the pre-event attention state after a
// definite non-send that delivered nothing: the event record, floor and
// round marker all return to their prior values, so the same callback may
// still remind once while replays remain inert. Caller holds no lock.
func (h *feishuHub) rollbackAttentionSnapshot(convID string, prev attentionSnapshot) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := h.eng.st.st.Convs[convID]
	if c == nil {
		return
	}
	c.restoreAttentionLocked(prev)
	if err := h.eng.st.save(); err != nil {
		log.Printf("intake: feishu 人工介入提醒回退未持久化: %s", errMessage(err, h.secrets))
	}
}

// attentionOpen reports whether the item still sits in a state that needs a
// human: an open hold, a candidate waiting for approval, or an unanswered
// Lead question.
func attentionOpen(it protocol.Item) bool {
	switch it.Status {
	case "needs_input", "paused":
		return true
	case "approval":
		return it.PR.Head != "" && !it.PR.Merged && !it.PR.Closed
	case "closed", "cancelled":
		return false
	}
	return it.QuestionID != ""
}

// observeAttention retires the round marker once an observed notice shows
// the issue has left every human-intervention state — no open hold, no open
// approval, no unanswered Lead question. Whatever path the human took (card
// button, direct topic reply, Web Console), the next delivered notice
// observes the transition and retires the round, so a later stall of the
// same kind reminds again. Only a genuinely fresh announcement may retire:
// a replayed or delayed older callback, even an unseen one with an older
// producer stamp, can neither re-mention nor retire. A notice without a
// producer stamp cannot order against a known floor (one missed reminder is
// preferred over a duplicate). A failed persistence keeps the stale marker:
// the worst case is one missed reminder, never a duplicate.
func (h *feishuHub) observeAttention(root, project, issue string, it protocol.Item, rest ...any) {
	key := ""
	var at time.Time
	for _, v := range rest {
		switch x := v.(type) {
		case string:
			if key == "" {
				key = x
			}
		case time.Time:
			at = x
		}
	}
	stamp := unixNano(at)
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := h.cardConvLocked("", root, project, issue)
	if c == nil {
		return
	}
	if len(rest) == 0 && key == "" {
		// Legacy keyless observation: no source identity is recorded, but a
		// non-open snapshot retires the marker when no producer floor exists.
		if !attentionOpen(it) && c.Attention != "" && c.attentionFloorLocked() == 0 {
			prev := c.attentionSnapshotLocked()
			c.Attention, c.AttentionAt = "", ""
			if err := h.eng.st.save(); err != nil {
				c.restoreAttentionLocked(prev)
				log.Printf("intake: feishu 人工介入提醒清除未持久化: %s", errMessage(err, h.secrets))
			}
		}
		return
	}
	floor := c.attentionFloorLocked()
	fresh := key != "" && c.attentionFreshLocked(key, stamp)
	if !fresh {
		return
	}
	prev := c.attentionSnapshotLocked()
	c.attentionRecordLocked(key, stamp)
	retired := false
	if !attentionOpen(it) && c.Attention != "" {
		// A fresh announcement retires the round only when it is provably
		// newer than what this topic already delivered. An unstamped notice
		// cannot order against a non-zero floor.
		if stamp > 0 || floor == 0 {
			c.Attention, c.AttentionAt = "", ""
			retired = true
		}
	}
	if err := h.eng.st.save(); err != nil {
		c.restoreAttentionLocked(prev)
		if retired {
			log.Printf("intake: feishu 人工介入提醒清除未持久化: %s", errMessage(err, h.secrets))
		} else {
			log.Printf("intake: feishu 人工介入提醒记录未持久化: %s", errMessage(err, h.secrets))
		}
	}
}
