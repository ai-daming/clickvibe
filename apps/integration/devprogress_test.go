package integration

// Cross-Runner development-progress regressions for #689: an already
// integrated candidate is saved as development progress the moment the
// integration succeeds (via cv_integrate or the direct cv_review path),
// before checks and Reviewer. Any later interruption — model failure,
// timeout, formal changes, machine switch — lets the next Runner resume
// from the saved candidate under an ordinary claim, without touching the
// formal task branch, Job.Head, the Handoff or the delivery record.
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
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
func serveCaptureProgress(t *testing.T, desk *server.Server) (*httptest.Server, func() []progressUploadRecord) {
	t.Helper()
	handler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())
	var mu sync.Mutex
	var uploads []progressUploadRecord
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					w.WriteHeader(rec.Code)
					_, _ = w.Write(rec.Body.Bytes())
					mu.Lock()
					uploads = append(uploads, progressUploadRecord{upload: up, status: rec.Code})
					mu.Unlock()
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

// devProgressTip reads the progress ref for the issue and verifies the
// internal commit's gates: empty tree, single real-candidate parent whose
// own message is a code commit, parseable metadata. It returns the commit
// OID (the confirmed Version) and its metadata.
func devProgressTip(t *testing.T, pr p.Project, issueID string) (string, p.ProgressCommitMeta) {
	t.Helper()
	ref := devProgressIssueRef(t, issueID)
	out, err := gitE(t, pr.Path, "rev-parse", "--verify", ref)
	if err != nil {
		t.Fatalf("progress ref %s absent: %v", ref, err)
	}
	tip := strings.TrimSpace(out)
	if tree := git(t, pr.Path, "rev-parse", tip+"^{tree}"); tree != p.EmptyTreeOID {
		t.Fatalf("internal progress commit %s carries tree %s, want the empty tree", tip, tree)
	}
	parent := git(t, pr.Path, "rev-parse", tip+"^")
	msg := git(t, pr.Path, "log", "-1", "--format=%B", tip)
	meta, ok := p.ParseProgressCommitMessage(msg)
	if !ok {
		t.Fatalf("internal progress commit %s message is not progress metadata: %q", tip, msg)
	}
	if meta.Candidate != parent {
		t.Fatalf("internal progress commit parent = %s, want the candidate %s", parent, meta.Candidate)
	}
	if err := p.ProgressCommitMetaValid(meta); err != nil {
		t.Fatalf("invalid progress commit metadata: %v", err)
	}
	if meta.Target != "" {
		t.Fatalf("internal progress commit records Target %s, want it left empty this wave", meta.Target)
	}
	codeMsg := git(t, pr.Path, "log", "-1", "--format=%B", parent)
	if strings.HasPrefix(strings.TrimSpace(codeMsg), p.ProgressMessageType) {
		t.Fatalf("candidate %s is itself an internal progress commit; history must stay the project's real history", parent)
	}
	return tip, meta
}

// devProgressAbsent asserts no development progress exists for the issue.
func devProgressAbsent(t *testing.T, pr p.Project, issueID string) {
	t.Helper()
	ref := devProgressIssueRef(t, issueID)
	if _, err := gitE(t, pr.Path, "rev-parse", "--verify", ref); err == nil {
		t.Fatalf("progress ref %s exists although no candidate was integrated", ref)
	}
}

