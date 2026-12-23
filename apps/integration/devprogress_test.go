package integration

// Cross-Runner development-progress regressions for #689 and #803.
// The Worker handback is saved before Lead integration. Adoption saves the
// integrated candidate through cv_integrate or the direct cv_review path.
// A later interruption lets the next Runner resume an ordinary claim from
// that candidate, leaving the formal head and approval state intact.
//
// Every test drives the real Server, Runner and Team entry points
// (node.Serve with team.Run), real Git and deterministic model CLIs. The
// old Runner runtime is deleted before resuming so recovery can never
// depend on the original machine's local files. Verification is against
// the actual facts the acceptance names: the real Lead workspace file
// tree, the candidate ancestry, the internal progress commit history, the
// upload compare-and-swap gates, and the untouched formal branch.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// progressUploadRecord captures one progress upload that travelled the
// existing bundle endpoint, with the status the Server answered.
type progressUploadRecord struct {
	upload p.ProgressUpload
	status int
}

// progressPartUpload extracts the progress part of a bundle request body.
// It reports whether the request carried the progress part at all, and
// fails the test when a progress part travels together with a formal
// result part.
func progressPartUpload(t *testing.T, body []byte, contentType string) (p.ProgressUpload, bool) {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		return p.ProgressUpload{}, false
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var up p.ProgressUpload
	found, formal := false, false
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		switch part.FormName() {
		case p.ExecBundleProgressPart:
			found = true
			if err := json.NewDecoder(part).Decode(&up); err != nil {
				t.Errorf("progress part is not a ProgressUpload: %v", err)
				return p.ProgressUpload{}, false
			}
		case "result":
			formal = true
		}
	}
	if found && formal {
		t.Error("progress and formal result parts travelled in the same bundle request")
	}
	return up, found
}

// serveCaptureProgress starts the desk behind a proxy that records every
// progress upload on the existing bundle endpoint without changing its
// behaviour. The returned func snapshots the uploads recorded so far.
func serveCaptureProgress(t *testing.T, desk *server.Server, legacy bool) (*httptest.Server, func() []progressUploadRecord) {
	t.Helper()
	handler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())
	var mu sync.Mutex
	var uploads []progressUploadRecord
	changed := make(chan struct{})
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n, ok := strings.CutPrefix(r.URL.Path, "/fixture/progress/"); ok {
			want, err := strconv.Atoi(n)
			if err != nil || want < 1 {
				http.Error(w, "invalid fixture progress count", http.StatusBadRequest)
				return
			}
			for {
				mu.Lock()
				if len(uploads) >= want {
					status := uploads[want-1].status
					mu.Unlock()
					w.WriteHeader(status)
					return
				}
				next := changed
				mu.Unlock()
				select {
				case <-next:
				case <-r.Context().Done():
					return
				}
			}
		}
		if legacy && r.URL.Path == "/api/v1/exec/claim" {
			r.Header.Del(p.ProgressCapabilityHeader)
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/"+p.ExecBundlePath {
			b, err := io.ReadAll(r.Body)
			if err == nil {
				if up, ok := progressPartUpload(t, b, r.Header.Get("Content-Type")); ok {
					r.Body = io.NopCloser(bytes.NewReader(b))
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, r)
					for k, vals := range rec.Header() {
						for _, v := range vals {
							w.Header().Add(k, v)
						}
					}
					mu.Lock()
					uploads = append(uploads, progressUploadRecord{upload: up, status: rec.Code})
					close(changed)
					changed = make(chan struct{})
					mu.Unlock()
					w.WriteHeader(rec.Code)
					_, _ = w.Write(rec.Body.Bytes())
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(b))
			}
		}
		handler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(proxy)
	return httpd, func() []progressUploadRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]progressUploadRecord(nil), uploads...)
	}
}

// serveRefuseProgress starts the desk behind a proxy that refuses every
// progress upload on the bundle endpoint before the Server sees it.
func serveRefuseProgress(t *testing.T, desk *server.Server) (*httptest.Server, func() int) {
	t.Helper()
	handler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())
	var mu sync.Mutex
	attempts := 0
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/"+p.ExecBundlePath {
			b, err := io.ReadAll(r.Body)
			if err == nil {
				if _, ok := progressPartUpload(t, b, r.Header.Get("Content-Type")); ok {
					mu.Lock()
					attempts++
					mu.Unlock()
					http.Error(w, "progress upload refused", http.StatusInternalServerError)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(b))
			}
		}
		handler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(proxy)
	return httpd, func() int {
		mu.Lock()
		defer mu.Unlock()
		return attempts
	}
}

// progressTeamCapture records claimed jobs and the original sink the Team
// received, so tests can assert the Team drives the save through the
// protocol.ProgressSaver seam on that sink.
type progressTeamCapture struct {
	mu   sync.Mutex
	jobs []p.Job
	sink p.ProgressSaver
}

func (c *progressTeamCapture) run(ctx context.Context, j p.Job, m p.Models, dir string, sink p.Sink, opts ...team.RunOption) (p.Result, error) {
	c.mu.Lock()
	c.jobs = append(c.jobs, j)
	if s, ok := sink.(p.ProgressSaver); ok {
		c.sink = s
	}
	c.mu.Unlock()
	return team.Run(ctx, j, m, dir, sink, opts...)
}

