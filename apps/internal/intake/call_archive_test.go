package intake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type fakeArchiveServer struct {
	mu           sync.Mutex
	token        string
	archiveToken map[string]protocol.IntakeScope
	// scopeSessions maps an X-Intake-Scope session key to its scope, the
	// same way the real Server resolves a callback session for archive
	// reads (BindArchive resolvers). Optional: archive-token auth is
	// checked first and stays unchanged.
	scopeSessions map[string]protocol.IntakeScope
	records       map[string]protocol.IntakeRecord
	recordOrder   []protocol.IntakeRecord
	attachment    map[string][]byte
	attachments   map[string]protocol.IntakeAttachment
	attMeta       map[string]protocol.IntakeAttachmentMeta
	failArchive   bool
	items         []protocol.Item
	materials     map[string][]byte
	creates       int
	createTitles  []string
	createCalls   []createCall
	itemsCalls    int
	itemsHook     func(n int)
}

// createCall records one actual create request payload received by the desk,
// separating creation attempts from issued model calls.
type createCall struct {
	Title     string
	Body      string
	RequestID string
}

func (f *fakeArchiveServer) setItems(items []protocol.Item) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = items
}

func newFakeArchiveServer(t *testing.T, scopes map[string]protocol.IntakeScope) (*fakeArchiveServer, string) {
	t.Helper()
	f := &fakeArchiveServer{
		token:         "intake-token",
		archiveToken:  scopes,
		scopeSessions: map[string]protocol.IntakeScope{},
		records:       map[string]protocol.IntakeRecord{},
		attachment:    map[string][]byte{},
		attachments:   map[string]protocol.IntakeAttachment{},
		attMeta:       map[string]protocol.IntakeAttachmentMeta{},
		materials:     map[string][]byte{},
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func (f *fakeArchiveServer) setFail(v bool) {
	f.mu.Lock()
	f.failArchive = v
	f.mu.Unlock()
}

func (f *fakeArchiveServer) scopeKey(sc protocol.IntakeScope, key string) string {
	raw, _ := json.Marshal(sc)
	return string(raw) + "\x00" + key
}

func (f *fakeArchiveServer) auth(r *http.Request) bool {
	return r.Header.Get("Authorization") == "Bearer "+f.token
}

func (f *fakeArchiveServer) archiveScope(r *http.Request) (protocol.IntakeScope, bool) {
	tok := r.Header.Get("X-Intake-Archive")
	if tok != "" {
		f.mu.Lock()
		defer f.mu.Unlock()
		sc, ok := f.archiveToken[tok]
		return sc, ok
	}
	scope := r.Header.Get("X-Intake-Scope")
	if scope == "" {
		return protocol.IntakeScope{}, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	sc, ok := f.scopeSessions[scope]
	return sc, ok
}

func (f *fakeArchiveServer) serve(w http.ResponseWriter, r *http.Request) {
	if !f.auth(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, intakeapi.Prefix)
	switch path {
	case "projects":
		_ = json.NewEncoder(w).Encode(map[string][]string{"projects": {"demo"}})
	case "items":
		f.mu.Lock()
		f.itemsCalls++
		hook := f.itemsHook
		f.mu.Unlock()
		if hook != nil {
			hook(f.itemsCalls)
		}
		f.mu.Lock()
		items := append([]protocol.Item{}, f.items...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case "material":
		id := r.URL.Query().Get("id")
		f.mu.Lock()
		b, ok := f.materials[id]
		f.mu.Unlock()
		if !ok {
			http.Error(w, "missing", http.StatusNotFound)
			return
		}
		_, _ = w.Write(b)
	case "create":
		var in struct {
			Project, Title, Body, RequestID string
		}
		in.Project = ""
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		var req struct {
			Project   string `json:"project"`
			Title     string `json:"title"`
			Body      string `json:"body"`
			RequestID string `json:"request_id"`
		}
		if dec.Decode(&req) != nil || req.Project != "demo" || req.RequestID == "" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.creates++
		f.createTitles = append(f.createTitles, req.Title)
		f.createCalls = append(f.createCalls, createCall{Title: req.Title, Body: req.Body, RequestID: req.RequestID})
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(protocol.Issue{ID: "641", Title: req.Title, Body: req.Body})
	case "source":
		_ = json.NewEncoder(w).Encode(map[string]string{"text": ""})
	case "archive":
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		sc, ok := f.archiveScope(r)
		if !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var rec protocol.IntakeRecord
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(&rec); err != nil || rec.Validate() != nil || rec.Scope != sc {
			http.Error(w, "bad record", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failArchive {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		k := f.scopeKey(rec.Scope, rec.Key)
		if old, exists := f.records[k]; exists {
			if !old.SameContent(rec) {
				http.Error(w, "conflict", http.StatusConflict)
				return
			}
		} else {
			f.records[k] = rec
			f.recordOrder = append(f.recordOrder, rec)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	case "archive/attachment":
		if r.Method == http.MethodGet {
			sc, ok := f.archiveScope(r)
			if !ok {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			digest := r.URL.Query().Get("digest")
			if !protocol.ValidIntakeDigest(digest) {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			referenced := false
			for _, rec := range f.recordOrder {
				if rec.Scope != sc || rec.Call == nil {
					continue
				}
				for _, n := range rec.Call.Native {
					if n.Digest == digest {
						referenced = true
					}
				}
			}
			b, ok := f.attachment[digest]
			f.mu.Unlock()
			if !referenced {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if !ok {
				http.Error(w, "missing", http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		sc, ok := f.archiveScope(r)
		if !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		q := r.URL.Query()
		key := q.Get("key")
		if key == "" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
		if err != nil {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(body)
		digest := hex.EncodeToString(sum[:])
		meta := protocol.IntakeAttachmentMeta{Name: q.Get("name"), ContentType: q.Get("content_type")}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failArchive {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		ck := f.scopeKey(sc, key)
		cand := protocol.IntakeAttachment{Digest: digest, Name: meta.Name, ContentType: meta.ContentType, Size: int64(len(body))}
		if old, exists := f.attachments[ck]; exists {
			if old != cand || f.attMeta[ck] != meta {
				http.Error(w, "conflict", http.StatusConflict)
				return
			}
		} else {
			f.attachments[ck] = cand
			f.attMeta[ck] = meta
			f.attachment[digest] = body
		}
		_ = json.NewEncoder(w).Encode(cand)
	case "archive/records":
		sc, ok := f.archiveScope(r)
		if !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		var rows []protocol.IntakeRecord
		for _, rec := range f.recordOrder {
			if rec.Scope == sc {
				rows = append(rows, rec)
			}
		}
		f.mu.Unlock()
		// The real Server always returns a JSON array, even when empty; a
		// nil slice would encode as null and look like a malformed response.
		if rows == nil {
			rows = []protocol.IntakeRecord{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"records": rows})
	default:
		http.Error(w, "not found: "+path, http.StatusNotFound)
	}
}

func (f *fakeArchiveServer) snapshot() ([]protocol.IntakeRecord, map[string][]byte, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rows := append([]protocol.IntakeRecord(nil), f.recordOrder...)
	atts := map[string][]byte{}
	for k, v := range f.attachment {
		atts[k] = append([]byte(nil), v...)
	}
	return rows, atts, f.creates
}

func writeFakeCLI(t *testing.T, name, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDiscussCallArchiveWithNativeMaterialToolsAndOldFlag(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-1", User: "alice", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	material := []byte("这是一份原始材料\nline 2\n")
	fake.mu.Lock()
	fake.materials["mat1"] = material
	fake.mu.Unlock()

	argvOut := filepath.Join(t.TempDir(), "argv.txt")
	callLog := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("ARGV_OUT", argvOut)
	t.Setenv("CALL_LOG", callLog)
	script := writeFakeCLI(t, "pi", `
case " $* " in *" --no-session "*) exit 23 ;; esac
printf '%s' "$*" > "$ARGV_OUT"
echo call >> "$CALL_LOG"
cat >/dev/null
mkdir -p "$PI_CODING_AGENT_DIR/sessions/2026"
cat > "$PI_CODING_AGENT_DIR/sessions/2026/session.jsonl" <<'JSON'
{"type":"session","id":"pi-sess-1"}
{"type":"message","id":"m1","message":{"role":"assistant","model":"glm-test","content":[],"usage":{"input":12,"output":3},"stopReason":"stop"}}
JSON
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_material","arguments":{"id":"mat1"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 25
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_draft","arguments":{"title":"归档测试","body":"完整正文"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 26
printf '草稿已整理。'`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script, "--no-session", "-p"}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 10,
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{
			ID: "msg-1", Seq: 10, Role: "user", Text: "先看材料再给草稿",
			Attachments: []dialog.Attachment{{ID: "mat1", Name: "note.txt", ContentType: "text/plain", Size: len(material)}},
		}},
	}
	body, _ := json.Marshal(q)
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer intake-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("discuss status %d body %s", w.Code, w.Body.String())
	}
	var resp dialog.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Draft == nil || resp.Draft.Title != "归档测试" {
		t.Fatalf("response %+v err=%v", resp, err)
	}
	args, _ := os.ReadFile(argvOut)
	if strings.Contains(string(args), "--no-session") {
		t.Fatalf("legacy --no-session leaked into launch argv: %q", args)
	}
	rows, atts, _ := fake.snapshot()
	if len(rows) != 1 {
		t.Fatalf("archived records = %d, want 1: %+v", len(rows), rows)
	}
	rec := rows[0]
	if rec.Scope != scope || rec.Key != "msg-1:call:01:discussion" || rec.Seq != 11 || rec.Kind != protocol.IntakeKindCall {
		t.Fatalf("record identity = %+v", rec)
	}
	call := rec.Call
	if call == nil || call.Kind != "discussion" || call.Outcome != "ok" || call.Decision != "draft" || call.DraftVersion != 1 || call.Issue != "" {
		t.Fatalf("call judgment/link = %+v", call)
	}
	if !strings.Contains(call.Input, "先看材料再给草稿") || !strings.Contains(call.Output, "草稿已整理") {
		t.Fatalf("raw input/output missing: %q / %q", call.Input, call.Output)
	}
	if call.NativeSession != "pi-sess-1" || call.Model != "glm-test" || call.CLI != "pi" {
		t.Fatalf("native/session/model facts = %+v", call)
	}
	if call.Usage.Requests != 1 || call.Usage.InputTokens != 12 || call.Usage.OutputTokens != 3 {
		t.Fatalf("usage = %+v", call.Usage)
	}
	if len(call.Tools) != 3 || call.Tools[0].Name != "cv_material" || call.Tools[1].Name != "cv_prepare_issue" || call.Tools[2].Name != "cv_draft" || !strings.Contains(call.Tools[0].Output, "原始材料") || !strings.Contains(call.Tools[1].Output, "# Issue Contract") || !strings.Contains(call.Tools[2].Output, "草稿") {
		t.Fatalf("tool calls = %+v", call.Tools)
	}
	sum := sha256.Sum256(material)
	if len(call.Material) != 1 || call.Material[0].Ref != "mat1" || call.Material[0].Digest != hex.EncodeToString(sum[:]) {
		t.Fatalf("materials = %+v", call.Material)
	}
	if len(call.Native) != 1 || call.Native[0].Rel != "native/sessions/2026/session.jsonl" {
		t.Fatalf("native entries = %+v", call.Native)
	}
	nativeBytes, ok := atts[call.Native[0].Digest]
	if !ok || len(nativeBytes) == 0 || !strings.Contains(string(nativeBytes), "pi-sess-1") {
		t.Fatalf("native att bytes missing: %v %q", ok, nativeBytes)
	}
	// The private CLI state was reclaimed only after the native bytes were
	// archived; the local spool is removed on a confirmed handoff.
	if ents, err := os.ReadDir(newCallSpool(cfg).entriesDir()); err == nil && len(ents) != 0 {
		t.Fatalf("spool residue after confirmed handoff: %v", ents)
	}
	logs, _ := os.ReadFile(callLog)
	if strings.Count(string(logs), "call") != 1 {
		t.Fatalf("model invoke count = %q", logs)
	}
}

func TestMultiCallCreateLinksDraftAndIssue(t *testing.T) {
	for _, tc := range []struct {
		name        string
		refuse      bool
		wantCreates int
		wantIssue   string
		wantDraft   int
	}{
		{"authorized", false, 1, "641", 1},
		{"refused", true, 0, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-" + tc.name, User: "alice", Project: "demo"}
			fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
			callLog := filepath.Join(t.TempDir(), "calls.log")
			t.Setenv("CALL_LOG", callLog)
			refuse := ""
			if tc.refuse {
				refuse = "REFUSE"
			}
			t.Setenv("REFUSE_AUTH", refuse)
			script := writeFakeCLI(t, "pi", `
echo call >> "$CALL_LOG"
prompt=$(cat)
mkdir -p "$PI_CODING_AGENT_DIR/sessions"
cat > "$PI_CODING_AGENT_DIR/sessions/s.jsonl" <<'JSON'
{"type":"session","id":"pi-multi"}
{"type":"message","id":"a1","message":{"role":"assistant","model":"glm","content":[],"usage":{"input":5,"output":2},"stopReason":"stop"}}
JSON
case "$prompt" in
  *"Call cv_authorize_issue"*)
    if [ "$REFUSE_AUTH" = "REFUSE" ]; then printf '不授权。'; exit 0; fi
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 25
    printf '允许开工。'
    ;;
  *)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_create_issue","arguments":{"title":"多调用测试","body":"完整正文"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 26
    printf '请开始建单。'
    ;;
esac`)
			cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script, "-p"}, ModelTimeout: 10}
			h := Handler(cfg, "intake-token")
			q := dialog.Request{
				Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 20,
				Project: "demo", NextVersion: 1,
				Messages: []dialog.Message{{ID: "msg-multi", Seq: 20, Role: "user", Text: "请直接开工"}},
			}
			body, _ := json.Marshal(q)
			r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
			r.Header.Set("Authorization", "Bearer intake-token")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("status %d body %s", w.Code, w.Body.String())
			}
			rows, _, creates := fake.snapshot()
			if len(rows) != 2 {
				t.Fatalf("archived calls = %d, want 2: %+v", len(rows), rows)
			}
			if creates != tc.wantCreates {
				t.Fatalf("creates = %d, want %d", creates, tc.wantCreates)
			}
			byKind := map[string]protocol.IntakeRecord{}
			for _, rec := range rows {
				byKind[rec.Call.Kind] = rec
				if rec.Seq != 21 && rec.Seq != 22 {
					t.Fatalf("call seq = %d, want base+n", rec.Seq)
				}
				if rec.Call.DraftVersion != tc.wantDraft || rec.Call.Issue != tc.wantIssue {
					t.Fatalf("call link = %+v, want draft=%d issue=%q", rec.Call, tc.wantDraft, tc.wantIssue)
				}
				if len(rec.Call.Native) != 1 || rec.Call.Usage.InputTokens != 5 {
					t.Fatalf("native/usage missing on %s: %+v", rec.Call.Kind, rec.Call)
				}
			}
			disc := byKind["discussion"]
			intent := byKind["work_intent"]
			if disc.Key != "msg-multi:call:01:discussion" || disc.Call.Decision != "create_requested" {
				t.Fatalf("discussion rec = %+v", disc)
			}
			if intent.Key != "msg-multi:call:02:work_intent" {
				t.Fatalf("intent key = %q", intent.Key)
			}
			wantDecision := "authorized"
			if tc.refuse {
				wantDecision = "denied"
			}
			if intent.Call.Decision != wantDecision {
				t.Fatalf("intent decision = %q, want %q", intent.Call.Decision, wantDecision)
			}
			logs, _ := os.ReadFile(callLog)
			if strings.Count(string(logs), "call") != 2 {
				t.Fatalf("model calls = %q, want 2", logs)
			}
		})
	}
}

func TestDraftAuthorizationAndDuplicateRecheckAreArchived(t *testing.T) {
	// Draft action: one message triggers discussion + draft_authorize and a
	// create; both calls link to the pending draft version and Issue.
	t.Run("draft authorize", func(t *testing.T) {
		scope := protocol.IntakeScope{Channel: protocol.IntakeChannelFeishu, Conversation: "conv-fs", User: "ou_1", Project: "demo", Chat: "oc_1", Bot: "cli_1", Root: "om_root"}
		fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
		script := writeFakeCLI(t, "pi", `
prompt=$(cat)
mkdir -p "$PI_CODING_AGENT_DIR/sessions"
cat > "$PI_CODING_AGENT_DIR/sessions/s.jsonl" <<'JSON'
{"type":"session","id":"pi-auth"}
{"type":"message","id":"a1","message":{"role":"assistant","model":"glm","content":[],"usage":{"input":4,"output":1},"stopReason":"stop"}}
JSON
case "$prompt" in
  *"Call cv_authorize_draft"*)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_draft","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 25
    printf '已授权草稿操作。'
    ;;
  *)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_use_draft","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
    printf '请按草稿建单。'
    ;;
esac`)
		cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script, "-p"}, ModelTimeout: 10}
		h := Handler(cfg, "intake-token")
		q := dialog.Request{
			Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 30,
			Project: "demo", NextVersion: 3, Feishu: true,
			Pending: &dialog.Draft{Version: 2, RequestID: "req-2", Title: "已有草稿", Body: "正文", IssueDigest: issueDigest(nil)},
			// Fresh Connector shape: a plain Feishu message carries the
			// stamped zero boundary (#956); without it this round is legacy
			// and discussion-only.
			Messages: []dialog.Message{{ID: "msg-fs", Seq: 30, Role: "user", Text: "按草稿建单", SpokenFrom: intp(0)}},
		}
		body, _ := json.Marshal(q)
		r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer intake-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
		rows, _, creates := fake.snapshot()
		if creates != 1 || len(rows) != 2 {
			t.Fatalf("creates=%d records=%d: %+v", creates, len(rows), rows)
		}
		kinds := map[string]protocol.IntakeCall{}
		for _, rec := range rows {
			kinds[rec.Call.Kind] = *rec.Call
			if rec.Call.DraftVersion != 2 || rec.Call.Issue != "641" {
				t.Fatalf("link = %+v", rec.Call)
			}
		}
		if kinds["discussion"].Decision != "request:confirm" || kinds["draft_authorize"].Decision != "authorized" {
			t.Fatalf("decisions = %+v", kinds)
		}
	})

	// Confirm round with stale duplicate digest triggers only the recheck
	// model call and links it to the confirmed draft and created Issue.
	t.Run("duplicate recheck", func(t *testing.T) {
		scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-dup", User: "u", Project: "demo"}
		fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
		script := writeFakeCLI(t, "recheck", `
cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_recheck_duplicates","arguments":{"duplicates":[]}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
printf '无重复。'`)
		cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 10}
		h := Handler(cfg, "intake-token")
		q := dialog.Request{
			Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 40,
			Project: "demo", NextVersion: 3, Confirm: true,
			Pending: &dialog.Draft{Version: 2, RequestID: "req-dup", Title: "复核草稿", Body: "复核正文", IssueDigest: "stale"},
		}
		body, _ := json.Marshal(q)
		r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer intake-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
		rows, _, creates := fake.snapshot()
		if creates != 1 || len(rows) != 1 {
			t.Fatalf("creates=%d records=%d: %+v", creates, len(rows), rows)
		}
		rec := rows[0]
		if rec.Key != "confirm:req-dup:call:01:duplicate_recheck" || rec.Seq != 41 {
			t.Fatalf("confirm call identity = %+v", rec)
		}
		if rec.Call.Kind != "duplicate_recheck" || rec.Call.Decision != "none" || rec.Call.DraftVersion != 2 || rec.Call.Issue != "641" {
			t.Fatalf("recheck call = %+v", rec.Call)
		}
	})
}

func TestModelFailureArchivedWithRedactedCause(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-fail", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	script := writeFakeCLI(t, "boom", `
cat >/dev/null
echo 'token=supersecret line1
line2 failed' >&2
exit 7`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 50,
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-fail", Seq: 50, Role: "user", Text: "触发失败"}},
	}
	body, _ := json.Marshal(q)
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer intake-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 502 {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	rows, _, _ := fake.snapshot()
	if len(rows) != 1 || rows[0].Call == nil {
		t.Fatalf("model failure call not archived: %+v", rows)
	}
	call := rows[0].Call
	if call.Outcome != "error" || call.Cause == "" || strings.Contains(call.Cause, "\n") || strings.Contains(call.Cause, "supersecret") || len([]rune(call.Cause)) > maxCauseRunes+20 {
		t.Fatalf("call failure evidence = %+v", call)
	}
	if !strings.Contains(call.Input, "触发失败") || call.Decision != "" {
		t.Fatalf("raw input/judgment = %+v", call)
	}
}

func TestArchiveOutageKeepsSpoolThenRestartHandoffDoesNotRerunModelOrCreate(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-restart", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.setFail(true)
	callLog := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("CALL_LOG", callLog)
	script := writeFakeCLI(t, "pi", `
echo call >> "$CALL_LOG"
prompt=$(cat)
mkdir -p "$PI_CODING_AGENT_DIR/sessions"
cat > "$PI_CODING_AGENT_DIR/sessions/s.jsonl" <<'JSON'
{"type":"session","id":"pi-restart"}
{"type":"message","id":"a1","message":{"role":"assistant","model":"glm","content":[],"usage":{"input":7,"output":2},"stopReason":"stop"}}
JSON
case "$prompt" in
  *"Call cv_authorize_issue"*)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 25
    printf '允许开工。'
    ;;
  *)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_create_issue","arguments":{"title":"重启补送","body":"完整正文"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 26
    printf '请开始建单。'
    ;;
esac`)
	dataDir := t.TempDir()
	cfg := Config{Server: srvURL, DataDir: dataDir, Model: []string{script, "-p"}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 60,
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-restart", Seq: 60, Role: "user", Text: "直接开工"}},
	}
	body, _ := json.Marshal(q)
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer intake-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("discuss status %d body %s", w.Code, w.Body.String())
	}
	rows, _, creates := fake.snapshot()
	if len(rows) != 0 || creates != 1 {
		t.Fatalf("archive outage should keep only local spool: records=%d creates=%d", len(rows), creates)
	}
	spool := newCallSpool(cfg)
	ents, err := os.ReadDir(spool.entriesDir())
	if err != nil || len(ents) != 2 {
		t.Fatalf("pending spool entries = %v err=%v", ents, err)
	}
	for _, ent := range ents {
		dir := filepath.Join(spool.entriesDir(), ent.Name())
		env, err := readSpoolEnvelope(dir)
		if err != nil || env.ArchiveToken != "archive-token-1" || env.Record.Call == nil || env.Record.Call.Outcome != "ok" {
			t.Fatalf("spool env = %+v err=%v", env, err)
		}
		if len(env.Record.Call.Native) != 1 {
			t.Fatalf("pending native missing: %+v", env.Record.Call)
		}
		if cliDirs, _ := filepath.Glob(filepath.Join(dir, "cli-*")); len(cliDirs) != 0 {
			t.Fatalf("private CLI state not cleaned after durable spool copy: %v", cliDirs)
		}
	}
	// Simulate an Intake/Server restart: the new process has no live round.
	fake.setFail(false)
	restarted := Config{Server: srvURL, DataDir: dataDir, Model: []string{"/nonexistent"}, ModelTimeout: 10}
	done := DrainPending(context.Background(), restarted, "intake-token")
	if done != 2 {
		t.Fatalf("drained = %d, want 2", done)
	}
	rows, atts, creates2 := fake.snapshot()
	if len(rows) != 2 || creates2 != 1 {
		t.Fatalf("after handoff records=%d creates=%d, want 2/1", len(rows), creates2)
	}
	if ents, err := os.ReadDir(spool.entriesDir()); err == nil && len(ents) != 0 {
		t.Fatalf("spool residue after restart handoff: %v", ents)
	}
	logs, _ := os.ReadFile(callLog)
	if strings.Count(string(logs), "call") != 2 {
		t.Fatalf("restart handoff re-ran the model: %q", logs)
	}
	// Replaying the drain is a no-op and never creates another Issue.
	if again := DrainPending(context.Background(), restarted, "intake-token"); again != 0 {
		t.Fatalf("second drain = %d, want 0", again)
	}
	if _, _, c3 := fake.snapshot(); c3 != 1 {
		t.Fatalf("replay created another issue: %d", c3)
	}
	for _, rec := range rows {
		if len(rec.Call.Native) != 1 {
			t.Fatalf("native refs missing: %+v", rec.Call)
		}
		b, ok := atts[rec.Call.Native[0].Digest]
		if !ok || !strings.Contains(string(b), "pi-restart") {
			t.Fatalf("native bytes not preserved: %v %q", ok, b)
		}
	}
}

func TestInterruptedModelSpoolSalvagedWithoutRerun(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-interrupted", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	cfg := Config{Server: srvURL, DataDir: t.TempDir()}
	spool := newCallSpool(cfg)
	dir := spoolDirFor(spool.root, scope, "msg-int:call:01:discussion")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stateFiles := filepath.Join(dir, "cli-crashed", "sessions")
	if err := os.MkdirAll(stateFiles, 0o700); err != nil {
		t.Fatal(err)
	}
	nativeBytes := []byte(`{"type":"session","id":"pi-crashed"}` + "\n" +
		`{"type":"message","id":"a1","message":{"role":"assistant","model":"glm","content":[],"usage":{"input":9,"output":4},"stopReason":"stop"}}` + "\n")
	if err := os.WriteFile(filepath.Join(stateFiles, "s.jsonl"), nativeBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	env := spoolEnvelope{
		ArchiveToken: "archive-token-1",
		Record: protocol.IntakeRecord{
			Scope: scope, Key: "msg-int:call:01:discussion", Kind: protocol.IntakeKindCall, Seq: 5,
			Time: "2026-12-23T00:00:00Z",
			Call: &protocol.IntakeCall{Kind: "discussion", CLI: "pi", Input: "中断前的原始输入", Outcome: "running"},
		},
	}
	if err := persistSpoolEnvelope(dir, env); err != nil {
		t.Fatal(err)
	}
	if done := DrainPending(context.Background(), cfg, "intake-token"); done != 1 {
		t.Fatalf("drained = %d, want 1", done)
	}
	rows, atts, _ := fake.snapshot()
	if len(rows) != 1 {
		t.Fatalf("records = %+v", rows)
	}
	call := rows[0].Call
	if call.Outcome != "interrupted" || !strings.Contains(call.Cause, "interrupted") || call.Output != "" || rows[0].Missing == "" || !strings.Contains(rows[0].Missing, "raw output") {
		t.Fatalf("interrupted record = %+v / missing=%q", call, rows[0].Missing)
	}
	if call.NativeSession != "pi-crashed" || call.Usage.InputTokens != 9 || len(call.Native) != 1 {
		t.Fatalf("salvaged native facts = %+v", call)
	}
	if !bytes.Equal(atts[call.Native[0].Digest], nativeBytes) {
		t.Fatalf("native bytes changed during salvage")
	}
	if _, err := os.Stat(filepath.Join(dir, "cli-crashed")); !os.IsNotExist(err) {
		t.Fatalf("private CLI state remained after spool removal: %v", err)
	}
}

func TestSanitizeSessionlessArgsBoundaries(t *testing.T) {
	clean, removed := sanitizeSessionlessArgs([]string{"/bin/pi", "--no-session", "-p", "--", "--no-session"})
	if len(removed) != 1 || removed[0] != "--no-session" {
		t.Fatalf("removed = %v", removed)
	}
	if strings.Join(clean, " ") != "/bin/pi -p -- --no-session" {
		t.Fatalf("clean = %v", clean)
	}
	for _, argv := range [][]string{
		{"pi", "--no-session=false", "-p"},
		{"codex", "exec", "--ephemeral=false", "-"},
		{"claude", "-p", "--no-session-persistence=0"},
		{"other", "--no-session"},
	} {
		cleaned, dropped := sanitizeSessionlessArgs(argv)
		if len(dropped) != 0 || strings.Join(cleaned, " ") != strings.Join(argv, " ") {
			t.Fatalf("false/foreign flags altered: %v -> %v %v", argv, cleaned, dropped)
		}
	}
	cleaned, dropped := sanitizeSessionlessArgs([]string{"claude", "-p", "--no-session-persistence=true"})
	if len(dropped) != 1 || len(cleaned) != 2 {
		t.Fatalf("claude explicit true not stripped: %v %v", cleaned, dropped)
	}
	_ = time.Second
}

func TestLegacyPersistenceFlagsHaveNoEffectForAllThreeCLIs(t *testing.T) {
	for _, tc := range []struct {
		cli, oldFlag, sessionScript, sessionRel string
	}{
		{"pi", "--no-session", `mkdir -p "$PI_CODING_AGENT_DIR/sessions"
cat > "$PI_CODING_AGENT_DIR/sessions/s.jsonl" <<'JSON'
{"type":"session","id":"pi-legacy"}
{"type":"message","id":"m1","message":{"role":"assistant","model":"m","content":[],"usage":{"input":2,"output":1},"stopReason":"stop"}}
JSON`, ""},
		{"codex", "--ephemeral", `mkdir -p "$CODEX_HOME/sessions/2026/12/23"
cat > "$CODEX_HOME/sessions/2026/12/23/rollout-1.jsonl" <<'JSON'
{"type":"session_meta","payload":{"session_id":"codex-legacy"}}
{"type":"token_usage_record","payload":{"model":"m","response_id":"r1","usage":{"input_tokens":3,"output_tokens":1}}}
JSON`, ""},
		{"claude", "--no-session-persistence", `mkdir -p "$CLAUDE_CONFIG_DIR/projects/-slug"
cat > "$CLAUDE_CONFIG_DIR/projects/-slug/sess.jsonl" <<'JSON'
{"type":"assistant","sessionId":"claude-legacy","message":{"id":"msg1","model":"m","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":4,"output_tokens":2}}}
JSON`, ""},
	} {
		t.Run(tc.cli, func(t *testing.T) {
			scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-legacy-" + tc.cli, User: "u", Project: "demo"}
			fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
			argvOut := filepath.Join(t.TempDir(), "argv.txt")
			t.Setenv("ARGV_OUT", argvOut)
			replyScript := `printf '已处理。'`
			if tc.cli == intakeNativeCodex {
				// Codex always runs under the normalized --json contract.
				replyScript = `echo '{"type":"thread.started","thread_id":"codex-legacy"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"已处理。"}}'
echo '{"type":"turn.completed"}'`
			}
			script := writeFakeCLI(t, tc.cli, `
printf '%s' "$*" > "$ARGV_OUT"
case " $* " in *" `+tc.oldFlag+` "*) exit 23 ;; esac
cat >/dev/null
`+tc.sessionScript+`
`+replyScript)
			// No data_dir: an old intake.json without the new optional field
			// must work unchanged and still archive every call.
			cfg := Config{Server: srvURL, Model: []string{script, tc.oldFlag, "-p"}, ModelTimeout: 10}
			h := Handler(cfg, "intake-token")
			q := dialog.Request{
				Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 1,
				Project: "demo", NextVersion: 1,
				Messages: []dialog.Message{{ID: "msg-legacy-" + tc.cli, Seq: 1, Role: "user", Text: "你好"}},
			}
			body, _ := json.Marshal(q)
			r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
			r.Header.Set("Authorization", "Bearer intake-token")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("status %d body %s", w.Code, w.Body.String())
			}
			args, _ := os.ReadFile(argvOut)
			if strings.Contains(string(args), tc.oldFlag) {
				t.Fatalf("legacy flag %s reached launch argv: %q", tc.oldFlag, args)
			}
			rows, _, _ := fake.snapshot()
			if len(rows) != 1 || rows[0].Call == nil {
				t.Fatalf("call not archived: %+v", rows)
			}
			call := rows[0].Call
			if call.Outcome != "ok" || len(call.Native) != 1 || call.NativeSession == "" || call.Usage.Requests == 0 {
				t.Fatalf("native capture unavailable under legacy config: %+v", call)
			}
		})
	}
}

func TestModelTimeoutArchivedAsTimeoutOutcome(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-timeout", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	script := writeFakeCLI(t, "slow", "sleep 3\n")
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 1}
	h := Handler(cfg, "intake-token")
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 1,
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-timeout", Seq: 1, Role: "user", Text: "超时输入"}},
	}
	body, _ := json.Marshal(q)
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer intake-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 502 {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	rows, _, _ := fake.snapshot()
	if len(rows) != 1 || rows[0].Call == nil || rows[0].Call.Outcome != "timeout" || !strings.Contains(rows[0].Call.Input, "超时输入") {
		t.Fatalf("timeout call = %+v", rows)
	}
}

func TestMissingLocalNativeAttachmentIsMarkedHonestlyOnRetry(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-missing", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.setFail(true)
	script := writeFakeCLI(t, "pi", `
cat >/dev/null
mkdir -p "$PI_CODING_AGENT_DIR/sessions"
cat > "$PI_CODING_AGENT_DIR/sessions/s.jsonl" <<'JSON'
{"type":"session","id":"pi-gone"}
JSON
printf '保留回复。'`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script, "-p"}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 1,
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-missing", Seq: 1, Role: "user", Text: "原始输入不能丢"}},
	}
	body, _ := json.Marshal(q)
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer intake-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	spool := newCallSpool(cfg)
	ents, err := os.ReadDir(spool.entriesDir())
	if err != nil || len(ents) != 1 {
		t.Fatalf("spool entries = %v err=%v", ents, err)
	}
	dir := filepath.Join(spool.entriesDir(), ents[0].Name())
	env, err := readSpoolEnvelope(dir)
	if err != nil || env.Record.Call == nil || len(env.Record.Call.Native) != 1 {
		t.Fatalf("spool env = %+v err=%v", env, err)
	}
	// Simulate the native original disappearing before archive handoff.
	local := filepath.Join(dir, "files", filepath.FromSlash(env.Record.Call.Native[0].Rel))
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	fake.setFail(false)
	if done := DrainPending(context.Background(), cfg, "intake-token"); done != 1 {
		t.Fatalf("drained = %d, want 1", done)
	}
	rows, atts, _ := fake.snapshot()
	if len(rows) != 1 || rows[0].Call == nil {
		t.Fatalf("record not archived after missing attachment: %+v", rows)
	}
	call := rows[0].Call
	if len(call.Native) != 0 || !strings.Contains(rows[0].Missing, "native session original missing") {
		t.Fatalf("missing native not marked honestly: call=%+v missing=%q", call, rows[0].Missing)
	}
	if !strings.Contains(call.Input, "原始输入不能丢") || !strings.Contains(call.Output, "保留回复") {
		t.Fatalf("surviving raw evidence lost: %+v", call)
	}
	if len(atts) != 0 {
		t.Fatalf("fabricated attachment bytes: %v", atts)
	}
}

func TestCaptureUnavailableAbortsModelLaunch(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-nospool", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	callLog := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("CALL_LOG", callLog)
	script := writeFakeCLI(t, "pi", `
echo call >> "$CALL_LOG"
cat >/dev/null
printf '不应出现的回复。'`)
	// The durable spool root cannot be created: DataDir is a regular file.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Server: srvURL, DataDir: blocker, Model: []string{script, "-p"}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1",
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-nospool", Seq: 1, Role: "user", Text: "原始输入不能丢"}},
	}
	body, _ := json.Marshal(q)
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer intake-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 502 {
		t.Fatalf("status = %d, want 502; body %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(callLog); !os.IsNotExist(err) {
		t.Fatalf("model launched despite unavailable call spool: %v", err)
	}
	if rows, _, creates := fake.snapshot(); len(rows) != 0 || creates != 0 {
		t.Fatalf("unexpected archive writes: records=%d creates=%d", len(rows), creates)
	}
}

func TestInitialPersistFailureAbortsModelLaunch(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-persist-begin", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	callLog := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("CALL_LOG", callLog)
	script := writeFakeCLI(t, "pi", `
echo call >> "$CALL_LOG"
cat >/dev/null
printf '不应出现的回复。'`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script, "-p"}, ModelTimeout: 10}
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 5,
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-begin-persist", Seq: 5, Role: "user", Text: "初次持久化失败不能启动模型"}},
	}
	rc := newRoundCapture(cfg, "intake-token", q, intakeapi.NewArchiveClient(srvURL, "intake-token", "archive-token-1"))
	// Make the begin-time record invalid so persistSpoolEnvelope fails after
	// the call directory was claimed.
	rc.scope = protocol.IntakeScope{}
	mr := &modelRunner{argv: cfg.Model, timeout: 10 * time.Second, secrets: []string{"intake-token"}, capture: rc, requireEvidence: true}
	if _, err := mr.invoke(context.Background(), "discussion", "原始输入", modeltools.Handler{}); err == nil {
		t.Fatal("model invocation succeeded although initial evidence persistence failed")
	}
	if _, err := os.Stat(callLog); !os.IsNotExist(err) {
		t.Fatalf("model launched despite initial persist failure: %v", err)
	}
	entries := newCallSpool(cfg).entriesDir()
	if ents, err := os.ReadDir(entries); err == nil && len(ents) != 0 {
		t.Fatalf("failed begin left a claimed call directory: %v", ents)
	}
	if rows, _, creates := fake.snapshot(); len(rows) != 0 || creates != 0 {
		t.Fatalf("unexpected archive writes: records=%d creates=%d", len(rows), creates)
	}
}

func TestOccupiedCallDirectoryAbortsWithoutModel(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-occupied", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	callLog := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("CALL_LOG", callLog)
	script := writeFakeCLI(t, "pi", `
echo call >> "$CALL_LOG"
cat >/dev/null
printf '不应出现的回复。'`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script, "-p"}, ModelTimeout: 10}
	occupied := spoolDirFor(newCallSpool(cfg).root, scope, "msg-occupied:call:01:discussion")
	if err := os.MkdirAll(occupied, 0o700); err != nil {
		t.Fatal(err)
	}
	h := Handler(cfg, "intake-token")
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1",
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-occupied", Seq: 2, Role: "user", Text: "占用也要中止"}},
	}
	body, _ := json.Marshal(q)
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer intake-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 502 {
		t.Fatalf("status = %d, want 502; body %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(callLog); !os.IsNotExist(err) {
		t.Fatalf("model launched on an occupied call directory: %v", err)
	}
	if rows, _, creates := fake.snapshot(); len(rows) != 0 || creates != 0 {
		t.Fatalf("unexpected archive writes: records=%d creates=%d", len(rows), creates)
	}
}

func TestExistingCallDirectoryRetryDoesNotLaunchSecondModel(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-retry", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.setFail(true)
	callLog := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("CALL_LOG", callLog)
	script := writeFakeCLI(t, "pi", `
echo call >> "$CALL_LOG"
cat >/dev/null
printf '第一次也是唯一一次模型回复。'`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script, "-p"}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 30,
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-retry", Seq: 30, Role: "user", Text: "归档重试不能再调模型"}},
	}
	body, _ := json.Marshal(q)
	post := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer intake-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := post(); w.Code != 200 {
		t.Fatalf("first status = %d body %s", w.Code, w.Body.String())
	}
	logs, _ := os.ReadFile(callLog)
	if strings.Count(string(logs), "call") != 1 {
		t.Fatalf("first model invokes = %q", logs)
	}
	// Archive is still down; the persisted call directory exists. Retrying
	// the same request must fail closed instead of launching the model again.
	if w := post(); w.Code != 502 {
		t.Fatalf("retry status = %d, want 502; body %s", w.Code, w.Body.String())
	}
	logs, _ = os.ReadFile(callLog)
	if strings.Count(string(logs), "call") != 1 {
		t.Fatalf("retry launched a second model: %q", logs)
	}
	if rows, _, creates := fake.snapshot(); len(rows) != 0 || creates != 0 {
		t.Fatalf("unexpected archive writes while down: records=%d creates=%d", len(rows), creates)
	}
	// Archive recovery replays the original local evidence, still with one
	// model invocation and no new Issue creation.
	fake.setFail(false)
	if done := DrainPending(context.Background(), cfg, "intake-token"); done != 1 {
		t.Fatalf("drained = %d, want 1", done)
	}
	rows, _, creates := fake.snapshot()
	if len(rows) != 1 || creates != 0 || rows[0].Call == nil || rows[0].Call.Outcome != "ok" || !strings.Contains(rows[0].Call.Output, "唯一一次") {
		t.Fatalf("recovered archive = rows=%d creates=%d %+v", len(rows), creates, rows)
	}
	logs, _ = os.ReadFile(callLog)
	if strings.Count(string(logs), "call") != 1 {
		t.Fatalf("archive recovery launched a model: %q", logs)
	}
}

func TestFinalizeWithFinishingToolCallbacks(t *testing.T) {
	q := dialog.Request{Scope: "callback-scope", Project: "demo", Pending: &dialog.Draft{Version: 2}}
	rc := newRoundCapture(Config{DataDir: t.TempDir()}, "", q, nil)
	c, err := rc.begin("discussion", "input", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.release() })
	handler := observeTools(modeltools.Handler{
		Call: func(_, _ string, _ json.RawMessage) modeltools.Result {
			return modeltools.Reply("callback result", nil)
		},
	}, c)
	result := dialog.Response{Reuse: "42"}
	// The tool endpoint may still be finishing a handler when the round
	// writes its final record. Run the writes concurrently without timing sleeps.
	const callbacks = 24
	for range callbacks {
		done := make(chan struct{})
		go func() {
			handler.Call("1", "cv_create_issue", json.RawMessage(`{}`))
			close(done)
		}()
		rc.finalize(q, result)
		<-done
	}
	rc.finalize(q, result)
	env, err := readSpoolEnvelope(c.dir)
	if err != nil {
		t.Fatal(err)
	}
	call := env.Record.Call
	if call.DraftVersion != 2 || call.Issue != "42" || len(call.Tools) != callbacks {
		t.Fatalf("final archive lost links or tool results: %+v", call)
	}
	for _, tool := range call.Tools {
		if tool.Name != "cv_create_issue" || tool.Input != "{}" || !strings.Contains(tool.Output, "callback result") {
			t.Fatalf("unexpected archived tool call: %+v", tool)
		}
	}
}

func TestOutputPersistFailureRecoversWithoutSecondModel(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-persist", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	callLog := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("CALL_LOG", callLog)
	cfg := Config{Server: srvURL, DataDir: t.TempDir()}
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 90,
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-persist", Seq: 90, Role: "user", Text: "输出持久化失败也要可恢复"}},
	}
	rc := newRoundCapture(cfg, "intake-token", q, intakeapi.NewArchiveClient(srvURL, "intake-token", "archive-token-1"))
	c, err := rc.begin("discussion", "原始输入必须先落盘", "pi", "glm-test")
	if err != nil || c == nil {
		t.Fatalf("begin = %v %v", c, err)
	}
	// The begin-time record already durably holds the raw input.
	if _, err := os.Stat(filepath.Join(c.dir, "record.json")); err != nil {
		t.Fatalf("begin-time record missing: %v", err)
	}
	c.update(func(call *protocol.IntakeCall) {
		call.Output = "模型原始输出"
		call.Outcome = "ok"
	})
	// Simulate a transient write failure on the call directory itself: the
	// full latest record must land in the durable pending sidecar.
	if err := os.Chmod(c.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(c.dir, 0o700) })
	if perr := persistCallRetry(c); perr != nil {
		t.Fatalf("pending fallback persist failed: %v", perr)
	}
	if _, err := os.Stat(pendingEnvelopePath(c.root, c.dir)); err != nil {
		t.Fatalf("pending sidecar missing: %v", err)
	}
	rc.finalize(q, dialog.Response{})
	rc.handoff(context.Background())
	if rows, _, creates := fake.snapshot(); len(rows) != 0 || creates != 0 {
		t.Fatalf("archived before pending recovery: records=%d creates=%d", len(rows), creates)
	}
	// Recovery once the call directory is writable again: the sidecar is
	// merged and archived with the raw output, without any second model run.
	if err := os.Chmod(c.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if done := DrainPending(context.Background(), cfg, "intake-token"); done != 1 {
		t.Fatalf("drained = %d, want 1", done)
	}
	rows, _, creates := fake.snapshot()
	if len(rows) != 1 || creates != 0 {
		t.Fatalf("records=%d creates=%d, want 1/0", len(rows), creates)
	}
	call := rows[0].Call
	if call == nil || call.Outcome != "ok" || call.Output != "模型原始输出" || !strings.Contains(call.Input, "原始输入必须先落盘") {
		t.Fatalf("recovered record = %+v", call)
	}
	if _, err := os.Stat(c.dir); !os.IsNotExist(err) {
		t.Fatalf("spool not removed after confirmed handoff: %v", err)
	}
	if _, err := os.Stat(pendingEnvelopePath(c.root, c.dir)); !os.IsNotExist(err) {
		t.Fatalf("pending sidecar residue after confirmed handoff: %v", err)
	}
	// Not a single model launch happened on this recovery path.
	if _, err := os.Stat(callLog); !os.IsNotExist(err) {
		t.Fatalf("recovery launched a model: %v", err)
	}
}

func TestOutputPersistFailureDuringInvokeRecoversOnDrain(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-invoke-persist", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	callLog := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("CALL_LOG", callLog)
	script := writeFakeCLI(t, "pi", `
echo call >> "$CALL_LOG"
cat >/dev/null
mkdir -p "$PI_CODING_AGENT_DIR/sessions"
printf '%s\n' '{"type":"session","id":"pi-persist"}' > "$PI_CODING_AGENT_DIR/sessions/s.jsonl"
chmod 0500 "$(dirname "$PI_CODING_AGENT_DIR")"
printf '持久化失败也要保留的输出。'`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script, "-p"}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")
	q := dialog.Request{
		Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 50,
		Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-invoke-persist", Seq: 50, Role: "user", Text: "输出持久化失败也要可恢复"}},
	}
	body, _ := json.Marshal(q)
	post := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer intake-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := post(); w.Code != 200 {
		t.Fatalf("status = %d body %s", w.Code, w.Body.String())
	}
	entries := newCallSpool(cfg).entriesDir()
	ents, err := os.ReadDir(entries)
	if err != nil || len(ents) != 1 {
		t.Fatalf("spool entries = %v err=%v", ents, err)
	}
	dir := filepath.Join(entries, ents[0].Name())
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if env, err := readSpoolEnvelope(dir); err != nil || env.Record.Call == nil || env.Record.Call.Output != "" {
		t.Fatalf("primary record unexpectedly updated: %+v err=%v", env, err)
	}
	if _, err := os.Stat(pendingEnvelopePath(newCallSpool(cfg).root, dir)); err != nil {
		t.Fatalf("pending output sidecar missing: %v", err)
	}
	// The model output already returned to the user; retrying the same
	// request must fail closed and never start a second model.
	if w := post(); w.Code != 502 {
		t.Fatalf("retry status = %d, want 502; body %s", w.Code, w.Body.String())
	}
	logs, _ := os.ReadFile(callLog)
	if strings.Count(string(logs), "call") != 1 {
		t.Fatalf("model invoke count = %q", logs)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if done := DrainPending(context.Background(), cfg, "intake-token"); done != 1 {
		t.Fatalf("drained = %d, want 1", done)
	}
	rows, atts, creates := fake.snapshot()
	if len(rows) != 1 || creates != 0 || rows[0].Call == nil {
		t.Fatalf("recovered archive = rows=%d creates=%d %+v", len(rows), creates, rows)
	}
	call := rows[0].Call
	if call.Outcome != "ok" || !strings.Contains(call.Output, "持久化失败也要保留的输出") || call.NativeSession != "pi-persist" {
		t.Fatalf("recovered call = %+v", call)
	}
	if len(call.Native) != 1 {
		t.Fatalf("native session not salvaged after recovery: %+v", call.Native)
	}
	if b, ok := atts[call.Native[0].Digest]; !ok || !strings.Contains(string(b), "pi-persist") {
		t.Fatalf("native attachment missing: ok=%v %q", ok, b)
	}
	logs, _ = os.ReadFile(callLog)
	if strings.Count(string(logs), "call") != 1 {
		t.Fatalf("recovery launched a second model: %q", logs)
	}
}

func TestProductionRunnerRequiresCaptureWhileIndependentEntryRuns(t *testing.T) {
	callLog := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("CALL_LOG", callLog)
	script := writeFakeCLI(t, "pi", `
echo call >> "$CALL_LOG"
cat >/dev/null
printf '独立入口回复。'`)
	prod := &modelRunner{argv: []string{script, "-p"}, timeout: 10 * time.Second, requireEvidence: true}
	if _, err := prod.run(context.Background(), "生产授权会话"); err == nil {
		t.Fatal("production runner ran without evidence capture")
	}
	if _, err := os.Stat(callLog); !os.IsNotExist(err) {
		t.Fatalf("production model launched without capture: %v", err)
	}
	direct := &modelRunner{argv: []string{script, "-p"}, timeout: 10 * time.Second}
	out, err := direct.run(context.Background(), "独立测试入口")
	if err != nil || out.Question != "独立入口回复。" {
		t.Fatalf("independent test entry = %+v err=%v", out, err)
	}
	logs, _ := os.ReadFile(callLog)
	if strings.Count(string(logs), "call") != 1 {
		t.Fatalf("independent test entry invokes = %q", logs)
	}
}
