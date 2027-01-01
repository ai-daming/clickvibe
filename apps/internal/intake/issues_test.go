package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	issueTestToken     = "private-token"
	issueTestDraftBody = "## Problem & Evidence\n- 登录超时\n\n## Goal\n- 修复登录超时"
)

var issueTestDraftJSON = `{"title":"修复登录超时","body":"` + `## Problem & Evidence\n- 登录超时\n\n## Goal\n- 修复登录超时` + `"}`

type issueTestTool struct {
	name string
	args string
}

func issueTestShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func issueTestRPC(t *testing.T, id int, name, args string) string {
	t.Helper()
	var raw json.RawMessage
	if err := json.Unmarshal([]byte(args), &raw); err != nil {
		t.Fatalf("bad tool args %s: %v", args, err)
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": raw},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(payload)
}

func issueTestWriteScript(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// issueTestRecordedToolScript builds a fake model CLI that performs the
// listed tool calls in order, records each raw MCP reply in a temp file, and
// then answers with reply.
func issueTestRecordedToolScript(t *testing.T, calls []issueTestTool, reply string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	var b strings.Builder
	b.WriteString("cat >/dev/null\n")
	for i, c := range calls {
		payload := issueTestRPC(t, i+1, c.name, c.args)
		out := filepath.Join(dir, fmt.Sprintf("%d.json", i+1))
		fmt.Fprintf(&b, "curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s \"$CLICKVIBE_MCP\" > %s || exit 23\n",
			issueTestShellQuote(payload), issueTestShellQuote(out))
	}
	fmt.Fprintf(&b, "printf '%%s' %s\n", issueTestShellQuote(reply))
	script := issueTestWriteScript(t, "model.sh", b.String())
	grantTestOutput(t, script, dir)
	return script, dir
}

// The recorder and prompt dumps must survive per-call cleanup. Grant
// only the fake script access to its own output directory.
func grantTestOutput(t *testing.T, script, dir string) {
	t.Helper()
	original := sandboxModelArgv
	sandboxModelArgv = func(argv []string, callDir, workDir string, writable, readable []string) ([]string, error) {
		if argv[0] == script {
			writable = append(writable, dir)
		}
		return original(argv, callDir, workDir, writable, readable)
	}
	t.Cleanup(func() { sandboxModelArgv = original })

}

func issueTestToolScript(t *testing.T, calls []issueTestTool, reply string) string {
	t.Helper()
	script, _ := issueTestRecordedToolScript(t, calls, reply)
	return script
}

type issueTestCreate struct {
	Project, Title, Body, RequestID string
}

// issueTestBackend is a deterministic /api/v1/intake callback server with a
// per-project issue store, mutable list/sequence failure injection, and a
// create log. It never exposes one project's issue through another project.
type issueTestBackend struct {
	mu           sync.Mutex
	token        string
	projects     []string
	items        map[string][]protocol.Item
	evidence     map[string]map[string]intakeapi.IssueEvidence
	queues       map[string][][]protocol.Item
	failList     bool
	failListFrom map[string]int
	listCalls    map[string]int
	itemCalls    map[string]int
	creates      []issueTestCreate
	nextID       int
	// archive/records support: on-demand recovery reads (#949) served from
	// a fixed oldest-first list, with optional failure injection and a
	// call counter so tests can prove when no read happens.
	records            []protocol.IntakeRecord
	archiveRecordCalls int
	failArchiveRecords bool
	// source/material support: the project snapshot and material reads use
	// the same callback paths the round uses; failures and call counts are
	// injectable so verification and gap guards can be exercised.
	sourceFiles     map[string]string
	failSource      bool
	failSourcePaths map[string]bool
	sourceCalls     map[string]int
	materials       map[string][]byte
	failMaterials   map[string]bool
	materialCalls   int
}

func newIssueTestBackend(t *testing.T, projects ...string) (*issueTestBackend, string) {
	t.Helper()
	if len(projects) == 0 {
		projects = []string{"demo"}
	}
	f := &issueTestBackend{
		token:        issueTestToken,
		projects:     append([]string(nil), projects...),
		items:        map[string][]protocol.Item{},
		evidence:     map[string]map[string]intakeapi.IssueEvidence{},
		queues:       map[string][][]protocol.Item{},
		failListFrom: map[string]int{},
		listCalls:    map[string]int{},
		itemCalls:    map[string]int{},
		sourceCalls:  map[string]int{},
	}
	for _, p := range projects {
		f.items[p] = []protocol.Item{}
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func (f *issueTestBackend) setRecords(records ...protocol.IntakeRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records = append([]protocol.IntakeRecord(nil), records...)
}

func (f *issueTestBackend) setFailArchiveRecords(v bool) {
	f.mu.Lock()
	f.failArchiveRecords = v
	f.mu.Unlock()
}

func (f *issueTestBackend) setSource(files map[string]string) {
	f.mu.Lock()
	f.sourceFiles = map[string]string{}
	for k, v := range files {
		f.sourceFiles[k] = v
	}
	f.mu.Unlock()
}

func (f *issueTestBackend) setFailSource(v bool) {
	f.mu.Lock()
	f.failSource = v
	f.mu.Unlock()
}

func (f *issueTestBackend) setFailSourcePath(path string) {
	f.mu.Lock()
	if f.failSourcePaths == nil {
		f.failSourcePaths = map[string]bool{}
	}
	f.failSourcePaths[path] = true
	f.mu.Unlock()
}

func (f *issueTestBackend) sourceCallsFor(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sourceCalls[op]
}

func (f *issueTestBackend) setMaterials(m map[string][]byte) {
	f.mu.Lock()
	f.materials = map[string][]byte{}
	for k, v := range m {
		f.materials[k] = append([]byte(nil), v...)
	}
	f.mu.Unlock()
}

func (f *issueTestBackend) setFailMaterial(id string) {
	f.mu.Lock()
	if f.failMaterials == nil {
		f.failMaterials = map[string]bool{}
	}
	f.failMaterials[id] = true
	f.mu.Unlock()
}

func (f *issueTestBackend) clearFailMaterial(id string) {
	f.mu.Lock()
	delete(f.failMaterials, id)
	f.mu.Unlock()
}

func (f *issueTestBackend) materialReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.materialCalls
}

// archiveReads returns how many archive/records reads this backend served;
// a plain short-history round must make zero.
func (f *issueTestBackend) archiveReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.archiveRecordCalls
}

func (f *issueTestBackend) setItems(project string, items ...protocol.Item) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items[project] = append([]protocol.Item(nil), items...)
}

// setEvidence attaches the optional #952 delivery/runtime projection to one
// issue read; it mirrors the Server's item sidecar on the same callback path.
func (f *issueTestBackend) setEvidence(project, issue string, ev intakeapi.IssueEvidence) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.evidence[project] == nil {
		f.evidence[project] = map[string]intakeapi.IssueEvidence{}
	}
	f.evidence[project][issue] = ev
}

