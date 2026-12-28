package intake

// Cross-turn recovery (#949, #998). The request window keeps only recent
// turns, so the original agreements, corrections and code provenance of a
// long conversation can fall out of it. On a prompt-transport round (a new
// or rebuilt native session, or a caller without the native-session
// capability) recovery reads back the FULL main-discussion history of this
// conversation's own private archive through the existing trusted callback
// channel (the same credential the round already holds) — there is no
// 20/60-message stitched window and no middle-omission bound. On a native
// transport round the resumed CLI session already carries the conversation
// memory, so no message backfill read runs at all. Archived repository
// tool evidence is still checked against the current project snapshot for
// operation rounds. The read never crosses conversations, never widens
// with an Issue binding, and is authenticated by the conversation's own
// scope. Recovery only adds background: nothing writes on recovered
// content alone, an assistant assertion archived as a message is not
// evidence, and a failed or partial read keeps the usable data while
// reporting a bounded, redacted gap.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// recentWindow is the number of immediately preceding messages the
	// Connector's request window carries. It stays the transport shape of
	// the request; it is no longer a recovery bound: a truncated window is
	// fully backfilled from the archive (#998).
	recentWindow = 20
	// bootstrapMaxPages bounds archive paging per recovery read so a
	// pathological archive cannot stall the round. Unlike the removed
	// per-message caps, exceeding it is reported as a gap instead of
	// silently omitting the middle of the conversation.
	bootstrapMaxPages = 200
	// recoverPageSize asks for a bounded page; the Server caps it anyway.
	recoverPageSize = 200
)

// archiveReader is the on-demand read-back over this conversation's own
// private archive. Both the round desk client and the archive client
// satisfy it; reads authenticate exactly like every other callback.
type archiveReader interface {
	ArchiveRecords(ctx context.Context, kind string, fromSeq int64, limit int, after string) ([]protocol.IntakeRecord, error)
}

// roundResolution is the resolved current event of one round (#949).
// Gap is non-empty when an explicit trigger is invalid or absent: such a
// round fails closed with no model run, draft or write. Stale marks a
// triggering message already overtaken by a newer user message; the newer
// correction owns the conversation and the stale round must not produce a
// stale draft or reply.
type roundResolution struct {
	Hist    []message
	Current *message
	Stale   bool
	Gap     string
}

// resolveRoundMessages resolves the current event of a round (#949). An
// explicit Trigger is authoritative and fails closed when its message
// identity is missing, unknown in this request window, or does not name a
// user message — it never falls back to another speaker or to a different
// current user message for authorization. A zero Trigger keeps the legacy
// inference for old Connectors: Start means an operation round (no current
// message), otherwise the last user message is the current utterance.
func resolveRoundMessages(q dialog.Request) roundResolution {
	msgs := q.Messages
	switch q.Trigger.Kind {
	case "":
		if q.Start {
			return roundResolution{Hist: msgs}
		}
		// Legacy zero-Trigger requests predate role-bearing messages: an
		// empty role in that compatibility path is the old implicit user
		// utterance. Explicit triggers never get this allowance.
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" || msgs[i].Role == "" {
				cur := msgs[i]
				if cur.Role == "" {
					cur.Role = "user"
				}
				return roundResolution{Hist: msgs[:i], Current: &cur}
			}
		}
		return roundResolution{Gap: "本轮没有可识别的用户触发消息，未生成草稿或建单。"}
	case dialog.TriggerStart:
		if q.Trigger.MessageID != "" {
			return roundResolution{Gap: "本轮开工事件的触发身份无效，未生成草稿或建单。"}
		}
		return roundResolution{Hist: msgs}
	case dialog.TriggerMessage:
		id := q.Trigger.MessageID
		if id == "" {
			return roundResolution{Gap: "本轮触发消息缺少身份标识，无法核对用户授权，未生成草稿或建单。"}
		}
		idx := -1
		for i, m := range msgs {
			if m.ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return roundResolution{Gap: "本轮触发消息不在当前会话上下文中，无法核对用户授权，未生成草稿或建单。"}
		}
		if msgs[idx].Role != "user" {
			return roundResolution{Gap: "本轮触发消息不是用户发言，不能作为授权依据，未生成草稿或建单。"}
		}
		stale := false
		for _, m := range msgs[idx+1:] {
			if m.Role == "user" {
				stale = true
				break
			}
		}
		cur := msgs[idx]
		return roundResolution{Hist: msgs[:idx], Current: &cur, Stale: stale}
	default:
		return roundResolution{Gap: "本轮触发事件类型无法识别，未生成草稿或建单。"}
	}
}

