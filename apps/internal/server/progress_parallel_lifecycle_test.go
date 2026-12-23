package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func progressClaimHTTP(t *testing.T, s *Server, op, format string, wantStatus int) p.Job {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, execPath+op, nil)
	r.Header.Set("Authorization", "Bearer private")
	if format != "" {
		r.Header.Set(p.ProgressCapabilityHeader, format)
	}
	w := httptest.NewRecorder()
	execH(s).ServeHTTP(w, r)
	if w.Code != wantStatus {
		t.Fatalf("%s with progress format %q: HTTP %d want %d: %s", op, format, w.Code, wantStatus, w.Body.String())
	}
	var j p.Job
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil || j.Claim == "" {
			t.Fatalf("claim response: %s: %v", w.Body.String(), err)
		}
	}
	return j
}

func TestProgressClaimNegotiation(t *testing.T) {
	t.Parallel()
	t.Run("no progress", func(t *testing.T) {
		for _, format := range []string{"", p.ProgressFormatV2, "v3"} {
			s, _, _, _ := setup(t, false)
			got := progressClaimHTTP(t, s, p.ClaimWork, format, http.StatusOK)
			want := ""
			if format == p.ProgressFormatV2 {
				want = format
			}
			if got.ProgressFormat != want || got.Progress != nil {
				t.Fatalf("format %q: got %q and %+v", format, got.ProgressFormat, got.Progress)
			}
			stored, err := s.current(got.Claim, false)
			if err != nil || stored.ProgressFormat != want {
				t.Fatalf("stored capability: %q, %v", stored.ProgressFormat, err)
			}
		}
	})
	t.Run("v1 progress", func(t *testing.T) {
		for _, format := range []string{"", p.ProgressFormatV2} {
			s, f, pr, _ := setup(t, false)
			i := f.issues[0]
			version := writeProgress(t, t.Context(), pr, i.ID, seed.head, seed.base, digest(i))
			got := progressClaimHTTP(t, s, p.ClaimAny, format, http.StatusOK)
			if got.ProgressFormat != format || got.Progress == nil || got.Progress.Version != version || got.Progress.Start != "" {
				t.Fatalf("format %q: got %q and %+v", format, got.ProgressFormat, got.Progress)
			}
		}
	})
	t.Run("queue", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		parkOne(t, s, f, pr)
		j := progressClaimHTTP(t, s, p.ClaimQueue, p.ProgressFormatV2, http.StatusOK)
		if j.Queue == nil || j.ProgressFormat != "" || j.Progress != nil {
			t.Fatalf("queue job: %+v", j)
		}
	})
}

func parallelLifecycleMeta(t *testing.T, pr p.Project, i p.Issue) p.ProgressCommitMeta {
	t.Helper()
	source := progressClone(t, pr, seed.base)
	one := progressCommitFile(t, source, "one.txt", "worker one\n")
	gitTest(t, source, "checkout", "--detach", seed.base)
	two := progressCommitFile(t, source, "two.txt", "worker two\n")
	gitTest(t, pr.Path, "fetch", "--no-tags", source, one, two)
	return p.ProgressCommitMeta{
		Base: seed.base, Start: seed.base, Digest: digest(i),
		Workers: []p.ProgressWorker{
			{Session: strings.Repeat("a", 32), Member: "one", Delegation: 1, Start: seed.base, Head: one, HandedBack: true},
			{Session: strings.Repeat("b", 32), Member: "two", Delegation: 1, Start: seed.base, Head: two, HandedBack: true},
		},
	}
}

func writeParallelLifecycleProgress(t *testing.T, pr p.Project, issueID string, meta p.ProgressCommitMeta) string {
	t.Helper()
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		t.Fatal(err)
	}
	tree := gitTest(t, pr.Path, "mktree")
	args := []string{"commit-tree", tree}
	for _, parent := range meta.Parents() {
		args = append(args, "-p", parent)
	}
	version := gitTest(t, pr.Path, append(args, "-m", p.ProgressCommitMessage(meta))...)
	gitTest(t, pr.Path, "update-ref", ref, version)
	return version
}