func (f *issueTestBackend) clearEvidence(project, issue string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.evidence[project], issue)
}

func (f *issueTestBackend) queueItems(project string, sets ...[]protocol.Item) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, set := range sets {
		f.queues[project] = append(f.queues[project], append([]protocol.Item(nil), set...))
	}
}

func (f *issueTestBackend) setFailList(v bool) {
	f.mu.Lock()
	f.failList = v
	f.mu.Unlock()
}

// setFailListFrom makes list calls from call n (1-based) onward fail.
func (f *issueTestBackend) setFailListFrom(project string, n int) {
	f.mu.Lock()
	f.failListFrom[project] = n
	f.mu.Unlock()
}

func (f *issueTestBackend) listCount(project string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls[project]
}

func (f *issueTestBackend) itemCount(project string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.itemCalls[project]
}

func (f *issueTestBackend) createLog() []issueTestCreate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]issueTestCreate(nil), f.creates...)
}

func (f *issueTestBackend) hasProject(project string) bool {
	for _, p := range f.projects {
		if p == project {
			return true
		}
	}
	return false
}

func (f *issueTestBackend) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, intakeapi.Prefix)
	switch rest {
	case "projects":
		f.mu.Lock()
		projects := append([]string(nil), f.projects...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"projects": projects})
	case "items":
		project := r.URL.Query().Get("project")
		f.mu.Lock()
		f.listCalls[project]++
		call := f.listCalls[project]
		fail := f.failList || !f.hasProject(project) || (f.failListFrom[project] > 0 && call >= f.failListFrom[project])
		if fail {
			f.mu.Unlock()
			http.Error(w, "issue list unavailable", http.StatusBadGateway)
			return
		}
		var items []protocol.Item
		if q := f.queues[project]; len(q) > 0 {
			items = append([]protocol.Item(nil), q[0]...)
			if len(q) == 1 {
				f.queues[project] = nil
			} else {
				f.queues[project] = q[1:]
			}
			f.items[project] = append([]protocol.Item(nil), items...)
		} else {
			items = append([]protocol.Item(nil), f.items[project]...)
		}
		f.mu.Unlock()
		if items == nil {
			items = []protocol.Item{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case "item":
		project := r.URL.Query().Get("project")
		id := r.URL.Query().Get("issue")
		f.mu.Lock()
		f.itemCalls[project]++
		var found protocol.Item
		ok := false
		if f.hasProject(project) {
			for _, it := range f.items[project] {
				if it.Issue.ID == id {
					found, ok = it, true
					break
				}
			}
		}
		var ev *intakeapi.IssueEvidence
		if ok {
			if byIssue := f.evidence[project]; byIssue != nil {
				if e, has := byIssue[id]; has {
					copy := e
					ev = &copy
				}
			}
		}
		f.mu.Unlock()
		if !ok {
			http.Error(w, "issue not found in this project", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(struct {
			protocol.Item
			Evidence *intakeapi.IssueEvidence `json:"evidence,omitempty"`
		}{Item: found, Evidence: ev})
	case "create":
		var req struct {
			Project   string `json:"project"`
			Title     string `json:"title"`
			Body      string `json:"body"`
			RequestID string `json:"request_id"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad create request", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		if !f.hasProject(req.Project) || req.RequestID == "" || validateIssueDraft(req.Title, req.Body) != nil {
			f.mu.Unlock()
			http.Error(w, "invalid create", http.StatusBadRequest)
			return
		}
		f.creates = append(f.creates, issueTestCreate{Project: req.Project, Title: req.Title, Body: req.Body, RequestID: req.RequestID})
		f.nextID++
		id := fmt.Sprintf("created-%d", f.nextID)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(protocol.Issue{ID: id, Title: req.Title, Body: req.Body})
	case "source":
		f.mu.Lock()
		f.mu.Unlock()
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Project, Op, Query, Path, Filter string
			Start                            int
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil {
			http.Error(w, "bad source request", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.sourceCalls[in.Op]++
		fail := f.failSource || f.failSourcePaths[in.Path]
		files := make(map[string]string, len(f.sourceFiles))
		for k, v := range f.sourceFiles {
			files[k] = v
		}
		f.mu.Unlock()
		if fail {
			http.Error(w, "source unavailable", http.StatusBadGateway)
			return
		}
		var out string
		switch in.Op {
		case "open":
		case "files":
			var paths []string
			for p := range files {
				if in.Filter == "" || strings.Contains(p, in.Filter) {
					paths = append(paths, p)
				}
			}
			sort.Strings(paths)
			out = strings.Join(paths, "\n")
		case "search":
			var paths []string
			for p := range files {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			var lines []string
			for _, p := range paths {
				for i, line := range strings.Split(files[p], "\n") {
					if strings.Contains(line, in.Query) {
						lines = append(lines, fmt.Sprintf("%s:%d:%s", p, i+1, line))
					}
				}
			}
			out = strings.Join(lines, "\n")
		case "read":
			content, ok := files[in.Path]
			if !ok {
				http.Error(w, "path not in snapshot", http.StatusBadGateway)
				return
			}
			if in.Start > 0 {
				lines := strings.Split(content, "\n")
				if in.Start > len(lines) {
					content = ""
				} else {
					content = strings.Join(lines[in.Start-1:], "\n")
				}
			}
			out = content
		default:
			http.Error(w, "bad source op", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": out})
	case "material":
		id := r.URL.Query().Get("id")
		f.mu.Lock()
		f.materialCalls++
		fail := f.failMaterials[id]
		data, ok := f.materials[id]
		f.mu.Unlock()
		if fail || !ok {
			http.Error(w, "material unavailable", http.StatusBadGateway)
			return
		}
		_, _ = w.Write(data)
	case "archive":
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "{}")
	case "archive/records":
		f.mu.Lock()
		f.archiveRecordCalls++
		fail, all := f.failArchiveRecords, append([]protocol.IntakeRecord(nil), f.records...)
		f.mu.Unlock()
		if fail {
			http.Error(w, "archive unavailable", http.StatusBadGateway)
			return
		}
		kind := r.URL.Query().Get("kind")
		var fromSeq int64
		if v := r.URL.Query().Get("from_seq"); v != "" {
			fromSeq, _ = strconv.ParseInt(v, 10, 64)
		}
		outLimit := 100
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				outLimit = min(n, 500)
			}
		}
		var out []protocol.IntakeRecord
		for _, rec := range all {
			if kind != "" && rec.Kind != kind {
				continue
			}
			if fromSeq > 0 && rec.Seq < fromSeq {
				continue
			}
			out = append(out, rec)
		}
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].Seq != out[j].Seq {
				return out[i].Seq < out[j].Seq
			}
			return out[i].Key < out[j].Key
		})
		if after := r.URL.Query().Get("after"); after != "" {
			idx := -1
			for i := range out {
				if out[i].Key == after {
					idx = i
					break
				}
			}
			if idx >= 0 {
				out = out[idx+1:]
			} else {
				http.Error(w, "bad cursor", http.StatusBadRequest)
				return
			}
		}
		if len(out) > outLimit {
			out = out[:outLimit]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"records": out})
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func issueTestPost(t *testing.T, h http.Handler, token string, q dialog.Request) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Body.Bytes()
}

func issueTestPostOK(t *testing.T, h http.Handler, token string, q dialog.Request) dialog.Response {
	t.Helper()
	code, raw := issueTestPost(t, h, token, q)
	if code != 200 {
		t.Fatalf("discuss status %d body %s", code, raw)
	}
	var resp dialog.Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode response %s: %v", raw, err)
	}
	return resp
}

func issueTestHandler(t *testing.T, server, script string) http.Handler {
	t.Helper()
	return Handler(Config{Server: server, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 10}, issueTestToken)
}

func issueTestRunTurn(t *testing.T, server, script string, q dialog.Request) (dialog.Response, error) {
	t.Helper()
	m := &modelRunner{argv: []string{script}, timeout: 10 * time.Second}
	desk := intakeapi.NewClient(server, issueTestToken, q.Scope)
	return m.turn(context.Background(), desk, q, nil)
}

func issueTestItem(id, title, body string) protocol.Item {
	return protocol.Item{
		Project: "demo",
		Issue:   protocol.Issue{ID: id, Title: title, Body: body},
		Status:  "available",
	}
}

// A discussion unrelated to existing issues must not preload the open-issue
// list: a failing list endpoint cannot end the round or suppress the answer.
func TestPlainDiscussionSurvivesUnavailableIssueList(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setFailList(true)
	const reply = "可以先讨论缓存失效策略，暂时不需要看现有工单。"
	script := issueTestToolScript(t, nil, reply)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-plain", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-plain", Role: "user", Text: "我们讨论一下缓存策略"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Question != reply || resp.Draft != nil || resp.Conflict != "" {
		t.Fatalf("unexpected response %+v", resp)
	}
	if got := backend.listCount("demo"); got != 0 {
		t.Fatalf("plain discussion read the issue list %d times, want 0", got)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("plain discussion wrote issues: %+v", creates)
	}
}

func TestIssuesToolListFailureAndDetail(t *testing.T) {
	t.Run("list failure is a tool error and the round continues", func(t *testing.T) {
		backend, srv := newIssueTestBackend(t, "demo")
		backend.setFailList(true)
		const reply = "工单列表暂时不可用，但需求仍然可以继续讨论。"
		script, outDir := issueTestRecordedToolScript(t, []issueTestTool{{name: "cv_issues", args: `{}`}}, reply)
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: "scope-list-fail", Project: "demo", NextVersion: 1,
			Messages: []dialog.Message{{ID: "m-listf", Role: "user", Text: "看看现有工单"}},
		}
		resp := issueTestPostOK(t, h, issueTestToken, q)
		if resp.Question != reply || resp.Draft != nil || resp.Conflict != "" {
			t.Fatalf("unexpected response %+v", resp)
		}
		if got := backend.listCount("demo"); got != 1 {
			t.Fatalf("cv_issues list calls = %d, want 1", got)
		}
		raw, err := os.ReadFile(filepath.Join(outDir, "1.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"isError":true`) || !strings.Contains(string(raw), "intake: request failed") {
			t.Fatalf("list failure must surface as a tool error, got %s", raw)
		}
		if creates := backend.createLog(); len(creates) != 0 {
			t.Fatalf("failed list must not create: %+v", creates)
		}
	})

	t.Run("cv_issues with an id returns the detail", func(t *testing.T) {
		backend, srv := newIssueTestBackend(t, "demo")
		item := issueTestItem("d7", "已有登录超时", "完整的登录超时背景说明")
		item.Detail = "执行细节可见"
		item.PR = protocol.PR{ID: "pr7", URL: "https://example.test/pr/7", Branch: "feature/login", Head: "abc123def", Base: "000111"}
		backend.setItems("demo", item)
		const reply = "已核对 #d7 的完整内容。"
		script, outDir := issueTestRecordedToolScript(t, []issueTestTool{{name: "cv_issues", args: `{"id":"d7"}`}}, reply)
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: "scope-detail", Project: "demo", NextVersion: 1,
			Messages: []dialog.Message{{ID: "m-detail", Role: "user", Text: "#d7 现在是什么情况？"}},
		}
		resp := issueTestPostOK(t, h, issueTestToken, q)
		if resp.Question != reply || resp.Draft != nil {
			t.Fatalf("unexpected response %+v", resp)
		}
		raw, err := os.ReadFile(filepath.Join(outDir, "1.json"))
		if err != nil {
			t.Fatal(err)
		}
		got := string(raw)
		if strings.Contains(got, `"isError":true`) {
			t.Fatalf("detail read failed: %s", raw)
		}
		for _, want := range []string{"# Issue d7", "已有登录超时", "完整的登录超时背景说明", "待领取 available", "执行细节可见", "https://example.test/pr/7", "abc123def"} {
			if !strings.Contains(got, want) {
				t.Fatalf("detail output missing %q: %s", want, raw)
			}
		}
		if backend.itemCount("demo") != 1 || backend.listCount("demo") != 0 {
			t.Fatalf("detail must use the single-item callback only: items=%d list=%d", backend.itemCount("demo"), backend.listCount("demo"))
		}
		if creates := backend.createLog(); len(creates) != 0 {
			t.Fatalf("detail read must not create: %+v", creates)
		}
	})
}