func (c *progressTeamCapture) last(t *testing.T) p.Job {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.jobs) == 0 {
		t.Fatal("runner never claimed a job")
	}
	return c.jobs[len(c.jobs)-1]
}

func (c *progressTeamCapture) saver(t *testing.T) p.ProgressSaver {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sink == nil {
		t.Fatal("Team did not receive a protocol.ProgressSaver on its sink")
	}
	return c.sink
}

// devProgressIssueRef resolves the single progress ref for an issue.
func devProgressIssueRef(t *testing.T, issueID string) string {
	t.Helper()
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		t.Fatalf("progress ref for issue %q: %v", issueID, err)
	}
	return ref
}

// devProgressMeta verifies the accepted Git object independently of its
// HTTP summary. Pending Worker heads are direct parents until adoption.
func devProgressMeta(t *testing.T, pr p.Project, version string) p.ProgressCommitMeta {
	t.Helper()
	if tree := git(t, pr.Path, "rev-parse", version+"^{tree}"); tree != p.EmptyTreeOID {
		t.Fatalf("internal progress commit %s carries tree %s, want the empty tree", version, tree)
	}
	msg := git(t, pr.Path, "show", "-s", "--format=%B", version)
	meta, ok := p.ParseProgressCommitMessage(msg)
	if !ok {
		t.Fatalf("internal progress commit %s message is not progress metadata: %q", version, msg)
	}
	if err := p.ProgressCommitMetaValid(meta); err != nil {
		t.Fatalf("invalid progress commit metadata: %v", err)
	}
	for _, parent := range meta.Parents() {
		codeMsg := git(t, pr.Path, "show", "-s", "--format=%B", parent)
		if strings.HasPrefix(codeMsg, p.ProgressMessageType) {
			t.Fatalf("progress parent %s is itself an internal progress commit", parent)
		}
	}
	parents := strings.Fields(git(t, pr.Path, "show", "-s", "--format=%P", version))
	if !slices.Equal(parents, meta.Parents()) {
		t.Fatalf("progress %s parents = %v, want %v", version, parents, meta.Parents())
	}
	return meta
}

func assertProgressRef(t *testing.T, pr p.Project, ref, version string) {
	t.Helper()
	if got := git(t, pr.Path, "rev-parse", "--verify", ref); got != version {
		t.Fatalf("progress ref %s = %s, want %s", ref, got, version)
	}
}

func devProgressAbsent(t *testing.T, pr p.Project, issueID string) {
	t.Helper()
	ref := devProgressIssueRef(t, issueID)
	if _, err := gitE(t, pr.Path, "rev-parse", "--verify", ref); err == nil {
		t.Fatalf("unexpected progress ref %s", ref)
	}
}

func assertProgressAncestor(t *testing.T, pr p.Project, ancestor, descendant string) {
	t.Helper()
	if out, err := gitE(t, pr.Path, "merge-base", "--is-ancestor", ancestor, descendant); err != nil {
		t.Fatalf("%s is not an ancestor of %s: %v %s", ancestor, descendant, err, out)
	}
}

// waitForProgress gives the handback its own observable upload before
// letting the Lead adopt it. The product is free to coalesce pending saves.
func waitForProgress(httpd *httptest.Server, n int) string {
	return fmt.Sprintf("curl -fsS --noproxy '*' --max-time 15 %s/fixture/progress/%d >/dev/null", httpd.URL, n)
}

// resumeAfterInterrupt requeues the issue after an interrupted claim. The
// fixture marker surfaces as a Serve error; when the current flow instead
// downgrades the interruption to a needs_input hold, the ordinary reply
// action reopens it the same way a user would.
func resumeAfterInterrupt(t *testing.T, desk *server.Server, ctx context.Context, pr p.Project, issueID, marker string, err error) {
	t.Helper()
	action := p.Action{Action: "resume", Project: pr.Name, Issue: issueID}
	if err != nil {
		if !strings.Contains(err.Error(), marker) {
			t.Fatalf("original failure did not surface: %v", err)
		}
	} else {
		action.Action = "reply"
		action.Text = "continue from where the run stopped"
	}
	if err := desk.Act(ctx, action); err != nil {
		t.Fatal(err)
	}
}

// assertFormalUntouched asserts the formal task branch and the target
// branch carry neither the candidate nor any progress artefact.
func assertFormalUntouched(t *testing.T, pr p.Project, branch, candidate string) {
	t.Helper()
	if branch != "" {
		if _, err := gitE(t, pr.Path, "rev-parse", "--verify", "refs/heads/"+branch); err == nil {
			t.Fatalf("formal task branch %s exists although nothing was delivered", branch)
		}
	}
	if _, err := gitE(t, pr.Path, "show", "main:feature.txt"); err == nil {
		t.Fatal("the interrupted candidate reached the target branch")
	}
	if candidate != "" && git(t, pr.Path, "rev-parse", "main") == candidate {
		t.Fatal("the target branch points at the development candidate")
	}
}