func fetchLifecycleProgress(t *testing.T, s *Server, job p.Job) string {
	t.Helper()
	httpd := httptest.NewServer(acc639Handler(t, s))
	defer httpd.Close()
	cache := t.TempDir()
	gitTest(t, cache, "init")
	gitTest(t, cache, "-c", "http.extraHeader=Authorization: Bearer exec-secret",
		"-c", "http.extraHeader=X-ClickVibe-Claim: "+job.Claim, "fetch", "--no-tags",
		httpd.URL+execPath+"git", job.Progress.Version+":refs/clickvibe/fetched")
	return cache
}

func TestParallelProgressIncompatibleClaimKeepsExpiredOwner(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	first := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	meta := parallelLifecycleMeta(t, pr, first.Issue)
	version := writeParallelLifecycleProgress(t, pr, first.Issue.ID, meta)
	f.issues = append(f.issues, p.Issue{ID: "unrelated", Title: "independent work"})
	second := progressClaimHTTP(t, s, p.ClaimWork, "", http.StatusOK)
	clock.Add(ttl)
	// Both leases are expired. Skipping the first candidate must also
	// continue scanning independent work in this tier.
	next := progressClaimHTTP(t, s, p.ClaimWork, "", http.StatusOK)
	if next.Issue.ID != second.Issue.ID || next.Claim == second.Claim {
		t.Fatalf("legacy claim picked wrong candidate: %+v", next)
	}
	progressClaimHTTP(t, s, p.ClaimWork, "", http.StatusNoContent)
	if !s.retainedExpired(pr.Name, first.Issue.ID, first.Claim) {
		t.Fatal("incompatible claim replaced expired owner")
	}
	if _, err := os.Stat(filepath.Join(root, "leases", first.Claim+".json")); err != nil {
		t.Fatalf("expired owner missing on disk: %v", err)
	}
	if got := progressRefVersion(t, t.Context(), pr, first.Issue.ID); got != version {
		t.Fatalf("incompatible claim changed progress: %s want %s", got, version)
	}
	successor := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if successor.Issue.ID != first.Issue.ID || successor.Claim == first.Claim || successor.Progress == nil ||
		successor.Progress.Version != version || successor.Progress.Start != meta.Start || successor.Head != "" {
		t.Fatalf("compatible successor did not get the snapshot: %+v", successor)
	}
	if w := runnerExec(execH(s), "tick", first.Claim, "", ""); w.Code != http.StatusConflict {
		t.Fatalf("old lease survived replacement: %d %s", w.Code, w.Body.String())
	}
}

type progressBranchHost struct{ *fixture }

func (h progressBranchHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	pr, err := h.fixture.Lookup(ctx, id, branch)
	if pr.Branch != branch {
		return p.PR{}, err
	}
	return pr, err
}