// The HTTP boundary maps turn failures to 502/error frames (existing behavior),
// while turn() itself marks the blocked submission with PhaseError status 422.
func TestUnpreparedDraftAndCreateAreBlocked(t *testing.T) {
	for _, tc := range []struct {
		name, tool, args string
		start            bool
	}{
		{"draft without prepare", "cv_draft", issueTestDraftJSON, false},
		{"create without prepare", "cv_create_issue", issueTestDraftJSON, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, srv := newIssueTestBackend(t, "demo")
			script := issueTestToolScript(t, []issueTestTool{{name: tc.tool, args: tc.args}}, "已提交。")
			q := dialog.Request{
				Scope: "scope-unprepared", Project: "demo", NextVersion: 1, Start: tc.start,
				Messages: []dialog.Message{{ID: "m-unprepared", Role: "user", Text: "请开始实现"}},
			}
			resp, err := issueTestRunTurn(t, srv, script, q)
			if err == nil {
				t.Fatalf("submission without cv_prepare_issue must be blocked, got %+v", resp)
			}
			var pe *dialog.PhaseError
			if !errors.As(err, &pe) || pe.Status != 422 {
				t.Fatalf("blocked submission must be a 422 phase error, got %v", err)
			}
			if !strings.Contains(err.Error(), "cv_prepare_issue") {
				t.Fatalf("error must name the missing preparation: %v", err)
			}
			if resp.Draft != nil {
				t.Fatalf("blocked submission returned a draft: %+v", resp)
			}
			if creates := backend.createLog(); len(creates) != 0 {
				t.Fatalf("blocked submission wrote an issue: %+v", creates)
			}
		})
	}

	t.Run("previous round preparation does not carry over", func(t *testing.T) {
		backend, srv := newIssueTestBackend(t, "demo")
		prep := issueTestToolScript(t, []issueTestTool{{name: "cv_prepare_issue", args: `{}`}}, "已查看契约，先继续讨论。")
		q1 := dialog.Request{
			Scope: "scope-round-1", Project: "demo", NextVersion: 1,
			Messages: []dialog.Message{{ID: "m-round-1", Role: "user", Text: "先讨论一下"}},
		}
		resp1, err := issueTestRunTurn(t, srv, prep, q1)
		if err != nil || resp1.Question == "" {
			t.Fatalf("first round failed: resp=%+v err=%v", resp1, err)
		}
		create := issueTestToolScript(t, []issueTestTool{{name: "cv_create_issue", args: issueTestDraftJSON}}, "已提交。")
		q2 := dialog.Request{
			Scope: "scope-round-2", Project: "demo", NextVersion: 1, Start: true,
			Messages: []dialog.Message{{ID: "m-round-2", Role: "user", Text: "现在开始实现"}},
		}
		_, err = issueTestRunTurn(t, srv, create, q2)
		var pe *dialog.PhaseError
		if !errors.As(err, &pe) || pe.Status != 422 {
			t.Fatalf("a new round without cv_prepare_issue must be blocked with 422, got %v", err)
		}
		if creates := backend.createLog(); len(creates) != 0 {
			t.Fatalf("stale preparation allowed a write: %+v", creates)
		}
	})
}

