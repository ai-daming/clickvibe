package node

// Executable end-to-end regression for #803: the ordinary claim path
// recovers two-way Worker work across Runner machines with an isolated
// Server. A Runner whose own cache is empty (a fresh machine) claims the
// saved development progress through the normal claim endpoint and
// continues what an earlier, now-unreachable Runner left behind — before
// the Lead integrated anything (pre-integration), after a partial
// integration (only slice A adopted), and after a Reviewer startup
// failure (both slices already adopted, review never concluded).
//
// One joined chain per scenario, all on the real production wiring
// (node.Execute → team.Dispatch → team.Run with fixture model scripts):
//
//  1. machine A: two Workers each commit their slice — Worker a commits
//     twice in a row natively (only the latest reachable head may travel)
//     and then runs a failing cv_exec so the failure exit is observed too;
//     Worker b commits through cv_exec and keeps an untracked scratch file
//     that must never enter the saved work. The Lead assigns both and —
//     per scenario — integrates nothing, integrates only a, or integrates
//     both and hits a Reviewer whose model process fails at startup.
//     The interruption point is deterministic: in the before/partial
//     modes the Workers that must be recovered never hand back (a idles
//     out after a failing cv_exec, b idles out with the scratch removed),
//     so the snapshot records their committed heads with handed_back=
//     false and machine B must re-dispatch to verify. In the partial
//     mode a handed back and was integrated (adopted work is taken over
//     directly); in the reviewer-failure mode both handed back.
//  2. machine A is lost: scenarios one and two cancel the Execute context
//     strictly after the Server confirmed the durable boundary (the
//     progress ref holds both committed heads with the exact handback
//     bits, plus the candidate for the partial case), so the kill never
//     races a pending save. The reviewer-failure scenario ends the run by
//     itself with a failed result; the progress ref stays untouched on
//     the Server.
//  3. machine B: a fresh Runner (its own empty runtime root) claims the
//     job through the ordinary claim endpoint, receives the progress
//     block, fetches every object from the isolated Server over the Git
//     endpoint, and the Lead continues per the real semantics: cv_team
//     shows each recovered Worker as adopted (taken over directly) or in
//     need of continuation, the Lead assigns the continuations, waits for
//     their live handback, then integrates. The re-dispatched Workers
//     verify their original commits are ancestors with the exact file
//     contents — nothing is redone and no uncommitted experiment
//     resurfaced.
//  4. formal delivery: the Lead integrates exactly what is still pending,
//     the real review runs, the candidate is bundled and published to the
//     delivery branch, and the Server side shows both original Worker
//     heads as ancestors, each file written exactly once, exactly one
//     adoption per Worker source, and the resume assign events linked to
//     the original machine A sources.
//
// Coverage boundaries, recorded deliberately: upload failures, late
// callbacks after withdrawal and stale writes of an old claim are covered
// by the dedicated progress CAS/redaction and lifecycle suites and are not
// repeated here; heartbeat blocking, reflog tracking and in-flight command
// interruption are non-goals of #803. Machine-specific git failure wording
// is matched on the production host by the dedicated suites.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

const recToken = "recovery-secret-token"

// recFixture is the isolated Server: an ordinary claim endpoint handing
// out queued jobs, the heartbeat/event/result routes, the Git endpoint
// backed by git-http-backend, one bundle route serving both the dev-
// progress compare-and-swap upload and the formal candidate delivery, and
// a permissive answer for reads this fixture does not model.
type recFixture struct {
	t       *testing.T
	repo    string
	branch  string
	base    string
	issue   p.Issue
	srv     *httptest.Server
	backend http.Handler

	mu       sync.Mutex
	jobs     []p.Job
	uploads  []p.ProgressUpload
	upMeta   []p.ProgressCommitMeta // per upload, parsed at receive time
	events   []p.Event
	results  []p.Result
	onUpload func(up p.ProgressUpload, data []byte) (int, string, bool)
}