func TestParallelProgressPartialDeliveryAndReclaim(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	s.hosts[pr.Name] = progressBranchHost{f}
	act := func(action string) {
		t.Helper()
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: f.issues[0].ID, Action: action, Text: "remaining manual step"}); err != nil {
			t.Fatal(err)
		}
	}
	act("partial")
	i := f.issues[0]
	meta := parallelLifecycleMeta(t, pr, i)
	candidateRepo := progressClone(t, pr, seed.base)
	meta.Candidate = progressCommitFile(t, candidateRepo, "candidate.txt", "integrated candidate\n")
	gitTest(t, pr.Path, "fetch", "--no-tags", candidateRepo, meta.Candidate)
	version := writeParallelLifecycleProgress(t, pr, i.ID, meta)
	j := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if j.Progress == nil || j.Progress.Version != version || j.Head != "" {
		t.Fatalf("initial claim did not receive full progress: %+v", j)
	}
	before := fetchLifecycleProgress(t, s, j)
	if got := gitTest(t, before, "rev-parse", "refs/clickvibe/fetched"); got != version {
		t.Fatalf("fetched version %s want %s", got, version)
	}
	if got := gitTest(t, before, "show", "-s", "--format=%T %P", version); got != p.EmptyTreeOID+" "+strings.Join(meta.Parents(), " ") {
		t.Fatalf("initial snapshot does not reach candidate and both Worker heads: %s", got)
	}
	if got := gitTest(t, before, "show", meta.Candidate+":candidate.txt"); got != "integrated candidate" {
		t.Fatalf("empty cache did not receive the candidate's code: %s", got)
	}
	for idx, name := range []string{"one", "two"} {
		if got := gitTest(t, before, "show", meta.Workers[idx].Head+":"+name+".txt"); got != "worker "+name {
			t.Fatalf("empty cache did not receive Worker %s's code: %s", name, got)
		}
	}
	mergedTree := gitTest(t, pr.Path, "merge-tree", "--write-tree", meta.Candidate, meta.Workers[0].Head)
	delivered := gitTest(t, pr.Path, "commit-tree", mergedTree, "-p", meta.Candidate, "-p", meta.Workers[0].Head, "-m", "partial result")
	setTaskHead(t, pr, i.ID, delivered)
	r := p.Result{Status: "ready", Summary: "partial result", Head: delivered,
		Review: p.Review{Decision: "approve", Message: "ok", Head: delivered, Base: j.Base, Digest: j.Digest}}

	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 1 || f.closes != 0 {
		t.Fatalf("partial delivery: merges %d, closes %d, err %v", f.merges, f.closes, err)
	}
	pending := progressRefVersion(t, ctx, pr, j.Issue.ID)
	if pending == "" || pending == version {
		t.Fatalf("partial delivery failed to retain only pending work: current %q old %q", pending, version)
	}
	remaining, err := parseProgressCommit(ctx, pr.Path, pending)
	if err != nil || remaining.ResumeHead() != r.Head || !slices.Equal(remaining.Workers, meta.Workers[1:]) {
		t.Fatalf("partial receipt retained the wrong work: %+v, %v", remaining, err)
	}
	if got := gitTest(t, pr.Path, "show", "-s", "--format=%T %P", pending); got != p.EmptyTreeOID+" "+r.Head+" "+meta.Workers[1].Head {
		t.Fatalf("remaining progress has unexpected Git parents: %s", got)
	}

	// Resuming this partial delivery creates a new task branch. A target
	// advancement must be the new recovery start, including on empty caches.
	f.base = progressChild(t, pr.Path, r.Head, "later target work")
	act("resume")
	next := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if next.Head != "" || next.Branch == j.Branch || next.Progress == nil ||
		next.Progress.Start != f.base || next.Progress.Candidate != "" || next.Progress.Version == pending {
		t.Fatalf("reclaim fell back from the new target: %+v", next)
	}
	if got := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+j.Branch); got != r.Head {
		t.Fatalf("progress rewrote the delivered branch: %s", got)
	}
	cache := fetchLifecycleProgress(t, s, next)
	if got := gitTest(t, cache, "show", "-s", "--format=%T %P", "refs/clickvibe/fetched"); got != p.EmptyTreeOID+" "+f.base+" "+meta.Workers[1].Head {
		t.Fatalf("empty cache did not receive both remaining code parents: %s", got)
	}

	act("pause")
	act("resume")
	empty := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if empty.Progress == nil || empty.Progress.Version != next.Progress.Version {
		t.Fatalf("pause changed saved progress: %+v", empty.Progress)
	}
	if err := s.Finish(ctx, empty.Claim, p.Result{Status: "no_changes", Summary: "no implementation performed"}); err != nil {
		t.Fatal(err)
	}
	act("resume")
	again := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if again.Progress == nil || again.Progress.Version != next.Progress.Version {
		t.Fatalf("empty run changed saved progress: %+v", again.Progress)
	}
	gitTest(t, cache, "checkout", "--detach", f.base)
	updated := remaining
	updated.Start, updated.Base = f.base, f.base
	updated.Candidate = progressCommitFile(t, cache, "new-work.txt", "work after partial delivery\n")
	updatedVersion := writeParallelLifecycleProgress(t, p.Project{Path: cache}, again.Issue.ID, updated)
	bundle := progressBundleBytes(t, cache, again.Progress.Ref, updatedVersion, updated.Base)
	upload := p.ProgressUpload{Progress: p.JobProgress{
		Ref: again.Progress.Ref, Start: updated.Start, Candidate: updated.Candidate,
		Base: updated.Base, Digest: updated.Digest, Version: updatedVersion, Expect: again.Progress.Version,
	}}
	if w := serveProgressUpload(t, s, again.Claim, upload, bundle); w.Code != http.StatusOK {
		t.Fatalf("reclaimed Team could not save progress over the rewritten snapshot: %d %s", w.Code, w.Body)
	}
	got, err := parseProgressCommit(ctx, pr.Path, updatedVersion)
	if err != nil || got.Candidate != updated.Candidate || !slices.Equal(got.Workers, meta.Workers[1:]) ||
		progressRefVersion(t, ctx, pr, j.Issue.ID) != updatedVersion {
		t.Fatalf("new progress lost a previously pending head: %+v %v", got, err)
	}
}