// After cv_prepare_issue succeeds, an issue list that is unavailable at the
// submit check must fail the round and never create an issue.
func TestPreparedSubmissionFailsWhenIssueListUnavailable(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setFailListFrom("demo", 2)
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}, "已提交。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-submit-fail", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-submitf", Role: "user", Text: "请直接开始实现"}},
	}
	code, raw := issueTestPost(t, h, issueTestToken, q)
	if code != http.StatusBadGateway {
		t.Fatalf("unavailable submit-time list must fail the round, got status %d body %s", code, raw)
	}
	if got := backend.listCount("demo"); got != 2 {
		t.Fatalf("list calls = %d, want preparation + submit check = 2", got)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("unavailable submit-time list must not write: %+v", creates)
	}
}

// issueTestBranchScript returns a fake model that behaves differently for
// the main discussion round and the duplicate recheck invocation.
func issueTestBranchScript(t *testing.T, discussion, recheck []issueTestTool, discussionReply, recheckReply string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Determine which open issues\"*)\n")
	for i, c := range recheck {
		payload := issueTestRPC(t, i+1, c.name, c.args)
		fmt.Fprintf(&b, "    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n", issueTestShellQuote(payload))
	}
	fmt.Fprintf(&b, "    printf '%%s' %s\n    ;;\n  *)\n", issueTestShellQuote(recheckReply))
	for i, c := range discussion {
		payload := issueTestRPC(t, i+1, c.name, c.args)
		fmt.Fprintf(&b, "    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n", issueTestShellQuote(payload))
	}
	fmt.Fprintf(&b, "    printf '%%s' %s\n    ;;\nesac\n", issueTestShellQuote(discussionReply))
	return issueTestWriteScript(t, "model.sh", b.String())
}