func newRecFixture(t *testing.T, repo, branch, base string) *recFixture {
	t.Helper()
	f := &recFixture{t: t, repo: repo, branch: branch, base: base}
	gitPath := strings.TrimSpace(gitRun(t, repo, "--exec-path"))
	f.backend = &cgi.Handler{
		Path: filepath.Join(gitPath, "git-http-backend"),
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Dir(repo),
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=uploadpack.allowAnySHA1InWant",
			"GIT_CONFIG_VALUE_0=true",
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *recFixture) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+recToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/api/v1/exec/" + p.ClaimWork:
		f.mu.Lock()
		if len(f.jobs) == 0 {
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		job := f.jobs[0]
		f.jobs = f.jobs[1:]
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(job)
		return
	case "/api/v1/exec/tick":
		w.WriteHeader(http.StatusOK)
		return
	case "/api/v1/exec/event":
		var e p.Event
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&e); err != nil {
			http.Error(w, "bad event", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		if len(f.events) < 20000 {
			f.events = append(f.events, e)
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	case "/api/v1/exec/result":
		var res p.Result
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&res); err != nil {
			http.Error(w, "bad result", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.results = append(f.results, res)
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	case "/api/v1/exec/base":
		_ = json.NewEncoder(w).Encode(f.base)
		return
	case "/api/v1/exec/issue":
		// The review gate re-reads the issue to bind the review to the
		// version it saw; serve the claimed issue.
		_ = json.NewEncoder(w).Encode(f.issue)
		return
	case "/api/v1/exec/" + p.ExecBundlePath:
		f.handleBundle(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/exec/git/") {
		r.URL.Path = "/" + filepath.Base(f.repo) + strings.TrimPrefix(r.URL.Path, "/api/v1/exec/git")
		f.backend.ServeHTTP(w, r)
		return
	}
	// Reads this fixture does not model (feedback, comments, reviews, …)
	// answer with JSON null, which decodes into any target.
	_, _ = w.Write([]byte("null"))
}

func (f *recFixture) handleBundle(w http.ResponseWriter, r *http.Request) {
	reader, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "invalid multipart", http.StatusBadRequest)
		return
	}
	first, err := reader.NextPart()
	if err != nil {
		http.Error(w, "missing meta part", http.StatusBadRequest)
		return
	}
	meta, err := io.ReadAll(io.LimitReader(first, p.MaxGitResultBytes))
	if err != nil {
		http.Error(w, "unreadable meta", http.StatusBadRequest)
		return
	}
	second, err := reader.NextPart()
	if err != nil || second.FormName() != "bundle" {
		http.Error(w, "missing bundle part", http.StatusBadRequest)
		return
	}
	data, err := io.ReadAll(io.LimitReader(second, p.MaxGitBundleBytes+1))
	if err != nil || len(data) > p.MaxGitBundleBytes {
		http.Error(w, "invalid bundle", http.StatusRequestEntityTooLarge)
		return
	}
	if _, err := reader.NextPart(); err != io.EOF {
		http.Error(w, "trailing parts", http.StatusBadRequest)
		return
	}
	switch first.FormName() {
	case p.ExecBundleProgressPart:
		var up p.ProgressUpload
		if err := json.Unmarshal(meta, &up); err != nil {
			http.Error(w, "invalid progress upload", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		hook := f.onUpload
		f.mu.Unlock()
		if hook != nil {
			status, body, handled := hook(up, data)
			if handled {
				if status == http.StatusOK {
					w.WriteHeader(http.StatusOK)
				} else {
					http.Error(w, body, status)
				}
				return
			}
		}
		if status, body := f.applyProgress(up, data); status != http.StatusOK {
			http.Error(w, body, status)
			return
		}
		if recMeta, ok := recMetaAt(f.t, f.repo, up.Progress.Version); ok {
			f.mu.Lock()
			f.uploads = append(f.uploads, up)
			f.upMeta = append(f.upMeta, recMeta)
			f.mu.Unlock()
		} else {
			f.t.Logf("progress version %s unreadable after upload", up.Progress.Version)
		}
		w.WriteHeader(http.StatusOK)
		return
	case "result":
		var res p.Result
		if err := json.Unmarshal(meta, &res); err != nil {
			http.Error(w, "invalid result meta", http.StatusBadRequest)
			return
		}
		if _, err := runGitOut(f.repo, "bundle", "unbundle", f.stage(data)); err != nil {
			f.t.Logf("delivery unbundle failed: %v", err)
			http.Error(w, "bundle prerequisites or objects invalid", http.StatusUnprocessableEntity)
			return
		}
		if _, err := runGitOut(f.repo, "update-ref", "refs/heads/"+f.branch, res.Head); err != nil {
			http.Error(w, "publish delivery branch failed", http.StatusInternalServerError)
			return
		}
		f.mu.Lock()
		f.results = append(f.results, res)
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Error(w, "unknown bundle kind", http.StatusBadRequest)
}

// stage parks the uploaded bundle bytes at a stable path for the git call.
func (f *recFixture) stage(data []byte) string {
	f.t.Helper()
	path := filepath.Join(f.t.TempDir(), "upload.bundle")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		f.t.Fatalf("stage bundle: %v", err)
	}
	return path
}

func (f *recFixture) enqueue(job p.Job) {
	f.mu.Lock()
	f.jobs = append(f.jobs, job)
	f.mu.Unlock()
}

func (f *recFixture) uploadsSnapshot() []p.ProgressUpload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]p.ProgressUpload(nil), f.uploads...)
}

func (f *recFixture) metasSnapshot() []p.ProgressCommitMeta {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]p.ProgressCommitMeta(nil), f.upMeta...)
}

func (f *recFixture) eventsSnapshot() []p.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]p.Event(nil), f.events...)
}

func (f *recFixture) resultsSnapshot() []p.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]p.Result(nil), f.results...)
}

// applyProgress mirrors the Server's dev-progress CAS: namespace, validity,
// one head equal to the uploaded version, unbundle, then compare-and-swap
// on the progress ref.
func (f *recFixture) applyProgress(up p.ProgressUpload, data []byte) (int, string) {
	if !strings.HasPrefix(up.Progress.Ref, p.ProgressRefNamespace) {
		return http.StatusUnprocessableEntity, "progress ref outside namespace"
	}
	if err := up.Progress.Valid(); err != nil {
		return http.StatusUnprocessableEntity, err.Error()
	}
	path := f.stage(data)
	heads, err := runGitOut(f.repo, "bundle", "list-heads", path)
	if err != nil {
		return http.StatusUnprocessableEntity, "invalid bundle"
	}
	fields := strings.Fields(strings.TrimSpace(heads))
	if len(fields) != 2 || fields[0] != up.Progress.Version {
		return http.StatusUnprocessableEntity, "bundle head must be the uploaded version"
	}
	if _, err := runGitOut(f.repo, "bundle", "unbundle", path); err != nil {
		return http.StatusUnprocessableEntity, "bundle prerequisites or objects invalid"
	}
	current, _ := runGitOut(f.repo, "for-each-ref", "--format=%(objectname)", up.Progress.Ref)
	current = strings.TrimSpace(current)
	expect := up.Progress.Expect
	if expect == "" {
		if current != "" {
			return http.StatusPreconditionFailed, "progress ref already exists"
		}
		if _, err := runGitOut(f.repo, "update-ref", up.Progress.Ref, up.Progress.Version); err != nil {
			return http.StatusInternalServerError, "create progress ref"
		}
		return http.StatusOK, ""
	}
	if current != expect {
		return http.StatusPreconditionFailed, "progress ref moved"
	}
	if _, err := runGitOut(f.repo, "update-ref", up.Progress.Ref, up.Progress.Version, expect); err != nil {
		return http.StatusPreconditionFailed, "progress compare-and-swap failed"
	}
	return http.StatusOK, ""
}

func recMetaAt(t *testing.T, repo, version string) (p.ProgressCommitMeta, bool) {
	t.Helper()
	out, err := runGitOut(repo, "show", "-s", "--format=%B", version)
	if err != nil {
		return p.ProgressCommitMeta{}, false
	}
	meta, ok := p.ParseProgressCommitMessage(strings.TrimSpace(out))
	return meta, ok
}

// recRefState reads the current Server-side progress ref and its metadata.
func recRefState(t *testing.T, repo, issueID string) (string, p.ProgressCommitMeta, bool) {
	t.Helper()
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		t.Fatal(err)
	}
	version := progressRefValue(t, repo, ref)
	if version == "" {
		return ref, p.ProgressCommitMeta{}, false
	}
	meta, ok := recMetaAt(t, repo, version)
	return ref, meta, ok
}

