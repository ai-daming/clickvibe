package intake

// Archive message paging and message reconstruction for cross-turn recovery
// (#949). The shared page budget bounds every read; partial data is kept and
// callers report the gap.

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func readAllMessagePages(ctx context.Context, reader archiveReader, budget *int) (recs []protocol.IntakeRecord, complete bool, err error) {
	return readMessagePages(ctx, reader, budget, 0)
}

// readMessagePages pages archived messages from after the given sequence
// (0 = from the beginning). Exhausting the page budget reports incomplete
// so the caller never silently omits history.
func readMessagePages(ctx context.Context, reader archiveReader, budget *int, fromSeq int64) (recs []protocol.IntakeRecord, complete bool, err error) {
	after := ""
	for {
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
		next := batch[len(batch)-1].Key
		if next == "" || next == after {
			// A full page must carry a forward cursor. A missing or repeated
			// marker cannot prove coverage: report the read incomplete so the
			// round fails closed before spawning the CLI instead of treating a
			// truncated page sequence as the whole archive (#998).
			return recs, false, nil
		}
		after = next
	}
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