// recoveredContext is the bounded context recovered for one round: the
// ordered history to render, honest non-blocking notes (intentional bounds,
// version changes, recovery summaries), archived repository evidence with
// its verification outcome. Archived evidence gaps stay notes and never
// block: the write gate lives with the current round's own declared reads
// (roundGuard) and the message-archive integrity (#995).
type recoveredContext struct {
	Hist     []message
	Notes    []string
	Evidence []evidenceItem
	// Complete reports whether the round's required message coverage was
	// fully recovered: no backfill or catch-up was needed, or the read
	// succeeded to the end of the archive. A bootstrap round (a new or
	// rebuilt native session) must not spawn the CLI with incomplete
	// bootstrap (#998): the caller fails the round before spawn instead.
	Complete bool
	// CatchUp carries accepted main-discussion messages a live native
	// session has never seen (archived after the session's last seen
	// sequence). They ride this round's prompt once so the session's
	// context stays complete; MaxSeq is the highest archived sequence
	// accounted, advanced on the session only after a successful round.
	CatchUp []message
	MaxSeq  int64
}

// note lines are single-line, bounded and already redacted (archive
// failure causes come only from the fixed Failure envelope or fixed
// wording, never from raw transport text).
func boundedNote(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || r == 0 {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
	if utf8.RuneCountInString(s) > 500 {
		s = string([]rune(s)[:500]) + "…"
	}
	return s
}

func failureReason(err error) string {
	if err == nil {
		return ""
	}
	var f *intakeapi.Failure
	if errors.As(err, &f) && f.Reason != "" {
		return redact(f.Reason, nil)
	}
	return "读取失败（原因未明）"
}

// recoverConversation prepares one round's discussion history. native
// marks a resumed native-CLI round (explicit session identity): the session
// already carries the conversation memory, so no archive message read runs
// and the carried window suffices. bootstrap marks a round that starts or
// rebuilds a native session: its prompt must carry the FULL trigger-bounded
// main-discussion archive even when the request window looks short — the
// Connector window is a transport shape, never a completeness proof (#998).
// Otherwise (a caller without the native-session capability) the FULL
// main-discussion archive is backfilled when the window was truncated, with
// no per-message cap — the original agreement and every mid-conversation
// correction stay in the prompt (#998). Prior repository tool evidence is recovered with its
// provenance checked against the current project snapshot on operation
// rounds, and on truncated-window rounds as before. On a partial or failed
// read it keeps everything already usable and reports a bounded, redacted
// gap; the returned Blocking list tells the round guard which gaps prevent
// a confident write.
func recoverConversation(ctx context.Context, reader archiveReader, open func(context.Context) (protocol.Source, error), q dialog.Request, hist []message, native, bootstrap bool, seen int64, currentID string) recoveredContext {
	out := recoveredContext{Hist: hist}
	if reader == nil {
		out.Complete = true
		return out
	}
	startRound := q.Event() == dialog.TriggerStart || q.Start
	// Without archive credentials nothing can be recovered: the carried
	// history is already usable as-is, so the round makes zero archive
	// requests (#949 compatibility — an archive-disabled Start must never
	// invoke ArchiveRecords on a request it cannot authenticate).
	archiveAvailable := q.ArchiveToken != "" || q.IntakeScope != nil
	if !archiveAvailable {
		out.Complete = true
		return out
	}
	// Trigger boundary (#998): ArchiveSeq is the sequence base of the exact
	// message or decision that triggered this round. Records at or above it
	// are the current trigger itself and any later queued successors — newer
	// user speech that a subsequent round must own. They never ride this
	// round's bootstrap or catch-up; the cursor advances only through what
	// this round actually consumed.
	upto := q.ArchiveSeq
	// A resumed native session carries the full conversation memory across
	// processes; the current event is all this round's prompt needs. The
	// operation round still recovers archived tool evidence: the write gate
	// needs the verified provenance even when the session remembers the
	// discussion.
	if native {
		if startRound {
			evidence, evNotes := recoverRepositoryEvidence(ctx, reader, open, q, out.Hist)
			out.Evidence = evidence
			out.Notes = evNotes
		}
		out.Complete = true
		// Catch-up (#998): accepted main-discussion messages archived after
		// the session's last seen sequence never entered the native session
		// (e.g. a round that failed after acceptance, or a rebuild gap). They
		// ride this round's prompt once; an incomplete catch-up read fails
		// the round before spawn instead of advancing the session on partial
		// memory. The current trigger is excluded — it is rendered as the
		// current event, never as bootstrap.
		budget := bootstrapMaxPages
		// ArchiveRecords is Seq>=fromSeq inclusive, so the first unseen
		// record starts at seen+1: an already-seen record must never ride
		// again (it is consumed context, and re-carrying it would duplicate
		// input the session already holds).
		recs, complete, err := readMessagePages(ctx, reader, &budget, seen+1)
		if err != nil {
			out.Complete = false
			return out
		}
		atts := map[string]Attachment{}
		needed := map[string]bool{}
		for _, rec := range recs {
			if rec.Message == nil {
				continue
			}
			for _, key := range rec.Message.Attachments {
				if key != "" {
					needed[key] = true
				}
			}
		}
		if len(needed) > 0 {
			got, aerr := readArchiveAttachments(ctx, reader, recoverMaxAttachmentPages)
			atts = got
			if aerr != nil {
				out.Complete = false
				return out
			}
		}
		for _, rec := range dedupeRecords(recs) {
			if rec.Message == nil {
				continue
			}
			if upto > 0 && rec.Seq >= upto {
				continue
			}
			if rec.Seq > out.MaxSeq {
				out.MaxSeq = rec.Seq
			}
			m, ok := archiveMessage(rec, atts)
			if !ok || !m.MainDiscussion() || m.ID == currentID || m.ID == "" {
				continue
			}
			// Delivered replies stay out: an assistant message in this range
			// was produced by this very session in an earlier round, so it is
			// already in the session's memory; only genuinely unseen user
			// input rides the catch-up, exactly once.
			if m.Role != "user" {
				continue
			}
			out.CatchUp = append(out.CatchUp, m)
		}
		if !complete {
			out.Complete = false
		}
		return out
	}

	// The window was not truncated and this is not an operation round:
	// the carried history is the complete conversation, so the round stays
	// read-free as before. A window exactly at the recent-window size is
	// the Connector's truncation boundary: no message backfill is needed,
	// but prior tool evidence is still recovered as before.
	// A short window is never proof of completeness: the Connector window is
	// a transport shape, so a native bootstrap round (new or rebuilt session)
	// always reads the full trigger-bounded archive even below the old
	// recentWindow cutoff (#998). A window exactly at the recent-window size
	// is the Connector's truncation boundary: no message backfill is needed,
	// but prior tool evidence is still recovered as before.
	truncated := len(hist) > recentWindow
	if !truncated && !startRound && !bootstrap {
		if len(hist) < recentWindow {
			out.Complete = true
			return out
		}
		evidence, evNotes := recoverRepositoryEvidence(ctx, reader, open, q, out.Hist)
		out.Evidence, out.Notes = evidence, evNotes
		out.Complete = true
		return out
	}

	var notes []string
	note := func(s string) {
		if s = boundedNote(s); s != "" {
			notes = append(notes, s)
		}
	}
	if truncated || bootstrap {
		known := map[string]bool{}
		for _, m := range hist {
			if m.ID != "" {
				known[m.ID] = true
			}
		}
		// Full scoped main-discussion bootstrap: every archived message of
		// this conversation, oldest first, with no omission bound. Exhausting
		// the paging bound is reported as a gap, never silently trimmed.
		pageBudget := bootstrapMaxPages
		recs, complete, err := readAllMessagePages(ctx, reader, &pageBudget)
		// Missing discussion memory is a non-blocking gap: it degrades the
		// prompt but never pauses a write by itself (write-evidence gate
		// boundary). It stays a visible, bounded note.
		if err != nil {
			note("归档消息回读失败：" + failureReason(err) + "；已保留可用内容，缺失部分按未知处理。")
		} else if !complete {
			note("归档消息分页达到上限，部分历史未回读；未回读部分按未知处理。")
		} else {
			out.Complete = true
		}
		// Attachment metadata is best-effort enrichment; a failed metadata
		// read keeps the archived references and notes the gap.
		neededAtts := map[string]bool{}
		for _, rec := range recs {
			if rec.Message == nil {
				continue
			}
			for _, key := range rec.Message.Attachments {
				if key != "" {
					neededAtts[key] = true
				}
			}
		}
		atts := map[string]Attachment{}
		if len(neededAtts) > 0 {
			got, aerr := readArchiveAttachments(ctx, reader, recoverMaxAttachmentPages)
			for k, v := range got {
				atts[k] = v
			}
			if aerr != nil {
				note("归档附件元数据回读失败：" + failureReason(aerr) + "；已保留可用引用，材料明细按未知处理。")
			}
		}
		var older []message
		for _, rec := range dedupeRecords(recs) {
			if rec.Message == nil || known[rec.Key] {
				continue
			}
			if upto > 0 && rec.Seq >= upto {
				continue
			}
			if rec.Key == currentID {
				continue
			}
			m, ok := archiveMessage(rec, atts)
			if !ok {
				continue
			}
			// Only the main discussion feeds the session bootstrap; private
			// Server notifications and other non-discussion roles stay in the
			// archive but never enter the conversation memory.
			if !m.MainDiscussion() {
				continue
			}
			older = append(older, m)
		}
		if len(older) > 0 {
			merged := make([]message, 0, len(older)+len(hist))
			merged = append(merged, older...)
			merged = append(merged, hist...)
			if allSequenced(merged) {
				sort.SliceStable(merged, func(i, j int) bool { return merged[i].Seq < merged[j].Seq })
			}
			merged = dedupeMessages(merged)
			note(fmt.Sprintf("（已回查 %d 条请求窗口之外的归档消息，按原会话顺序排列。）", len(older)))
			hist = merged
		}
		out.Hist = hist
	}
	// Bootstrap advancement basis (#998): the highest archived sequence the
	// rendered context covers; the caller advances the session only after a
	// successful round.
	for _, m := range hist {
		if m.Seq > out.MaxSeq {
			out.MaxSeq = m.Seq
		}
	}

	// Prior repository/tool evidence from archived model calls. Assistant
	// assertions stored as messages are conversation text, never verified
	// evidence; only real archived tool calls are recovered, and each is
	// checked against the current project snapshot.
	evidence, evNotes := recoverRepositoryEvidence(ctx, reader, open, q, out.Hist)
	out.Evidence = evidence
	out.Notes = append(notes, evNotes...)
	return out
}

func takePage(budget *int) bool {
	if budget == nil {
		return true
	}
	if *budget <= 0 {
		return false
	}
	*budget--
	return true
}
