package intakeapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

func jsonEncode(w io.Writer, v any) error { return json.NewEncoder(w).Encode(v) }

func TestArchiveClientWritesWithPersistedArchiveToken(t *testing.T) {
	var mu sync.Mutex
	var gotHeaders []string
	var gotPaths []string
	var gotRecord p.IntakeRecord
	var gotAttachmentBody, gotKey, gotName, gotCT string
	digest := strings.Repeat("a", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = append(gotHeaders, r.Header.Get("X-Intake-Archive")+"|"+r.Header.Get("X-Intake-Scope"))
		gotPaths = append(gotPaths, r.URL.Path)
		mu.Unlock()
		switch {
		case r.URL.Path == Prefix+"archive" && r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = jsonUnmarshal(b, &gotRecord)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{}"))
		case r.URL.Path == Prefix+"archive/attachment" && r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotAttachmentBody = string(b)
			gotKey, gotName, gotCT = r.URL.Query().Get("key"), r.URL.Query().Get("name"), r.URL.Query().Get("content_type")
			mu.Unlock()
			_ = jsonEncode(w, p.IntakeAttachment{Digest: digest, Name: gotName, ContentType: gotCT, Size: int64(len(b))})
		default:
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewArchiveClient(srv.URL, "tok", "archive-token")
	scope := p.IntakeScope{Channel: p.IntakeChannelWeb, Conversation: "c1"}
	rec := p.IntakeRecord{Scope: scope, Key: "k1", Kind: p.IntakeKindCall, Seq: 1,
		Call: &p.IntakeCall{Kind: "discussion", Input: "in", Output: "out"}}
	if err := c.Archive(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	att, err := c.ArchiveAttachment(context.Background(), "key-1",
		p.IntakeAttachmentMeta{Name: "s.jsonl", ContentType: "application/x-ndjson"}, strings.NewReader("native-bytes"))
	if err != nil || att.Digest != digest || att.Size != 12 {
		t.Fatalf("attachment = %+v err=%v", att, err)
	}
	if gotRecord.Key != "k1" || gotRecord.Call.Input != "in" {
		t.Fatalf("archive record body = %+v", gotRecord)
	}
	if gotAttachmentBody != "native-bytes" || gotKey != "key-1" || gotName != "s.jsonl" || gotCT != "application/x-ndjson" {
		t.Fatalf("attachment request = %q key=%q name=%q ct=%q", gotAttachmentBody, gotKey, gotName, gotCT)
	}
	for i := range gotPaths {
		if gotHeaders[i] != "archive-token|" {
			t.Fatalf("request %d headers = %q, want persisted archive token only", i, gotHeaders[i])
		}
	}
}

func TestArchiveClientActiveScopeFallbackAndFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Intake-Scope") != "active-scope" || r.Header.Get("X-Intake-Archive") != "" {
			http.Error(w, "wrong auth", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == Prefix+"archive" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == Prefix+"archive/attachment" {
			_ = jsonEncode(w, map[string]any{"digest": "bad", "size": 1})
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "active-scope")
	rec := p.IntakeRecord{Scope: p.IntakeScope{Channel: p.IntakeChannelWeb, Conversation: "c1"}, Key: "k", Kind: p.IntakeKindCall, Seq: 1,
		Call: &p.IntakeCall{Kind: "discussion"}}
	if err := c.Archive(context.Background(), rec); err == nil {
		t.Fatal("503 accepted")
	}
	if _, err := c.ArchiveAttachment(context.Background(), "key", p.IntakeAttachmentMeta{}, strings.NewReader("x")); err == nil {
		t.Fatal("invalid attachment receipt accepted")
	}
	// Without any archive token or active scope the client must not silently
	// claim an unauthenticated conversation.
	noAuth := NewClient(srv.URL, "tok", "")
	if err := noAuth.Archive(context.Background(), rec); err == nil {
		t.Fatal("unauthenticated archive accepted")
	}
}

func TestArchiveClientReadback(t *testing.T) {
	digest := strings.Repeat("b", 64)
	var gotKind string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Intake-Archive") != "archive-token" {
			http.Error(w, "no token", http.StatusForbidden)
			return
		}
		switch {
		case r.URL.Path == Prefix+"archive/records":
			gotKind = r.URL.Query().Get("kind")
			_ = jsonEncode(w, map[string]any{"records": []p.IntakeRecord{{
				Scope: p.IntakeScope{Channel: p.IntakeChannelWeb, Conversation: "c1"},
				Key:   "k1", Kind: p.IntakeKindCall, Call: &p.IntakeCall{Kind: "discussion"},
			}}})
		case r.URL.Path == Prefix+"archive/attachment" && r.URL.Query().Get("digest") == digest:
			_, _ = w.Write([]byte("native"))
		default:
			http.Error(w, "bad", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := NewArchiveClient(srv.URL, "tok", "archive-token")
	rows, err := c.ArchiveRecords(context.Background(), p.IntakeKindCall, 0, 5, "after")
	if err != nil || len(rows) != 1 || rows[0].Key != "k1" || gotKind != p.IntakeKindCall {
		t.Fatalf("records = %+v err=%v kind=%q", rows, err, gotKind)
	}
	b, err := c.ArchiveAttachmentBytes(context.Background(), digest)
	if err != nil || string(b) != "native" {
		t.Fatalf("attachment bytes = %q err=%v", b, err)
	}
	if _, err := c.ArchiveAttachmentBytes(context.Background(), "not-a-digest"); err == nil {
		t.Fatal("invalid digest accepted")
	}
}
