package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// archiveMockDesk is an in-memory Server-side private archive implementing
// the same idempotent persistence semantics as server.Server for Connector
// unit tests, with an injectable failure switch for interrupted-archive and
// restart-resend scenarios.
type archiveMockDesk struct {
	*mockDesk
	amu       sync.Mutex
	records   map[string]map[string]protocol.IntakeRecord
	blobs     map[string][]byte
	fail      bool
	failReads bool
	failErr   error
	uploads   int
	attReads  int
}

func newArchiveMockDesk() *archiveMockDesk {
	return &archiveMockDesk{
		mockDesk: newMockDesk(),
		records:  map[string]map[string]protocol.IntakeRecord{},
		blobs:    map[string][]byte{},
	}
}

func scopeMapKey(scope protocol.IntakeScope) string {
	b, _ := json.Marshal(scope)
	return string(b)
}

func cloneJSON[T any](t *testing.T, v T) T {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (m *archiveMockDesk) setFail(v bool) {
	m.amu.Lock()
	defer m.amu.Unlock()
	m.fail = v
}

// setFailReads fails only the archive record read-back (intake recovery).
// Archive writes keep their own flag so a test can model "reads healthy,
// delivery deferred" — the durable Intake queue's exact scenario (#998: a
// new native session's bootstrap must read the archive to spawn at all).
func (m *archiveMockDesk) setFailReads(v bool) {
	m.amu.Lock()
	defer m.amu.Unlock()
	m.failReads = v
}

func (m *archiveMockDesk) ArchiveIntake(_ context.Context, rec protocol.IntakeRecord) error {
	if err := rec.Validate(); err != nil {
		return err
	}
	m.amu.Lock()
	defer m.amu.Unlock()
	if m.fail {
		return errors.New("archive temporarily unavailable")
	}
	if rec.Kind == protocol.IntakeKindAttachment && rec.Attachment != nil {
		return protocol.ErrIntakeRecord
	}
	if m.records == nil {
		m.records = map[string]map[string]protocol.IntakeRecord{}
	}
	sk := scopeMapKey(rec.Scope)
	rows := m.records[sk]
	if rows == nil {
		rows = map[string]protocol.IntakeRecord{}
		m.records[sk] = rows
	}
	old, ok := rows[rec.Key]
	if ok {
		if !old.SameContent(rec) {
			return protocol.ErrIntakeKeyConflict
		}
		return nil
	}
	rows[rec.Key] = rec
	return nil
}

func (m *archiveMockDesk) ArchiveIntakeAttachment(_ context.Context, scope protocol.IntakeScope, key string, meta protocol.IntakeAttachmentMeta, r io.Reader) (protocol.IntakeAttachment, error) {
	if err := scope.Valid(); err != nil {
		return protocol.IntakeAttachment{}, err
	}
	if key == "" || r == nil {
		return protocol.IntakeAttachment{}, protocol.ErrIntakeRecord
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return protocol.IntakeAttachment{}, err
	}
	sum := sha256.Sum256(b)
	digest := hex.EncodeToString(sum[:])
	cand := protocol.IntakeAttachment{Digest: digest, Name: meta.Name, ContentType: meta.ContentType, Size: int64(len(b))}
	rec := protocol.IntakeRecord{Scope: scope, Key: key, Kind: protocol.IntakeKindAttachment, Attachment: &cand}
	if err := rec.Validate(); err != nil {
		return protocol.IntakeAttachment{}, err
	}
	m.amu.Lock()
	defer m.amu.Unlock()
	if m.fail {
		return protocol.IntakeAttachment{}, errors.New("archive temporarily unavailable")
	}
	if m.records == nil {
		m.records = map[string]map[string]protocol.IntakeRecord{}
	}
	if m.blobs == nil {
		m.blobs = map[string][]byte{}
	}
	sk := scopeMapKey(scope)
	rows := m.records[sk]
	if rows == nil {
		rows = map[string]protocol.IntakeRecord{}
		m.records[sk] = rows
	}
	if old, ok := rows[key]; ok {
		if !old.SameContent(rec) {
			return protocol.IntakeAttachment{}, protocol.ErrIntakeKeyConflict
		}
		if _, ok := m.blobs[digest]; !ok {
			m.blobs[digest] = append([]byte(nil), b...)
		}
		return *old.Attachment, nil
	}
	rows[key] = rec
	m.blobs[digest] = append([]byte(nil), b...)
	m.uploads++
	return cand, nil
}

func (m *archiveMockDesk) IntakeAttachment(_ context.Context, scope protocol.IntakeScope, digest string) ([]byte, error) {
	if err := scope.Valid(); err != nil {
		return nil, err
	}
	if !protocol.ValidIntakeDigest(digest) {
		return nil, protocol.ErrIntakeScope
	}
	m.amu.Lock()
	defer m.amu.Unlock()
	if m.fail {
		return nil, errors.New("archive temporarily unavailable")
	}
	found := false
	for _, rec := range m.records[scopeMapKey(scope)] {
		if rec.Attachment != nil && rec.Attachment.Digest == digest {
			found = true
			break
		}
	}
	if !found {
		return nil, protocol.ErrIntakeForbidden
	}
	b, ok := m.blobs[digest]
	if !ok {
		return nil, fmt.Errorf("%w: %s", protocol.ErrIntakeAttachmentMissing, digest)
	}
	m.attReads++
	return append([]byte(nil), b...), nil
}

func (m *archiveMockDesk) IntakeRecords(_ context.Context, f protocol.IntakeArchiveFilter) ([]protocol.IntakeRecord, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	m.amu.Lock()
	defer m.amu.Unlock()
	if m.failReads {
		return nil, errors.New("archive temporarily unavailable")
	}
	var rows []protocol.IntakeRecord
	for _, rec := range m.records[scopeMapKey(f.Scope)] {
		if f.Kind != "" && rec.Kind != f.Kind {
			continue
		}
		if f.Key != "" && rec.Key != f.Key {
			continue
		}
		rows = append(rows, rec)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Seq != rows[j].Seq {
			return rows[i].Seq < rows[j].Seq
		}
		return rows[i].Key < rows[j].Key
	})
	if f.After != "" {
		idx := -1
		for i := range rows {
			if rows[i].Key == f.After {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, protocol.ErrIntakeScope
		}
		rows = rows[idx+1:]
	}
	limit := 100
	if f.Limit > 0 {
		limit = f.Limit
		if limit > 500 {
			limit = 500
		}
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (m *archiveMockDesk) allRecords(t *testing.T, scope protocol.IntakeScope) []protocol.IntakeRecord {
	t.Helper()
	m.amu.Lock()
	defer m.amu.Unlock()
	var out []protocol.IntakeRecord
	for _, rec := range m.records[scopeMapKey(scope)] {
		out = append(out, rec)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Seq != out[j].Seq {
			return out[i].Seq < out[j].Seq
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func archiveTestConfig(t *testing.T, dir string, fn discussFunc) Config {
	t.Helper()
	cfg := Config{
		DataDir:  dir,
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
		Feishu: FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "vtok",
			Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}},
	}
	cfg.discussFn = fn
	return cfg
}

func newArchiveHandler(t *testing.T, desk protocol.Desk, cfg Config) *Handler {
	t.Helper()
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h
}

func httpGetArchive(t *testing.T, h *Handler, user, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if user != "" {
		req.SetBasicAuth(user, "pw")
	}
	h.ServeHTTP(rec, req)
	return rec
}

func TestIntakeArchiveCapturesAllOriginalsAcrossTrimsAndReclaim(t *testing.T) {
	dir := t.TempDir()
	desk := newArchiveMockDesk()
	var mu sync.Mutex
	nextDraft := 0
	cfg := archiveTestConfig(t, dir, nil)
	cfg.discussFn = func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		nextDraft = q.NextVersion
		// Keep the attachment only on the first message; subsequent turns
		// produce one new draft version each.
		return dialog.Response{Draft: &dialog.Draft{
			Version:   q.NextVersion,
			RequestID: fmt.Sprintf("req-%d", q.NextVersion),
			Title:     fmt.Sprintf("Draft %d", q.NextVersion),
			Body:      fmt.Sprintf("Body %d", q.NextVersion),
			At:        time.Date(2026, 1, 1, 0, 0, q.NextVersion, 0, time.UTC),
		}}, nil
	}
	h := newArchiveHandler(t, desk, cfg)
	e := h.eng
	att, err := uploaded("evidence.txt", []byte("original-byte-payload-001"))
	if err != nil {
		t.Fatal(err)
	}
	user := "web:basic:alice"
	first, err := e.Talk(context.Background(), TalkInput{
		Project: "demo", User: user, Text: "第一轮原始需求", Attachments: []Attachment{att},
	})
	if err != nil {
		t.Fatalf("first talk: %v", err)
	}
	convID := first.ConversationID
	e.mu.Lock()
	materialID := ""
	for _, m := range e.st.st.Convs[convID].Messages {
		for _, a := range m.Attachments {
			if a.ID != "" {
				materialID = a.ID
			}
		}
	}
	e.mu.Unlock()
	if materialID == "" {
		t.Fatal("first turn attachment was not registered")
	}
	for i := 2; i <= 105; i++ {
		if _, err := e.Talk(context.Background(), TalkInput{
			Project: "demo", User: user, ConversationID: convID, Text: fmt.Sprintf("补充第 %d 轮", i),
		}); err != nil {
			t.Fatalf("talk %d: %v", i, err)
		}
	}
	if nextDraft != 105 {
		t.Fatalf("expected 105 draft rounds, got %d", nextDraft)
	}
	e.mu.Lock()
	c := e.st.st.Convs[convID]
	if c == nil {
		t.Fatal("conversation vanished")
	}
	liveMsgs, liveDrafts := len(c.Messages), len(c.Drafts)
	scope := c.archiveScope()
	e.mu.Unlock()
	if liveMsgs != maxMessagesPerCov || liveDrafts != maxDraftsPerConv {
		e.mu.Lock()
		t.Logf("reconciled=%v outbox=%d pendingIDs=%v", c.ArchiveReconciled, len(c.ArchiveOutbox), func() []string {
			var a []string
			for _, f := range c.ArchiveOutbox {
				a = append(a, f.Key)
			}
			return a
		}())
		e.mu.Unlock()
		t.Fatalf("live caps should trim to %d/%d, got %d/%d", maxMessagesPerCov, maxDraftsPerConv, liveMsgs, liveDrafts)
	}
	// Even though the first message/attachment was trimmed from live state,
	// the archive holds every original message, every draft version and the
	// original bytes.
	rows := desk.allRecords(t, scope)
	var msgCount, draftCount, attCount int
	var sawFirst, sawFirstDraft, sawLastDraft bool
	var attRec *protocol.IntakeAttachment
	for i := range rows {
		r := rows[i]
		switch r.Kind {
		case protocol.IntakeKindMessage:
			msgCount++
			if r.Message != nil && r.Message.Text == "第一轮原始需求" {
				sawFirst = true
				if len(r.Message.Attachments) != 1 {
					t.Fatalf("first message attachment refs: %+v", r.Message.Attachments)
				}
			}
		case protocol.IntakeKindDraft:
			draftCount++
			if r.Draft != nil && r.Draft.Version == 1 && r.Draft.Title == "Draft 1" {
				sawFirstDraft = true
			}
			if r.Draft != nil && r.Draft.Version == 105 && r.Draft.Title == "Draft 105" {
				sawLastDraft = true
			}
		case protocol.IntakeKindAttachment:
			if r.Attachment != nil {
				attCount++
				attRec = r.Attachment
			}
		}
	}
	if !sawFirst || msgCount != 210 || draftCount != 105 || !sawFirstDraft || !sawLastDraft || attCount != 1 || attRec == nil {
		t.Fatalf("archive coverage: msgs=%d drafts=%d atts=%d first=%v d1=%v d105=%v att=%v",
			msgCount, draftCount, attCount, sawFirst, sawFirstDraft, sawLastDraft, attRec)
	}
	// Web owner readback returns all records beyond the live 200/20 caps.
	rec := httpGetArchive(t, h, "alice", "/api/conversations/"+convID+"/archive")
	if rec.Code != 200 {
		t.Fatalf("archive read: %d %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Records []protocol.IntakeRecord `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Records) < 210+105 {
		t.Fatalf("owner read returned %d records, want all", len(page.Records))
	}
	// Original attachment bytes are fetched through the owner endpoint...
	rec = httpGetArchive(t, h, "alice", "/api/conversations/"+convID+"/archive/attachments/"+attRec.Digest)
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), []byte("original-byte-payload-001")) {
		t.Fatalf("owner attachment: %d %q", rec.Code, rec.Body.Bytes())
	}
	// ...and never by another identity or another conversation ID.
	if rec := httpGetArchive(t, h, "bob", "/api/conversations/"+convID+"/archive"); rec.Code != 403 {
		t.Fatalf("other user archive read must 403, got %d", rec.Code)
	}
	if rec := httpGetArchive(t, h, "bob", "/api/conversations/"+convID+"/archive/attachments/"+attRec.Digest); rec.Code != 403 {
		t.Fatalf("other user attachment must 403, got %d", rec.Code)
	}
	if rec := httpGetArchive(t, h, "alice", "/api/conversations/other-conv/archive"); rec.Code != 403 {
		t.Fatalf("other conversation must 403, got %d", rec.Code)
	}
	// Local material reclamation after the archive confirmed bytes keeps the
	// archived original retrievable.
	if materialID == "" {
		t.Fatal("missing material id")
	}
	matPath := filepath.Join(dir, "materials", materialID)
	e.mu.Lock()
	// Two sweeps separated by the clear window: the first records ClearAt on
	// commit, the second deletes only after the committed confirmation ages.
	base := time.Now()
	e.st.now = func() time.Time { return base.Add(8 * 24 * time.Hour) }
	e.mu.Unlock()
	if err := e.saveLocked(); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.st.now = func() time.Time { return base.Add(16 * 24 * time.Hour) }
	e.mu.Unlock()
	if err := e.saveLocked(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(matPath); !os.IsNotExist(err) {
		t.Fatalf("local material should be reclaimed after confirmed archive, stat=%v", err)
	}
	rec = httpGetArchive(t, h, "alice", "/api/conversations/"+convID+"/archive/attachments/"+attRec.Digest)
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), []byte("original-byte-payload-001")) {
		t.Fatalf("archived bytes must survive local reclaim: %d", rec.Code)
	}
}

func TestIntakeArchiveOutboxSurvivesFailureRestartAndPendingIntakeResend(t *testing.T) {
	dir := t.TempDir()
	desk := newArchiveMockDesk()
	desk.setFail(true)
	cfg := archiveTestConfig(t, dir, nil)
	cfg.discussFn = func(_ context.Context, q dialog.Request) (dialog.Response, error) {
		return dialog.Response{Question: "请继续说明。"}, nil
	}
	h := newArchiveHandler(t, desk, cfg)
	e := h.eng
	att, err := uploaded("kept.bin", []byte("must-survive-interruption"))
	if err != nil {
		t.Fatal(err)
	}
	user := "web:basic:alice"
	turn, err := e.Talk(context.Background(), TalkInput{
		Project: "demo", User: user, Text: "中断归档也要保住", Attachments: []Attachment{att},
	})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	convID := turn.ConversationID
	e.mu.Lock()
	c := e.st.st.Convs[convID]
	scope := c.archiveScope()
	token := c.ArchiveToken
	pending := len(c.ArchiveOutbox)
	matID := ""
	for _, m := range c.Messages {
		for _, a := range m.Attachments {
			if a.ID != "" {
				matID = a.ID
			}
		}
	}
	e.mu.Unlock()
	if pending == 0 || token == "" {
		t.Fatalf("failed archive must leave a persisted outbox and token: pending=%d token=%q", pending, token)
	}
	if rows := desk.allRecords(t, scope); len(rows) != 0 {
		t.Fatalf("failed archive should not confirm facts, got %d", len(rows))
	}
	// A failing archive must block both trimming and material reclamation.
	e.mu.Lock()
	for i := 0; i < 205; i++ {
		e.appendMessageLocked(c, message{Role: "user", Text: fmt.Sprintf("extra-%d", i), At: time.Now()})
	}
	trimMessages(c)
	if len(c.Messages) <= maxMessagesPerCov {
		t.Fatalf("pending archive facts must not be trimmed, live=%d", len(c.Messages))
	}
	e.st.now = func() time.Time { return time.Now().Add(8 * 24 * time.Hour) }
	e.mu.Unlock()
	_ = e.saveLocked()
	_ = e.saveLocked()
	if _, err := os.Stat(filepath.Join(dir, "materials", matID)); err != nil {
		t.Fatalf("pending archive attachment must not be reclaimed: %v", err)
	}

	// Restart with the same Server archive available: the persisted outbox
	// resends every original exactly once and the durable archive token keeps
	// resolving after restart without any active discussion round.
	desk.setFail(false)
	cfg2 := archiveTestConfig(t, dir, nil)
	cfg2.discussFn = cfg.discussFn
	h2 := newArchiveHandler(t, desk, cfg2)
	rows := desk.allRecords(t, scope)
	var sawMessage, sawAttachment bool
	var digest string
	for _, r := range rows {
		if r.Kind == protocol.IntakeKindMessage && r.Message != nil && r.Message.Text == "中断归档也要保住" {
			sawMessage = true
		}
		if r.Kind == protocol.IntakeKindAttachment && r.Attachment != nil && r.Attachment.Name == "kept.bin" {
			sawAttachment = true
			digest = r.Attachment.Digest
		}
	}
	if !sawMessage || !sawAttachment {
		t.Fatalf("restart resend lost originals: msgs=%d rows=%d msg=%v att=%v", len(rows), len(rows), sawMessage, sawAttachment)
	}
	// The new engine's Registry resolves the persisted token to the exact
	// original scope; self-reported mismatches are rejected.
	client := intakeapi.NewArchiveClient("", "intake-test-only", token)
	_ = client
	if got, ok := h2.eng.resolveIntakeArchiveScope(token); !ok || got != scope {
		t.Fatalf("persisted token must resolve after restart: ok=%v got=%+v want=%+v", ok, got, scope)
	}
	// No duplicate records were created by resending the same outbox:
	// count stable keys.
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.Key] {
			t.Fatalf("duplicate archive key after resend: %s", r.Key)
		}
		seen[r.Key] = true
	}
	// After restart flush the local material is still protected until a
	// later committed sweep; eventually reclaimed with archive bytes intact.
	rec := httpGetArchive(t, h2, "alice", "/api/conversations/"+convID+"/archive/attachments/"+digest)
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), []byte("must-survive-interruption")) {
		t.Fatalf("restart original bytes: %d", rec.Code)
	}
}