func TestConfirmRechecksNewlyAddedDuplicate(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	// After the draft was taken against an empty open set, a new issue
	// appears before the user confirms.
	discussion := []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: issueTestDraftJSON},
	}
	recheck := []issueTestTool{{name: "cv_recheck_duplicates", args: `{"duplicates":["dup-1"]}`}}
	script := issueTestBranchScript(t, discussion, recheck, "草稿已整理。", "发现重复。")
	h := issueTestHandler(t, srv, script)

	draftResp := issueTestPostOK(t, h, issueTestToken, dialog.Request{
		Scope: "scope-recheck", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-recheck", Role: "user", Text: "先给一个修复登录超时的草稿预览"}},
	})
	if draftResp.Draft == nil || draftResp.Draft.Title != "修复登录超时" {
		t.Fatalf("draft preview missing: %+v", draftResp)
	}
	if len(backend.createLog()) != 0 {
		t.Fatalf("preview must not create: %+v", backend.createLog())
	}
	expiredDigest := draftResp.Draft.IssueDigest
	if expiredDigest == "" {
		t.Fatal("draft must record the issue digest snapshot")
	}

	dup := issueTestItem("dup-1", "登录超时修复", "已存在的登录超时需求")
	backend.setItems("demo", dup)

	// Confirming the stale digest runs a duplicate recheck, finds the new
	// duplicate, and returns Conflict "duplicates" without writing.
	confirmResp := issueTestPostOK(t, h, issueTestToken, dialog.Request{
		Scope: "scope-recheck", Project: "demo", NextVersion: 2, Confirm: true,
		Pending: draftResp.Draft,
	})
	if confirmResp.Conflict != "duplicates" {
		t.Fatalf("expected duplicates conflict, got %+v", confirmResp)
	}
	if confirmResp.Draft == nil || len(confirmResp.Draft.Duplicates) != 1 || confirmResp.Draft.Duplicates[0].ID != "dup-1" {
		t.Fatalf("new duplicate not attached to draft: %+v", confirmResp.Draft)
	}
	if got := confirmResp.Draft.IssueDigest; got != issueDigest([]protocol.Item{dup}) {
		t.Fatalf("updated digest = %q, want current open-set digest", got)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("unacked duplicate must not create: %+v", creates)
	}

	// Acknowledging the identified duplicate allows the same draft to create.
	ackResp := issueTestPostOK(t, h, issueTestToken, dialog.Request{
		Scope: "scope-recheck", Project: "demo", NextVersion: 2, Confirm: true,
		Pending: confirmResp.Draft, Ack: []string{"dup-1"},
	})
	if ackResp.Conflict != "" {
		t.Fatalf("acked duplicate should proceed, got %+v", ackResp)
	}
	creates := backend.createLog()
	if len(creates) != 1 {
		t.Fatalf("create calls = %d, want 1: %+v", len(creates), creates)
	}
	if creates[0].Title != "修复登录超时" || creates[0].RequestID != confirmResp.Draft.RequestID || creates[0].Project != "demo" {
		t.Fatalf("unexpected create %+v", creates[0])
	}
}

