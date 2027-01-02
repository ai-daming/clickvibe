package connector

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Private intake archive wiring (#641) -----------------------------------
//
// Every original fact of a pre-issue Web/Feishu conversation — each user
// and assistant message, every draft version, explicit confirmation /
// refusal / reuse / start / create decisions (including an uncertain
// create receipt), and every original attachment byte — is queued in the
// conversation's persisted ArchiveOutbox and confirmed into the Server's
// private archive before any trimming, eviction, idle compression or
// material reclamation may drop the live copy. The outbox survives a
// crash/restart and resends idempotently by stable key. Visibility follows
// the frozen original conversation scope; binding an Issue is provenance
// only and never widens who can read the private bodies.

type intakeArchive interface {
	protocol.IntakeArchiver
	protocol.IntakeAttachmentStore
	protocol.IntakeArchiveReader
}

func (e *Engine) archiveStore() (intakeArchive, bool) {
	a, ok := e.desk.(intakeArchive)
	return a, ok
}

func archiveScopeable(c *conversation) bool {
	return c != nil && (c.Kind == "web" || c.Kind == "feishu")
}

func archiveScopeOf(c *conversation) protocol.IntakeScope {
	ch := protocol.IntakeChannelWeb
	if c.Kind == "feishu" {
		ch = protocol.IntakeChannelFeishu
	}
	return protocol.IntakeScope{
		Channel:      ch,
		Conversation: c.ID,
		User:         c.User,
		Project:      c.Project,
		Chat:         c.Chat,
		Bot:          c.Bot,
		Root:         c.Root,
	}
}

// archiveScope returns the frozen original visibility scope. It never
// follows a later routing mutation: the first captured identity stays
// authoritative for the whole conversation.
func (c *conversation) archiveScope() protocol.IntakeScope {
	if c.ArchiveIdentity != nil {
		return *c.ArchiveIdentity
	}
	return archiveScopeOf(c)
}

func legacyMessageID(convID string, idx int) string {
	return convID + "-l" + strconv.Itoa(idx)
}

func (e *Engine) archiveEnabledFor(c *conversation) bool {
	return e.st.archiveRequired && archiveScopeable(c)
}

// ensureArchiveBindingLocked freezes the original conversation identity
// and mints its durable archive token once. Caller holds e.mu.
func (e *Engine) ensureArchiveBindingLocked(c *conversation) {
	if c.ArchiveIdentity == nil {
		scope := archiveScopeOf(c)
		c.ArchiveIdentity = &scope
	}
	if c.ArchiveToken == "" {
		c.ArchiveToken = "at-" + rand.Text()
	}
}

func (e *Engine) nextArchiveSeqLocked(c *conversation) int64 {
	c.ArchiveNextSeq += 1000
	return c.ArchiveNextSeq
}

func (e *Engine) nextMessageIDLocked(c *conversation) string {
	c.ArchiveNextMsg++
	return c.ID + "-m" + strconv.FormatInt(c.ArchiveNextMsg, 10)
}

func archiveTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func attachmentKey(materialID string) string { return "att-" + materialID }

func shortContentHash(parts ...string) string {
	h := sha256.New()
	for _, s := range parts {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func (e *Engine) enqueueFactLocked(c *conversation, f archiveFact) {
	if !e.archiveEnabledFor(c) {
		return
	}
	e.ensureArchiveBindingLocked(c)
	if f.Seq == 0 {
		f.Seq = e.nextArchiveSeqLocked(c)
	}
	for _, old := range c.ArchiveOutbox {
		if old.Key == f.Key && old.Kind == f.Kind {
			return // already queued; one idempotent fact per key
		}
	}
	c.ArchiveOutbox = append(c.ArchiveOutbox, f)
}

// appendMessageLocked assigns the stable message identity/sequence and
// archives the original message before it can be displayed or trimmed.
// Caller holds e.mu; caller still trims and saves.
func (e *Engine) appendMessageLocked(c *conversation, m message) *message {
	// Every accepted message gets a stable identity and order number, even
	// without archive capture: the round-staleness gate and the triggering
	// message binding key on them, and trimming must not hide a newer
	// accepted event.
	if m.ID == "" {
		m.ID = e.nextMessageIDLocked(c)
	}
	if m.Seq == 0 {
		m.Seq = e.nextArchiveSeqLocked(c)
	}
	c.Messages = append(c.Messages, m)
	appended := &c.Messages[len(c.Messages)-1]
	e.enqueueMessageFactLocked(c, appended)
	return appended
}

// enqueueMessageFactLocked archives one message with its stable key equal
// to its ID. Attachments with local bytes are archived separately when
// those bytes are written; external references and already-missing locals
// are represented honestly as attachment gap records of the same scope.
func (e *Engine) enqueueMessageFactLocked(c *conversation, m *message) {
	if !e.archiveEnabledFor(c) || m == nil {
		return
	}
	if m.ID == "" {
		m.ID = e.nextMessageIDLocked(c)
	}
	if m.Seq == 0 {
		m.Seq = e.nextArchiveSeqLocked(c)
	}
	im := &protocol.IntakeMessage{
		Direction: "out",
		Sender:    m.Role,
		Text:      m.Text,
	}
	if m.Role == "user" {
		im.Direction = "in"
	}
	for i, a := range m.Attachments {
		if a.ID != "" {
			im.Attachments = append(im.Attachments, attachmentKey(a.ID))
			continue
		}
		// External reference: no local original bytes exist to store; keep
		// its metadata as an honest reference record of this conversation.
		key := "ref-" + m.ID + "-" + strconv.Itoa(i)
		im.Attachments = append(im.Attachments, key)
		desc := strings.TrimSpace(a.Name + " " + a.Ref)
		e.enqueueFactLocked(c, archiveFact{
			Key: key, Kind: protocol.IntakeKindAttachment, Time: archiveTime(m.At),
			Missing: "外部引用未存原件: " + desc,
		})
	}
	if len(im.Attachments) == 0 {
		im.Attachments = nil
	}
	e.enqueueFactLocked(c, archiveFact{
		Key: m.ID, Kind: protocol.IntakeKindMessage, Seq: m.Seq,
		Time: archiveTime(m.At), Message: im,
	})
}

func (e *Engine) enqueueAttachmentFactLocked(c *conversation, a Attachment, at time.Time) {
	if !e.archiveEnabledFor(c) || a.ID == "" || !validMaterialID(a.ID) {
		return
	}
	e.enqueueFactLocked(c, archiveFact{
		Key: attachmentKey(a.ID), Kind: protocol.IntakeKindAttachment,
		Time: archiveTime(at), MaterialID: a.ID,
		Name: a.Name, ContentType: a.ContentType, Size: int64(a.Size),
	})
}

func (e *Engine) enqueueDraftFactLocked(c *conversation, d draft, at time.Time) {
	if !e.archiveEnabledFor(c) {
		return
	}
	key := fmt.Sprintf("draft:v%d:%s", d.Version, shortContentHash(d.RequestID, d.Title, d.Body, issueDupKey(d.Duplicates)))
	dups := make([]protocol.IntakeDuplicate, 0, len(d.Duplicates))
	for _, dup := range d.Duplicates {
		dups = append(dups, protocol.IntakeDuplicate{ID: dup.ID, Title: dup.Title})
	}
	if len(dups) == 0 {
		dups = nil
	}
	if at.IsZero() {
		at = c.UpdatedAt
	}
	e.enqueueFactLocked(c, archiveFact{
		Key: key, Kind: protocol.IntakeKindDraft, Time: archiveTime(at),
		Draft: &protocol.IntakeDraft{
			Version: d.Version, RequestID: d.RequestID,
			Title: d.Title, Body: d.Body, Duplicates: dups,
		},
	})
}

func issueDupKey(dups []Duplicate) string {
	var b strings.Builder
	for _, d := range dups {
		b.WriteString(d.ID)
		b.WriteByte('/')
		b.WriteString(d.Title)
		b.WriteByte('\n')
	}
	return b.String()
}

// enqueueDecisionFactLocked records one explicit action/outcome separately
// from both original words and model judgment. It returns the fact's archive
// sequence so a round triggered by the decision can anchor its calls there.
func (e *Engine) enqueueDecisionFactLocked(c *conversation, suffix string, dec protocol.IntakeDecision, at time.Time) int64 {
	if !e.archiveEnabledFor(c) {
		return 0
	}
	seq := e.nextArchiveSeqLocked(c)
	if dec.Actor == "" {
		dec.Actor = c.User
	}
	e.enqueueFactLocked(c, archiveFact{
		Key: "decision:" + suffix, Kind: protocol.IntakeKindDecision, Seq: seq,
		Time: archiveTime(at), Decision: &dec,
	})
	return seq
}

func (e *Engine) recordRefusalLocked(c *conversation, action string, version int, requestID, outcome string, err error) {
	if !e.archiveEnabledFor(c) {
		return
	}
	text := e.safeArchiveCause(err, 300)
	key := fmt.Sprintf("refused:%s:v%d:%s:%s", action, version, shortContentHash(requestID, outcome, text), outcome)
	e.enqueueDecisionFactLocked(c, key, protocol.IntakeDecision{
		Action: action, DraftVersion: version, RequestID: requestID,
		Outcome: outcome, Text: text,
	}, time.Time{})
}

func (e *Engine) safeArchiveCause(err error, limit int) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, s := range e.secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[已脱敏]")
		}
	}
	msg = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, msg)
	r := []rune(msg)
	if len(r) > limit {
		msg = string(r[:limit]) + "…"
	}
	return msg
}