func TestParallelProgressTerminalCleanupUsesDeliveryCoverage(t *testing.T) {
	t.Parallel()
	for _, cancel := range []bool{false, true} {
		name := "delivery"
		if cancel {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, f, pr, _ := setup(t, false)
			j, r := ready(t, s)
			meta := parallelLifecycleMeta(t, pr, j.Issue)
			meta.Workers[0].Head = r.Head
			version := writeParallelLifecycleProgress(t, pr, j.Issue.ID, meta)
			other := writeParallelLifecycleProgress(t, pr, "other issue", meta)
			if cancel {
				if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "cancel"}); err != nil {
					t.Fatal(err)
				}
				if got := progressRefVersion(t, ctx, pr, j.Issue.ID); got != "" {
					t.Fatalf("confirmed cancel retained progress: %s", got)
				}
			} else {
				if err := s.Finish(ctx, j.Claim, r); err != nil || f.closes != 1 {
					t.Fatalf("full delivery: closes %d, err %v", f.closes, err)
				}
				got := progressRefVersion(t, ctx, pr, j.Issue.ID)
				remaining, err := parseProgressCommit(ctx, pr.Path, got)
				if got == "" || got == version || err != nil || remaining.ResumeHead() != r.Head ||
					!slices.Equal(remaining.Workers, meta.Workers[1:]) {
					t.Fatalf("full delivery did not preserve only uncovered work: %+v %v", remaining, err)
				}
			}
			progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusNoContent)
			if got := progressRefVersion(t, ctx, pr, "other issue"); got != other {
				t.Fatalf("terminal cleanup changed another issue's ref: %s want %s", got, other)
			}
		})
	}
}

func TestProgressUploadAndClaimShareIssueAuthority(t *testing.T) {
	t.Run("v1", func(t *testing.T) { testProgressUploadAndClaim(t, false) })
	t.Run("v2", func(t *testing.T) { testProgressUploadAndClaim(t, true) })
}

func testProgressUploadAndClaim(t *testing.T, parallel bool) {
	t.Helper()
	s, f, pr, _ := setup(t, false)
	start := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	var elapsed atomic.Int64
	s.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	original := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	var upload p.ProgressUpload
	var bundle []byte
	var version string
	if parallel {
		clone := progressClone(t, pr, original.Base)
		candidate := progressCommitFile(t, clone, "feature.txt", "latest parallel work\n")
		meta := p.ProgressCommitMeta{Start: original.Base, Base: original.Base, Candidate: candidate, Digest: original.Digest}
		version = writeParallelLifecycleProgress(t, p.Project{Path: clone}, original.Issue.ID, meta)
		upload = progressUploadFor(t, original, meta, version, "")
		upload.Progress.Start = original.Base
		bundle = progressBundleBytes(t, clone, upload.Progress.Ref, version, original.Base)
	} else {
		upload, bundle, version = progressUploadForDigest(t, pr, original, original.Digest, "latest saved work\n", "")
	}
	f.issues = append(f.issues, p.Issue{ID: "independent", Title: "independent work"})

	gate := t.TempDir()
	t.Setenv("CV_PROGRESS_TEST_GATE", gate)
	fakeGit(t, `
case "$*" in
  *" update-ref --no-deref refs/clickvibe/progress/"*)
    touch "$CV_PROGRESS_TEST_GATE/entered" || exit 1
    i=0
    while [ "$i" -lt 150 ]; do
      [ -f "$CV_PROGRESS_TEST_GATE/release" ] && break
      i=$((i+1))
      sleep 0.1
    done
    [ -f "$CV_PROGRESS_TEST_GATE/release" ] || exit 1
    ;;
esac
`)
	req := progressRequest(t, original.Claim, upload, bundle).WithContext(t.Context())
	write := make(chan *httptest.ResponseRecorder, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w := httptest.NewRecorder()
		acc639Handler(t, s).ServeHTTP(w, req)
		write <- w
	}()
	release := filepath.Join(gate, "release")
	defer func() {
		_ = os.WriteFile(release, nil, 0o600)
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			t.Error("upload did not exit after test released its gate")
		}
	}()
	deadline := time.After(8 * time.Second)
	wait := time.NewTicker(20 * time.Millisecond)
	defer wait.Stop()