// writeRecScript installs one fixture model script that reads its identity
// from the prompt's first line and its scripted tool calls from per-turn
// lines, exactly like the team suite's fixture models. Once the scripted
// actions are exhausted the script fails fast (exit 20) instead of
// returning empty replies — an idle model must never spin the team run.
// The post hook still runs first, so a deliberate park can hold the turn.
func writeRecScript(t *testing.T, bin, name, pre, post string, lines []string) []string {
	t.Helper()
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(bin, name+".lines")
	if err := os.WriteFile(data, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || exit 21
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
q=$n
# every call carries a unique request id and fails fast on a tool error
mcp() { q=$((q+1)); curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$q,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$d.out-$id-$n.json" || exit 23; grep -q '"isError":true' "$d.out-$id-$n.json" && { echo "tool error: $1" >&2; cat "$d.out-$id-$n.json" >&2; exit 26; }; return 0; }
%s
params=$(sed -n "${n}p" %q)
if [ -n "$params" ]; then mcp "$params"; fi
%s
[ -n "$params" ] || { echo "scripted actions exhausted" >&2; exit 20; }
`, data, pre, data, post)
	path := filepath.Join(bin, name)
	if err := os.WriteFile(path, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

const recAssign = `{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"Implement slice A"},{"id":"b","task":"Implement slice B"}]}}`

func TestE2EWorkerProgressCrossRunnerRecovery(t *testing.T) {
	// The two #825 modes reproduce #805: both Workers have handed back and
	// the Server confirmed the progress, then the Lead's real model process
	// exits after a nonfatal system-skill permission warning. The routing
	// timeout must end the run as an automatic wait (no human answer) that
	// a second Runner recovers through the ordinary claim; a real
	// permission denial must instead fail the run without ever waiting.
	for _, mode := range []string{"before integration", "partial integration", "reviewer startup failure", "lead routing timeout", "lead permission denial"} {
		t.Run(mode, func(t *testing.T) {
			runRecRecovery(t, mode)
		})
	}
}

func runRecRecovery(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	root := t.TempDir()
	repo := initGitRepo(t, root)
	base := headSHAOf(t, repo)
	branch := "clickvibe/recovery-j803"
	issue := p.Issue{ID: "803", Title: "cross runner recovery", Body: "resume both slices on an empty machine"}
	digest := p.Digest(issue)
	claimA, claimB := strings.Repeat("aa", 24), strings.Repeat("bb", 24)
	f := newRecFixture(t, repo, branch, base)
	f.issue = issue
	// Both Runs need to write fixture counters and observations from inside
	// the filesystem sandbox. Give them a test-owned writable directory via
	// GOCACHE, including on CI where the Go tool's default cache is not
	// exported to the test process.
	bin := t.TempDir()
	t.Setenv("GOCACHE", bin)

	// ---- machine A fixture model: the shared worker script dispatches on
	// the member id. The interruption point is the scenario itself: in the
	// before/partial modes the recovered Workers never hand back, so the
	// model script has no cv_done for them and they idle out after their
	// last tool call — a worker that stops without a reply records a
	// failure result but never a handback. a: two consecutive native
	// commits (only the latest reachable head may travel) then a failing
	// cv_exec so the failure exit is observed too; b: one cv_exec commit
	// and an untracked scratch file that must never enter the saved work,
	// removed before the script ends. In the partial mode a formally hands
	// back (the Lead integrates handed-back work only); in the
	// reviewer-failure mode both do. ----
	handBack := map[string]bool{"a": false, "b": false}
	switch mode {
	case "partial integration":
		handBack["a"] = true
	case "reviewer startup failure", "lead routing timeout", "lead permission denial":
		handBack["a"], handBack["b"] = true, true
	}
	aHand, bHand := "exit 0", "exit 0"
	if handBack["a"] {
		aHand = `mcp '{"name":"cv_done","arguments":{"summary":"A landed two commits"}}'`
	}
	if handBack["b"] {
		bHand = `mcp '{"name":"cv_done","arguments":{"summary":"B landed"}}'`
	}
	workerScript := fmt.Sprintf(`#!/bin/sh
bin=%q
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
# the turn counter is per member: both ids run this one script
d=$bin/worker.lines-$id
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || exit 21
q=$n
# every call carries a unique request id and fails fast on a tool error;
# raw() is for the one scripted call whose failure exit is the test point
mcp() { q=$((q+1)); curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$q,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$d.out-$id-$n.json" || exit 23; grep -q '"isError":true' "$d.out-$id-$n.json" && { echo "tool error: $1" >&2; cat "$d.out-$id-$n.json" >&2; exit 26; }; return 0; }
raw() { q=$((q+1)); curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$q,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$d.out-$id-$n.json" || exit 23; }
case "$id-$n" in
a-1)
  echo from-A > a.txt
  git add a.txt && git commit -qm a1 || exit 25
  printf 'more\n' >> a.txt
  git commit -qam a2 || exit 25
  git rev-parse HEAD > %s || exit 25
  raw '{"name":"cv_exec","arguments":{"command":"test -f a-never-here"}}'
  ;;
a-2)
  mcp '{"name":"cv_exec","arguments":{"command":"git rev-parse HEAD"}}'
  ;;
a-3)
  %s
  ;;
b-1)
  mcp '{"name":"cv_exec","arguments":{"command":"echo from-B > b.txt && git add b.txt && git commit -qm b1 && git rev-parse HEAD > %s"}}'
  ;;
b-2)
  # the untracked experiment must exist across a tool return while the
  # incremental sync observes, yet never reach the formal handback
  echo scratch > scratch.txt
  mcp '{"name":"cv_exec","arguments":{"command":"test -f scratch.txt"}}'
  ;;
b-3)
  rm scratch.txt
  %s
  ;;
*) exit 0 ;;
esac
`, bin, filepath.Join(bin, "a.head"), aHand, filepath.Join(bin, "b.head"), bHand)
	if err := os.WriteFile(filepath.Join(bin, "worker-a"), []byte(workerScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// The machine A Lead assigns both slices and — per scenario — parks
	// after integrating what has been handed back. Integration waits until
	// the member's round is fully finished (cv_team reports idle), because
	// a handback becomes an integrable result only when the worker session
	// has closed. Every scripted lead run is bounded and stops deliberately
	// if the test has not cancelled it by then.
	leadALines := []string{recAssign}
	// before: park after the assign; partial: park after integrating a;
	// reviewer-failure: no park — the failed review must conclude the run
	// by itself, and if the lead is ever prompted again the exhausted
	// script fails fast instead.
	leadAParkFrom := 99
	leadAPre := `