// archiveDiag keeps archive retry diagnostics bounded and single-line.
func archiveDiag(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, err.Error())
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	return msg
}

// saveLocked persists business state first, then attempts to confirm every
// queued archive fact. An archive failure leaves the durable outbox intact
// (it is already committed with the business state) and never loses the
// original; a later save/startup retries idempotently.
func (e *Engine) saveLocked() error {
	if err := e.st.save(); err != nil {
		return err
	}
	e.flushArchivesLocked()
	return nil
}

// flushArchivesLocked sends queued facts to the shared Server archive in
// conversation order. A conversation stops at the first retryable failure
// so ordering and dependency (attachment before referencing record) hold;
// the remaining facts stay in the persisted outbox. Confirmed facts are
// removed and the progress is committed.
func (e *Engine) flushArchivesLocked() {
	if !e.st.archiveRequired {
		return
	}
	store, ok := e.archiveStore()
	if !ok {
		return
	}
	changed := false
	for _, c := range e.st.st.Convs {
		if !archiveScopeable(c) || len(c.ArchiveOutbox) == 0 {
			continue
		}
		scope := c.archiveScope()
		kept := make([]archiveFact, 0, len(c.ArchiveOutbox))
		stop := false
		for _, f := range c.ArchiveOutbox {
			if stop {
				kept = append(kept, f)
				continue
			}
			err := e.flushArchiveFactLocked(store, scope, f)
			if err != nil {
				if errors.Is(err, protocol.ErrIntakeKeyConflict) {
					// The original already stored under this key stays
					// authoritative; a differing stale duplicate is dropped
					// instead of blocking all later facts forever.
					e.logf("私有归档键已存在不同原始记录，保留原件: %s", f.Key)
					changed = true
					continue
				}
				e.logf("私有归档暂未确认，保留待补送: %s", archiveDiag(err))
				stop = true
				kept = append(kept, f)
				continue
			}
			changed = true
		}
		c.ArchiveOutbox = kept
	}
	if changed {
		if err := e.st.commit(); err != nil {
			e.logf("私有归档进度未落盘，重启将幂等补送: %s", archiveDiag(err))
		}
	}
}