waiting:
	for {
		select {
		case w := <-write:
			t.Fatalf("upload finished before the ref transaction: %d %s", w.Code, w.Body.String())
		case <-deadline:
			t.Fatal("upload did not reach the ref transaction")
		case <-wait.C:
			if _, err := os.Stat(filepath.Join(gate, "entered")); err == nil {
				break waiting
			}
		}
	}
	elapsed.Store(int64(ttl))
	next := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if next.Issue.ID != "independent" {
		t.Fatalf("upload blocked independent work or was overtaken: %+v", next)
	}
	progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusNoContent)
	if !s.retainedExpired(pr.Name, original.Issue.ID, original.Claim) {
		t.Fatal("takeover overlapped an in-flight ref transaction")
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-write:
		if w.Code != http.StatusOK {
			t.Fatalf("upload under issue authority: %d %s", w.Code, w.Body.String())
		}
	case <-time.After(8 * time.Second):
		t.Fatal("upload did not finish after releasing the ref transaction")
	}
	resume := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if resume.Claim == original.Claim || resume.Issue.ID != original.Issue.ID || resume.Progress == nil || resume.Progress.Version != version {
		t.Fatalf("takeover did not get the completed in-flight snapshot: %+v", resume)
	}
	if w := serveProgressUpload(t, s, original.Claim, upload, bundle); w.Code != http.StatusConflict {
		t.Fatalf("replaced owner could upload: %d %s", w.Code, w.Body.String())
	}
	if got := progressRefVersion(t, t.Context(), pr, original.Issue.ID); got != version {
		t.Fatalf("stale owner changed progress: %s want %s", got, version)
	}
}

func TestParallelProgressRewriteReconcilesLostReport(t *testing.T) {
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	i := f.issues[0]
	meta := parallelLifecycleMeta(t, pr, i)
	old := writeParallelLifecycleProgress(t, pr, i.ID, meta)
	ref, err := p.ProgressRef(i.ID)
	if err != nil {
		t.Fatal(err)
	}
	meta.Start = meta.Workers[0].Head
	meta.Workers = meta.Workers[1:]
	jp := &p.JobProgress{Ref: ref, Version: old, Start: seed.base, Base: seed.base, Digest: meta.Digest}
	fakeGit(t, `
case "$*" in
  *" update-ref --no-deref refs/clickvibe/progress/"*)
    "$LC_REAL_GIT" "$@" || exit $?
    echo "simulated lost update report" >&2
    exit 1
    ;;
esac
`)
	next, err := s.applyProgressCoverage(ctx, pr, jp, &meta, false)
	if err != nil || next.Version == old || next.Start != meta.Start {
		t.Fatalf("lost rewrite report: %+v %v", next, err)
	}
	if got := progressRefVersion(t, ctx, pr, i.ID); got != next.Version {
		t.Fatalf("confirmed rewrite: %s want %s", got, next.Version)
	}
	meta.Digest = strings.Repeat("c", 64)
	if _, err := s.applyProgressCoverage(ctx, pr, jp, &meta, false); !errors.Is(err, p.ErrProgressExpectMismatch) {
		t.Fatalf("stale rewrite did not refuse to replace the newer version: %v", err)
	}
	if got := progressRefVersion(t, ctx, pr, i.ID); got != next.Version {
		t.Fatalf("stale rewrite changed confirmed version: %s want %s", got, next.Version)
	}
}
