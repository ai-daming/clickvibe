package intake

// Archive message paging and message reconstruction for cross-turn recovery
// (#949). The shared page budget bounds every read; partial data is kept and
// callers report the gap.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// readMessagePages reads archived message records from fromSeq in bounded
// pages under the shared page budget. complete is false when the budget
// ran out before a short page or the boundary sequence was reached. On a
// later-page error it returns the partial records gathered so far with
// the error.
func readMessagePages(ctx context.Context, reader archiveReader, fromSeq, boundary int64, maxPages int, budget *int) (recs []protocol.IntakeRecord, complete bool, err error) {
	after := ""
	for page := 0; page < maxPages; page++ {
		if !takePage(budget) {
			return recs, false, nil
		}
		batch, err := reader.ArchiveRecords(ctx, protocol.IntakeKindMessage, fromSeq, recoverPageSize, after)
		if err != nil {
			return recs, false, err
		}
		recs = append(recs, batch...)
		if len(batch) < recoverPageSize {
			return recs, true, nil
		}
		if boundary > 0 && batch[len(batch)-1].Seq >= boundary {
			return recs, true, nil
		}
		next := batch[len(batch)-1].Key
		if next == "" || next == after {
			return recs, true, nil
		}
		after = next
	}
	return recs, false, nil
}

func readAllMessagePages(ctx context.Context, reader archiveReader, budget *int) (recs []protocol.IntakeRecord, complete bool, err error) {
	after := ""
	for {
		if !takePage(budget) {
			return recs, false, nil
		}
		batch, err := reader.ArchiveRecords(ctx, protocol.IntakeKindMessage, 0, recoverPageSize, after)
		if err != nil {
			return recs, false, err
		}
		recs = append(recs, batch...)
		if len(batch) < recoverPageSize {
			return recs, true, nil
		}
		next := batch[len(batch)-1].Key
		if next == "" || next == after {
			return recs, true, nil
		}
		after = next
	}
}

// readRecentOlderMessages recovers the archived messages immediately
// before the recent window. The archive API pages forward from a sequence
// lower bound, so the read probes a bounded range below the window's
// oldest sequence and adapts: expand when the range holds no older
// messages, shrink when the range is too dense to reach the boundary
// within the page budget. Partial data is returned with honest notes.
func readRecentOlderMessages(ctx context.Context, reader archiveReader, oldest int64, known map[string]bool, hist []message, budget *int) ([]protocol.IntakeRecord, []string, []string) {
	var notes, blocking []string
	step := seqStep(hist)
	span := int64(recoverMaxMessages)
	if step > 0 {
		span = step * int64(recoverMaxMessages)
	}
	if span <= 0 {
		span = int64(recoverMaxMessages)
	}
	collect := func(recs []protocol.IntakeRecord) []protocol.IntakeRecord {
		var found []protocol.IntakeRecord
		for _, rec := range recs {
			if rec.Message == nil || rec.Key == "" || known[rec.Key] {
				continue
			}
			if rec.Seq > 0 && rec.Seq < oldest {
				found = append(found, rec)
			}
		}
		found = dedupeRecords(found)
		sort.SliceStable(found, func(i, j int) bool { return found[i].Seq < found[j].Seq })
		return found
	}
	for attempt := 0; attempt < 5; attempt++ {
		lower := oldest - span
		if lower < 0 {
			lower = 0
		}
		recs, complete, err := readMessagePages(ctx, reader, lower, oldest, 2, budget)
		if err != nil {
			// Keep whatever was read before the failure.
			found := lastN(collect(recs), recoverMaxMessages-recoverEarlyQuota)
			notes = append(notes, boundedNote("窗口前的归档消息回读失败："+failureReason(err)+"；已保留可用内容，缺失部分按未知处理。"))
			blocking = append(blocking, boundedNote("归档回查失败："+failureReason(err)))
			return found, notes, blocking
		}
		if !complete && lower > 0 {
			// Too dense to reach the window boundary within the page
			// budget; narrow the range toward the window.
			if span > 1 {
				span /= 2
			}
			continue
		}
		found := collect(recs)
		if !complete {
			// The shared page budget ran out before reaching the window
			// boundary even at the beginning of the archive.
			notes = append(notes, boundedNote("窗口前的归档消息回读未完成：归档分页达到上限；已保留可用内容，未回读部分按未知处理。"))
			blocking = append(blocking, boundedNote("归档回查不完整：分页达到上限"))
			return lastN(found, recoverMaxMessages-recoverEarlyQuota), notes, blocking
		}
		if len(found) > 0 {
			return lastN(found, recoverMaxMessages-recoverEarlyQuota), notes, blocking
		}
		if lower == 0 {
			return nil, notes, blocking
		}
		// No older message in this range; widen and retry.
		span *= 10
		if span <= 0 {
			span = oldest
		}
	}
	notes = append(notes, boundedNote("未能在有界回查范围内定位到窗口前的全部归档消息；缺失部分按未知处理。"))
	blocking = append(blocking, boundedNote("归档回查不完整：回查范围受限"))
	return nil, notes, blocking
}

