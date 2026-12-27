package connector

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Conversation archiving: after 90 idle days an unbound conversation's
// messages and drafts are compressed into one checksummed payload embedded
// in connector-state.json. The conversation identity — id, kind, user,
// project, feishu index, confirms, binding — stays live, so routing,
// idempotency and permissions are unchanged and a restore is always the
// same conversation, never a new one.

const (
	// archiveIdleAfter is the idle period before an unbound conversation
	// may be compressed.
	archiveIdleAfter = 90 * 24 * time.Hour
	// archiveMagic prefixes every payload; the 32 bytes that follow are
	// the sha256 of the gzip body, so corruption is detected before any
	// content is interpreted.
	archiveMagic = "CVA1"
)

// archivePayload is the compressed journal of one archived conversation.
type archivePayload struct {
	// Identity binds the payload to exactly one conversation, so a
	// swapped or transplanted package is rejected before any content is
	// restored into the wrong journal.
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	User        string    `json:"user"`
	Project     string    `json:"project"`
	Chat        string    `json:"chat,omitempty"`
	Messages    []message `json:"messages"`
	Drafts      []draft   `json:"drafts,omitempty"`
	Pending     *draft    `json:"pending,omitempty"`
	Confirmable int       `json:"confirmable,omitempty"`
	NextVersion int       `json:"next_version,omitempty"`
}

func sealArchive(p archivePayload) ([]byte, error) {
	raw, err := json.Marshal(&p)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	gz := buf.Bytes()
	sum := sha256.Sum256(gz)
	out := make([]byte, 0, len(archiveMagic)+len(sum)+len(gz))
	out = append(out, archiveMagic...)
	out = append(out, sum[:]...)
	return append(out, gz...), nil
}

func openArchive(b []byte) (archivePayload, error) {
	var p archivePayload
	head := len(archiveMagic) + sha256.Size
	if len(b) < head || string(b[:len(archiveMagic)]) != archiveMagic {
		return p, errors.New("归档格式无法识别")
	}
	sum := sha256.Sum256(b[head:])
	if !bytes.Equal(sum[:], b[len(archiveMagic):head]) {
		return p, errors.New("归档校验不符")
	}
	zr, err := gzip.NewReader(bytes.NewReader(b[head:]))
	if err != nil {
		return p, fmt.Errorf("归档解压失败: %w", err)
	}
	defer zr.Close()
	raw, err := readAllLimit(zr, 64<<20)
	if err != nil {
		return p, fmt.Errorf("归档解压失败: %w", err)
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("归档内容损坏: %w", err)
	}
	return p, nil
}

func readAllLimit(zr *gzip.Reader, limit int64) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(io.LimitReader(zr, limit+1)); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > limit {
		return nil, errors.New("归档内容超出限制")
	}
	return buf.Bytes(), nil
}

// archivable reports whether the conversation may be compressed now. The
// caller holds e.mu, so busy/confirming are stable. Confirms are permanent
// idempotency receipts and queue-waiting conversations still expect a
// callback, so both stay out of the archive; an already-archived
// conversation without live content is never re-sealed (which would
// overwrite the original ArchivedAt with an empty journal).
func (c *conversation) archivable(now time.Time, queueWaiting bool) bool {
	if c.Archived != nil || c.IssueID != "" || c.Pending != nil ||
		c.busy || c.confirming != nil || c.UpdatedAt.IsZero() ||
		len(c.Confirms) > 0 || queueWaiting || len(c.ArchiveOutbox) > 0 ||
		(c.Kind != "web" && c.Kind != "feishu") {
		return false
	}
	if c.ArchiveIdentity != nil && !c.ArchiveReconciled {
		return false
	}
	if !c.ArchivedAt.IsZero() && len(c.Messages) == 0 && len(c.Drafts) == 0 {
		return false
	}
	return now.Sub(c.UpdatedAt) >= archiveIdleAfter
}

// queueWaiting lists the conversation ids that a still-queued Feishu job
// will call back into; their journals stay live until the job resolves.
func (s *store) queueWaiting() map[string]bool {
	out := map[string]bool{}
	for _, j := range s.st.Queue {
		for id, c := range s.st.Convs {
			if c.Chat == j.Chat && c.User == j.Who {
				out[id] = true
			}
		}
	}
	return out
}

// sweepArchive compresses every eligible idle conversation. Enter and leave
// with e.mu held. Each seal is verified by a full openArchive round trip
// before the source is cleared; a failure leaves the conversation
// untouched and reports it in failed, so eviction never drops it either.
// sealed lists the conversation ids archived by this round, so callers can
// persist the change atomically.
func (s *store) sweepArchive(waiting map[string]bool) (sealed, failed []string) {
	now := s.now()
	for _, c := range s.st.Convs {
		if !c.archivable(now, waiting[c.ID]) {
			continue
		}
		p := archivePayload{
			ID:          c.ID,
			Kind:        c.Kind,
			User:        c.User,
			Project:     c.Project,
			Chat:        c.Chat,
			Messages:    c.Messages,
			Drafts:      c.Drafts,
			Pending:     c.Pending,
			Confirmable: c.Confirmable,
			NextVersion: c.NextVersion,
		}
		seal, err := sealArchive(p)
		if err == nil {
			var back archivePayload
			back, err = openArchive(seal)
			// Compare canonical JSON, not structs: omitempty fields make
			// struct equality too strict while JSON round-trips exactly.
			if err == nil {
				pj, e1 := json.Marshal(&p)
				bj, e2 := json.Marshal(&back)
				if e1 != nil || e2 != nil || !bytes.Equal(pj, bj) {
					err = errors.New("归档往返校验不符")
				}
			}
		}
		if err != nil {
			storeTempNote(fmt.Sprintf("会话 %s 归档失败，保留原内容: %v", c.ID, err))
			failed = append(failed, c.ID)
			continue
		}
		c.Archived = seal
		c.ArchivedAt = now
		c.ArchivedRefs = archivedRefs(c.Messages)
		// Keep the pre-archive list title: the same first-user-sentence rule
		// the Web list applies to live conversations, bounded so the state
		// file never keeps an unbounded body copy.
		c.ArchiveTitle = archiveTitleOf(c.Messages)
		c.Messages, c.Drafts, c.Pending = nil, nil, nil
		c.PendingStartCard = ""
		c.Confirmable = 0
		sealed = append(sealed, c.ID)
	}
	return sealed, failed
}