park() { i=0; while [ $i -lt 2400 ]; do sleep 0.05; i=$((i+1)); done; exit 24; }
wait_idle() { i=0; while [ $i -lt 2400 ]; do mcp "{\"name\":\"cv_team\",\"arguments\":{\"member\":\"$1\"}}" "$d.out-$id-$n.json" || exit 23; grep -q ', idle)' "$d.out-$id-$n.json" && return 0; i=$((i+1)); sleep 0.05; done; exit 28; }
case "$n" in
`
	switch mode {
	case "partial integration":
		leadALines = append(leadALines, `{"name":"cv_integrate","arguments":{"integrate":["a"]}}`)
		leadAPre += "2) wait_idle a ;;\n"
		leadAParkFrom = 3
	case "reviewer startup failure":
		leadALines = append(leadALines,
			`{"name":"cv_integrate","arguments":{}}`,
			`{"name":"cv_review","arguments":{}}`)
		leadAPre += "2) wait_idle a; wait_idle b ;;\n"
	}
	leadAPre += "esac\n"
	leadA := writeRecScript(t, bin, "lead-a", leadAPre,
		fmt.Sprintf(`if [ "$n" -ge %d ]; then park; fi`, leadAParkFrom), leadALines)
	if mode == "lead routing timeout" || mode == "lead permission denial" {
		// The Lead is a Codex CLI: the production launch passes the MCP
		// endpoint through `-c mcp_servers.clickvibe.url=…` argv config
		// (not CLICKVIBE_MCP), and the terminal turn is the model process
		// exit itself — first the nonfatal system-skill permission warning,
		// then the error. The codex argv is what makes the exit evidence be
		// judged by the Codex selection rules, exactly like production.
		leadA = writeRecCodexLead(t, bin, recLeadCause(mode))
	}

	revScript := filepath.Join(bin, "reviewer-a")
	if err := os.WriteFile(revScript, []byte("#!/bin/sh\nexit 15\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	modelsA := p.Models{
		Lead: leadA, Worker: []string{filepath.Join(bin, "worker-a")},
		Reviewer: []string{revScript}, MaxWorkers: 2, TimeoutSeconds: 150,
		// workers may only use cv_exec when their command opts into the shell
		ShellFallback: []string{filepath.Join(bin, "worker-a")},
	}
	jobBase := p.Job{
		Project: p.Project{Name: "recovery", Kind: "local", Path: repo, Base: "main",
			Checks: [][]string{{"sh", "-c", "test -f a.txt && test -f b.txt"}}},
		Issue: issue, Branch: branch, Base: base, Digest: digest,
		ProgressFormat: p.ProgressFormatV2,
	}
	jobA := jobBase
	jobA.Claim = claimA
	f.enqueue(jobA)

	// machine A claims through the ordinary claim endpoint
	claimClient := NewClient(f.srv.URL, recToken, "", filepath.Join(root, "claimer"))
	got, err := claimClient.Claim(ctx, p.ClaimWork, true)
	if err != nil || got.Claim != claimA {
		t.Fatalf("ordinary claim: %v %+v", err, got)
	}

	runtimeA, runtimeB := filepath.Join(root, "runner-a"), filepath.Join(root, "runner-b")
	if err := os.MkdirAll(runtimeA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runtimeB, 0o700); err != nil {
		t.Fatal(err)
	}
	ctxA, cancelA := context.WithCancel(ctx)
	var errA error
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		errA = Execute(ctxA, Config{Server: f.srv.URL, Runtime: runtimeA, Models: modelsA},
			recToken, got, team.Dispatch)
	}()
	// Cancel and join machine A before cleaning up its temporary files,
	// including when an assertion fails while the Lead is parked.
	teardownA := sync.OnceFunc(func() {
		cancelA()
		select {
		case <-doneA:
		case <-time.After(30 * time.Second):
			t.Fatal("machine A did not stop after cancellation")
		}
	})
	defer teardownA()

	// ---- the durable boundary: the Server holds the committed work at a
	// deterministic interruption point. The snapshot must record exactly
	// the handback bits the scenario prescribes: in the before/partial
	// modes the recovered Workers stay un-handed-back (machine B must
	// re-dispatch and verify), while handed-back-and-integrated work is
	// already in the candidate. ----
	wantHandedBack := map[string]bool{"a": false, "b": false}
	switch mode {
	case "partial integration":
		wantHandedBack["a"] = true
	case "reviewer startup failure", "lead routing timeout", "lead permission denial":
		wantHandedBack["a"], wantHandedBack["b"] = true, true
	}
	handbackOf := func(meta p.ProgressCommitMeta) map[string]bool {
		out := map[string]bool{}
		for _, w := range meta.Workers {
			out[w.Member] = w.HandedBack
		}
		return out
	}
	uploadsBeforeA := 0
	if mode == "lead routing timeout" || mode == "lead permission denial" {
		select {
		case <-doneA:
			// The integrated candidate and both handbacks stay saved: the
			// failure happened after the durable boundary, never across it.
			refDeadline := time.Now().Add(30 * time.Second)
			for {
				_, meta, ok := recRefState(t, repo, issue.ID)
				hb := handbackOf(meta)
				bound := ok && meta.Candidate != ""
				for m, want := range wantHandedBack {
					if hb[m] != want {
						bound = false
					}
				}
				if bound {
					break
				}
				if time.Now().After(refDeadline) {
					t.Logf("machine A ended with: %v", errA)
					for _, res := range f.resultsSnapshot() {
						t.Logf("result %s head=%s summary=%.300s", res.Status, res.Head, res.Summary)
					}
					for _, e := range f.eventsSnapshot() {
						t.Logf("event %s to=%s agent=%s text=%.200s", e.Kind, e.To, e.Agent, e.Text)
					}
					t.Fatalf("the saved progress never recorded both handbacks and the integrated candidate: ok=%v meta=%+v", ok, meta)
				}
				time.Sleep(100 * time.Millisecond)
			}
			if mode == "lead routing timeout" {
				// The routing timeout is transient after the #806 evidence
				// selection: the run ends as an automatic wait — never as a
				// failure — and the summary carries the concrete cause while
				// stating plainly that unconfirmed in-flight work is not
				// claimed as recovered.
				if errA != nil {
					t.Fatalf("the routing timeout must end as an automatic wait, got error: %v", errA)
				}
				waits := 0
				for _, res := range f.resultsSnapshot() {
					if res.Status == "failed" {
						t.Fatalf("the routing timeout must not end the run as a failure: %+v", res)
					}
					if res.Status != "wait" {
						continue
					}
					waits++
					for _, want := range []string{
						"模型服务暂时不可用", "无需人工介入",
						"workspace routing discovery timed out",
						"尚未记录的进行中工作不会保留",
					} {
						if !strings.Contains(res.Summary, want) {
							t.Fatalf("the wait summary must tell the truth about the cause and the unconfirmed boundary, missing %q: %+.200s", want, res.Summary)
						}
					}
					// RetryAt stays zero when the CLI named no reset time: the
					// Server then applies its own backoff plan, so the absence
					// of an explicit retry instant never blocks the wait.
					if !res.RetryAt.IsZero() && res.RetryAt.Before(time.Now().Add(-24*time.Hour)) {
						t.Fatalf("the automatic wait retry time is in the past: %v", res.RetryAt)
					}
				}
				if waits != 1 {
					t.Fatalf("exactly one automatic wait result expected, got %d: %+v", waits, f.resultsSnapshot())
				}
			} else {
				// A real permission refusal is deterministic: it must fail the
				// run instead of arming an automatic wait, even with the same
				// nonfatal skill warning in front of it.
				if errA == nil {
					t.Fatal("a real permission denial must fail the run, not end as an automatic wait")
				}
				failed, waited := false, false
				for _, res := range f.resultsSnapshot() {
					if res.Status == "wait" {
						waited = true
					}
					if res.Status == "failed" {
						failed = true
						if !strings.Contains(res.Summary, "permission denied") {
							t.Fatalf("the failure summary must keep the real refusal: %+.200s", res.Summary)
						}
					}
				}
				if !failed || waited {
					t.Fatalf("a real permission denial must record exactly a failed result: failed=%v wait=%v %+v", failed, waited, f.resultsSnapshot())
				}
			}
		case <-time.After(150 * time.Second):
			for _, e := range f.eventsSnapshot() {
				t.Logf("event %s to=%s agent=%s text=%.160s", e.Kind, e.To, e.Agent, e.Text)
			}
			for _, res := range f.resultsSnapshot() {
				t.Logf("result %s head=%s summary=%.200s", res.Status, res.Head, res.Summary)
			}
			t.Fatalf("machine A did not conclude after the lead model exit (%s)", mode)
		}
		uploadsBeforeA = len(f.uploadsSnapshot())
	} else if mode != "reviewer startup failure" {
		waitFor(t, 120*time.Second, "the incremental Worker sync to publish both committed heads with the scripted handback bits", func() error {
			select {
			case <-doneA:
				t.Fatalf("machine A stopped before reaching the saved progress boundary: %v", errA)
			default:
			}
			_, meta, ok := recRefState(t, repo, issue.ID)
			if !ok {
				return fmt.Errorf("no progress ref yet")
			}
			if mode == "partial integration" && meta.Candidate == "" {
				return fmt.Errorf("candidate not integrated yet")
			}
			hb := handbackOf(meta)
			for m, want := range wantHandedBack {
				if seen, recorded := hb[m]; !recorded || seen != want {
					return fmt.Errorf("worker %s handback %v (want %v): %v", m, seen, want, hb)
				}
			}
			return nil
		})
		uploadsBeforeA = len(f.uploadsSnapshot())
		// Interrupt machine A after the Server has saved the progress.
		// Cancellation stops the parked Lead and joins Execute before the
		// test discards A's runtime.
		teardownA()
		if !errors.Is(errA, context.Canceled) {
			t.Fatalf("machine A ended with %v, want the cancellation", errA)
		}
	} else {
		select {
		case <-doneA:
			t.Logf("machine A ended with: %v", errA)
			if errA == nil {
				t.Fatal("machine A must fail after the reviewer startup failure")
			}
			// The failed result must be the review failing, not the Lead's
			// scripted run ending or some other phase: the reviewer model
			// process must be the thing that died at startup.
			if !strings.Contains(errA.Error(), "review phase") || !strings.Contains(errA.Error(), "exit status 15") {
				t.Fatalf("machine A must fail in the review phase with the reviewer's exit status, got: %v", errA)
			}
			failed := false
			for _, res := range f.resultsSnapshot() {
				if res.Status == "failed" {
					failed = true
				}
			}
			if !failed {
				for _, e := range f.eventsSnapshot() {
					t.Logf("event %s to=%s agent=%s text=%.140s", e.Kind, e.To, e.Agent, e.Text)
				}
				t.Fatalf("the reviewer startup failure must report a failed result: %+v", f.resultsSnapshot())
			}
			if _, meta, ok := recRefState(t, repo, issue.ID); !ok || meta.Candidate == "" {
				for _, e := range f.eventsSnapshot() {
					t.Logf("event %s to=%s agent=%s text=%.140s", e.Kind, e.To, e.Agent, e.Text)
				}
				t.Fatalf("the adopted candidate must stay saved after the failed review: ok=%v", ok)
			}
		case <-time.After(150 * time.Second):
			for _, e := range f.eventsSnapshot() {
				t.Logf("event %s to=%s agent=%s text=%.160s", e.Kind, e.To, e.Agent, e.Text)
			}
			for _, res := range f.resultsSnapshot() {
				t.Logf("result %s head=%s summary=%.200s", res.Status, res.Head, res.Summary)
			}
			t.Fatal("machine A did not conclude after the reviewer startup failure")
		}
		uploadsBeforeA = len(f.uploadsSnapshot())
	}
	// Both Workers recorded their committed heads on machine A by now, in
	// every scenario.
	aHead := strings.TrimSpace(readRec(t, filepath.Join(bin, "a.head")))
	bHead := strings.TrimSpace(readRec(t, filepath.Join(bin, "b.head")))

	// ---- machine A upload facts: strictly serial compare-and-swap, and
	// only each Worker's latest reachable head travels ----
	uploads := f.uploadsSnapshot()
	metas := f.metasSnapshot()
	if len(uploads) != len(metas) || len(uploads) < uploadsBeforeA {
		t.Fatalf("upload records incomplete: %d uploads, %d metas", len(uploads), len(metas))
	}
	seen := map[string]bool{}
	for i, up := range uploads {
		if seen[up.Progress.Version] {
			t.Fatalf("progress version %s uploaded twice", up.Progress.Version)
		}
		seen[up.Progress.Version] = true
		want := ""
		if i > 0 {
			want = uploads[i-1].Progress.Version
		}
		if up.Progress.Expect != want {
			t.Fatalf("upload %d broke the serial CAS chain: expect %q, want %q", i, up.Progress.Expect, want)
		}
	}
	aHeads, bHeads := map[string]bool{}, map[string]bool{}
	for _, meta := range metas[:uploadsBeforeA] {
		for _, w := range meta.Workers {
			if w.Member == "a" {
				aHeads[w.Head] = true
			}
			if w.Member == "b" {
				bHeads[w.Head] = true
			}
		}
	}
	if !aHeads[aHead] {
		for _, e := range f.eventsSnapshot() {
			t.Logf("event %s to=%s agent=%s text=%.140s", e.Kind, e.To, e.Agent, e.Text)
		}
		t.Fatalf("machine A never uploaded worker a's latest committed head %s: %v", aHead, aHeads)
	}
	for h := range aHeads {
		if h != aHead {
			t.Fatalf("worker a's intermediate commit %s must collapse into the latest head %s", h, aHead)
		}
	}
	if !bHeads[bHead] {
		t.Fatalf("machine A never uploaded worker b's committed head %s: %v", bHead, bHeads)
	}

	// ---- machine B: a fresh Runner with an empty cache claims and resumes ----
	// A real permission denial ends the regression by design: the run
	// failed, no automatic wait was armed, and nothing reclaims the job
	// without human action.
	if mode == "lead permission denial" {
		return
	}
	if err := os.RemoveAll(runtimeA); err != nil {
		t.Fatalf("remove machine A runtime before recovery: %v", err)
	}
	ref, metaA, ok := recRefState(t, repo, issue.ID)
	if !ok {
		t.Fatal("the Server lost the saved progress before machine B claimed")
	}
	// The saved session identity is the derived, non-secret run session,
	// never the claim key; the recovery facts below all key off the meta.
	if len(metaA.Workers) < 2 {
		t.Fatalf("the saved progress lost a worker entry: %+v", metaA.Workers)
	}
	sessionA := metaA.Workers[0].Session
	for _, w := range metaA.Workers {
		if w.Session != sessionA || (w.Member != "a" && w.Member != "b") {
			t.Fatalf("unexpected saved worker entry %v in %+v", w, metaA.Workers)
		}
	}
	if sessionA == claimA || sessionA != p.RunSession(claimA) {
		t.Fatalf("saved session %q must be the derived run session of the claim, not the claim key", sessionA)
	}
	hb := handbackOf(metaA)
	for m, want := range wantHandedBack {
		if hb[m] != want {
			t.Fatalf("worker %s handed back %v, want %v at the interruption point: %v", m, hb[m], want, hb)
		}
	}
	if mode == "partial integration" {
		for _, w := range metaA.Workers {
			if w.Member == "a" && w.AdoptedBy != metaA.Candidate {
				t.Fatalf("adopted slice a not bound to the candidate at its head: %+v candidate %s", w, metaA.Candidate)
			}
		}
	}
	jobB := jobBase
	jobB.Claim = claimB
	jobB.Progress = &p.JobProgress{
		Ref: ref, Version: progressRefValue(t, repo, ref), Start: metaA.Start,
		Candidate: metaA.Candidate, Base: metaA.Base, Target: metaA.Target, Digest: metaA.Digest,
	}
	for _, w := range metaA.Workers {
		jobB.WorkerProgress = append(jobB.WorkerProgress, p.WorkerProgressSummary{
			Source: w.Source(), Task: "Implement slice " + w.Member,
			ApplicableDigest: digest, AdoptedBy: w.AdoptedBy,
		})
	}
	f.enqueue(jobB)
	gotB, err := NewClient(f.srv.URL, recToken, "", filepath.Join(root, "claimer-b")).
		Claim(ctx, p.ClaimWork, true)
	if err != nil || gotB.Claim != claimB {
		t.Fatalf("machine B claim: %v %+v", err, gotB)
	}

	// machine B workers verify the saved slices instead of redoing them
	workerBScript := fmt.Sprintf(`#!/bin/sh