func seqStep(msgs []message) int64 {
	var seqs []int64
	for _, m := range msgs {
		if m.Seq > 0 {
			seqs = append(seqs, m.Seq)
		}
	}
	if len(seqs) < 2 {
		return 0
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	var step int64
	for i := 1; i < len(seqs); i++ {
		d := seqs[i] - seqs[i-1]
		if d > 0 && (step == 0 || d < step) {
			step = d
		}
	}
	return step
}

func dedupeRecords(recs []protocol.IntakeRecord) []protocol.IntakeRecord {
	seen := map[string]bool{}
	out := recs[:0]
	for _, rec := range recs {
		key := rec.Key
		if key == "" {
			key = fmt.Sprintf("%d|%s", rec.Seq, rec.Time)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, rec)
	}
	return out
}

func lastN[T any](in []T, n int) []T {
	if n <= 0 {
		return nil
	}
	if len(in) > n {
		in = in[len(in)-n:]
	}
	return append([]T(nil), in...)
}

func allSequenced(msgs []message) bool {
	for _, m := range msgs {
		if m.Seq <= 0 {
			return false
		}
	}
	return true
}

func dedupeMessages(msgs []message) []message {
	seen := map[string]bool{}
	out := make([]message, 0, len(msgs))
	for _, m := range msgs {
		key := m.ID
		if key == "" {
			key = fmt.Sprintf("%d|%s|%s", m.Seq, m.Role, m.Text)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, m)
	}
	return out
}

func readArchiveAttachments(ctx context.Context, reader archiveReader, maxPages int) (map[string]Attachment, error) {
	atts := map[string]Attachment{}
	after := ""
	for page := 0; page < maxPages; page++ {
		recs, err := reader.ArchiveRecords(ctx, protocol.IntakeKindAttachment, 0, recoverPageSize, after)
		for _, rec := range recs {
			if rec.Attachment == nil || rec.Key == "" {
				continue
			}
			atts[rec.Key] = Attachment{ID: attachmentID(rec.Key), Name: rec.Attachment.Name, ContentType: rec.Attachment.ContentType, Size: int(rec.Attachment.Size)}
		}
		if err != nil {
			return atts, err
		}
		if len(recs) < recoverPageSize {
			return atts, nil
		}
		next := recs[len(recs)-1].Key
		if next == "" || next == after {
			return atts, nil
		}
		after = next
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
// the round's existing material access can resolve. An unrecognized sender
// role stays unrecognized; it is never coerced to a user.
func archiveMessage(rec protocol.IntakeRecord, atts map[string]Attachment) (message, bool) {
	m := rec.Message
	if m == nil {
		return message{}, false
	}
	role := m.Sender
	if role == "out" {
		role = "assistant"
	}
	if role == "" {
		if m.Direction == "in" {
			role = "user"
		} else {
			role = "assistant"
		}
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
