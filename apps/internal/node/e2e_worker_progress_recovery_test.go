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
//  2. machine A is lost: scenarios one and two cancel the Execute context
//     strictly after the Server confirmed the durable boundary (the
//     progress ref holds both committed heads, plus the candidate for the
//     partial case), so the kill never races a pending save. The
//     reviewer-failure scenario ends the run by itself with a failed
//     result; the progress ref stays untouched on the Server.
//  3. machine B: a fresh Runner (its own empty runtime root) claims the
//     job through the ordinary claim endpoint, receives the progress
//     block, fetches every object from the isolated Server over the Git
//     endpoint, and the re-dispatched Workers verify their original
//     commits are ancestors with the exact file contents — nothing is
//     redone and no uncommitted experiment resurfaced.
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
// interruption are non-goals of #803. Scenarios one and two require the
// wave-2/3 incremental Worker sync to pass; they fail at their boundary
// wait until that lands. Machine-specific git failure wording is matched
// on the production host by the dedicated suites.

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
// lines, exactly like the team suite's fixture models.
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
mcp() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$n,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$d.out-$id-$n.json" || exit 23; }
%s
params=$(sed -n "${n}p" %q)
if [ -n "$params" ]; then mcp "$params"; fi
%s
`, data, pre, data, post)
	path := filepath.Join(bin, name)
	if err := os.WriteFile(path, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

const recAssign = `{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"Implement slice A"},{"id":"b","task":"Implement slice B"}]}}`

func TestE2EWorkerProgressCrossRunnerRecovery(t *testing.T) {
	for _, mode := range []string{"before integration", "partial integration", "reviewer startup failure"} {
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
	// The fixture models live in the sandbox-writable build-cache root the
	// team suite uses for its fake bins (newFixtureDirIn): when GOCACHE is
	// inherited, member processes can write their turn counters there,
	// while the managed temp roots stay read-only inside the run sandbox.
	binRoot := os.Getenv("GOCACHE")
	if binRoot == "" {
		binRoot = root
	}
	bin, err0 := os.MkdirTemp(binRoot, "cv-rec-fixture-")
	if err0 != nil {
		t.Fatal(err0)
	}
	t.Cleanup(func() { os.RemoveAll(bin) })

	// ---- machine A fixture model: the shared worker script dispatches on
	// the member id. a: two consecutive native commits, then a failing
	// cv_exec, then done. b: one cv_exec commit, an untracked scratch file,
	// then done. ----
	workerScript := fmt.Sprintf(`#!/bin/sh
bin=%q
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
# the turn counter is per member: both ids run this one script
d=$bin/worker.lines-$id
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || exit 21
mcp() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$n,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$d.out-$id-$n.json" || exit 23; }
case "$id-$n" in
a-1)
  echo from-A > a.txt
  git add a.txt && git commit -qm a1 || exit 25
  printf 'more\n' >> a.txt
  git commit -qam a2 || exit 25
  git rev-parse HEAD > %s || exit 25
  mcp '{"name":"cv_exec","arguments":{"command":"test -f a-never-here"}}'
  ;;
a-2)
  mcp '{"name":"cv_exec","arguments":{"command":"git rev-parse HEAD"}}'
  ;;
a-3)
  mcp '{"name":"cv_done","arguments":{"summary":"A landed two commits"}}'
  touch %s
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
  git rev-parse HEAD > %s
  mcp '{"name":"cv_done","arguments":{"summary":"B landed"}}'
  touch %s
  ;;
*) exit 0 ;;
esac
`, bin, filepath.Join(bin, "a.head"), filepath.Join(bin, "a.done"), filepath.Join(bin, "b.head"),
		filepath.Join(bin, "b.head"), filepath.Join(bin, "b.done"))
	if err := os.WriteFile(filepath.Join(bin, "worker-a"), []byte(workerScript), 0o755); err != nil {
		t.Fatal(err)
	}

	integrate := map[string]string{
		"before integration":       "",
		"partial integration":      `{"name":"cv_integrate","arguments":{"integrate":["a"]}}`,
		"reviewer startup failure": `{"name":"cv_integrate","arguments":{}}`,
	}
	park := mode != "reviewer startup failure"
	leadA := writeRecScript(t, bin, "lead-a", fmt.Sprintf(`
wait_done() { i=0; while [ ! -f %[1]q ] && [ $i -lt 2400 ]; do sleep 0.05; i=$((i+1)); done; [ -f %[1]q ] || exit 24
             i=0; while [ ! -f %[2]q ] && [ $i -lt 2400 ]; do sleep 0.05; i=$((i+1)); done; [ -f %[2]q ] || exit 24; }