// devProgressSources asserts the recorded contribution sources carry this
// round's real contributions: at least one and at most
// protocol.ProgressMaxSources entries, each a unique full OID and an
// ancestor of the candidate, and every one of this round's worker commits
// (the non-merge "task: worker" commits between the recorded base and the
// candidate) included. Sources are not required to equal the whole
// base..candidate range: commits the candidate may have picked up from a
// historical PR or the Lead's alignment merge are not forced into the
// list, and a contribution range wider than the bound is the producer's
// truncation, not an error.
func devProgressSources(t *testing.T, pr p.Project, base, candidate string, sources []string) {
	t.Helper()
	if _, err := gitE(t, pr.Path, "merge-base", "--is-ancestor", base, candidate); err != nil {
		t.Fatalf("candidate %s does not descend from recorded base %s: %v", candidate, base, err)
	}
	if len(sources) == 0 || len(sources) > p.ProgressMaxSources {
		t.Fatalf("progress has %d sources, outside the 1..%d bound", len(sources), p.ProgressMaxSources)
	}
	seen := make(map[string]bool, len(sources))
	for _, s := range sources {
		if !p.GitOID(s) {
			t.Fatalf("progress source %q is not a full commit OID", s)
		}
		if seen[s] {
			t.Fatalf("progress source %s is recorded twice", s)
		}
		seen[s] = true
		if _, err := gitE(t, pr.Path, "merge-base", "--is-ancestor", s, candidate); err != nil {
			t.Fatalf("progress source %s is not an ancestor of candidate %s: %v", s, candidate, err)
		}
	}
	round := strings.Fields(git(t, pr.Path, "rev-list", "--no-merges", "--fixed-strings",
		"--grep", "task: worker", base+".."+candidate))
	if len(round) == 0 {
		t.Fatalf("no worker commits between recorded base %s and candidate %s", base, candidate)
	}
	for _, c := range round {
		if !seen[c] {
			t.Fatalf("this round's worker commit %s is missing from the progress sources %v", c, sources)
		}
	}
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
func integrateThenInterruptModels(t *testing.T, bin string) p.Models {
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

// resumeCheckModels builds models whose Lead verifies, on its first turn
// after the workers, that the resumed workspace carries the saved
// candidate's files (check must exit nonzero otherwise and may capture
// git rev-parse HEAD), then stops with a fixture marker.
func resumeCheckModels(t *testing.T, bin, check, marker string) p.Models {
	t.Helper()
	lead := fake(t, bin, "lead", `cat >/dev/null
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 23; }
if [ -f "$TMPDIR/assigned" ]; then
  `+check+` || exit 26
  echo '`+marker+`' >&2
  exit 27
fi
touch "$TMPDIR/assigned"
call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"verify resumed progress"}],"spec":"resume from saved progress"}}}'
`)
	// The worker signals completion through the same tool the real flow
	// uses, so the Lead's cv_wait returns deterministically instead of the
	// fixture riding out the model timeout.
	worker := fake(t, bin, "worker", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"verified"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	reviewer := fake(t, bin, "reviewer", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"unexpected approval"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	return p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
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

// assertJobProgress asserts the resumed claim carries the saved progress
// block and nothing else: no synthesized approval, no upload-only fields.
func assertJobProgress(t *testing.T, job p.Job, ref, candidate, savedBase, digest, version string) {
	t.Helper()
	got := job.Progress
	if got == nil {
		t.Fatal("claim carries no Job.Progress although a candidate was saved")
	}
	if got.Ref != ref {
		t.Fatalf("Progress.Ref = %q, want %q", got.Ref, ref)
	}
	if got.Candidate != candidate {
		t.Fatalf("Progress.Candidate = %q, want the saved candidate %q", got.Candidate, candidate)
	}
	if got.Base != savedBase {
		t.Fatalf("Progress.Base = %q, want the integration target %q", got.Base, savedBase)
	}
	if got.Target != "" {
		t.Fatalf("Progress.Target = %q, want it left empty this wave", got.Target)
	}
	if got.Digest != digest {
		t.Fatalf("Progress.Digest = %q, want the issue digest %q", got.Digest, digest)
	}
	if got.Version != version {
		t.Fatalf("Progress.Version = %q, want the confirmed tip %q", got.Version, version)
	}
	if got.Expect != "" {
		t.Fatalf("Progress.Expect = %q on the claim side, want it reserved for uploads", got.Expect)
	}
	if err := got.Valid(); err != nil {
		t.Fatalf("claimed progress block is invalid: %v", err)
	}
	if job.Handoff != nil {
		t.Fatalf("progress synthesized a Handoff: %+v — progress never grants approval", job.Handoff)
	}
}

// assertProgressUpload asserts one captured upload matches the repo facts.
func assertProgressUpload(t *testing.T, rec progressUploadRecord, ref, candidate, savedBase, digest, version, expect string) {
	t.Helper()
	if rec.status != http.StatusOK {
		t.Fatalf("progress upload answered %d, want 200", rec.status)
	}
	up := rec.upload
	if err := up.Progress.Valid(); err != nil {
		t.Fatalf("uploaded progress invalid: %v", err)
	}
	if up.Progress.Ref != ref || up.Progress.Candidate != candidate ||
		up.Progress.Base != savedBase || up.Progress.Digest != digest ||
		up.Progress.Version != version || up.Progress.Expect != expect || up.Progress.Target != "" {
		t.Fatalf("uploaded progress = %+v, want Ref=%s Candidate=%s Base=%s Digest=%s Version=%s Expect=%q Target=",
			up.Progress, ref, candidate, savedBase, digest, version, expect)
	}
}

// TestDevProgressResumesIntegratedCandidateOnFreshRunner covers the first
// save on a fresh formal head (首次) plus a target advance between the two
// Runners (目标推进): the interrupted candidate stays saved on the original
// target, the formal branch never appears, and the next Runner's real Lead
// workspace holds the candidate's files together with the advanced target.
func TestDevProgressResumesIntegratedCandidateOnFreshRunner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "progress recovery", "implement feature.txt", "devprogress")
	if err != nil {
		t.Fatal(err)
	}
	httpd, uploads := serveCaptureProgress(t, desk)
	defer httpd.Close()

	oldRuntime := t.TempDir()
	oldCap := &progressTeamCapture{}
	cfg := node.Config{Server: httpd.URL, Runtime: oldRuntime, Capacity: 1, PollSeconds: 1, Models: integrateThenInterruptModels(t, t.TempDir())}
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
	tip, meta := devProgressTip(t, project, issue.ID)
	devProgressSources(t, project, oldJob.Base, candidate, meta.Sources)
	if meta.Base != oldJob.Base || meta.Digest != oldJob.Digest || meta.Candidate != candidate {
		t.Fatalf("progress metadata = %+v, want Base=%s Digest=%s Candidate=%s",
			meta, oldJob.Base, oldJob.Digest, candidate)
	}
	assertFormalUntouched(t, project, oldJob.Branch, candidate)

	got := uploads()
	if len(got) != 1 {
		t.Fatalf("captured %d progress uploads, want exactly the one save", len(got))
	}
	assertProgressUpload(t, got[0], ref, candidate, oldJob.Base, oldJob.Digest, tip, "")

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
	assertJobProgress(t, job, ref, candidate, oldJob.Base, oldJob.Digest, tip)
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
	if tip2, _ := devProgressTip(t, project, issue.ID); tip2 != tip {
		t.Fatalf("resumption moved the progress ref to %s, want %s untouched", tip2, tip)
	}
	if got := uploads(); len(got) != 1 {
		t.Fatalf("resumption uploaded progress %d more times without a new integration", len(got)-1)
	}
}

// TestDevProgressKeepsExistingPRHead covers resumption when the issue
// already has a formal PR head (#793): the saved candidate resumes the
// work, the PR head stays exactly where it was, and the progress save
// never publishes to the task branch.
func TestDevProgressKeepsExistingPRHead(t *testing.T) {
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
	httpd, uploads := serveCaptureProgress(t, desk)
	defer httpd.Close()

	oldRuntime := t.TempDir()
	oldCap := &progressTeamCapture{}
	cfg := node.Config{Server: httpd.URL, Runtime: oldRuntime, Capacity: 1, PollSeconds: 1, Models: integrateThenInterruptModels(t, t.TempDir())}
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
	tip, meta := devProgressTip(t, project, issue.ID)
	devProgressSources(t, project, oldJob.Base, candidate, meta.Sources)
	assertFormalUntouchedExcept(t, project, branch, prHead, candidate)
	if got := uploads(); len(got) != 1 {
		t.Fatalf("captured %d progress uploads, want exactly the one save", len(got))
	}

	if err := desk.Act(ctx, p.Action{Action: "resume", Project: project.Name, Issue: issue.ID}); err != nil {
		t.Fatal(err)
	}
	const resumedMarker = "fixture verified resumed progress beside existing pr"
	check := `test "$(cat feature.txt)" = integrated && git rev-parse HEAD > "$TMPDIR/resumed-head"`
	newCap := &reviewJobCapture{}
	cfg.Runtime = t.TempDir()
	cfg.Models = resumeCheckModels(t, t.TempDir(), check, resumedMarker)
	err = node.Serve(ctx, cfg, "secret", "", true, newCap.run)
	job := newCap.last(t)
	if job.Head != prHead {
		t.Fatalf("resumed claim Head = %q, want the untouched PR head %q", job.Head, prHead)
	}
	assertJobProgress(t, job, devProgressIssueRef(t, issue.ID), candidate, oldJob.Base, oldJob.Digest, tip)
	if err == nil || !strings.Contains(err.Error(), resumedMarker) {
		t.Fatalf("new Team did not resume from the saved candidate: %v", err)
	}
	if head := readLeadFile(t, cfg.Runtime, job.Claim, "resumed-head"); head != candidate {
		t.Fatalf("Lead workspace HEAD = %s, want the saved candidate %s", head, candidate)
	}
	assertFormalUntouchedExcept(t, project, branch, prHead, candidate)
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
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "progress across changes", "implement feature.txt", "devprogress-changes")
	if err != nil {
		t.Fatal(err)
	}
	httpd, uploads := serveCaptureProgress(t, desk)
	defer httpd.Close()

	bin := t.TempDir()
	leadPre := `
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 24; }
if [ -f "$TMPDIR/reviewed" ]; then
  echo 'fixture interrupted after formal changes' >&2
  exit 25
fi
if [ -f "$TMPDIR/assigned" ]; then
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
	cfg := node.Config{Server: httpd.URL, Runtime: t.TempDir(), Capacity: 1, PollSeconds: 1, Models: models}
	if err := node.Serve(ctx, cfg, "secret", "", true, oldCap.run); err == nil ||
		!strings.Contains(err.Error(), "fixture interrupted after formal changes") {
		t.Fatalf("original failure did not surface after the formal changes: %v", err)
	}
	oldJob := oldCap.last(t)
	// devProgressTip returns the internal empty-tree meta commit and its
	// metadata; the real candidate is the recorded parent, never the tip.
	tip, meta := devProgressTip(t, project, issue.ID)
	candidate := meta.Candidate
	if meta.Base != oldJob.Base || meta.Digest != oldJob.Digest || meta.Candidate != candidate || meta.Candidate == tip {
		t.Fatalf("progress metadata = %+v, want Base=%s Digest=%s", meta, oldJob.Base, oldJob.Digest)
	}
	devProgressSources(t, project, oldJob.Base, candidate, meta.Sources)
	assertFormalUntouched(t, project, oldJob.Branch, candidate)
	first := uploads()
	if len(first) != 1 {
		t.Fatalf("captured %d progress uploads in round one, want one", len(first))
	}
	if first[0].upload.Progress.Version != tip {
		t.Fatalf("round-one upload Version = %s, want the confirmed tip %s", first[0].upload.Progress.Version, tip)
	}
	if h := reviewHistory(t, httpd.URL, project.Name, issue.ID); len(h) != 1 || h[0].Decision != "changes" {
		t.Fatalf("formal changes not recorded: %+v", h)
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
    touch "$TMPDIR/reviewed"
    call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"review the documented feature"}}}'
    exit $?
  fi
  if [ -f "$TMPDIR/waited" ]; then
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
test "$(cat feature.txt)" = integrated || exit 26
touch "$TMPDIR/assigned"
call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"add the docs"}],"spec":"resume"}}}'
exit $?
`
	models2 := reviewRunnerModels(t, bin2, leadPre2, "printf integrated-docs > feature.txt\n", approvedSummary)
	newCap := &reviewJobCapture{}
	cfg.Runtime, cfg.Models = t.TempDir(), models2
	if err := node.Serve(ctx, cfg, "secret", "", true, newCap.run); err != nil {
		t.Fatalf("resumed claim did not complete delivery: %v", err)
	}
	job := newCap.last(t)
	// The claim side still carries the state as of the claim: the saved
	// candidate from round one, before the new work existed.
	assertJobProgress(t, job, devProgressIssueRef(t, issue.ID), candidate, oldJob.Base, oldJob.Digest, tip)
	// The second round produced a genuinely new candidate and compare-and-
	// swapped the ref from the first confirmed version.
	second := uploads()
	if len(second) != 2 {
		t.Fatalf("captured %d progress uploads, want the round-one save plus the round-two save of the new candidate", len(second))
	}
	// Serve completed the formal delivery, so the progress ref is already
	// cleaned up on the Server — the round-two ref value and metadata can
	// only be read from the second upload's success response, never from
	// the project repo after the fact.
	up2 := second[1].upload.Progress
	tip2, newCandidate := up2.Version, up2.Candidate
	if newCandidate == candidate {
		t.Fatalf("round-two candidate %s equals the round-one candidate; the rollback round did no real work", newCandidate)
	}
	assertProgressUpload(t, second[1], devProgressIssueRef(t, issue.ID), newCandidate, oldJob.Base, oldJob.Digest, tip2, tip)
	devProgressSources(t, project, oldJob.Base, newCandidate, up2.Sources)
	// The formal changes conclusion is not an approval: the Reviewer judged
	// the new candidate fresh and only then delivered.
	history := reviewHistory(t, httpd.URL, project.Name, issue.ID)
	if len(history) != 2 || history[0].Decision != "changes" || history[1].Decision != "approve" || history[1].Head != newCandidate {
		t.Fatalf("review history after resumption: %+v", history)
	}
	verifyDeliveredContent(t, project, issue.ID, archive, job.Branch, "integrated-docs")
	// Formal acceptance with no pending work cleans the progress up by the
	// expected old value; the delivered history stays the project's own.
	devProgressAbsent(t, project, issue.ID)
}

// TestDevProgressWithoutIntegrationKeepsOriginalPath is the no-progress
// control (#791): an interruption before any integration saves nothing, so
// the next Runner takes the original start path with the reusable formal
// head — no progress block, no synthesized work, no task-branch movement.
func TestDevProgressWithoutIntegrationKeepsOriginalPath(t *testing.T) {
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
	httpd, uploads := serveCaptureProgress(t, desk)
	defer httpd.Close()

	oldCap := &progressTeamCapture{}
	cfg := node.Config{Server: httpd.URL, Runtime: t.TempDir(), Capacity: 1, PollSeconds: 1,
		Models: reviewRunnerModels(t, t.TempDir(), `
if [ -f "$TMPDIR/assigned" ]; then
  echo 'fixture interrupted before integration' >&2
  exit 25
fi
`, ":\n", "unexpected approval")}
	err = node.Serve(ctx, cfg, "secret", "", true, oldCap.run)
	resumeAfterInterrupt(t, desk, ctx, project, issue.ID, "fixture interrupted before integration", err)
	devProgressAbsent(t, project, issue.ID)
	if got := uploads(); len(got) != 0 {
		t.Fatalf("an empty run uploaded progress %d times", len(got))
	}
	assertFormalUntouchedExcept(t, project, branch, prHead, "")

	if err := desk.Act(ctx, p.Action{Action: "resume", Project: project.Name, Issue: issue.ID}); err != nil {
		t.Fatal(err)
	}
	const originalMarker = "fixture verified original start path"
	newCap := &reviewJobCapture{}
	cfg.Runtime = t.TempDir()
	cfg.Models = resumeCheckModels(t, t.TempDir(), `test ! -e feature.txt`, originalMarker)
	err = node.Serve(ctx, cfg, "secret", "", true, newCap.run)
	job := newCap.last(t)
	if job.Head != prHead || job.Progress != nil {
		t.Fatalf("no-progress resume changed the start path: Head=%q Progress=%+v, want Head=%s nil", job.Head, job.Progress, prHead)
	}
	if err == nil || !strings.Contains(err.Error(), originalMarker) {
		t.Fatalf("next Team did not follow the original start path: %v", err)
	}
	assertFormalUntouchedExcept(t, project, branch, prHead, "")
	devProgressAbsent(t, project, issue.ID)
}

// TestDevProgressUploadFailureKeepsOriginalFailure covers the upload
// failure path: the save is refused before the Server applies it, the
// original exit reason still surfaces, nothing is falsely reported as
// saved, and the next Runner takes the original start path.
func TestDevProgressUploadFailureKeepsOriginalFailure(t *testing.T) {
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
	cfg := node.Config{Server: httpd.URL, Runtime: t.TempDir(), Capacity: 1, PollSeconds: 1, Models: integrateThenInterruptModels(t, t.TempDir())}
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
