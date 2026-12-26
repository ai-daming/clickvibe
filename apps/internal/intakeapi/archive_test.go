package intakeapi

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
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type archiveFixture struct {
	mu      sync.Mutex
	records map[string]map[string]p.IntakeRecord
	blobs   map[string][]byte
}

func newArchiveFixture() *archiveFixture {
	return &archiveFixture{records: map[string]map[string]p.IntakeRecord{}, blobs: map[string][]byte{}}
}

func scopeKey(s p.IntakeScope) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (a *archiveFixture) ArchiveIntake(_ context.Context, r p.IntakeRecord) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.Kind == p.IntakeKindAttachment && r.Attachment != nil {
		return p.ErrIntakeRecord
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rows := a.records[scopeKey(r.Scope)]
	if rows == nil {
		rows = map[string]p.IntakeRecord{}
		a.records[scopeKey(r.Scope)] = rows
	}
	if old, ok := rows[r.Key]; ok {
		if !old.SameContent(r) {
			return p.ErrIntakeKeyConflict
		}
		return nil
	}
	rows[r.Key] = r
	return nil
}

func (a *archiveFixture) ArchiveIntakeAttachment(_ context.Context, scope p.IntakeScope, key string, meta p.IntakeAttachmentMeta, r io.Reader) (p.IntakeAttachment, error) {
	if err := scope.Valid(); err != nil {
		return p.IntakeAttachment{}, err
	}
	if key == "" || r == nil {
		return p.IntakeAttachment{}, p.ErrIntakeRecord
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return p.IntakeAttachment{}, err
	}
	sum := sha256.Sum256(b)
	att := p.IntakeAttachment{Digest: hex.EncodeToString(sum[:]), Name: meta.Name, ContentType: meta.ContentType, Size: int64(len(b))}
	rec := p.IntakeRecord{Scope: scope, Key: key, Kind: p.IntakeKindAttachment, Attachment: &att}
	if err := rec.Validate(); err != nil {
		return p.IntakeAttachment{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rows := a.records[scopeKey(scope)]
	if rows == nil {
		rows = map[string]p.IntakeRecord{}
		a.records[scopeKey(scope)] = rows
	}
	if old, ok := rows[key]; ok {
		if !old.SameContent(rec) {
			return p.IntakeAttachment{}, p.ErrIntakeKeyConflict
		}
		return *old.Attachment, nil
	}
	rows[key] = rec
	a.blobs[att.Digest] = append([]byte(nil), b...)
	return att, nil
}

func (a *archiveFixture) IntakeAttachment(_ context.Context, scope p.IntakeScope, digest string) ([]byte, error) {
	if err := scope.Valid(); err != nil {
		return nil, err
	}
	if !p.ValidIntakeDigest(digest) {
		return nil, p.ErrIntakeScope
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	found := false
	for _, rec := range a.records[scopeKey(scope)] {
		if rec.Attachment != nil && rec.Attachment.Digest == digest {
			found = true
			break
		}
	}
	if !found {
		return nil, p.ErrIntakeForbidden
	}
	b, ok := a.blobs[digest]
	if !ok {
		return nil, fmt.Errorf("%w: %s", p.ErrIntakeAttachmentMissing, digest)
	}
	return append([]byte(nil), b...), nil
}

func (a *archiveFixture) IntakeRecords(_ context.Context, f p.IntakeArchiveFilter) ([]p.IntakeRecord, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var rows []p.IntakeRecord
	for _, rec := range a.records[scopeKey(f.Scope)] {
		if f.Kind != "" && rec.Kind != f.Kind {
			continue
		}
		if rec.Seq < f.FromSeq {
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
			return nil, p.ErrIntakeScope
		}
		rows = rows[idx+1:]
	}
	limit := 100
	if f.Limit > 0 {
		limit = min(f.Limit, 500)
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func archiveTestServer(t *testing.T, store *archiveFixture, resolver func(string) (p.IntakeScope, bool)) (*httptest.Server, *Registry) {
	t.Helper()
	reg := NewRegistry("intake-shared-token")
	reg.BindArchive(store, resolver)
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	return srv, reg
}

func testScope(conv string) p.IntakeScope {
	return p.IntakeScope{Channel: p.IntakeChannelWeb, Conversation: conv, User: "web:basic:alice", Project: "demo"}
}

func TestArchiveHTTPDurableTokenAndTrustedScope(t *testing.T) {
	store := newArchiveFixture()
	scope := testScope("c1")
	foreign := testScope("c2")
	// Simulate the Connector's persisted token -> original scope mapping.
	resolver := func(tok string) (p.IntakeScope, bool) {
		if tok == "tok-c1" {
			return scope, true
		}
		return p.IntakeScope{}, false
	}
	srv, _ := archiveTestServer(t, store, resolver)
	client := NewArchiveClient(srv.URL, "intake-shared-token", "tok-c1")
	rec := p.IntakeRecord{Scope: scope, Key: "m1:call:01:discussion", Kind: p.IntakeKindCall, Seq: 10,
		Call: &p.IntakeCall{Kind: "discussion", Input: "原始输入", Output: "原始输出", Decision: "ask", Outcome: "ok"}}
	if err := client.Archive(t.Context(), rec); err != nil {
		t.Fatalf("durable token archive write: %v", err)
	}
	// Resend is idempotent identical content.
	if err := client.Archive(t.Context(), rec); err != nil {
		t.Fatalf("idempotent resend: %v", err)
	}
	rec.Call.Output = "改写"
	if err := client.Archive(t.Context(), rec); err == nil {
		t.Fatal("changed content must conflict")
	}
	rec.Call.Output = "原始输出"
	// Self-reported scope is never trusted: mismatch with the token's scope
	// is refused even with a valid Bearer token and valid record shape.
	if err := client.Archive(t.Context(), p.IntakeRecord{Scope: foreign, Key: "foreign", Kind: p.IntakeKindMessage,
		Seq: 1, Message: &p.IntakeMessage{Direction: "in", Text: "别人的正文"}}); err == nil {
		t.Fatal("mismatched self-reported scope must be rejected")
	}
	// Attachment upload + read through the durable token; digest/size computed.
	att, err := client.ArchiveAttachment(t.Context(), "m1:call:01:native:session.jsonl",
		p.IntakeAttachmentMeta{Name: "session.jsonl", ContentType: "application/jsonl"},
		strings.NewReader("native-session-bytes"))
	if err != nil {
		t.Fatalf("attachment upload: %v", err)
	}
	sum := sha256.Sum256([]byte("native-session-bytes"))
	if att.Digest != hex.EncodeToString(sum[:]) || att.Size != int64(len("native-session-bytes")) {
		t.Fatalf("server-computed metadata wrong: %+v", att)
	}
	got, err := client.ArchiveAttachmentBytes(t.Context(), att.Digest)
	if err != nil || !bytes.Equal(got, []byte("native-session-bytes")) {
		t.Fatalf("attachment readback: %q %v", got, err)
	}
	rows, err := client.ArchiveRecords(t.Context(), "", 0, 0, "")
	if err != nil || len(rows) != 2 {
		t.Fatalf("records readback: %v %+v", err, rows)
	}
	// Another conversation's durable token cannot read c1's words/attachment.
	otherResolver := func(tok string) (p.IntakeScope, bool) {
		if tok == "tok-c2" {
			return foreign, true
		}
		return p.IntakeScope{}, false
	}
	store2Srv, _ := archiveTestServer(t, store, otherResolver)
	other := NewArchiveClient(store2Srv.URL, "intake-shared-token", "tok-c2")
	if _, err := other.ArchiveAttachmentBytes(t.Context(), att.Digest); err == nil {
		t.Fatal("foreign conversation must not read attachment bytes")
	}
	if got, err := other.ArchiveRecords(t.Context(), "", 0, 0, ""); err != nil || len(got) != 0 {
		t.Fatalf("foreign records must be empty: %v %+v", err, got)
	}
	// Unknown token and missing auth are refused before any archive access.
	bad := NewArchiveClient(srv.URL, "intake-shared-token", "tok-nope")
	if err := bad.Archive(t.Context(), rec); err == nil {
		t.Fatal("unknown token must be rejected")
	}
	wrong := NewArchiveClient(srv.URL, "wrong-token", "tok-c1")
	if err := wrong.Archive(t.Context(), rec); err == nil {
		t.Fatal("wrong bearer must be rejected")
	}
}

func TestArchiveHTTPActiveRoundBindingAndRelease(t *testing.T) {
	store := newArchiveFixture()
	scope := testScope("c-active")
	reg := NewRegistry("intake-shared-token")
	reg.BindArchive(store, func(string) (p.IntakeScope, bool) { return p.IntakeScope{}, false })
	handler := httptest.NewServer(reg)
	defer handler.Close()
	callbackScope, release := reg.RegisterScoped("demo", &fakeDesk{}, nil, nil, "tok-active", &scope)
	client := NewClient(handler.URL, "intake-shared-token", callbackScope)
	rec := p.IntakeRecord{Scope: scope, Key: "m1:call:01:discussion", Kind: p.IntakeKindCall, Seq: 1,
		Call: &p.IntakeCall{Kind: "discussion", Input: "in", Output: "out", Outcome: "ok"}}
	// During the active round the trusted Registry binding alone attributes
	// the write without any self-reported scope or durable token header.
	if err := client.Archive(t.Context(), rec); err != nil {
		t.Fatalf("active binding archive: %v", err)
	}
	// Releasing the round ends the capability: a later resend must present
	// the persisted durable archive token instead.
	release()
	if err := client.Archive(t.Context(), rec); err == nil {
		t.Fatal("released active scope without durable token must be refused")
	}
	// Restart simulation: a fresh Registry + resolver resolves the durable
	// token and accepts the resend (identical content is idempotent).
	restarted := NewRegistry("intake-shared-token")
	restarted.BindArchive(store, func(tok string) (p.IntakeScope, bool) {
		if tok == "tok-active" {
			return scope, true
		}
		return p.IntakeScope{}, false
	})
	srv2 := httptest.NewServer(restarted)
	defer srv2.Close()
	durable := NewArchiveClient(srv2.URL, "intake-shared-token", "tok-active")
	if err := durable.Archive(t.Context(), rec); err != nil {
		t.Fatalf("restart durable resend: %v", err)
	}
	rows, err := store.IntakeRecords(t.Context(), p.IntakeArchiveFilter{Scope: scope})
	if err != nil || len(rows) != 1 {
		t.Fatalf("resend must not duplicate: %v %+v", err, rows)
	}
	// Without any binding the endpoint never accepts a body-supplied scope.
	unbound := NewRegistry("intake-shared-token")
	unbound.BindArchive(store, nil)
	unboundSrv := httptest.NewServer(unbound)
	defer unboundSrv.Close()
	body, _ := json.Marshal(rec)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, unboundSrv.URL+Prefix+"archive", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer intake-shared-token")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(scopeHeader, callbackScope)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("unbound self-reported scope must be 403, got %d", res.StatusCode)
	}
}

func TestArchiveHTTPAttachmentErrorsAndFiltering(t *testing.T) {
	store := newArchiveFixture()
	scope := testScope("c-err")
	resolver := func(tok string) (p.IntakeScope, bool) {
		if tok == "tok-err" {
			return scope, true
		}
		return p.IntakeScope{}, false
	}
	srv, _ := archiveTestServer(t, store, resolver)
	client := NewArchiveClient(srv.URL, "intake-shared-token", "tok-err")
	// Gap marker (no bytes) is accepted for attachment kind; direct attachment
	// payload remains rejected.
	gap := p.IntakeRecord{Scope: scope, Key: "att-gone", Kind: p.IntakeKindAttachment, Seq: 2,
		Missing: "原件在归档前已缺失"}
	if err := client.Archive(t.Context(), gap); err != nil {
		t.Fatalf("gap marker: %v", err)
	}
	direct := p.IntakeRecord{Scope: scope, Key: "att-direct", Kind: p.IntakeKindAttachment, Seq: 3,
		Attachment: &p.IntakeAttachment{Digest: strings.Repeat("a", 64), Size: 1}}
	if err := client.Archive(t.Context(), direct); err == nil {
		t.Fatal("direct attachment payload must be rejected")
	}
	// Records filter + paging.
	for i := 1; i <= 3; i++ {
		rec := p.IntakeRecord{Scope: scope, Key: fmt.Sprintf("call-%d", i), Kind: p.IntakeKindCall, Seq: int64(10 + i),
			Call: &p.IntakeCall{Kind: "discussion", Input: fmt.Sprintf("in-%d", i), Output: fmt.Sprintf("out-%d", i)}}
		if err := client.Archive(t.Context(), rec); err != nil {
			t.Fatal(err)
		}
	}
	page, err := client.ArchiveRecords(t.Context(), p.IntakeKindCall, 0, 2, "")
	if err != nil || len(page) != 2 || page[0].Key != "call-1" || page[1].Key != "call-2" {
		t.Fatalf("filter/page: %v %+v", err, page)
	}
	after, err := client.ArchiveRecords(t.Context(), p.IntakeKindCall, 0, 0, "call-2")
	if err != nil || len(after) != 1 || after[0].Key != "call-3" {
		t.Fatalf("after cursor: %v %+v", err, after)
	}
	// Turn-scoped read (#949): a from_seq floor excludes earlier turns and
	// the triggering record itself below the base.
	turn, err := client.ArchiveRecords(t.Context(), p.IntakeKindCall, 12, 0, "")
	if err != nil || len(turn) != 2 || turn[0].Key != "call-2" || turn[1].Key != "call-3" {
		t.Fatalf("from_seq turn read: %v %+v", err, turn)
	}
	if turn, err = client.ArchiveRecords(t.Context(), p.IntakeKindCall, 11, 1, ""); err != nil || len(turn) != 1 || turn[0].Key != "call-1" {
		t.Fatalf("from_seq with limit: %v %+v", err, turn)
	}
	// A negative floor is a rejected filter, not an unbounded read.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet,
		srv.URL+Prefix+"archive/records?"+url.Values{"from_seq": {"-1"}}.Encode(), nil)
	req.Header.Set("Authorization", "Bearer intake-shared-token")
	req.Header.Set("X-Intake-Archive", "tok-err")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("negative from_seq must be 400, got %d", res.StatusCode)
	}
	// Upload then delete stored blob to exercise missing-bytes 404 distinct
	// from a foreign/invalid scope.
	att, err := client.ArchiveAttachment(t.Context(), "att-ok", p.IntakeAttachmentMeta{Name: "a.bin"},
		strings.NewReader("bytes"))
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	delete(store.blobs, att.Digest)
	store.mu.Unlock()
	req, _ = http.NewRequestWithContext(t.Context(), http.MethodGet,
		srv.URL+Prefix+"archive/attachment?"+url.Values{"digest": {att.Digest}}.Encode(), nil)
	req.Header.Set("Authorization", "Bearer intake-shared-token")
	req.Header.Set("X-Intake-Archive", "tok-err")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("missing bytes must be 404, got %d", res.StatusCode)
	}
	err = client.Archive(t.Context(), p.IntakeRecord{Scope: scope, Key: "bad", Kind: p.IntakeKindMessage, Seq: 1})
	if !errors.Is(err, errFailed) {
		t.Fatalf("client error surface must stay opaque: %v", err)
	}
}

func TestArchiveHTTPConflictingDurableScopes(t *testing.T) {
	store := newArchiveFixture()
	resolver := func(id string) func(string) (p.IntakeScope, bool) {
		return func(tok string) (p.IntakeScope, bool) {
			return testScope(id), tok == "shared"
		}
	}
	srv, reg := archiveTestServer(t, store, resolver("c1"))
	reg.BindArchive(store, resolver("c2"))
	client := NewArchiveClient(srv.URL, "intake-shared-token", "shared")
	_, err := client.ArchiveAttachment(t.Context(), "native", p.IntakeAttachmentMeta{}, strings.NewReader("private"))
	var failure *Failure
	if !errors.As(err, &failure) || failure.Reason != "upstream HTTP 403" {
		t.Fatalf("conflicting credentials must be forbidden, got %v", err)
	}
}
