package intake

// Cross-turn recovery (#949). The request window keeps only recent turns,
// so the original agreements, corrections and code provenance of a long
// conversation can fall out of it. Recovery reads them back, on demand,
// from this conversation's own private archive through the existing
// trusted callback channel (the same credential the round already holds).
// The read never crosses conversations, never widens with an Issue
// binding, and reaches records older than this round's ArchiveSeq because
// the read is bounded per kind instead of per turn. Recovery only adds
// background: nothing writes on recovered content alone, and a failed read
// keeps the usable window and reports a bounded, redacted gap instead of
// guessing.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// recentWindow is the number of immediately preceding messages always
	// rendered from the request window — unchanged from the previous
	// prompt behaviour.
	recentWindow = 20
	// recoverMaxMessages bounds how many older messages one round may
	// recover; recovery enriches context, it never replaces the window.
	recoverMaxMessages = 60
	// recoverMaxPages bounds the archive paging per recovery read so a
	// huge conversation cannot stall the round.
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

// resolveRoundMessages resolves the current event of a round (#949). An
// explicit Trigger wins; a zero Trigger keeps the legacy inference so old
// Connectors are unchanged. The returned current message is nil for a
// start operation round: no message in the window is the user's current
// speech then, even when the window ends with the assistant's own
// suggestion. For a message round the triggering message is the one the
// Connector identified and always included in the request window by
// contract; when an older sender fails to include it, the fallback is the
// last user message in the window — the newest user intent the request
// actually carries — then the last message (the legacy shape, where the
// window always ended with the user's words). Intake never refuses on an
// out-of-window trigger ID; the Connector guarantees the trigger's
// presence by keeping the window at least as long as the trigger's
// position.
//
// stale reports whether the window already carries a newer user message
// behind the triggering one: a queued or delayed trigger then no longer
// represents the proposer's latest intent, so its own words must never
// authorize a write (#949 — a newer accepted correction overrides it).
func resolveRoundMessages(q dialog.Request) ([]message, *message, bool) {
	msgs := q.Messages
	if q.Event() == dialog.TriggerStart {
		return msgs, nil, false
	}
	idx := -1
	if id := q.TriggerMessageID(); id != "" {
		for i, m := range msgs {
			if m.ID == id {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		idx = len(msgs) - 1
	}
	stale := false
	for _, m := range msgs[idx+1:] {
		if m.Role == "user" {
			stale = true
			break
		}
	}
	cur := msgs[idx]
	return msgs[:idx], &cur, stale
}

// recoverHistory backfills the messages the recent window dropped, from
// this conversation's own archive. It returns the history to render, with
// any bounded, redacted gap or recovery note leading as a system entry; on
// failure it keeps the usable window instead of guessing.
func recoverHistory(ctx context.Context, reader archiveReader, q dialog.Request, hist []message) []message {
	if reader == nil || len(hist) <= recentWindow {
		return hist
	}
	window, dropped := hist[len(hist)-recentWindow:], hist[:len(hist)-recentWindow]
	oldest := int64(0)
	inWindow := map[string]bool{}
	for _, m := range window {
		if m.ID != "" {
			inWindow[m.ID] = true
		}
		if m.Seq > 0 && (oldest == 0 || m.Seq < oldest) {
			oldest = m.Seq
		}
	}
	recs, atts, err := readArchiveMessages(ctx, reader, oldest)
	if err != nil {
		return withNote(hist, recoveryGap(len(dropped), err))
	}
	var older []message
	for _, rec := range recs {
		if rec.Key == "" || inWindow[rec.Key] {
			continue
		}
		if rec.Seq > 0 && oldest > 0 && rec.Seq >= oldest {
			continue // already covered by the request window
		}
		m, ok := archiveMessage(rec, atts)
		if !ok {
			continue
		}
		older = append(older, m)
	}
	if len(older) == 0 {
		return withNote(hist, fmt.Sprintf("（历史窗口之前的 %d 条消息在归档中没有可读的原件记录；本轮仅使用近期窗口内可核实的内容，缺失部分按未知处理，不作为任何写入依据。）", len(dropped)))
	}
	note := ""
	if len(older) < len(dropped) {
		note = fmt.Sprintf("（已回查 %d 条更早的归档消息，另有 %d 条未能回读，按未知处理。）", len(older), len(dropped)-len(older))
	} else {
		note = fmt.Sprintf("（已回查 %d 条近期窗口之外的归档消息，按原会话顺序排列。）", len(older))
	}
	return append(append([]message{{Role: "system", Text: note}}, older...), window...)
}

// withNote prepends a bounded system note without mutating the caller's
// message window backing array.
func withNote(hist []message, note string) []message {
	return append([]message{{Role: "system", Text: note}}, hist...)
}

// recoveryGap renders a bounded, already-redacted recovery failure. The
// callback failure contract carries only the phase and a redacted reason;
// anything else collapses to the phase-free fixed wording.
func recoveryGap(dropped int, err error) string {
	cause := "归档回读失败"
	var f *intakeapi.Failure
	if errors.As(err, &f) && f.Reason != "" {
		cause = f.Reason
	}
	return fmt.Sprintf("（更早的 %d 条历史暂不可回查：%s。本轮仅使用近期窗口内可核实的内容，缺失部分按未知处理，不作为任何写入依据。）", dropped, cause)
}

// readArchiveMessages pages this conversation's archived message records
// oldest-first until it passes the window boundary or hits its bounded
// page budget. Attachment metadata is a best-effort enrichment; a failed
// metadata read falls back to the record keys and keeps the recovery.
func readArchiveMessages(ctx context.Context, reader archiveReader, before int64) ([]protocol.IntakeRecord, map[string]Attachment, error) {
	var recs []protocol.IntakeRecord
	after := ""
	for page := 0; page < recoverMaxPages; page++ {
		batch, err := reader.ArchiveRecords(ctx, protocol.IntakeKindMessage, 0, recoverPageSize, after)
		if err != nil {
			return nil, nil, err
		}
		recs = append(recs, batch...)
		if len(batch) < recoverPageSize || batch[len(batch)-1].Seq >= before {
			break
		}
		after = batch[len(batch)-1].Key
	}
	atts, err := readArchiveAttachments(ctx, reader)
	if err != nil {
		atts = nil
	}
	return recs, atts, nil
}

func readArchiveAttachments(ctx context.Context, reader archiveReader) (map[string]Attachment, error) {
	recs, err := reader.ArchiveRecords(ctx, protocol.IntakeKindAttachment, 0, recoverPageSize, "")
	if err != nil {
		return nil, err
	}
	atts := map[string]Attachment{}
	for _, rec := range recs {
		if rec.Attachment == nil || rec.Key == "" {
			continue
		}
		atts[rec.Key] = Attachment{ID: attachmentID(rec.Key), Name: rec.Attachment.Name, ContentType: rec.Attachment.ContentType, Size: int(rec.Attachment.Size)}
	}
	return atts, nil
}

// attachmentID maps an archived attachment record key back to the
// conversation material ID the cv_material tool reads by.
func attachmentID(key string) string {
	if id, ok := strings.CutPrefix(key, "att-"); ok && id != "" {
		return id
	}
	return ""
}

// archiveMessage converts one archived message record back into a prompt
// message under its original speaker role, with attachments as references
// the round's existing material access can resolve.
func archiveMessage(rec protocol.IntakeRecord, atts map[string]Attachment) (message, bool) {
	m := rec.Message
	if m == nil {
		return message{}, false
	}
	role := m.Sender
	switch {
	case m.Direction == "in":
		role = "user"
	case role == "" || role == "out":
		role = "assistant"
	}
	var list []Attachment
	for _, key := range m.Attachments {
		if key == "" {
			continue
		}
		if a, ok := atts[key]; ok && a.ID != "" {
			list = append(list, a)
			continue
		}
		if id := attachmentID(key); id != "" {
			list = append(list, Attachment{ID: id, Name: id})
			continue
		}
		// External reference or gap record: keep it as an honest reference,
		// never as bytes the round does not actually have.
		list = append(list, Attachment{Name: key, Ref: "archive://" + key})
	}
	return message{ID: rec.Key, Seq: rec.Seq, Role: role, Text: m.Text, Attachments: list}, true
}