bin=%q
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
d=$bin/worker-b2.lines-$id
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || exit 21
q=$n
# every call carries a unique request id and fails fast on a tool error
mcp() { q=$((q+1)); curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$q,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$d.out-$id-$n.json" || exit 23; grep -q '"isError":true' "$d.out-$id-$n.json" && { echo "tool error: $1" >&2; cat "$d.out-$id-$n.json" >&2; exit 26; }; return 0; }
case "$id" in
a)
  git merge-base --is-ancestor %[2]s HEAD || exit 43
  grep -qx from-A a.txt && grep -qx more a.txt || exit 44
  ;;
b)
  git merge-base --is-ancestor %[3]s HEAD || exit 43
  grep -qx from-B b.txt || exit 44
  [ ! -e scratch.txt ] || exit 45
  ;;
esac
mcp "{\"name\":\"cv_done\",\"arguments\":{\"summary\":\"slice $id verified from the saved progress, nothing to redo\"}}"
`, bin, aHead, bHead)
	if err := os.WriteFile(filepath.Join(bin, "worker-b2"), []byte(workerBScript), 0o755); err != nil {
		t.Fatal(err)
	}
	// The machine B Lead continues per the real semantics: inspect each
	// recovered Worker (adopted slices are taken over directly), assign the
	// un-handed-back rounds for continuation, wait for their live handback,
	// integrate, review. Every step asserts the observed team state, every
	// wait is bounded, and running past the scripted turns fails fast
	// (exit 20) instead of idling the run.
	const (
		bAssignAB = `{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"Verify and finish slice A from the saved progress"},{"id":"b","task":"Verify and finish slice B from the saved progress"}]}}`
		bAssignB  = `{"name":"cv_assign","arguments":{"assignments":[{"id":"b","task":"Verify and finish slice B from the saved progress"}]}}`
		bTeamA    = `{"name":"cv_team","arguments":{"member":"a"}}`
		bTeamB    = `{"name":"cv_team","arguments":{"member":"b"}}`
		bIntAll   = `{"name":"cv_integrate","arguments":{}}`
		bIntB     = `{"name":"cv_integrate","arguments":{"integrate":["b"]}}`
		bReview   = `{"name":"cv_review","arguments":{}}`
	)
	bCheck := func(json, tag, expect string) string {
		return fmt.Sprintf("call '%s' %s\ngrep -q %q \"$d.out.%s\" || { cat \"$d.out.%s\" >&2; exit 25; }\n", json, tag, expect, tag, tag)
	}
	bWait := `wait_ready() { i=0; while [ $i -lt 2400 ]; do call "{\"name\":\"cv_team\",\"arguments\":{\"member\":\"$1\"}}" w; grep -q ', idle)' "$d.out.w" && return 0; i=$((i+1)); sleep 0.05; done; exit 27; }