// verifyArchivedMaterials cross-checks every archive's actual payload
// material ids against its ArchivedRefs index. It runs at startup and
// before any material deletion — never on ordinary saves, which never
// unpack archives. The diagnostic carries only the conversation id, never
// message or attachment content.
func (s *store) verifyArchivedMaterials() error {
	for _, c := range s.st.Convs {
		if c.Archived == nil {
			continue
		}
		p, err := openArchive(c.Archived)
		if err != nil {
			return fmt.Errorf("会话 %s 归档无法核验: %v", c.ID, err)
		}
		if p.ID != c.ID || p.Kind != c.Kind || p.User != c.User || p.Project != c.Project || p.Chat != c.Chat {
			return fmt.Errorf("会话 %s 归档身份不符", c.ID)
		}
		if !sameStrings(archivedRefs(p.Messages), c.ArchivedRefs) {
			return fmt.Errorf("会话 %s 归档附件索引与实际内容不符", c.ID)
		}
	}
	return nil
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// archivedRefs records which local materials the archived messages
// reference, so reclamation never needs to decompress an archive and a
// missing or corrupt index is impossible by construction.
func archivedRefs(msgs []message) []string {
	var refs []string
	for _, m := range msgs {
		for _, a := range m.Attachments {
			if a.ID != "" {
				refs = append(refs, a.ID)
			}
		}
	}
	return refs
}

// archiveTitleOf applies the existing unbound list title rule — the first
// user message's first sentence, at most 42 units of the Web rule's measure
// — so an archived conversation stays findable by the title it had before
// archiving. Only the derived bounded title is kept, never the message body.
func archiveTitleOf(msgs []message) string {
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		t := strings.Join(strings.Fields(m.Text), " ")
		runes := []rune(t)
		if len(runes) == 0 {
			continue
		}
		line := t
		for i, r := range runes {
			if strings.ContainsRune("。！？!?", r) {
				line = string(runes[:i+1])
				break
			}
		}
		if utf16Len(line) > maxArchiveTitleUnits {
			line = truncateTitleUnits(line) + "…"
		}
		return line
	}
	return ""
}

// maxArchiveTitleUnits matches the Web derive.ts rule's 42 UTF-16 code
// units, so a title captured at seal time never shifts against the live
// rule — including emoji and other astral characters, which count as two.
const maxArchiveTitleUnits = 42

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}

// truncateTitleUnits cuts at 42 UTF-16 units without splitting a surrogate
// pair: an astral character straddling the boundary is dropped whole. (The
// Web rule's raw slice can render a broken half; the archive keeps a valid
// whole-character prefix, which only differs for that edge case.)
func truncateTitleUnits(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if n+w > maxArchiveTitleUnits {
			break
		}
		b.WriteRune(r)
		n += w
	}
	return b.String()
}

// restoreConv validates and unpacks an archived conversation in place.
// Enter and leave with e.mu held. The payload's bound identity must match
// the conversation, so a swapped package is rejected instead of being
// restored into the wrong journal. Corrupt payloads stay in place — the
// error is reported, nothing is overwritten and no new conversation is
// created. A successful restore clears the payload but keeps ArchivedAt,
// so the archived marker stays visible until the conversation is truly
// reactivated by appending a message or binding an issue; the next save
// persists the restored conversation.
func (s *store) restoreConv(c *conversation) error {
	if c.Archived == nil {
		return nil
	}
	p, err := openArchive(c.Archived)
	if err != nil {
		return failStatus(500, "archive", "会话归档损坏，原始归档已保留，暂无法读取或继续: %v", err)
	}
	if p.ID != c.ID || p.Kind != c.Kind || p.User != c.User || p.Project != c.Project || p.Chat != c.Chat {
		return failStatus(500, "archive", "归档与会话身份不符，拒绝恢复以防止跨会话内容错配")
	}
	c.Messages, c.Drafts, c.Pending = p.Messages, p.Drafts, p.Pending
	// Old compressed payloads predate message IDs; assign the same
	// deterministic legacy identities used by archive backfill so restored
	// originals keep their original association.
	for i := range c.Messages {
		if c.Messages[i].ID == "" {
			c.Messages[i].ID = legacyMessageID(c.ID, i)
		}
	}
	c.Confirmable, c.NextVersion = p.Confirmable, p.NextVersion
	if c.NextVersion == 0 {
		c.NextVersion = 1
	}
	c.Archived, c.ArchivedRefs = nil, nil
	return nil
}