func (e *Engine) flushArchiveFactLocked(store intakeArchive, scope protocol.IntakeScope, f archiveFact) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if f.Kind == protocol.IntakeKindAttachment && f.MaterialID != "" && f.Missing == "" {
		data, missing, err := e.readMaterialForArchive(f.MaterialID, f.Size)
		if err != nil {
			return err
		}
		if missing {
			rec := protocol.IntakeRecord{
				Scope: scope, Key: f.Key, Kind: protocol.IntakeKindAttachment,
				Time: f.Time, Seq: f.Seq,
				Missing: "附件原件缺失，归档时未找到原始字节",
			}
			return store.ArchiveIntake(ctx, rec)
		}
		meta := protocol.IntakeAttachmentMeta{Name: f.Name, ContentType: f.ContentType}
		_, err = store.ArchiveIntakeAttachment(ctx, scope, f.Key, meta, bytes.NewReader(data))
		return err
	}
	rec := protocol.IntakeRecord{
		Scope: scope, Key: f.Key, Kind: f.Kind, Time: f.Time, Seq: f.Seq,
		Missing: f.Missing, Message: f.Message, Draft: f.Draft, Decision: f.Decision,
	}
	if err := rec.Validate(); err != nil {
		return err
	}
	return store.ArchiveIntake(ctx, rec)
}

