package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fakeArchiveIntake simulates the Intake process over the real HTTP
// boundaries: it receives the dialog.Request with the durable archive token,
// archives every actual model call and native-session bytes through the
// authenticated intake archive endpoints, and answers with a draft or a
// confirmed creation through the real create callback.
type fakeArchiveIntake struct {
	base     atomic.Value // current Server base URL (changes across restart)
	token    string
	tokenURL string // test-only intake server URL used by the connector config

	mu             sync.Mutex
	discussCalls   int
	confirmCalls   int
	createCalls    int
	lastToken      string
	lastScope      p.IntakeScope
	lastMessageID  string
	lastArchiveSeq int64
	failNext       bool
}

func (f *fakeArchiveIntake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/discuss" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		http.Error(w, "bad token", 401)
		return
	}
	var q dialog.Request
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&q); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	base, _ := f.base.Load().(string)
	if base == "" || q.Scope == "" || q.ArchiveToken == "" || q.IntakeScope == nil || q.ArchiveSeq == 0 {
		http.Error(w, "missing trusted archive context", 400)
		return
	}
	lastText := ""
	if len(q.Messages) > 0 {
		lastText = q.Messages[len(q.Messages)-1].Text
	}
	trigger := q.ArchiveToken
	if len(q.Messages) > 0 && q.Messages[len(q.Messages)-1].ID != "" {
		trigger = q.Messages[len(q.Messages)-1].ID
	}
	f.mu.Lock()
	f.lastToken = q.ArchiveToken
	f.lastScope = *q.IntakeScope
	if len(q.Messages) > 0 {
		f.lastMessageID = q.Messages[len(q.Messages)-1].ID
	}
	f.lastArchiveSeq = q.ArchiveSeq
	f.mu.Unlock()
	client := intakeapi.NewArchiveClient(base, f.token, q.ArchiveToken)
	ctx := r.Context()

	var draftVersion int
	var issueID string
	callKind := "discussion"
	if q.Confirm && q.Pending != nil {
		callKind = "draft_authorize"
		draftVersion = q.Pending.Version
		trigger = fmt.Sprintf("confirm:%s", q.Pending.RequestID)
		f.mu.Lock()
		f.confirmCalls++
		f.mu.Unlock()
		// Real create callback through the Registry.
		creator := intakeapi.NewClient(base, f.token, q.Scope)
		iss, err := creator.Create(ctx, q.Project, q.Pending.Title, q.Pending.Body, q.Pending.RequestID)
		if err != nil {
			http.Error(w, "create failed", 502)
			return
		}
		issueID = iss.ID
		f.mu.Lock()
		f.createCalls++
		f.mu.Unlock()
	} else {
		draftVersion = q.NextVersion
		f.mu.Lock()
		f.discussCalls++
		f.mu.Unlock()
	}
	// Native session evidence: upload original bytes first, then reference
	// its digest in the call record.
	nativeBytes := []byte("native-session-bytes-" + trigger)
	nativeKey := trigger + ":call:01:native:session.jsonl"
	native, err := client.ArchiveAttachment(ctx, nativeKey,
		p.IntakeAttachmentMeta{Name: "session.jsonl", ContentType: "application/jsonl"},
		bytes.NewReader(nativeBytes))
	if err != nil {
		http.Error(w, "native archive failed", 502)
		return
	}
	call := &p.IntakeCall{
		Kind: callKind, Session: "sess-" + trigger, Launch: 1, Attempt: 1,
		CLI: "codex", Model: "test-model", NativeSession: "native-" + trigger,
		Native:   []p.JournalEntry{{Rel: "native/session.jsonl", Digest: native.Digest, Size: native.Size}},
		Input:    "PROMPT:" + lastText,
		Output:   "OUTPUT:" + trigger,
		Tools:    []p.IntakeToolCall{{Name: "cv_files", Input: "filter=*.go", Output: "engine.go"}},
		Material: []p.IntakeMaterial{{Ref: "spec.txt", Version: 1, Digest: strings.Repeat("a", 64)}},
		Decision: "drafted", Outcome: "ok",
		Usage:        p.IntakeUsage{Requests: 1, InputTokens: 11, OutputTokens: 7},
		DraftVersion: draftVersion, Issue: issueID,
	}
	rec := p.IntakeRecord{Scope: *q.IntakeScope, Key: trigger + ":call:01:" + callKind,
		Kind: p.IntakeKindCall, Time: time.Now().UTC().Format(time.RFC3339Nano),
		Seq: q.ArchiveSeq + 1, Call: call}
	if err := client.Archive(ctx, rec); err != nil {
		http.Error(w, "call archive failed", 502)
		return
	}
	// One user message triggers more than one actual model call: archive a
	// second judgment (work-intent authorization) anchored to the same
	// message with the next per-call ordinal.
	if !q.Confirm {
		call2 := &p.IntakeCall{
			Kind: "work_intent", Session: "sess-intent-" + trigger, Launch: 2, Attempt: 1,
			CLI: "codex", Model: "test-model",
			Input: "INTENT:" + lastText, Output: "authorized",
			Decision: "authorize", Outcome: "ok", DraftVersion: draftVersion,
			Usage: p.IntakeUsage{Requests: 1, InputTokens: 3, OutputTokens: 2},
		}
		rec2 := p.IntakeRecord{Scope: *q.IntakeScope, Key: trigger + ":call:02:work_intent",
			Kind: p.IntakeKindCall, Time: time.Now().UTC().Format(time.RFC3339Nano),
			Seq: q.ArchiveSeq + 2, Call: call2}
		if err := client.Archive(ctx, rec2); err != nil {
			http.Error(w, "second call archive failed", 502)
			return
		}
	}
	var resp dialog.Response
	if q.Confirm && q.Pending != nil {
		resp.Draft = q.Pending
	} else if strings.Contains(lastText, "草稿") {
		resp.Draft = &dialog.Draft{
			Version: q.NextVersion, RequestID: fmt.Sprintf("req-%d", q.NextVersion),
			Title: "E2E 草稿标题", Body: "E2E 草稿正文",
			At: time.Date(2026, 2, 1, 0, 0, q.NextVersion, 0, time.UTC),
		}
	} else {
		resp.Question = "请继续说明需求。"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func archiveE2ESetup(t *testing.T, root string, demo p.Project, beta p.Project, fb *fixture, fake *fakeArchiveIntake, token string) (*Server, *httptest.Server) {
	t.Helper()
	fd, err := host.Open(demo, root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(root, []p.Project{demo, beta}, map[string]p.Host{"demo": fd, "beta": fb}, true)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	reg := intakeapi.NewRegistry(token)
	cfg := connector.Config{
		DataDir:  filepath.Join(root, "connector"),
		Token:    token,
		Registry: reg,
		Intake:   connector.Endpoint{URL: fakeServerURL(fake), Timeout: 5},
	}
	ui, err := connector.New(s, cfg)
	if err != nil {
		t.Fatalf("connector.New: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", s.Handler("exec-secret", "admin", "pw", ui, token))
	mux.Handle(intakeapi.Prefix, reg)
	srv := httptest.NewServer(mux)
	fake.base.Store(srv.URL)
	t.Cleanup(srv.Close)
	return s, srv
}

// fakeServerURL is replaced by the fake server's own URL; kept as a helper
// so the connector config is built after the intake server exists.
func fakeServerURL(fake *fakeArchiveIntake) string { return fake.tokenURL }

func TestIntakeArchiveEndToEndWebCallsDecisionsIssueRestart(t *testing.T) {
	t.Parallel()
	const token = "intake-e2e-token"
	fake := &fakeArchiveIntake{token: token}
	fakeSrv := httptest.NewServer(fake)
	defer fakeSrv.Close()
	fake.tokenURL = fakeSrv.URL

	demo, _ := boardRepo(t, "demo")
	gitTest(t, demo.Path, "config", "user.name", "Test")
	gitTest(t, demo.Path, "config", "user.email", "test@example.org")
	beta, fb := boardRepo(t, "beta", "t1")
	root := t.TempDir()
	s, srv := archiveE2ESetup(t, root, demo, beta, fb, fake, token)
	client := srv.Client()

	// 1. Web talk with a real uploaded attachment. The fake Intake archives
	// its actual model call, tool result, material, usage and native bytes.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("payload", `{"project":"demo","text":"请给草稿"}`); err != nil {
		t.Fatal(err)
	}
	part, err := mw.CreateFormFile("files", "spec.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("web-original-bytes"))
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/conversations/talk", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "pw")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("talk request: %v", err)
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("talk: %d %s", res.StatusCode, raw)
	}
	var turn struct {
		ConversationID string `json:"conversation_id"`
		Draft          *struct {
			Version int `json:"version"`
		} `json:"draft"`
	}
	if err := json.Unmarshal(raw, &turn); err != nil {
		t.Fatal(err)
	}
	convID := turn.ConversationID
	if convID == "" || turn.Draft == nil || turn.Draft.Version != 1 {
		t.Fatalf("draft turn: %s", raw)
	}
	// Read the owner archive: original message, draft, call evidence and both
	// the web original and Intake native-session attachment records.
	archiveGet := func(path string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.SetBasicAuth("admin", "pw")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, b
	}
	res, raw = archiveGet("/api/conversations/" + convID + "/archive")
	if res.StatusCode != 200 {
		t.Fatalf("owner archive read: %d %s", res.StatusCode, raw)
	}
	var page struct {
		Records []p.IntakeRecord `json:"records"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	var sawMsg, sawDraft, sawCall, sawWebAtt, sawNative bool
	var call *p.IntakeCall
	webDigest, nativeDigest := "", ""
	for i := range page.Records {
		r := page.Records[i]
		switch r.Kind {
		case p.IntakeKindMessage:
			if r.Message != nil && r.Message.Text == "请给草稿" {
				sawMsg = true
			}
		case p.IntakeKindDraft:
			if r.Draft != nil && r.Draft.Version == 1 && r.Draft.Title == "E2E 草稿标题" {
				sawDraft = true
			}
		case p.IntakeKindCall:
			if r.Call != nil && r.Call.Kind == "discussion" {
				sawCall = true
				call = r.Call
			}
		case p.IntakeKindAttachment:
			if r.Attachment != nil {
				if r.Attachment.Name == "spec.txt" {
					sawWebAtt = true
					webDigest = r.Attachment.Digest
				}
				if r.Attachment.Name == "session.jsonl" {
					sawNative = true
					nativeDigest = r.Attachment.Digest
				}
			}
		}
	}
	if !sawMsg || !sawDraft || !sawCall || !sawWebAtt || !sawNative || call == nil {
		t.Fatalf("e2e archive coverage: msg=%v draft=%v call=%v webAtt=%v native=%v", sawMsg, sawDraft, sawCall, sawWebAtt, sawNative)
	}
	if call.Input != "PROMPT:请给草稿" || call.Output == "" || len(call.Tools) != 1 ||
		len(call.Material) != 1 || len(call.Native) != 1 || call.Usage.InputTokens != 11 ||
		call.DraftVersion != 1 || call.NativeSession == "" {
		t.Fatalf("call evidence incomplete: %+v", call)
	}
	// Both model calls of the one message are present, ordered by per-call
	// ordinal after the trigger message, and separately auditable.
	var sawIntent bool
	for _, r := range page.Records {
		if r.Kind == p.IntakeKindCall && r.Call != nil && r.Call.Kind == "work_intent" {
			sawIntent = r.Call.Input == "INTENT:请给草稿" && r.Call.Decision == "authorize" && r.Call.Outcome == "ok"
		}
	}
	if !sawIntent {
		t.Fatalf("second model call from same message not archived: %+v", page.Records)
	}
	// The call is anchored to the persisted original message ID and archive
	// sequence of the triggering message.
	var triggerMsg *p.IntakeMessage
	for i := range page.Records {
		r := page.Records[i]
		if r.Kind == p.IntakeKindMessage && r.Message != nil && r.Message.Text == "请给草稿" {
			triggerMsg = r.Message
			if !strings.HasPrefix(page.Records[i].Key, convID+"-m") || page.Records[i].Seq == 0 {
				t.Fatalf("message identity/sequence missing: %+v", page.Records[i])
			}
			if call != nil {
				// Calls from this message follow it in ordinal order
				// (message.Seq+1 discussion, message.Seq+2 intent).
				for _, r := range page.Records {
					if r.Kind == p.IntakeKindCall && r.Call != nil {
						want := page.Records[i].Seq + 1
						if r.Call.Kind == "work_intent" {
							want = page.Records[i].Seq + 2
						}
						if r.Call.Kind == "discussion" || r.Call.Kind == "work_intent" {
							if r.Seq != want {
								t.Fatalf("call %s seq %d not ordered from trigger message seq %d", r.Call.Kind, r.Seq, page.Records[i].Seq)
							}
						}
					}
				}
			}
		}
	}
	_ = triggerMsg
	// Attachment bytes are returned through the owner endpoint for both
	// originals, byte-for-byte.
	for digest, want := range map[string]string{webDigest: "web-original-bytes", nativeDigest: "native-session-bytes-" + fake.lastMessageID} {
		res, raw = archiveGet("/api/conversations/" + convID + "/archive/attachments/" + digest)
		if res.StatusCode != 200 || string(raw) != want {
			t.Fatalf("attachment %s: %d %q want %q", digest, res.StatusCode, raw, want)
		}
	}

	// 2. Confirm through the real Web entry: Intake create callback creates
	// the Issue, and both the confirm and create decisions bind to it.
	confirmBody := fmt.Sprintf(`{"conversation_id":%q,"version":1}`, convID)
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/api/conversations/confirm", strings.NewReader(confirmBody))
	req.SetBasicAuth("admin", "pw")
	req.Header.Set("Content-Type", "application/json")
	res, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("confirm: %d %s", res.StatusCode, raw)
	}
	var confResp struct {
		Issue p.Issue `json:"issue"`
	}
	if err := json.Unmarshal(raw, &confResp); err != nil || confResp.Issue.ID == "" {
		t.Fatalf("confirm issue: %v %s", err, raw)
	}
	issueID := confResp.Issue.ID
	stored, err := s.hosts[demo.Name].Get(t.Context(), issueID)
	if err != nil || stored.ID != issueID || hasTemporaryIgnore(stored) {
		t.Fatalf("confirmed Issue was not released: %+v %v", stored, err)
	}
	// A refused confirm is archived separately and does not create an Issue.
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/api/conversations/confirm", strings.NewReader(fmt.Sprintf(`{"conversation_id":%q,"version":99}`, convID)))
	req.SetBasicAuth("admin", "pw")
	req.Header.Set("Content-Type", "application/json")
	res, _ = client.Do(req)
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode == 200 {
		t.Fatal("expired confirm should be refused")
	}
	res, raw = archiveGet("/api/conversations/" + convID + "/archive")
	if res.StatusCode != 200 {
		t.Fatalf("archive after confirm: %d", res.StatusCode)
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	var sawConfirmResult, sawCreateResult, sawRefused, sawConfirmCall bool
	for _, r := range page.Records {
		if r.Kind == p.IntakeKindDecision && r.Decision != nil {
			switch {
			case r.Decision.Action == "confirm" && r.Decision.Outcome == "created" && r.Decision.Issue == issueID:
				sawConfirmResult = true
			case r.Decision.Action == "create" && r.Decision.Outcome == "created" && r.Decision.Issue == issueID:
				sawCreateResult = true
			case r.Decision.Action == "confirm" && r.Decision.Outcome == "rejected":
				sawRefused = true
			}
		}
		if r.Kind == p.IntakeKindCall && r.Call != nil && r.Call.Kind == "draft_authorize" && r.Call.Issue == issueID {
			sawConfirmCall = true
		}
	}
	if !sawConfirmResult || !sawCreateResult || !sawRefused || !sawConfirmCall {
		t.Fatalf("decision/issue links: confirm=%v create=%v refused=%v call=%v",
			sawConfirmResult, sawCreateResult, sawRefused, sawConfirmCall)
	}
	beforeCalls := fake.discussCalls
	beforeConfirmCalls := fake.confirmCalls
	beforeCreateCalls := fake.createCalls
	// Confirming the same version again returns the original Issue and never
	// calls the model or creates another Issue.
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/api/conversations/confirm", strings.NewReader(confirmBody))
	req.SetBasicAuth("admin", "pw")
	req.Header.Set("Content-Type", "application/json")
	res, _ = client.Do(req)
	raw, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(raw), issueID) {
		t.Fatalf("idempotent confirm: %d %s", res.StatusCode, raw)
	}
	if fake.discussCalls != beforeCalls || fake.confirmCalls != beforeConfirmCalls || fake.createCalls != beforeCreateCalls {
		t.Fatalf("idempotent confirm made extra calls: discuss %d->%d confirm %d->%d create %d->%d",
			beforeCalls, fake.discussCalls, beforeConfirmCalls, fake.confirmCalls, beforeCreateCalls, fake.createCalls)
	}

	// 3. Restart Server + Connector on the same data directory: archived
	// originals, call evidence, decisions and attachments remain readable,
	// and pending Intake evidence can still be resent with the persisted
	// durable token (no active round, no new user message).
	fake.mu.Lock()
	savedToken := fake.lastToken
	savedScope := fake.lastScope
	fake.mu.Unlock()
	if savedToken == "" || savedScope.Conversation != convID {
		t.Fatalf("fake intake did not receive trusted archive binding: token=%q scope=%+v", savedToken, savedScope)
	}
	srv.Close()
	s2, srv2 := archiveE2ESetup(t, root, demo, beta, fb, fake, token)
	_ = s2
	client2 := srv2.Client()
	req, _ = http.NewRequest(http.MethodGet, srv2.URL+"/api/conversations/"+convID+"/archive", nil)
	req.SetBasicAuth("admin", "pw")
	res, err = client2.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("archive after restart: %d %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "请给草稿") || !strings.Contains(string(raw), issueID) || !strings.Contains(string(raw), "E2E 草稿正文") {
		t.Fatalf("archive after restart missing originals: %s", raw)
	}
	res, raw = func() (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodGet, srv2.URL+"/api/conversations/"+convID+"/archive/attachments/"+nativeDigest, nil)
		req.SetBasicAuth("admin", "pw")
		res, err := client2.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, b
	}()
	if res.StatusCode != 200 || string(raw) != "native-session-bytes-"+fake.lastMessageID {
		t.Fatalf("native bytes after restart: %d %q", res.StatusCode, raw)
	}
	// Resend pending Intake call evidence after restart with the durable
	// token only (no active callback scope); the Server resolves the token to
	// the original conversation and rejects a mismatched self-reported scope.
	durable := intakeapi.NewArchiveClient(srv2.URL, token, savedToken)
	resend := p.IntakeRecord{
		Scope: savedScope, Key: "restart-pending:call:01:work_intent", Kind: p.IntakeKindCall,
		Seq: 999999, Call: &p.IntakeCall{Kind: "work_intent", Input: "重启补送输入", Output: "授权",
			Decision: "authorized", Outcome: "ok", Usage: p.IntakeUsage{Requests: 1, InputTokens: 1}},
	}
	if err := durable.Archive(context.Background(), resend); err != nil {
		t.Fatalf("restart durable resend: %v", err)
	}
	foreign := savedScope
	foreign.Conversation = "other-conversation"
	if err := durable.Archive(context.Background(), p.IntakeRecord{
		Scope: foreign, Key: "foreign", Kind: p.IntakeKindMessage, Seq: 1,
		Message: &p.IntakeMessage{Direction: "in", Text: "越权正文"},
	}); err == nil {
		t.Fatal("restart durable token must not accept another conversation scope")
	}
	req, _ = http.NewRequest(http.MethodGet, srv2.URL+"/api/conversations/"+convID+"/archive?kind=call", nil)
	req.SetBasicAuth("admin", "pw")
	res, _ = client2.Do(req)
	raw, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(raw), "重启补送输入") {
		t.Fatalf("resent call not readable after restart: %d %s", res.StatusCode, raw)
	}
	// The unrelated conversation never sees the private archive or bytes.
	if rec := getIntakeArchiveStatus(t, srv2, "other-conversation"); rec != http.StatusForbidden {
		t.Fatalf("other conversation archive must 403, got %d", rec)
	}
}

func getIntakeArchiveStatus(t *testing.T, srv *httptest.Server, convID string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/conversations/"+convID+"/archive", nil)
	req.SetBasicAuth("admin", "pw")
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	io.Copy(io.Discard, res.Body)
	return res.StatusCode
}