// readLeadFile reads a file the Lead fixture wrote into its own workspace.
func readLeadFile(t *testing.T, runtime, claim, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(runtime, claim, "tmp", "lead", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// integrateThenInterruptModels builds models whose Lead integrates the
// worker's candidate through cv_integrate and then exits with a fixture
// marker: the integration and its save have succeeded, everything after
// (checks, Reviewer) is interrupted. cv_integrate only executes when the
// turn is handed back, so the turn that requests it ends without reading
// HEAD (an earlier same-turn read recorded the pre-merge head) and the
// next turn records the integrated candidate before interrupting.
func integrateThenInterruptModels(t *testing.T, bin, beforeIntegration string) p.Models {
	t.Helper()
	leadPre := `
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 24; }
if [ -f "$TMPDIR/assigned" ]; then
  if [ -f "$TMPDIR/integrated" ]; then
    # cv_integrate executed at the previous hand-back: HEAD is now the
    # integrated candidate. Record it, then interrupt the later phases.
    git rev-parse HEAD > "$TMPDIR/integrated" || exit 24
    echo 'fixture interrupted after integration' >&2
    exit 25
  fi
  if [ -f "$TMPDIR/waited" ]; then
    ` + beforeIntegration + `
    touch "$TMPDIR/integrated"
    call '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"cv_integrate","arguments":{}}}' || exit 24
    exit 0
  fi
  touch "$TMPDIR/waited"
  call '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_wait","arguments":{}}}'
  exit $?
fi
`
	return reviewRunnerModels(t, bin, leadPre, "printf integrated > feature.txt\n", "unexpected approval")
}

// resumeCheckModels checks the restored Lead checkout on its first turn.
// Deliberate failures make a new, read-only claim stop at a known point.
func resumeCheckModels(t *testing.T, bin, check, marker string) p.Models {
	t.Helper()
	lead := fake(t, bin, "lead", `cat >/dev/null
`+check+` || exit 26
echo '`+marker+`' >&2
exit 27
`)
	unexpected := fake(t, bin, "unexpected", "echo 'read-only claim invoked a Worker or Reviewer' >&2\nexit 28\n")
	return p.Models{Lead: lead, Worker: unexpected, Reviewer: unexpected, TimeoutSeconds: 30}
}

// advanceTarget commits a new upstream file on the target branch and
// returns its new tip.
func advanceTarget(t *testing.T, pr p.Project) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(pr.Path, "upstream.txt"), []byte("new target"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, pr.Path, "add", "upstream.txt")
	git(t, pr.Path, "commit", "-m", "advance target")
	return git(t, pr.Path, "rev-parse", "main")
}

// seedFormalHead simulates an already existing formal PR head on the
// issue's stable task branch: it claims once to learn the branch, commits
// a reservation the candidate does not contain, and expires the probe
// lease so the real run starts fresh.
func seedFormalHead(t *testing.T, desk *server.Server, ctx context.Context, pr p.Project, archive string) (*server.Server, string, string) {
	t.Helper()
	seed, err := desk.Claim(ctx)
	if err != nil || seed.Claim == "" {
		t.Fatal("probe claim", err, seed)
	}
	wt := t.TempDir()
	git(t, pr.Path, "worktree", "add", "--detach", wt, seed.Base)
	if err := os.WriteFile(filepath.Join(wt, "prhead.txt"), []byte("reserved pr head"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, wt, "add", "prhead.txt")
	git(t, wt, "commit", "-m", "existing pr head")
	head := git(t, wt, "rev-parse", "HEAD")
	git(t, pr.Path, "worktree", "remove", wt)
	git(t, pr.Path, "update-ref", "refs/heads/"+seed.Branch, head)
	if got := git(t, pr.Path, "rev-parse", "refs/heads/"+seed.Branch); got != head {
		t.Fatalf("seeded task branch = %s, want %s", got, head)
	}
	// Expire the probe lease and reload the Server so the next claim starts
	// fresh and reads the task branch head it now finds. The caller must use
	// the returned desk (its HTTP handler) from here on.
	expireLeaseFile(t, archive, seed.Claim)
	fresh, _ := open(t, pr, archive)
	return fresh, seed.Branch, head
}

// verifyDeliveredContent verifies formal delivery of one content version
// on the real Server facts, cold: target branch content, closed issue,
// merged PR, drained claims.
func verifyDeliveredContent(t *testing.T, pr p.Project, issue, archive, branch, content string) {
	t.Helper()
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != content {
		t.Fatalf("target branch feature.txt = %q, want %q", got, content)
	}
	desk, h := open(t, pr, archive)
	i, e := h.Get(t.Context(), issue)
	if e != nil || !i.Closed {
		t.Fatalf("issue after cold reload: %+v %v", i, e)
	}
	ps, e := desk.Items(t.Context(), pr.Name)
	if e != nil || len(ps) != 1 || !ps[0].PR.Merged {
		t.Fatal(ps, e)
	}
	merged, e := h.Lookup(t.Context(), issue, branch)
	if e != nil || !merged.Merged || merged.Head != git(t, pr.Path, "rev-parse", "main") {
		t.Fatal(merged, e)
	}
	if j, e := desk.Claim(t.Context()); e != nil || j.Claim != "" {
		t.Fatal(j, e)
	}
}

func assertProgressSummary(t *testing.T, got *p.JobProgress, ref, version, expect string, meta p.ProgressCommitMeta) {
	t.Helper()
	if got == nil {
		t.Fatal("missing progress block")
	}
	if err := got.Valid(); err != nil {
		t.Fatalf("invalid progress block: %v", err)
	}
	if got.Ref != ref || got.Version != version || got.Expect != expect ||
		got.Start != meta.Start || got.Candidate != meta.Candidate || got.Base != meta.Base ||
		got.Digest != meta.Digest || got.Target != "" || len(got.Sources) != 0 {
		t.Fatalf("progress = %+v, want Ref=%s Version=%s Expect=%q and metadata %+v", got, ref, version, expect, meta)
	}
}

func assertJobProgress(t *testing.T, job p.Job, ref, version string, meta p.ProgressCommitMeta) {
	t.Helper()
	if job.ProgressFormat != p.ProgressFormatV2 {
		t.Fatalf("claim progress format = %q, want v2", job.ProgressFormat)
	}
	assertProgressSummary(t, job.Progress, ref, version, "", meta)
	if job.Handoff != nil {
		t.Fatalf("progress synthesized a formal Handoff: %+v", job.Handoff)
	}
}

// assertProgressRound follows the two real v2 commits for one Worker
// delegation. Both save the same Worker head, with adoption binding it to
// the actual integrated candidate. The initial CAS expectation is empty
// or the preceding claim's confirmed version.
func assertProgressRound(t *testing.T, pr p.Project, records []progressUploadRecord, job p.Job,
	start, priorCandidate, candidate, digest, expect, content string, priorWorkers []p.ProgressWorker,
) (string, p.ProgressCommitMeta) {
	t.Helper()
	if job.ProgressFormat != p.ProgressFormatV2 {
		t.Fatalf("initial claim progress format = %q, want v2", job.ProgressFormat)
	}
	if len(records) != 2 {
		t.Fatalf("got %d progress uploads, want Worker handback and candidate adoption", len(records))
	}
	ref := devProgressIssueRef(t, job.Issue.ID)
	workerCommits := strings.Fields(git(t, pr.Path, "rev-list", "--no-merges", "--fixed-strings",
		"--grep", "task: worker", start+".."+candidate))
	if len(workerCommits) != 1 {
		t.Fatalf("worker commits from %s to %s = %v, want exactly one", start, candidate, workerCommits)
	}
	worker := p.ProgressWorker{
		Session: p.RunSession(job.Claim), Member: "worker", Delegation: 1,
		Start: start, Head: workerCommits[0], HandedBack: true,
	}
	assertProgressAncestor(t, pr, job.Base, start)
	assertProgressAncestor(t, pr, start, worker.Head)
	assertProgressAncestor(t, pr, worker.Head, candidate)
	for _, head := range []string{worker.Head, candidate} {
		if got := git(t, pr.Path, "show", head+":feature.txt"); got != content {
			t.Fatalf("%s:feature.txt = %q, want %q", head, got, content)
		}
	}
	var version string
	var meta p.ProgressCommitMeta
	for i, rec := range records {
		if rec.status != http.StatusOK {
			t.Fatalf("progress upload %d answered %d, want 200: %+v", i+1, rec.status, rec.upload.Progress)
		}
		want := p.ProgressCommitMeta{Start: start, Candidate: priorCandidate, Base: job.Base, Digest: digest}
		if i == 1 {
			worker.AdoptedBy = candidate
			want.Candidate = candidate
		}
		want.Workers = append(slices.Clone(priorWorkers), worker)
		version = rec.upload.Progress.Version
		if version == expect {
			t.Fatalf("progress upload %d reused preceding version %s", i+1, expect)
		}
		assertProgressSummary(t, &rec.upload.Progress, ref, version, expect, want)
		meta = devProgressMeta(t, pr, version)
		if meta.Start != want.Start || meta.Candidate != want.Candidate || meta.Base != want.Base ||
			meta.Digest != want.Digest || meta.Target != "" || !slices.Equal(meta.Workers, want.Workers) {
			t.Fatalf("progress metadata at %s = %+v, want %+v", version, meta, want)
		}
		expect = version
	}
	return version, meta
}

// TestDevProgressResumesIntegratedCandidateOnFreshRunner covers the first
// save on a fresh formal head (首次) plus a target advance between the two
// Runners (目标推进): the interrupted candidate stays saved on the original
// target, the formal branch never appears, and the next Runner's real Lead
// workspace holds the candidate's files together with the advanced target.
func TestDevProgressResumesIntegratedCandidateOnFreshRunner(t *testing.T) {
	useDevProgressSandboxStandin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "progress recovery", "implement feature.txt", "devprogress")
	if err != nil {
		t.Fatal(err)
	}
	httpd, uploads := serveCaptureProgress(t, desk, false)
	defer httpd.Close()

	oldRuntime := t.TempDir()
	oldCap := &progressTeamCapture{}
	cfg := node.Config{Server: httpd.URL, Runtime: oldRuntime, Capacity: 1, PollSeconds: 1, Models: integrateThenInterruptModels(t, t.TempDir(), waitForProgress(httpd, 1))}
	if err := node.Serve(ctx, cfg, "secret", "", true, oldCap.run); err == nil ||
		!strings.Contains(err.Error(), "fixture interrupted after integration") {
		t.Fatalf("original failure did not surface after integration: %v", err)
	}
	oldCap.saver(t) // the Team drove the save through the sink's ProgressSaver
	oldJob := oldCap.last(t)
	candidate := readLeadFile(t, oldRuntime, oldJob.Claim, "integrated")
	if !p.GitOID(candidate) || candidate == oldJob.Base {
		t.Fatalf("Lead did not integrate a candidate: %q", candidate)
	}
	if err := os.RemoveAll(oldRuntime); err != nil {
		t.Fatal(err)
	}

	ref := devProgressIssueRef(t, issue.ID)
	tip, meta := assertProgressRound(t, project, uploads(), oldJob, oldJob.Base, "", candidate, oldJob.Digest, "", "integrated", nil)
	assertProgressRef(t, project, ref, tip)
	assertFormalUntouched(t, project, oldJob.Branch, candidate)

	// The next Runner starts on an empty machine and an advanced target.
	newBase := advanceTarget(t, project)
	if err := desk.Act(ctx, p.Action{Action: "resume", Project: project.Name, Issue: issue.ID}); err != nil {
		t.Fatal(err)
	}
	const resumedMarker = "fixture verified resumed progress and advanced target"
	check := `test "$(cat feature.txt)" = integrated && test "$(cat upstream.txt)" = 'new target' && git merge-base --is-ancestor ` + candidate + ` HEAD && git merge-base --is-ancestor ` + newBase + ` HEAD && { git rev-parse HEAD; git merge-base ` + candidate + ` HEAD; git merge-base ` + newBase + ` HEAD; } > "$TMPDIR/resumed-head"`
	newRuntime := t.TempDir()
	newCap := &reviewJobCapture{}
	cfg.Runtime = newRuntime
	cfg.Models = resumeCheckModels(t, t.TempDir(), check, resumedMarker)
	err = node.Serve(ctx, cfg, "secret", "", true, newCap.run)
	job := newCap.last(t)
	if job.Claim == oldJob.Claim || job.Head != "" || job.Base != newBase {
		t.Fatalf("new claim did not resume with an empty formal head and the current target: Claim=%s Head=%q Base=%q, want %q Base=%q; Runner: %v",
			job.Claim, job.Head, job.Base, oldJob.Claim, newBase, err)
	}
	assertJobProgress(t, job, ref, tip, meta)
	if err == nil || !strings.Contains(err.Error(), resumedMarker) {
		t.Fatalf("new Team did not start from the saved code and current target: %v", err)
	}
	// The target advanced between the Runners, so the resumed workspace is
	// a fresh alignment, not the old candidate. The alignment HEAD only
	// exists in the Lead's own workspace — it is not pushed anywhere the
	// project repo can see — so the ancestry proof is produced inside the
	// Lead script (its merge-base checks gate the marker above) and the
	// proof file carries HEAD plus the two merge-bases for assertion here.
	proof := strings.Fields(readLeadFile(t, newRuntime, job.Claim, "resumed-head"))
	if len(proof) != 3 || !p.GitOID(proof[0]) || proof[0] == candidate || proof[1] != candidate || proof[2] != newBase {
		t.Fatalf("resumed Lead alignment proof = %v, want a HEAD distinct from candidate %s whose merge-bases with it and target %s are exactly those two sides", proof, candidate, newBase)
	}
	assertFormalUntouched(t, project, oldJob.Branch, candidate)
	assertProgressRef(t, project, ref, tip)
	if got := uploads(); len(got) != 2 {
		t.Fatalf("read-only resumption added %d unexpected progress uploads", len(got)-2)
	}
}

// TestDevProgressKeepsExistingPRHead covers resumption when the issue
// already has a formal PR head (#793): the saved candidate resumes the
// work, the PR head stays exactly where it was, and the progress save
// never publishes to the task branch.
func TestDevProgressKeepsExistingPRHead(t *testing.T) {
	useDevProgressSandboxStandin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "progress with existing pr", "implement feature.txt", "devprogress-pr")
	if err != nil {
		t.Fatal(err)
	}
	desk, branch, prHead := seedFormalHead(t, desk, ctx, project, archive)
	httpd, uploads := serveCaptureProgress(t, desk, false)
	defer httpd.Close()

	oldRuntime := t.TempDir()
	oldCap := &progressTeamCapture{}
	cfg := node.Config{Server: httpd.URL, Runtime: oldRuntime, Capacity: 1, PollSeconds: 1, Models: integrateThenInterruptModels(t, t.TempDir(), waitForProgress(httpd, 1))}
	err = node.Serve(ctx, cfg, "secret", "", true, oldCap.run)
	resumeAfterInterrupt(t, desk, ctx, project, issue.ID, "fixture interrupted after integration", err)
	oldJob := oldCap.last(t)
	if oldJob.Head != prHead {
		t.Fatalf("claim Head = %q, want the existing PR head %q", oldJob.Head, prHead)
	}
	candidate := readLeadFile(t, oldRuntime, oldJob.Claim, "integrated")
	if err := os.RemoveAll(oldRuntime); err != nil {
		t.Fatal(err)
	}
	ref := devProgressIssueRef(t, issue.ID)
	tip, meta := assertProgressRound(t, project, uploads(), oldJob, prHead, "", candidate, oldJob.Digest, "", "integrated", nil)
	assertProgressRef(t, project, ref, tip)
	assertFormalUntouchedExcept(t, project, branch, prHead, candidate)

	const resumedMarker = "fixture verified resumed progress beside existing pr"
	check := `test "$(cat feature.txt)" = integrated && test "$(cat prhead.txt)" = "reserved pr head" && git rev-parse HEAD > "$TMPDIR/resumed-head"`
	newCap := &reviewJobCapture{}
	cfg.Runtime = t.TempDir()
	cfg.Models = resumeCheckModels(t, t.TempDir(), check, resumedMarker)
	err = node.Serve(ctx, cfg, "secret", "", true, newCap.run)
	job := newCap.last(t)
	if job.Claim == oldJob.Claim || job.Head != prHead {
		t.Fatalf("resumed claim did not get a new lease at unchanged PR head %s: Head=%q", prHead, job.Head)
	}
	assertJobProgress(t, job, ref, tip, meta)
	if err == nil || !strings.Contains(err.Error(), resumedMarker) {
		t.Fatalf("new Team did not resume from the saved candidate: %v", err)
	}
	if head := readLeadFile(t, cfg.Runtime, job.Claim, "resumed-head"); head != candidate {
		t.Fatalf("Lead workspace HEAD = %s, want the saved candidate %s", head, candidate)
	}
	assertFormalUntouchedExcept(t, project, branch, prHead, candidate)
	assertProgressRef(t, project, ref, tip)
	if got := uploads(); len(got) != 2 {
		t.Fatalf("read-only resumption added %d unexpected progress uploads", len(got)-2)
	}
}