// readMaterialForArchive reads one registered original exactly once from
// the scoped material directory. A missing/non-regular/hard-linked/corrupt
// file is reported as an honest gap (missing=true); only a transient I/O
// error returns err so the outbox retries.
func (e *Engine) readMaterialForArchive(id string, size int64) (data []byte, missing bool, err error) {
	if !validMaterialID(id) || e.cfg.DataDir == "" {
		return nil, true, nil
	}
	dir := filepath.Join(e.cfg.DataDir, "materials")
	root, err := openMaterialRoot(e.cfg.DataDir)
	if err != nil {
		if _, statErr := os.Lstat(dir); os.IsNotExist(statErr) {
			return nil, true, nil
		}
		return nil, false, err
	}
	defer root.Close()
	f, missing, err := openMaterialFile(root, id)
	if err != nil {
		return nil, false, err
	}
	if missing {
		return nil, true, nil
	}
	defer f.Close()
	limit := int64(64 << 20)
	if size > 0 && size < limit {
		limit = size
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(b)) > limit || len(b) == 0 || (size > 0 && int64(len(b)) != size) {
		return nil, true, nil
	}
	return b, false, nil
}

// reconcileArchiveLocked backfills legacy conversations (pre-#641 state,
// including old compressed payloads) once into the permanent archive before
// startup maintenance may compress or reclaim anything. Missing/corrupt old
// originals are recorded as honest gap markers instead of being invented.
func (e *Engine) reconcileArchiveLocked() {
	if !e.st.archiveRequired {
		return
	}
	for _, c := range e.st.st.Convs {
		if !archiveScopeable(c) || c.ArchiveReconciled {
			continue
		}
		e.ensureArchiveBindingLocked(c)
		covered := map[string]bool{}
		for i := range c.Messages {
			m := &c.Messages[i]
			if m.ID == "" {
				m.ID = legacyMessageID(c.ID, i)
			}
			if m.Seq == 0 {
				m.Seq = e.nextArchiveSeqLocked(c)
			}
			for _, a := range m.Attachments {
				if a.ID != "" {
					covered[a.ID] = true
					e.enqueueAttachmentFactLocked(c, a, m.At)
				}
			}
			e.enqueueMessageFactLocked(c, m)
		}
		for _, d := range c.Drafts {
			e.enqueueDraftFactLocked(c, d, d.At)
		}
		if c.Pending != nil {
			e.enqueueDraftFactLocked(c, *c.Pending, c.Pending.At)
		}
		// Confirm map iteration order is sorted so a retry after a crash
		// before the state commit assigns identical archive sequences.
		versions := make([]int, 0, len(c.Confirms))
		for v := range c.Confirms {
			versions = append(versions, v)
		}
		sort.Ints(versions)
		for _, v := range versions {
			rec := c.Confirms[v]
			e.enqueueDecisionFactLocked(c, fmt.Sprintf("legacy-confirm:v%d:%s", v, rec.IssueID), protocol.IntakeDecision{
				Action: "confirm", Actor: c.User, DraftVersion: v,
				Issue: rec.IssueID, Outcome: "created",
			}, rec.At)
		}
		if c.IssueID != "" && len(c.Confirms) == 0 {
			action, outcome := "create", "created"
			if c.Reused {
				action, outcome = "reuse", "reused"
			}
			e.enqueueDecisionFactLocked(c, fmt.Sprintf("legacy-issue:%s", c.IssueID), protocol.IntakeDecision{
				Action: action, Actor: c.User, DraftVersion: c.Confirmable,
				Issue: c.IssueID, Outcome: outcome,
			}, c.UpdatedAt)
		}
		if len(c.Archived) > 0 {
			e.reconcileCompressedPayloadLocked(c, covered)
		}
		// ArchivedRefs preserves local materials whose original messages
		// may have been trimmed before this archive existed. Archive any
		// still-present bytes; missing ones become honest gaps. If no
		// message referenced one, keep an explicit gap message pointing at
		// its attachment record.
		for _, id := range c.ArchivedRefs {
			if id == "" || !validMaterialID(id) {
				continue
			}
			e.enqueueAttachmentFactLocked(c, Attachment{ID: id}, c.UpdatedAt)
			if !covered[id] {
				key := attachmentKey(id)
				e.enqueueFactLocked(c, archiveFact{
					Key: "gap-ref:" + id, Kind: protocol.IntakeKindMessage,
					Time: archiveTime(c.UpdatedAt),
					Message: &protocol.IntakeMessage{Direction: "in", Text: "",
						Attachments: []string{key}},
					Missing: "原消息已缺失，仅保留附件引用",
				})
			}
		}
		c.ArchiveReconciled = true
	}
	// Persist the outbox/IDs/reconciled markers before any archive write so
	// a crash between the two resends same-key same-content idempotently.
	if err := e.st.commit(); err != nil {
		e.logf("私有归档初始化进度未落盘: %s", archiveDiag(err))
	}
	e.flushArchivesLocked()
	// Only now may startup compression and material reclamation proceed.
	e.st.startupMaintenance()
}

