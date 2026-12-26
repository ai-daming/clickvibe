package intake

// Cross-turn recovery (#949). The request window keeps only recent turns,
// so the original agreements, corrections and code provenance of a long
// conversation can fall out of it. Recovery reads them back, on demand,
// from this conversation's own private archive through the existing
// trusted callback channel (the same credential the round already holds),
// and checks archived repository tool evidence against the current project
// snapshot. The read never crosses conversations, never widens with an
// Issue binding, and reaches records older than this round's ArchiveSeq
// because the read is bounded per kind instead of per turn. Recovery only
// adds background: nothing writes on recovered content alone, an assistant
// assertion archived as a message is not evidence, and a failed or partial
// read keeps the usable data while reporting a bounded, redacted gap.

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
	// recentWindow is the number of immediately preceding messages always
	// rendered from the request window.
	recentWindow = 20
	// recoverMaxMessages bounds how many messages before the recent window
	// one round may render (recovered older turns plus messages the request
	// itself already carried just outside the window).
	recoverMaxMessages = 60
	// recoverEarlyQuota is the part of recoverMaxMessages reserved for the
	// earliest archived agreement when the recovered span must be trimmed.
	recoverEarlyQuota = 20
	// recoverMaxPages bounds archive paging per recovery read so a huge
	// conversation cannot stall the round.
	recoverMaxPages = 5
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
// its verification outcome, and blocking gaps that must keep a write at
// zero when the usable inputs cannot establish the confirmed scope.
type recoveredContext struct {
	Hist     []message
	Notes    []string
	Evidence []evidenceItem
	Blocking []string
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

// recoverConversation backfills the messages the recent window did not
// carry from this conversation's own archive, and recovers prior
// repository tool evidence with its provenance checked against the current
// project snapshot. On a partial or failed read it keeps everything
// already usable and reports a bounded, redacted gap; the returned
// Blocking list tells the round guard which gaps prevent a confident write.
func recoverConversation(ctx context.Context, reader archiveReader, open func(context.Context) (protocol.Source, error), q dialog.Request, hist []message) recoveredContext {
	out := recoveredContext{Hist: hist}
	if reader == nil {
		return out
	}
	// Message backfill runs only when the request carried more history
	// than the recent window and the archive is authenticated: a full
	// connector window (21 carried messages) means earlier turns were
	// dropped, while a shorter window proves nothing was lost.
	archiveAvailable := q.ArchiveToken != "" || q.IntakeScope != nil
	// Without archive credentials nothing can be recovered: the carried
	// history is already usable as-is, so the round makes zero archive
	// requests (#949 compatibility — an archive-disabled Start must never
	// invoke ArchiveRecords on a request it cannot authenticate).
	if !archiveAvailable {
		return out
	}
	// Short history: the recent window was not truncated, so no message
	// backfill read is needed. Prior repository tool evidence is still
	// recovered on demand for a Start round (independently of the message
	// window, so a Start after a short investigation keeps its verified
	// code provenance) and for a full non-Start window as before; shorter
	// ordinary message rounds stay read-free.
	if len(hist) <= recentWindow {
		if q.Event() == dialog.TriggerStart || q.Start || len(hist) == recentWindow {
			evidence, evNotes, evBlocking := recoverRepositoryEvidence(ctx, reader, open, q, out.Hist)
			out.Evidence = evidence
			out.Notes = evNotes
			out.Blocking = evBlocking
		}
		return out
	}

	windowStart := len(hist) - recentWindow
	window := hist[windowStart:]
	dropped := hist[:windowStart]
	known := map[string]bool{}
	oldest := int64(0)
	for _, m := range hist {
		if m.ID != "" {
			known[m.ID] = true
		}
		if m.Seq > 0 && (oldest == 0 || m.Seq < oldest) {
			oldest = m.Seq
		}
	}

	var notes []string
	var blocking []string
	note := func(s string) {
		if s = boundedNote(s); s != "" {
			notes = append(notes, s)
		}
	}
	block := func(s string) {
		if s = boundedNote(s); s != "" {
			blocking = append(blocking, s)
		}
	}

	// A shared page budget bounds all message paging for one recovery
	// read; exhausting it is reported as a gap instead of silently
	// stopping at an arbitrary page count.
	pageBudget := recoverMaxPages

	// 1) Early original agreement: the oldest archived messages, read from
	// the beginning in one bounded page block. This keeps the original
	// agreement even when the conversation is far longer than the paging
	// budget would reach in a single forward scan.
	var olderRecs []protocol.IntakeRecord
	earlySeen := map[string]bool{}
	earlyResp, _, earlyErr := readMessagePages(ctx, reader, 0, oldest, 1, &pageBudget)
	if earlyErr != nil {
		note("更早的归档消息回读失败：" + failureReason(earlyErr) + "；已保留可用内容，缺失部分按未知处理。")
		block("归档回查失败：" + failureReason(earlyErr))
	}
	for _, rec := range earlyResp {
		if rec.Message == nil || rec.Key == "" || known[rec.Key] || earlySeen[rec.Key] {
			continue
		}
		if oldest > 0 && rec.Seq > 0 && rec.Seq >= oldest {
			continue
		}
		earlySeen[rec.Key] = true
		olderRecs = append(olderRecs, rec)
		if len(olderRecs) >= recoverEarlyQuota {
			break
		}
	}
	// The first record of an oldest-first archive page proves whether any
	// older message exists at all, avoiding pointless range probing on a
	// conversation that has not dropped older messages.
	hasOlder := len(earlyResp) > 0 && earlyResp[0].Seq > 0 && (oldest == 0 || earlyResp[0].Seq < oldest)

	// 2) Recently archived corrections just outside the window: probe a
	// bounded seq range below the oldest known message, adapting the range
	// to the observed sequence step so both sparse and dense histories
	// reach the window boundary within the paging budget.
	if oldest > 0 && hasOlder {
		recentRecs, recentNotes, recentBlocking := readRecentOlderMessages(ctx, reader, oldest, known, hist, &pageBudget)
		notes = append(notes, recentNotes...)
		blocking = append(blocking, recentBlocking...)
		for _, rec := range recentRecs {
			if rec.Key == "" || known[rec.Key] || earlySeen[rec.Key] {
				continue
			}
			earlySeen[rec.Key] = true
			olderRecs = append(olderRecs, rec)
		}
	} else if oldest == 0 && earlyErr == nil {
		// Legacy records without client sequence numbers: read the shared
		// page budget from the beginning and keep whatever is not already
		// in the request history.
		earlyRecs, complete, err := readAllMessagePages(ctx, reader, &pageBudget)
		for _, rec := range earlyRecs {
			if rec.Message == nil || rec.Key == "" || known[rec.Key] || earlySeen[rec.Key] {
				continue
			}
			earlySeen[rec.Key] = true
			olderRecs = append(olderRecs, rec)
		}
		if err != nil {
			note("更早的归档消息回读失败：" + failureReason(err) + "；已保留可用内容，缺失部分按未知处理。")
			block("归档回查失败：" + failureReason(err))
		} else if !complete {
			note("归档消息分页达到上限，窗口前的部分历史可能未回读；未回读部分按未知处理。")
			block("归档回查不完整：分页达到上限")
		}
	}

	// Collection and metadata for the archived older messages. Attachment
	// metadata is best-effort enrichment; a failed metadata read keeps the
	// archived keys (and derived material IDs where possible) and notes the
	// gap without discarding usable messages.
	sort.SliceStable(olderRecs, func(i, j int) bool {
		if olderRecs[i].Seq != olderRecs[j].Seq {
			return olderRecs[i].Seq < olderRecs[j].Seq
		}
		return olderRecs[i].Key < olderRecs[j].Key
	})
	neededAtts := map[string]bool{}
	for _, rec := range olderRecs {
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
		got, err := readArchiveAttachments(ctx, reader, recoverMaxAttachmentPages)
		for k, v := range got {
			atts[k] = v
		}
		if err != nil {
			note("归档附件元数据回读失败：" + failureReason(err) + "；已保留可用引用，材料明细按未知处理。")
		}
	}

	var older []message
	for _, rec := range olderRecs {
		m, ok := archiveMessage(rec, atts)
		if !ok {
			continue
		}
		older = append(older, m)
	}

	// Keep both ends when the combined pre-window history exceeds the
	// bound: the earliest original agreement and the most recent dropped
	// turns/corrections, reporting the omitted middle honestly.
	nonWindow := make([]message, 0, len(older)+len(dropped))
	nonWindow = append(nonWindow, older...)
	nonWindow = append(nonWindow, dropped...)
	if allSequenced(nonWindow) {
		sort.SliceStable(nonWindow, func(i, j int) bool { return nonWindow[i].Seq < nonWindow[j].Seq })
	}
	nonWindow = dedupeMessages(nonWindow)
	omitted := 0
	if len(nonWindow) > recoverMaxMessages {
		omitted = len(nonWindow) - recoverMaxMessages
		early := recoverMaxMessages - (recoverMaxMessages - recoverEarlyQuota)
		keepEarly := nonWindow[:early]
		keepLate := nonWindow[len(nonWindow)-(recoverMaxMessages-early):]
		nonWindow = append(append([]message(nil), keepEarly...), keepLate...)
		note(fmt.Sprintf("（已省略历史中段 %d 条消息：保留最早 %d 条与最近 %d 条，其余未展开，不作为已核实依据。）", omitted, len(keepEarly), len(keepLate)))
	}
	if len(older) > 0 {
		note(fmt.Sprintf("（已回查 %d 条近期窗口之外的归档消息，按原会话顺序排列。）", len(older)))
	}
	histOut := make([]message, 0, len(nonWindow)+len(window))
	histOut = append(histOut, nonWindow...)
	histOut = append(histOut, window...)
	out.Hist = histOut
	out.Notes = notes
	out.Blocking = blocking

	// 3) Prior repository/tool evidence from archived model calls. Assistant
	// assertions stored as messages are conversation text, never verified
	// evidence; only real archived tool calls are recovered, and each is
	// checked against the current project snapshot.
	evidence, evNotes, evBlocking := recoverRepositoryEvidence(ctx, reader, open, q, out.Hist)
	out.Evidence = evidence
	out.Notes = append(out.Notes, evNotes...)
	out.Blocking = append(out.Blocking, evBlocking...)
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