park() { i=0; while [ ! -f %[3]q ] && [ $i -lt 1800 ]; do sleep 0.05; i=$((i+1)); done; exit 24; }
case "$n" in
2) wait_done ;;
esac
if [ "$n" -ge 3 ]; then %s; fi
`, filepath.Join(bin, "a.done"), filepath.Join(bin, "b.done"), filepath.Join(bin, "gate"),
		map[bool]string{true: "park", false: ":"}[park]),
		"", []string{recAssign, integrate[mode], `{"name":"cv_review","arguments":{}}`})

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

	if err := os.MkdirAll(filepath.Join(root, "runner-a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "runner-b"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctxA, cancelA := context.WithCancel(ctx)
	var errA error
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		errA = Execute(ctxA, Config{Server: f.srv.URL, Runtime: filepath.Join(root, "runner-a"), Models: modelsA},
			recToken, got, team.Dispatch)
	}()
	// Machine A never outlives the test — even a failed assertion cancels
	// the run and waits out the team teardown, so TempDir cleanup never
	// races live processes.
	teardownA := func() {
		cancelA()
		select {
		case <-doneA:
		case <-time.After(30 * time.Second):
		}
	}
	defer teardownA()

	// ---- the durable boundary: the Server holds the committed work ----
	uploadsBeforeA := 0
	if mode != "reviewer startup failure" {
		waitFor(t, 120*time.Second, "the incremental Worker sync to publish both committed heads", func() error {
			_, meta, ok := recRefState(t, repo, issue.ID)
			if !ok {
				return fmt.Errorf("no progress ref yet")
			}
			if mode == "partial integration" && meta.Candidate == "" {
				return fmt.Errorf("candidate not integrated yet")
			}
			heads := map[string]string{}
			for _, w := range meta.Workers {
				heads[w.Member] = w.Head
			}
			if heads["a"] == "" || heads["b"] == "" {
				return fmt.Errorf("worker heads missing: %v", heads)
			}
			return nil
		})
		uploadsBeforeA = len(f.uploadsSnapshot())
		// machine A is lost: cancel the Execute context hard after the
		// boundary, so the run's own teardown never completes — the crash
		// shape the recovery must survive. The cancel reaches the whole
		// team process tree the way a dead Runner's context would.
		teardownA()
		select {
		case <-doneA:
			if !errors.Is(errA, context.Canceled) {
				t.Fatalf("machine A ended with %v, want the cancellation", errA)
			}
		default:
			t.Fatal("machine A did not stop after cancellation")
		}
	} else {
		select {
		case <-doneA:
			t.Logf("machine A ended with: %v", errA)
			if errA == nil {
				t.Fatal("machine A must fail after the reviewer startup failure")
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
	aHead := strings.TrimSpace(readRec(t, filepath.Join(bin, "a.head")))
	bHead := strings.TrimSpace(readRec(t, filepath.Join(bin, "b.head")))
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
	ref, metaA, ok := recRefState(t, repo, issue.ID)
	if !ok {
		t.Fatal("the Server lost the saved progress before machine B claimed")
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
mcp() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$n,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$d.out-$id-$n.json" || exit 23; }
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
	leadBActions := map[string][]string{
		"before integration": []string{
			`{"name":"cv_team","arguments":{"member":"a"}}`,
			`{"name":"cv_team","arguments":{"member":"b"}}`,
			`{"name":"cv_integrate","arguments":{}}`,
			`{"name":"cv_review","arguments":{}}`,
		},
		"partial integration": []string{
			`{"name":"cv_team","arguments":{"member":"a"}}`,
			`{"name":"cv_team","arguments":{"member":"b"}}`,
			`{"name":"cv_integrate","arguments":{"integrate":["b"]}}`,
			`{"name":"cv_review","arguments":{}}`,
		},
		"reviewer startup failure": []string{
			`{"name":"cv_team","arguments":{"member":"a"}}`,
			`{"name":"cv_team","arguments":{"member":"b"}}`,
			`{"name":"cv_no_changes","arguments":{"summary":"both slices are already adopted"}}`,
			`{"name":"cv_review","arguments":{}}`,
		},
	}
	leadB := writeRecScript(t, bin, "lead-b", "", "", leadBActions[mode])
	reviewerB := writeRecScript(t, bin, "reviewer-b",
		"test -f a.txt && test -f b.txt || exit 31", "", []string{
			`{"name":"cv_approve","arguments":{"summary":"both slices verified"}}`})
	modelsB := p.Models{
		Lead: leadB, Worker: []string{filepath.Join(bin, "worker-b2")},
		Reviewer: reviewerB, MaxWorkers: 2, TimeoutSeconds: 150,
		ShellFallback: []string{filepath.Join(bin, "worker-b2")},
	}
	if err := Execute(ctx, Config{Server: f.srv.URL, Runtime: filepath.Join(root, "runner-b"), Models: modelsB},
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
	for _, path := range []string{"a.txt", "b.txt"} {
		out, err := exec.Command("git", "-C", repo, "rev-list", "--count", base+".."+delivered.Head, "--", path).Output()
		if err != nil || strings.TrimSpace(string(out)) != "1" {
			t.Fatalf("%s was committed %q times on the delivery (want exactly once): %v", path, strings.TrimSpace(string(out)), err)
		}
	}

	// ---- adoption and resume identity facts across both machines ----
	events := f.eventsSnapshot()
	for member, head := range map[string]string{"a": aHead, "b": bHead} {
		source := p.WorkerSource{Session: claimA, Member: member, Delegation: 1}
		adopts := 0
		for _, e := range events {
			if e.Kind == "adopt" && e.WorkerSource != nil && *e.WorkerSource == source {
				adopts++
				if !slices.Contains(e.Commits, head) {
					t.Fatalf("adoption of %s lacks the original commit %s: %+v", member, head, e)
				}
			}
		}
		if adopts != 1 {
			t.Fatalf("worker %s was adopted %d times across the recovery (want exactly once)", member, adopts)
		}
	}
	for _, e := range events {
		if e.Kind == "assign" && e.Session != claimA && e.WorkerSource != nil && e.WorkerSource.Session != claimA {
			t.Fatalf("machine B resumed without linking the original source: %+v", e)
		}
	}
}

func readRec(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}