`
	arms := ""
	maxTurn := 0
	turn := func(body string) {
		maxTurn++
		arms += fmt.Sprintf("%d)\n%s;;\n", maxTurn, body)
	}
	switch mode {
	// An assign request only takes effect when the turn ends, so the
	// assignment gets its own turn and the follow-up turn waits for the
	// live continuations before integrating.
	case "before integration":
		turn(bCheck(bTeamA, "c1", "needs continuation"))
		turn(bCheck(bTeamB, "c2", "needs continuation"))
		turn(fmt.Sprintf("call '%s' as\n", bAssignAB))
		turn("wait_ready a\nwait_ready b\n" + fmt.Sprintf("call '%s' ig\n", bIntAll))
		turn(fmt.Sprintf("call '%s' rv\n", bReview))
	case "partial integration":
		turn(bCheck(bTeamA, "c1", "adopted"))
		turn(bCheck(bTeamB, "c2", "needs continuation"))
		turn(fmt.Sprintf("call '%s' as\n", bAssignB))
		turn("wait_ready b\n" + fmt.Sprintf("call '%s' ig\n", bIntB))
		turn(fmt.Sprintf("call '%s' rv\n", bReview))
	case "reviewer startup failure", "lead routing timeout":
		turn(bCheck(bTeamA, "c1", "adopted"))
		turn(bCheck(bTeamB, "c2", "adopted"))
		turn(fmt.Sprintf("call '%s' rv\n", bReview))
	}
	leadB := filepath.Join(bin, "lead-b")
	leadBScript := fmt.Sprintf(`#!/bin/sh