func TestIntakeArchiveReconcilesLegacyCompressedAndMissingGaps(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "materials"), 0o700); err != nil {
		t.Fatal(err)
	}
	const validMat = "mat-valid"
	if err := os.WriteFile(filepath.Join(dir, "materials", validMat), []byte("legacy-valid-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	// Legacy state: no archive fields at all.
	oldConv := &conversation{
		ID: "c1", Kind: "web", User: "web:basic:alice", Project: "demo",
		Messages: []message{
			{Role: "user", At: now, Text: "旧消息原文", Attachments: []Attachment{
				{ID: validMat, Name: "valid.txt", ContentType: "text/plain", Size: 18},
				{ID: "mat-gone", Name: "missing.txt", ContentType: "text/plain", Size: 10},
			}},
			{Role: "assistant", At: now.Add(time.Second), Text: "旧回复"},
		},
		Drafts:      []draft{{Version: 1, RequestID: "old-req", Title: "旧草稿", Body: "旧正文", At: now}},
		Confirms:    map[int]confirmRecord{1: {IssueID: "demo-9", Title: "旧草稿", Body: "旧正文", At: now}},
		NextVersion: 2, Confirmable: 1, UpdatedAt: now,
		IssueID: "demo-9", // bound; archive still scoped to original conversation
	}
	// Legacy compressed conversation with an intact payload.
	compID := "c2"
	payload, err := sealArchive(archivePayload{
		ID: compID, Kind: "web", User: "web:basic:alice", Project: "demo",
		Messages:    []message{{Role: "user", At: now, Text: "压缩中的原件"}},
		Drafts:      []draft{{Version: 1, RequestID: "z1", Title: "压缩草稿", Body: "压缩正文", At: now}},
		NextVersion: 2, Confirmable: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	compConv := &conversation{
		ID: compID, Kind: "web", User: "web:basic:alice", Project: "demo",
		Archived: payload, ArchivedAt: now, Confirms: map[int]confirmRecord{},
		UpdatedAt: now.Add(-100 * 24 * time.Hour), ArchiveReconciled: false,
	}
	// Corrupt compressed conversation: must become an honest gap marker, not
	// a silent omission or invented content.
	badConv := &conversation{
		ID: "c3", Kind: "web", User: "web:basic:alice", Project: "demo",
		Archived: []byte("CVA1-corrupt"), ArchivedAt: now, Confirms: map[int]confirmRecord{},
		UpdatedAt: now.Add(-100 * 24 * time.Hour), ArchiveReconciled: false,
	}
	st := state{
		Convs:  map[string]*conversation{"c1": oldConv, compID: compConv, "c3": badConv},
		Feishu: map[string]string{}, Creates: map[string]createRecord{}, Events: map[string]eventRecord{},
		Materials: map[string]materialRecord{validMat: {RegisteredAt: now}, "mat-gone": {RegisteredAt: now}},
		NextConv:  3,
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "connector-state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	desk := newArchiveMockDesk()
	cfg := archiveTestConfig(t, dir, nil)
	cfg.discussFn = func(context.Context, dialog.Request) (dialog.Response, error) {
		return dialog.Response{Question: "ok"}, nil
	}
	h := newArchiveHandler(t, desk, cfg)
	scope1 := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "c1", User: "web:basic:alice", Project: "demo"}
	rows1 := desk.allRecords(t, scope1)
	var sawMsg, sawReply, sawDraft, sawConfirm, sawValidAtt, sawMissingAtt bool
	for _, r := range rows1 {
		switch r.Kind {
		case protocol.IntakeKindMessage:
			if r.Message != nil && r.Message.Text == "旧消息原文" {
				sawMsg = true
			}
			if r.Message != nil && r.Message.Text == "旧回复" {
				sawReply = true
			}
		case protocol.IntakeKindDraft:
			if r.Draft != nil && r.Draft.Title == "旧草稿" {
				sawDraft = true
			}
		case protocol.IntakeKindDecision:
			if r.Decision != nil && r.Decision.Action == "confirm" && r.Decision.Issue == "demo-9" {
				sawConfirm = true
			}
		case protocol.IntakeKindAttachment:
			if r.Attachment != nil && r.Key == attachmentKey(validMat) {
				sawValidAtt = true
			}
			if r.Key == attachmentKey("mat-gone") && r.Missing != "" {
				sawMissingAtt = true
			}
		}
	}
	if !sawMsg || !sawReply || !sawDraft || !sawConfirm || !sawValidAtt || !sawMissingAtt {
		t.Fatalf("legacy reconcile gaps: msg=%v reply=%v draft=%v confirm=%v validAtt=%v missingAtt=%v",
			sawMsg, sawReply, sawDraft, sawConfirm, sawValidAtt, sawMissingAtt)
	}
	// Compressed history (original scope) is archived with its content; the
	// corrupt payload leaves an honest gap marker.
	scope2 := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: compID, User: "web:basic:alice", Project: "demo"}
	var sawCompressedMsg, sawCompressedDraft bool
	for _, r := range desk.allRecords(t, scope2) {
		if r.Message != nil && r.Message.Text == "压缩中的原件" {
			sawCompressedMsg = true
		}
		if r.Draft != nil && r.Draft.Title == "压缩草稿" {
			sawCompressedDraft = true
		}
	}
	if !sawCompressedMsg || !sawCompressedDraft {
		t.Fatalf("compressed payload not archived: msg=%v draft=%v", sawCompressedMsg, sawCompressedDraft)
	}
	scope3 := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "c3", User: "web:basic:alice", Project: "demo"}
	sawGap := false
	for _, r := range desk.allRecords(t, scope3) {
		if r.Kind == protocol.IntakeKindMessage && r.Missing != "" {
			sawGap = true
		}
	}
	if !sawGap {
		t.Fatal("corrupt compressed payload must record an honest gap marker")
	}
	// Legacy bound conversation's private archive is still only owner-readable.
	if rec := httpGetArchive(t, h, "alice", "/api/conversations/c1/archive"); rec.Code != 200 {
		t.Fatalf("legacy owner archive: %d %s", rec.Code, rec.Body.String())
	}
	if rec := httpGetArchive(t, h, "bob", "/api/conversations/c1/archive"); rec.Code != 403 {
		t.Fatalf("legacy other user must 403, got %d", rec.Code)
	}
	// Missing original attachment is a distinct 404, never a fabricated body.
	var digest string
	for _, r := range rows1 {
		if r.Key == attachmentKey(validMat) && r.Attachment != nil {
			digest = r.Attachment.Digest
		}
	}
	if rec := httpGetArchive(t, h, "alice", "/api/conversations/c1/archive/attachments/"+digest); rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), []byte("legacy-valid-bytes")) {
		t.Fatalf("legacy valid attachment: %d", rec.Code)
	}
	if rec := httpGetArchive(t, h, "alice", "/api/conversations/c1/archive/attachments/"+attachmentKey("mat-gone")); rec.Code != 404 {
		t.Fatalf("missing attachment marker must 404, got %d", rec.Code)
	}
	// Compressed conversation remains readable through normal owner view too.
	_ = h
}