func (e *Engine) reconcileCompressedPayloadLocked(c *conversation, covered map[string]bool) {
	p, err := openArchive(c.Archived)
	if err != nil {
		e.enqueueFactLocked(c, archiveFact{
			Key: "gap-archived-payload", Kind: protocol.IntakeKindMessage,
			Time:    archiveTime(c.ArchivedAt),
			Missing: "压缩会话的历史归档无法读取，更早原文已缺失",
		})
		return
	}
	if p.ID != c.ID || p.Kind != c.Kind || p.User != c.User || p.Project != c.Project || p.Chat != c.Chat {
		e.enqueueFactLocked(c, archiveFact{
			Key: "gap-archived-identity", Kind: protocol.IntakeKindMessage,
			Time:    archiveTime(c.ArchivedAt),
			Missing: "压缩会话归档身份与原会话不符，拒绝归入错误归属",
		})
		return
	}
	for i := range p.Messages {
		m := p.Messages[i]
		if m.ID == "" {
			m.ID = legacyMessageID(c.ID, i)
		}
		if m.Seq == 0 {
			m.Seq = e.nextArchiveSeqLocked(c)
		}
		for _, a := range m.Attachments {
			if a.ID != "" {
				covered[a.ID] = true
				e.enqueueAttachmentFactLocked(c, a, m.At)
			}
		}
		e.enqueueMessageFactLocked(c, &m)
	}
	for _, d := range p.Drafts {
		e.enqueueDraftFactLocked(c, d, d.At)
	}
	if p.Pending != nil {
		e.enqueueDraftFactLocked(c, *p.Pending, p.Pending.At)
	}
}

// archiveRecords reads records of one scope, optionally narrowed by one
// exact record key (still inside the same verified scope), following the
// Server's cursor pagination when no explicit page limit was requested.
func (e *Engine) archiveRecords(ctx context.Context, scope protocol.IntakeScope, kind, key string, limit int, after string) ([]protocol.IntakeRecord, error) {
	store, ok := e.archiveStore()
	if !ok {
		return nil, failStatus(503, "archive", "此部署不支持私有归档读取")
	}
	if limit > 0 {
		records, err := store.IntakeRecords(ctx, protocol.IntakeArchiveFilter{Scope: scope, Kind: kind, Key: key, Limit: limit, After: after})
		return projectOwnerIntakeRecords(records), err
	}
	var all []protocol.IntakeRecord
	cursor := after
	for {
		page, err := store.IntakeRecords(ctx, protocol.IntakeArchiveFilter{Scope: scope, Kind: kind, Key: key, Limit: 500, After: cursor})
		if err != nil {
			return nil, causef("archive", e.secrets, err)
		}
		all = append(all, page...)
		if len(page) < 500 {
			break
		}
		cursor = page[len(page)-1].Key
		if len(all) > 100000 {
			return nil, failStatus(500, "archive", "归档记录翻页超出上限")
		}
	}
	return projectOwnerIntakeRecords(all), nil
}