func TestConfirmConflictsWhenIssueSetKeepsMoving(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dup1 := issueTestItem("dup-1", "登录超时修复", "第一个重复需求")
	dup2 := issueTestItem("dup-2", "登录超时补充", "复核期间新增的重复需求")
	// First list read for the confirm sees dup1; the read after the recheck
	// sees a second new issue, so the snapshot keeps moving.
	backend.queueItems("demo", []protocol.Item{dup1}, []protocol.Item{dup1, dup2})
	recheck := []issueTestTool{{name: "cv_recheck_duplicates", args: `{"duplicates":["dup-1"]}`}}
	script := issueTestBranchScript(t, nil, recheck, "草稿已整理。", "发现重复。")
	h := issueTestHandler(t, srv, script)
	pending := &dialog.Draft{
		Version: 1, RequestID: "req-moving", Title: "修复登录超时", Body: issueTestDraftBody,
		IssueDigest: issueDigest(nil),
	}
	resp := issueTestPostOK(t, h, issueTestToken, dialog.Request{
		Scope: "scope-moving", Project: "demo", NextVersion: 2, Confirm: true,
		Pending: pending, Ack: []string{"dup-1"},
	})
	if resp.Conflict != "changed" {
		t.Fatalf("moving open set must return changed conflict, got %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("moving open set must not create: %+v", creates)
	}
	if got := backend.listCount("demo"); got != 2 {
		t.Fatalf("list calls = %d, want initial + post-recheck = 2", got)
	}
}

func TestStartRoundCreatesInSameRound(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}, "已按要求提交建单。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-start", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-start", Role: "user", Text: "范围已经清楚，请现在开始实现"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "" {
		t.Fatalf("authorized start round must create without conflict, got %+v", resp)
	}
	creates := backend.createLog()
	if len(creates) != 1 {
		t.Fatalf("create calls = %d, want exactly 1: %+v", len(creates), creates)
	}
	if creates[0].Project != "demo" || creates[0].Title != "修复登录超时" || creates[0].Body != issueTestDraftBody || creates[0].RequestID == "" {
		t.Fatalf("unexpected create %+v", creates[0])
	}
	if resp.Draft == nil || resp.Draft.RequestID != creates[0].RequestID {
		t.Fatalf("created candidate missing or mismatched: %+v", resp.Draft)
	}
}