// assertFormalUntouchedExcept is assertFormalUntouched for an issue that
// already owns a formal task branch: the branch must still point at the
// original PR head and never at the candidate.
func assertFormalUntouchedExcept(t *testing.T, pr p.Project, branch, prHead, candidate string) {
	t.Helper()
	if got := git(t, pr.Path, "rev-parse", "refs/heads/"+branch); got != prHead {
		t.Fatalf("formal task branch %s = %s, want the untouched PR head %s", branch, got, prHead)
	}
	if got := git(t, pr.Path, "rev-parse", "main"); got == candidate {
		t.Fatal("the target branch points at the development candidate")
	}
}

// TestDevProgressSurvivesFormalChangesThenRedelivers covers the formal
// rollback path (#627): the direct cv_review path integrates and saves, the
// Reviewer formally requests changes, the run is interrupted; the next
// Runner resumes from the saved candidate, the Reviewer re-judges fresh and
// the issue completes a normal delivery. The re-save on the second claim
// compare-and-swaps against the first confirmed version.
func TestDevProgressSurvivesFormalChangesThenRedelivers(t *testing.T) {
	useDevProgressSandboxStandin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "progress across changes", "implement feature.txt", "devprogress-changes")
	if err != nil {
		t.Fatal(err)
	}
	httpd, uploads := serveCaptureProgress(t, desk, false)
	defer httpd.Close()

	bin := t.TempDir()
	leadPre := `
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 24; }
if [ -f "$TMPDIR/reviewed" ]; then
  echo 'fixture interrupted after formal changes' >&2
  exit 25
fi
if [ -f "$TMPDIR/assigned" ]; then
  ` + waitForProgress(httpd, 1) + `
  touch "$TMPDIR/reviewed"
  call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"review the feature"}}}'
  exit $?
fi
`
	models := reviewRunnerModels(t, bin, leadPre, "printf integrated > feature.txt\n", "")
	models.Reviewer = fake(t, bin, "reviewer", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_changes","arguments":{"summary":"missing docs"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	oldCap := &progressTeamCapture{}
	oldRuntime := t.TempDir()
	cfg := node.Config{Server: httpd.URL, Runtime: oldRuntime, Capacity: 1, PollSeconds: 1, Models: models}
	if err := node.Serve(ctx, cfg, "secret", "", true, oldCap.run); err == nil ||
		!strings.Contains(err.Error(), "fixture interrupted after formal changes") {
		t.Fatalf("original failure did not surface after the formal changes: %v", err)
	}
	oldJob := oldCap.last(t)
	history := reviewHistory(t, httpd.URL, project.Name, issue.ID)
	if len(history) != 1 || history[0].Decision != "changes" || history[0].Base != oldJob.Base || history[0].Digest != oldJob.Digest {
		t.Fatalf("formal changes not recorded against the first candidate: %+v", history)
	}
	candidate := history[0].Head
	ref := devProgressIssueRef(t, issue.ID)
	tip, meta := assertProgressRound(t, project, uploads(), oldJob, oldJob.Base, "", candidate, oldJob.Digest, "", "integrated", nil)
	assertProgressRef(t, project, ref, tip)
	assertFormalUntouched(t, project, oldJob.Branch, candidate)
	if err := os.RemoveAll(oldRuntime); err != nil {
		t.Fatal(err)
	}

	if err := desk.Act(ctx, p.Action{Action: "resume", Project: project.Name, Issue: issue.ID}); err != nil {
		t.Fatal(err)
	}
	const approvedSummary = "docs verified on the new candidate"
	bin2 := t.TempDir()
	// The rollback conclusion is real feedback: the second round truly
	// changes the file and goes through review again, producing a new
	// candidate on top of the saved one. cv_integrate only executes when
	// the turn is handed back, so the worker's integrated-docs file only
	// reaches this workspace on the turn after the integrate request.
	leadPre2 := `
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 23; }
if [ -f "$TMPDIR/assigned" ]; then
  if [ -f "$TMPDIR/reviewed" ]; then
    # cv_review already returned and the delivery went through; stay idle.
    call '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"cv_wait","arguments":{}}}'
    exit $?
  fi
  if [ -f "$TMPDIR/integrated" ]; then
    # Only after the hand-back integrate does the worker's file exist here.
    test "$(cat feature.txt)" = integrated-docs || exit 26
    git rev-parse HEAD > "$TMPDIR/review-head"
    touch "$TMPDIR/reviewed"
    call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"review the documented feature"}}}'
    exit $?
  fi
  if [ -f "$TMPDIR/waited" ]; then
    ` + waitForProgress(httpd, 3) + `
    touch "$TMPDIR/integrated"
    call '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_integrate","arguments":{}}}' || exit 24
    exit 0
  fi
  touch "$TMPDIR/waited"
  call '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"cv_wait","arguments":{}}}'
  exit $?
fi
# The workspace must have resumed from the saved candidate before any of
# this round's work: the round-one content is what the worker builds on.
test "$(cat feature.txt)" = integrated && test "$(git rev-parse HEAD)" = ` + candidate + ` || exit 26
touch "$TMPDIR/assigned"
call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"add the docs"}],"spec":"resume"}}}'
exit $?
`
	models2 := reviewRunnerModels(t, bin2, leadPre2, `test "$(cat feature.txt)" = integrated
printf integrated-docs > feature.txt
`, approvedSummary)
	models2.Reviewer = fake(t, bin2, "reviewer", fmt.Sprintf(`cat >/dev/null
test "$(cat feature.txt)" = integrated-docs
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":%q}}}' "$CLICKVIBE_MCP" >/dev/null
`, approvedSummary))
	newCap := &reviewJobCapture{}
	cfg.Runtime, cfg.Models = t.TempDir(), models2
	run2, captured2 := captureTeamFiles(t, newCap.run, "lead/review-head")
	if err := node.Serve(ctx, cfg, "secret", "", true, run2); err != nil {
		t.Fatalf("resumed claim did not complete delivery: %v", err)
	}
	job := newCap.last(t)
	if job.Claim == oldJob.Claim || job.Head != "" || job.Base != oldJob.Base || job.Digest != oldJob.Digest {
		t.Fatalf("resumed claim has unexpected formal head, baseline or digest: Head=%q Base=%s Digest=%s", job.Head, job.Base, job.Digest)
	}
	assertJobProgress(t, job, ref, tip, meta)
	records := uploads()
	if len(records) != 4 {
		t.Fatalf("got %d progress uploads, want one handback and one adoption in each round", len(records))
	}
	heads := captured2["lead/review-head"]
	if len(heads) != 1 {
		t.Fatalf("captured %d lead review heads, want the one the Lead sent for review", len(heads))
	}
	newCandidate := strings.TrimSpace(heads[0])
	if !p.GitOID(newCandidate) {
		t.Fatalf("lead review head %q is not a git object id", newCandidate)
	}
	if newCandidate == candidate {
		t.Fatal("the second round reviewed the original candidate")
	}
	assertProgressRound(t, project, records[2:], job, candidate, candidate, newCandidate, oldJob.Digest, tip, "integrated-docs", meta.Workers)
	// The formal changes conclusion is followed by a fresh approval of the
	// candidate the Lead sent, and that code reaches the target.
	history = reviewHistory(t, httpd.URL, project.Name, issue.ID)
	if len(history) != 2 || history[0].Decision != "changes" || history[0].Head != candidate ||
		history[1].Decision != "approve" || history[1].Head != newCandidate ||
		history[1].Base != job.Base || history[1].Digest != job.Digest {
		t.Fatalf("review history after resumption: %+v", history)
	}
	assertProgressAncestor(t, project, newCandidate, git(t, project.Path, "rev-parse", "main"))
	verifyDeliveredContent(t, project, issue.ID, archive, job.Branch, "integrated-docs")
	// Formal acceptance with no pending work cleans the progress up by the
	// expected old value; the delivered history stays the project's own.
	devProgressAbsent(t, project, issue.ID)
}