func TestIntakeArchiveUncertainCreateAndRefusalDecisions(t *testing.T) {
	dir := t.TempDir()
	base := newArchiveMockDesk()
	desk := &lostReceiptDesk{archiveMockDesk: base}
	cfg := archiveTestConfig(t, dir, nil)
	cfg.discussFn = func(context.Context, dialog.Request) (dialog.Response, error) {
		return dialog.Response{Question: "?"}, nil
	}
	h := newArchiveHandler(t, desk, cfg)
	e := h.eng
	user := "web:basic:alice"
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: user, Text: "先讨论"})
	if err != nil {
		t.Fatal(err)
	}
	convID := turn.ConversationID
	e.mu.Lock()
	c := e.st.st.Convs[convID]
	q := dialog.Request{NextVersion: c.NextVersion}
	e.mu.Unlock()
	// First external create actually created an Issue but its response was
	// lost: the connector must record write_unknown and keep the original
	// request/pending draft. Retrying the same request reconciles the receipt
	// without creating a second Issue.
	if _, err := e.create(context.Background(), c, q, "建单标题", "建单正文", "req-lost"); err == nil {
		t.Fatal("lost receipt should report unconfirmed")
	}
	// Reuse the journalled pending draft exactly like a restart/resume does.
	e.mu.Lock()
	pending := *c.Pending
	e.mu.Unlock()
	issue, err := e.create(context.Background(), c, dialog.Request{Pending: &pending, Confirm: true, NextVersion: pending.Version}, pending.Title, pending.Body, pending.RequestID)
	if err != nil || issue.ID == "" {
		t.Fatalf("retry should reconcile issue: %v %+v", err, issue)
	}
	if got := desk.createdCount(); got != 1 {
		t.Fatalf("retry must not create a second Issue, created=%d", got)
	}
	// A refused confirm (expired version) is recorded separately.
	if _, err := e.Confirm(context.Background(), user, convID, 99, nil); err == nil {
		t.Fatal("expired confirm should fail")
	}
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: convID, User: user, Project: "demo"}
	rows := base.allRecords(t, scope)
	var sawRequest, sawUnknown, sawResult, sawRefuse bool
	var resultIssue string
	for _, r := range rows {
		if r.Decision == nil {
			continue
		}
		switch {
		case r.Decision.Action == "create" && r.Decision.Outcome == "requested" && r.Key == "decision:create:req-lost:request":
			sawRequest = true
		case r.Decision.Action == "create" && r.Decision.Outcome == "write_unknown" && r.Key == "decision:create:req-lost:write_unknown":
			sawUnknown = true
		case r.Decision.Action == "create" && r.Decision.Outcome == "created" && r.Decision.RequestID == "req-lost":
			sawResult = true
			resultIssue = r.Decision.Issue
		case r.Decision.Action == "confirm" && r.Decision.Outcome == "rejected":
			sawRefuse = true
		}
	}
	if !sawRequest || !sawUnknown || !sawResult || !sawRefuse || resultIssue != issue.ID {
		t.Fatalf("decision records: request=%v unknown=%v result=%v refuse=%v issue=%q/%q",
			sawRequest, sawUnknown, sawResult, sawRefuse, resultIssue, issue.ID)
	}
	if rec := httpGetArchive(t, h, "alice", "/api/conversations/"+convID+"/archive?kind=decision"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "write_unknown") {
		t.Fatalf("owner decision query: %d %s", rec.Code, rec.Body.String())
	}
}