d=%q
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || exit 21
q=$n
# every call carries a unique request id and fails fast on a tool error
call() { q=$((q+1)); curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$q,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$d.out.$2" || exit 23; grep -q '"isError":true' "$d.out.$2" && { echo "tool error: $1" >&2; cat "$d.out.$2" >&2; exit 26; }; return 0; }
%s
case "$n" in
%s*) echo "scripted actions exhausted" >&2; exit 20 ;;
esac
`, leadB, bWait, arms)
	reviewerB := writeRecScript(t, bin, "reviewer-b",
		// The reviewer verifies the real review object: the delivered tree
		// must be present and the reviewed head is recorded for the test to
		// compare against the published delivery.
		fmt.Sprintf(`test -f a.txt && test -f b.txt || exit 31
git rev-parse HEAD > %s || exit 31
`, filepath.Join(bin, "review.head")), "", []string{
			`{"name":"cv_approve","arguments":{"summary":"both slices verified"}}`})
	if err := os.WriteFile(leadB, []byte(leadBScript), 0o755); err != nil {
		t.Fatal(err)
	}
	modelsB := p.Models{
		Lead: []string{leadB}, Worker: []string{filepath.Join(bin, "worker-b2")},
		Reviewer: reviewerB, MaxWorkers: 2, TimeoutSeconds: 150,
		ShellFallback: []string{filepath.Join(bin, "worker-b2")},
	}
	if err := Execute(ctx, Config{Server: f.srv.URL, Runtime: runtimeB, Models: modelsB},
		recToken, gotB, team.Dispatch); err != nil {
		t.Fatalf("machine B recovery run: %v", err)
	}

	// ---- formal delivery facts on the isolated Server ----
	delivered := p.Result{}
	for _, res := range f.resultsSnapshot() {
		if res.Status == "ready" {
			delivered = res
		}
	}
	if delivered.Head == "" {
		t.Fatalf("machine B never delivered: %+v", f.resultsSnapshot())
	}
	if delivered.Review.Member != "review" || delivered.Review.Round < 1 {
		t.Fatalf("the review must have run for real: %+v", delivered.Review)
	}
	if delivered.Review.Decision != "approve" {
		t.Fatalf("the review must have approved the delivery: %+v", delivered.Review)
	}
	if delivered.Review.Head != delivered.Head {
		t.Fatalf("the review judged head %s, not the delivered head %s", delivered.Review.Head, delivered.Head)
	}
	if got := strings.TrimSpace(readRec(t, filepath.Join(bin, "review.head"))); got != delivered.Head {
		t.Fatalf("the reviewer's checkout head %s differs from the delivered head %s", got, delivered.Head)
	}
	if head := progressRefValue(t, repo, "refs/heads/"+branch); head != delivered.Head {
		t.Fatalf("published branch %s != delivered head %s", head, delivered.Head)
	}
	for _, ancestor := range []string{base, aHead, bHead} {
		if _, err := runGitOut(repo, "merge-base", "--is-ancestor", ancestor, delivered.Head); err != nil {
			t.Fatalf("%s is not an ancestor of the delivered head %s: %v", ancestor, delivered.Head, err)
		}
	}
	if got := gitRun(t, repo, "show", "refs/heads/"+branch+":a.txt"); got != "from-A\nmore\n" {
		t.Fatalf("delivered a.txt = %q", got)
	}
	if got := gitRun(t, repo, "show", "refs/heads/"+branch+":b.txt"); got != "from-B\n" {
		t.Fatalf("delivered b.txt = %q", got)
	}
	if got := strings.TrimSpace(gitRun(t, repo, "ls-tree", "--name-only", "refs/heads/"+branch, "--", "scratch.txt")); got != "" {
		t.Fatalf("the uncommitted scratch file entered the delivery: %q", got)
	}
	// a.txt carries both original commits (integrate fast-forwards, so the
	// original revisions survive), b.txt exactly its one.
	wantCounts := map[string]int{"a.txt": 2, "b.txt": 1}
	for path, want := range wantCounts {
		out, err := exec.Command("git", "-C", repo, "rev-list", "--count", base+".."+delivered.Head, "--", path).Output()
		if err != nil || strings.TrimSpace(string(out)) != strconv.Itoa(want) {
			t.Fatalf("%s was committed %q times on the delivery (want exactly %d): %v", path, strings.TrimSpace(string(out)), want, err)
		}
	}

	// ---- adoption and resume identity facts across both machines ----
	// The session identity travels in the saved meta, never as the claim
	// key; every provenance assertion keys off the meta's WorkerSource.
	events := f.eventsSnapshot()
	sessionB := p.RunSession(claimB)
	sources := map[string]p.WorkerSource{}
	for _, w := range metaA.Workers {
		sources[w.Member] = w.Source()
	}
	// On machine A a plain Worker result carries no source, so its adopt
	// event names none; a continuation adopted on machine B must link the
	// original machine A source.
	adoptOnB := map[string]bool{}
	switch mode {
	case "before integration":
		adoptOnB["a"], adoptOnB["b"] = true, true
	case "partial integration":
		adoptOnB["b"] = true
	}
	for member, head := range map[string]string{"a": aHead, "b": bHead} {
		src := sources[member]
		adopts := 0
		for _, e := range events {
			if e.Kind != "adopt" || e.To != member {
				continue
			}
			adopts++
			// The adoption preserves the original head exactly when it was
			// taken over as-is; a continuation on machine B rebases the saved
			// work onto the current baseline and carries the original head as
			// an ancestor of its own commits.
			preserved := slices.Contains(e.Commits, head)
			for _, c := range e.Commits {
				if !preserved {
					if _, err := runGitOut(repo, "merge-base", "--is-ancestor", head, c); err == nil {
						preserved = true
					}
				}
			}
			if !preserved || len(e.Commits) == 0 {
				t.Fatalf("adoption of %s preserves neither %s nor a continuation containing it: %+v", member, head, e)
			}
			if e.Candidate == "" {
				t.Fatalf("adoption of %s records no candidate: %+v", member, e)
			}
			if e.WorkerSource != nil && *e.WorkerSource != src {
				t.Fatalf("adoption of %s names the wrong source %+v, want %v", member, *e.WorkerSource, src)
			}
			if adoptOnB[member] && (e.WorkerSource == nil || *e.WorkerSource != src) {
				t.Fatalf("machine B adopted %s without linking the original source %v: %+v", member, src, e)
			}
		}
		if adopts != 1 {
			t.Fatalf("worker %s was adopted %d times across the recovery (want exactly once)", member, adopts)
		}
	}
	// each re-dispatched continuation was assigned under its original source
	for member := range adoptOnB {
		linked := false
		for _, e := range events {
			if e.Kind == "assign" && e.Session == sessionB && e.WorkerSource != nil && *e.WorkerSource == sources[member] {
				linked = true
			}
		}
		if !linked {
			t.Fatalf("machine B never re-dispatched %s with its original source %v", member, sources[member])
		}
	}
}

// writeRecCodexLead installs the Codex fixture Lead for the #825 modes.
// Turn 1 assigns both slices, turn 2 waits for both Workers to go idle and
// integrates every handed-back slice, and turn 3 is the model process's
// terminal exit: the nonfatal system-skill permission warning on stderr,
// then the given error line, then a nonzero exit. Like the real CLI, the
// fixture discovers the MCP endpoint from its own `-c
// mcp_servers.clickvibe.url=…` launch config and writes a native session
// file under CODEX_HOME so the session spool capture succeeds.
func writeRecCodexLead(t *testing.T, bin, cause string) []string {
	t.Helper()
	data := filepath.Join(bin, "codex-lead.lines")
	lines := []string{
		recAssign,
		`{"name":"cv_integrate","arguments":{}}`,
	}
	if err := os.WriteFile(data, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh := fmt.Sprintf(`#!/bin/sh
cat >/dev/null
url=
prev=
for a in "$@"; do
  if [ "$prev" = "-c" ]; then
    case "$a" in mcp_servers.clickvibe.url=*) url=$(printf %%s "${a#mcp_servers.clickvibe.url=}" | tr -d '"');; esac
  fi
  prev=$a
done
[ -n "$url" ] || { echo "no mcp url in launch config" >&2; exit 22; }
if [ -n "$CODEX_HOME" ]; then
  mkdir -p "$CODEX_HOME/sessions/2026"
  printf '%%s\n' '{"type":"session_meta","id":"rec-lead-rollout","model":"fixture","cli":"codex"}' > "$CODEX_HOME/sessions/2026/rollout-rec.jsonl"
fi
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || exit 21
q=$n
mcp() { q=$((q+1)); curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$q,\"method\":\"tools/call\",\"params\":$1}" "$url" > "$d.out-$n.json" || exit 23; grep -q '"isError":true' "$d.out-$n.json" && { echo "tool error: $1" >&2; cat "$d.out-$n.json" >&2; exit 26; }; return 0; }
wait_idle() { i=0; while [ $i -lt 2400 ]; do mcp "{\"name\":\"cv_team\",\"arguments\":{\"member\":\"$1\"}}" || exit 23; grep -q ', idle)' "$d.out-$n.json" && return 0; i=$((i+1)); sleep 0.05; done; exit 28; }
params=$(sed -n "${n}p" %q)
case "$n" in
1) [ -n "$params" ] && mcp "$params" ;;
2) wait_idle a; wait_idle b; [ -n "$params" ] && mcp "$params" ;;
3) echo 'WARN codex_skills_extension: Operation not permitted' >&2; echo 'ERROR: %s' >&2; exit 12 ;;
*) exit 20 ;;
esac
`, data, data, cause)
	path := filepath.Join(bin, "codex")
	if err := os.WriteFile(path, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

// recLeadCause names the terminal error the Lead's model process exits
// with in the two #825 modes: the same nonfatal skill warning sits in
// front of both, so only the terminal line may decide the classification.
func recLeadCause(mode string) string {
	if mode == "lead permission denial" {
		return "permission denied"
	}
	return "workspace routing discovery timed out"
}

func readRec(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}