func issueTestRecheckDuplicatesJSON(duplicates string) string {
	return `{"duplicates":` + duplicates + `}`
}

// A duplicate created after cv_prepare_issue in the same turn must still be
// recognized before an authorized create writes.
func TestSameTurnCreateRechecksDuplicateAddedAfterPrepare(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dup := issueTestItem("dup-1", "登录超时修复", "已存在的登录超时需求")
	// prepare sees no open issues; the submit and stability checks see dup.
	backend.queueItems("demo", []protocol.Item{}, []protocol.Item{dup}, []protocol.Item{dup})
	discussion := []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}
	recheck := []issueTestTool{{name: "cv_recheck_duplicates", args: issueTestRecheckDuplicatesJSON(`["dup-1"]`)}}
	script := issueTestBranchScript(t, discussion, recheck, "已提交。", "发现重复。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-same-turn-create", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-same-turn-create", Role: "user", Text: "请直接开始实现"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "" {
		t.Fatalf("duplicate found during recheck must return a draft preview, got %+v", resp)
	}
	if resp.Draft == nil || len(resp.Draft.Duplicates) != 1 || resp.Draft.Duplicates[0].ID != "dup-1" {
		t.Fatalf("newly added duplicate must attach to the draft: %+v", resp.Draft)
	}
	if resp.Draft.IssueDigest != issueDigest([]protocol.Item{dup}) {
		t.Fatalf("draft digest = %q, want current open-set digest", resp.Draft.IssueDigest)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("newly added duplicate must block create: %+v", creates)
	}
	if got := backend.listCount("demo"); got != 3 {
		t.Fatalf("list calls = %d, want prepare + submit + post-recheck = 3", got)
	}
}