// projectOwnerIntakeRecords is the single owner-facing presentation
// projection of the connector's archive read boundary (#1194). Every
// connector caller of Engine.archiveRecords is owner-authorized — the Web
// read-back handler and the Feishu private export — and the conversation
// owner is not necessarily an admin, so the admin-only credential-selection
// record (IntakeCall.CredentialSelection) is stripped here, once, before
// any serialization. Ordinary call metadata, usage facts and pagination
// keys stay intact, and the Server's own internal archive read for the
// admin /api/usage query is unaffected.
//
// The projection is non-destructive on both levels. It shallow-copies the
// IntakeCall value instead of mutating the shared *IntakeCall pointer, and
// it never replaces a slot in the caller-supplied slice: the store may hand
// out a slice aliasing its own internal state, so the first record that
// needs stripping triggers a one-shot copy of the slice, and untouched
// input is returned as-is. Only the CredentialSelection pointer is
// replaced; all other fields, including slice-backed metadata and usage
// facts, stay aliased and unmodified.
func projectOwnerIntakeRecords(records []protocol.IntakeRecord) []protocol.IntakeRecord {
	out := records
	copied := false
	for i := range records {
		call := records[i].Call
		if call == nil || call.CredentialSelection == nil {
			continue
		}
		if !copied {
			out = make([]protocol.IntakeRecord, len(records))
			copy(out, records)
			copied = true
		}
		c := *call
		c.CredentialSelection = nil
		out[i].Call = &c
	}
	return out
}

// archiveAttachmentBytes reads one original attachment's stored bytes by
// digest, only when the original conversation's archive references it.
func (e *Engine) archiveAttachmentBytes(ctx context.Context, scope protocol.IntakeScope, digest string) ([]byte, error) {
	store, ok := e.archiveStore()
	if !ok {
		return nil, failStatus(503, "archive", "此部署不支持私有归档读取")
	}
	b, err := store.IntakeAttachment(ctx, scope, digest)
	if err != nil {
		switch {
		case errors.Is(err, protocol.ErrIntakeAttachmentMissing):
			return nil, failStatus(404, "archive", "归档附件缺失，原始字节已不存在")
		case errors.Is(err, protocol.ErrIntakeForbidden), errors.Is(err, protocol.ErrIntakeScope):
			return nil, failStatus(403, "archive", "当前会话无权取回该归档附件")
		default:
			return nil, causef("archive", e.secrets, err)
		}
	}
	return b, nil
}

// resolveIntakeArchiveScope resolves a durable archive token (issued by
// Connector and persisted in its state, including tombstones of evicted
// conversations) to the original conversation scope. It is wired into the
// intake callback Registry so restart-time resends remain attributable
// without trusting a self-reported scope.
func (e *Engine) resolveIntakeArchiveScope(token string) (protocol.IntakeScope, bool) {
	if token == "" {
		return protocol.IntakeScope{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.st.st.Convs {
		if c.ArchiveToken == token && c.ArchiveIdentity != nil && c.ArchiveIdentity.Valid() == nil {
			return *c.ArchiveIdentity, true
		}
	}
	for _, t := range e.st.st.ArchiveTombstones {
		if t.Token == token && t.Scope.Valid() == nil {
			return t.Scope, true
		}
	}
	return protocol.IntakeScope{}, false
}

// archiveLookup returns the frozen scope of a live conversation or an
// evicted tombstone, for owner-authorized reads only.
func (e *Engine) archiveScopeByID(id string) (protocol.IntakeScope, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c := e.st.st.Convs[id]; c != nil {
		return c.archiveScope(), true
	}
	if t, ok := e.st.st.ArchiveTombstones[id]; ok {
		return t.Scope, true
	}
	return protocol.IntakeScope{}, false
}

// archiveContentType chooses an honest content type without inventing
// anything about the original bytes when the archived metadata is absent.
func archiveContentType(defaultType string, b []byte) string {
	if defaultType != "" {
		return defaultType
	}
	return http.DetectContentType(b)
}