// TestDevProgressWithoutIntegrationKeepsOriginalPath is the no-progress
// control (#791). A legacy handback or a v2 interruption before dispatch
// leaves no progress. The next Runner starts at the reusable formal head.
func TestDevProgressWithoutIntegrationKeepsOriginalPath(t *testing.T) {
	t.Run("legacy_worker_handback", func(t *testing.T) { testDevProgressWithoutIntegration(t, true) })
	t.Run("v2_before_dispatch", func(t *testing.T) { testDevProgressWithoutIntegration(t, false) })
}

func testDevProgressWithoutIntegration(t *testing.T, legacy bool) {
	useDevProgressSandboxStandin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "no progress control", "implement feature.txt", "devprogress-none")
	if err != nil {
		t.Fatal(err)
	}
	desk, branch, prHead := seedFormalHead(t, desk, ctx, project, archive)
	httpd, uploads := serveCaptureProgress(t, desk, legacy)
	defer httpd.Close()

	const interruptMarker = "fixture interrupted before integration"
	models := resumeCheckModels(t, t.TempDir(), `test "$(cat prhead.txt)" = "reserved pr head"`, interruptMarker)
	wantFormat := p.ProgressFormatV2
	if legacy {
		wantFormat = ""
		models = reviewRunnerModels(t, t.TempDir(), `
if [ -f "$TMPDIR/assigned" ]; then
  if [ ! -f "$TMPDIR/waited" ]; then
    touch "$TMPDIR/waited"
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_wait","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null
    exit 0
  fi
  echo '`+interruptMarker+`' >&2
  exit 25
fi
`, ":\n", "unexpected approval")
	}
	oldCap := &progressTeamCapture{}
	cfg := node.Config{Server: httpd.URL, Runtime: t.TempDir(), Capacity: 1, PollSeconds: 1, Models: models}
	err = node.Serve(ctx, cfg, "secret", "", true, oldCap.run)
	resumeAfterInterrupt(t, desk, ctx, project, issue.ID, interruptMarker, err)
	oldJob := oldCap.last(t)
	if oldJob.ProgressFormat != wantFormat || oldJob.Progress != nil || oldJob.Head != prHead {
		t.Fatalf("initial claim Head=%q Format=%q Progress=%+v, want %s %q nil", oldJob.Head, oldJob.ProgressFormat, oldJob.Progress, prHead, wantFormat)
	}
	if err := os.RemoveAll(cfg.Runtime); err != nil {
		t.Fatal(err)
	}
	devProgressAbsent(t, project, issue.ID)
	if got := uploads(); len(got) != 0 {
		t.Fatalf("an empty run uploaded progress %d times", len(got))
	}
	assertFormalUntouchedExcept(t, project, branch, prHead, "")

	const originalMarker = "fixture verified original start path"
	newCap := &reviewJobCapture{}
	cfg.Runtime = t.TempDir()
	cfg.Models = resumeCheckModels(t, t.TempDir(), `test ! -e feature.txt && test "$(cat prhead.txt)" = "reserved pr head" && test "$(git rev-parse HEAD)" = `+prHead, originalMarker)
	err = node.Serve(ctx, cfg, "secret", "", true, newCap.run)
	job := newCap.last(t)
	if job.Claim == oldJob.Claim || job.Head != prHead || job.Progress != nil || job.ProgressFormat != wantFormat {
		t.Fatalf("no-progress resume changed the start path: Head=%q Progress=%+v, want Head=%s nil", job.Head, job.Progress, prHead)
	}
	if err == nil || !strings.Contains(err.Error(), originalMarker) {
		t.Fatalf("next Team did not follow the original start path: %v", err)
	}
	assertFormalUntouchedExcept(t, project, branch, prHead, "")
	devProgressAbsent(t, project, issue.ID)
	if got := uploads(); len(got) != 0 {
		t.Fatalf("read-only resumption uploaded progress %d times", len(got))
	}
}