// The same freshness check applies to a draft preview: stale preparation must
// recheck against the live list and expose the new duplicate.
func TestSameTurnDraftRechecksDuplicateAddedAfterPrepare(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dup := issueTestItem("dup-1", "登录超时修复", "已存在的登录超时需求")
	backend.queueItems("demo", []protocol.Item{}, []protocol.Item{dup}, []protocol.Item{dup})
	discussion := []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: issueTestDraftJSON},
	}
	recheck := []issueTestTool{{name: "cv_recheck_duplicates", args: issueTestRecheckDuplicatesJSON(`["dup-1"]`)}}
	script := issueTestBranchScript(t, discussion, recheck, "草稿已整理。", "发现重复。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-same-turn-draft", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-same-turn-draft", Role: "user", Text: "先给一个登录超时的草稿预览"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft == nil || len(resp.Draft.Duplicates) != 1 || resp.Draft.Duplicates[0].ID != "dup-1" {
		t.Fatalf("newly added duplicate must attach to the preview: %+v", resp.Draft)
	}
	if resp.Draft.IssueDigest != issueDigest([]protocol.Item{dup}) {
		t.Fatalf("draft digest = %q, want current open-set digest", resp.Draft.IssueDigest)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("preview must not create: %+v", creates)
	}
	if got := backend.listCount("demo"); got != 3 {
		t.Fatalf("list calls = %d, want prepare + submit + post-recheck = 3", got)
	}
}

func TestSameTurnSubmissionConflictsWhenIssueSetKeepsMoving(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dup1 := issueTestItem("dup-1", "登录超时修复", "第一个重复需求")
	dup2 := issueTestItem("dup-2", "登录超时补充", "复核期间新增的重复需求")
	backend.queueItems("demo", []protocol.Item{}, []protocol.Item{dup1}, []protocol.Item{dup1, dup2})
	discussion := []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}
	recheck := []issueTestTool{{name: "cv_recheck_duplicates", args: issueTestRecheckDuplicatesJSON(`["dup-1"]`)}}
	script := issueTestBranchScript(t, discussion, recheck, "已提交。", "发现重复。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-same-turn-moving", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-same-turn-moving", Role: "user", Text: "请直接开始实现"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "changed" {
		t.Fatalf("moving open set must return changed conflict, got %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("moving open set must not create: %+v", creates)
	}
	if got := backend.listCount("demo"); got != 3 {
		t.Fatalf("list calls = %d, want prepare + submit + post-recheck = 3", got)
	}
}

func TestIssuesReadStaysWithinProject(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo", "other")
	backend.setItems("demo", issueTestItem("demo-7", "本项目工单", "demo-body"))
	backend.setItems("other", protocol.Item{
		Project: "other",
		Issue:   protocol.Issue{ID: "other-9", Title: "其他项目工单", Body: "other-secret-body"},
		Status:  "available",
	})
	const reply = "无法读取其他项目的工单 #other-9。"
	script, outDir := issueTestRecordedToolScript(t, []issueTestTool{{name: "cv_issues", args: `{"id":"other-9"}`}}, reply)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-isolation", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-isolation", Role: "user", Text: "看看 other-9 的内容"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Question != reply || resp.Draft != nil {
		t.Fatalf("unexpected response %+v", resp)
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "1.json"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if !strings.Contains(got, `"isError":true`) {
		t.Fatalf("cross-project id must surface as a tool error: %s", raw)
	}
	for _, leak := range []string{"other-secret-body", "其他项目工单"} {
		if strings.Contains(got, leak) {
			t.Fatalf("cross-project issue leaked %q: %s", leak, raw)
		}
	}
	if backend.itemCount("demo") != 1 || backend.itemCount("other") != 0 {
		t.Fatalf("item reads must stay on the authenticated project: demo=%d other=%d", backend.itemCount("demo"), backend.itemCount("other"))
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("isolation check must not write: %+v", creates)
	}
}