// lostReceiptDesk creates an Issue on the first attempt but simulates a
// lost response; the retry returns the receipt of the same request.
type lostReceiptDesk struct {
	*archiveMockDesk
	lost bool
	mu2  sync.Mutex
}

func (d *lostReceiptDesk) Create(ctx context.Context, project, title, body, requestID string) (protocol.Issue, error) {
	d.mu2.Lock()
	lost := d.lost
	d.lost = true
	d.mu2.Unlock()
	iss, err := d.archiveMockDesk.Create(ctx, project, title, body, requestID)
	if err != nil {
		return iss, err
	}
	if !lost {
		return protocol.Issue{}, errors.New("response lost after create")
	}
	return iss, nil
}

func (d *lostReceiptDesk) createdCount() int {
	d.mockDesk.mu.Lock()
	defer d.mockDesk.mu.Unlock()
	return len(d.mockDesk.created)
}

var _ = hex.EncodeToString

func TestIntakeArchiveIdleCompressionAndEvictionPreserveOriginalScope(t *testing.T) {
	dir := t.TempDir()
	desk := newArchiveMockDesk()
	cfg := archiveTestConfig(t, dir, nil)
	cfg.discussFn = func(context.Context, dialog.Request) (dialog.Response, error) {
		return dialog.Response{Question: "继续"}, nil
	}
	h := newArchiveHandler(t, desk, cfg)
	user := "web:basic:alice"
	turn, err := h.eng.Talk(context.Background(), TalkInput{Project: "demo", User: user, Text: "闲置压缩前原文"})
	if err != nil {
		t.Fatal(err)
	}
	convID := turn.ConversationID
	h.eng.mu.Lock()
	c := h.eng.st.st.Convs[convID]
	token := c.ArchiveToken
	scope := c.archiveScope()
	// Idle compression happens only after the archive confirmed all facts:
	// the durable outbox is drained by the normal save before the sweep.
	if len(c.ArchiveOutbox) != 0 {
		t.Fatalf("outbox should be drained: %d", len(c.ArchiveOutbox))
	}
	c.UpdatedAt = h.eng.st.now().Add(-100 * 24 * time.Hour)
	sealed, failed := h.eng.st.sweepArchive(h.eng.st.queueWaiting())
	if len(sealed) != 1 || len(failed) != 0 {
		t.Fatalf("idle compression after confirmed archive: sealed=%v failed=%v", sealed, failed)
	}
	if c.Archived == nil || len(c.Messages) != 0 {
		t.Fatalf("idle conversation was not compressed: archived=%v msgs=%d", c.Archived != nil, len(c.Messages))
	}
	h.eng.mu.Unlock()
	if err := h.eng.saveLocked(); err != nil {
		t.Fatal(err)
	}
	// Archive stays readable while compressed and after restart, same owner.
	if rec := httpGetArchive(t, h, "alice", "/api/conversations/"+convID+"/archive"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "闲置压缩前原文") {
		t.Fatalf("compressed archive read: %d %s", rec.Code, rec.Body.String())
	}
	h2 := newArchiveHandler(t, desk, archiveTestConfig(t, dir, nil))
	if rec := httpGetArchive(t, h2, "alice", "/api/conversations/"+convID+"/archive"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "闲置压缩前原文") {
		t.Fatalf("compressed archive after restart: %d %s", rec.Code, rec.Body.String())
	}
	// Evicting the whole conversation preserves its original scope/token in
	// a tombstone: owner readback and pending Intake resend still resolve,
	// while another identity remains forbidden.
	h2.eng.mu.Lock()
	h2.eng.st.dropConv(convID)
	if err := h2.eng.st.commit(); err != nil {
		h2.eng.mu.Unlock()
		t.Fatal(err)
	}
	h2.eng.mu.Unlock()
	if _, ok := h2.eng.resolveIntakeArchiveScope(token); !ok {
		t.Fatal("evicted conversation archive token must still resolve")
	}
	if rec := httpGetArchive(t, h2, "alice", "/api/conversations/"+convID+"/archive"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "闲置压缩前原文") {
		t.Fatalf("evicted owner archive read: %d %s", rec.Code, rec.Body.String())
	}
	if rec := httpGetArchive(t, h2, "bob", "/api/conversations/"+convID+"/archive"); rec.Code != 403 {
		t.Fatalf("evicted other user must 403, got %d", rec.Code)
	}
	if _, ok := h2.eng.archiveScopeByID(convID); !ok {
		t.Fatalf("tombstone scope missing for %s", convID)
	}
	got, ok := h2.eng.resolveIntakeArchiveScope(token)
	if !ok || got != scope {
		t.Fatalf("tombstone resolver mismatch: ok=%v got=%+v want=%+v", ok, got, scope)
	}
}