// TestDevProgressUploadFailureKeepsOriginalFailure covers the upload
// failure path: the save is refused before the Server applies it, the
// original exit reason still surfaces, nothing is falsely reported as
// saved, and the next Runner takes the original start path.
func TestDevProgressUploadFailureKeepsOriginalFailure(t *testing.T) {
	useDevProgressSandboxStandin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "progress upload failure", "implement feature.txt", "devprogress-fail")
	if err != nil {
		t.Fatal(err)
	}
	httpd, attempts := serveRefuseProgress(t, desk)
	defer httpd.Close()

	oldCap := &progressTeamCapture{}
	cfg := node.Config{Server: httpd.URL, Runtime: t.TempDir(), Capacity: 1, PollSeconds: 1, Models: integrateThenInterruptModels(t, t.TempDir(), "")}
	err = node.Serve(ctx, cfg, "secret", "", true, oldCap.run)
	oldJob := oldCap.last(t)
	candidate := ""
	if b, readErr := os.ReadFile(filepath.Join(cfg.Runtime, oldJob.Claim, "tmp", "lead", "integrated")); readErr == nil {
		candidate = strings.TrimSpace(string(b))
	}
	if err == nil || !strings.Contains(err.Error(), "fixture interrupted after integration") {
		t.Fatalf("the refused save masked or replaced the original failure: %v", err)
	}
	devProgressAbsent(t, project, issue.ID)
	tip := git(t, project.Path, "rev-parse", "main")
	if candidate != "" && candidate != oldJob.Base && candidate != tip {
		assertFormalUntouched(t, project, oldJob.Branch, candidate)
	}
	if n := attempts(); n < 1 {
		t.Fatalf("the integration save never attempted an upload (attempts=%d)", n)
	}

	if err := desk.Act(ctx, p.Action{Action: "resume", Project: project.Name, Issue: issue.ID}); err != nil {
		t.Fatal(err)
	}
	const originalMarker = "fixture verified start path after failed upload"
	newCap := &reviewJobCapture{}
	cfg.Runtime = t.TempDir()
	cfg.Models = resumeCheckModels(t, t.TempDir(), `test ! -e feature.txt`, originalMarker)
	err = node.Serve(ctx, cfg, "secret", "", true, newCap.run)
	job := newCap.last(t)
	if job.Progress != nil {
		t.Fatalf("a refused upload was reported as saved progress: %+v", job.Progress)
	}
	if err == nil || !strings.Contains(err.Error(), originalMarker) {
		t.Fatalf("next Team did not follow the original start path: %v", err)
	}
	devProgressAbsent(t, project, issue.ID)
}
