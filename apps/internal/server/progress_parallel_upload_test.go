package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func parallelProgressCommit(t *testing.T, repo string, meta p.ProgressCommitMeta, parents []string) string {
	t.Helper()
	args := []string{"commit-tree", p.EmptyTreeOID}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	return gitTest(t, repo, append(args, "-m", p.ProgressCommitMessage(meta))...)
}

func TestExecGitParallelProgressUpload(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v, %v", j, err)
	}
	h := acc639Handler(t, s)
	repo := progressClone(t, pr, j.Base)
	left := progressCommitFile(t, repo, "left.txt", "left")
	gitTest(t, repo, "checkout", "--detach", j.Base)
	right := progressCommitFile(t, repo, "right.txt", "right")
	session := p.RunSession(j.Claim)
	meta := p.ProgressCommitMeta{
		Start: j.Base, Base: j.Base, Digest: j.Digest,
		Workers: []p.ProgressWorker{
			{Session: session, Member: "left", Delegation: 1, Start: j.Base, Head: left},
			{Session: session, Member: "right", Delegation: 1, Start: j.Base, Head: right},
		},
	}
	for _, worker := range meta.Workers {
		if err := s.Log(t.Context(), j.Claim, p.Event{
			ID: "assign-" + worker.Member, Kind: "assign", Agent: "lead", Role: "lead",
			To: worker.Member, Session: session, Delegation: worker.Delegation,
		}); err != nil {
			t.Fatal(err)
		}
	}
	ref, _ := p.ProgressRef(j.Issue.ID)
	post := func(m p.ProgressCommitMeta, parents []string, expect string, status int, diagnostic string) string {
		t.Helper()
		version := parallelProgressCommit(t, repo, m, parents)
		bundle := progressBundleBytes(t, repo, "refs/clickvibe/bundle", version, j.Base)
		upload := progressUploadFor(t, j, m, version, expect)
		upload.Progress.Start = m.Start
		w := httptest.NewRecorder()
		h.ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
		if w.Code != status || !strings.Contains(w.Body.String(), diagnostic) {
			t.Fatalf("upload: HTTP %d %q, want %d and %q", w.Code, w.Body, status, diagnostic)
		}
		return version
	}
	post(meta, meta.Parents(), "", http.StatusUnprocessableEntity, "negotiated")
	s.leases.Lock()
	s.active[j.Claim].Job.ProgressFormat = p.ProgressFormatV2
	s.leases.Unlock()
	foreign := meta
	foreign.Workers = append([]p.ProgressWorker(nil), meta.Workers...)
	foreign.Workers[0].Session = p.RunSession("different claim")
	post(foreign, foreign.Parents(), "", http.StatusUnprocessableEntity, "source")
	foreign.Workers[0] = meta.Workers[0]
	foreign.Workers[0].Delegation++
	post(foreign, foreign.Parents(), "", http.StatusUnprocessableEntity, "delegation")
	foreign.Workers[0] = meta.Workers[0]
	foreign.Workers[0].Start = right
	post(foreign, foreign.Parents(), "", http.StatusUnprocessableEntity, "recorded start")
	post(meta, []string{j.Base, right, left}, "", http.StatusUnprocessableEntity, "parent")
	if err := exec.Command("git", "-C", pr.Path, "cat-file", "-e", left).Run(); err == nil {
		t.Fatal("rejected bundle installed Worker objects")
	}
	version := post(meta, meta.Parents(), "", http.StatusOK, "")
	jp, err := readJobProgress(t.Context(), pr.Path, j.Issue.ID)
	if err != nil || jp == nil || jp.Start != j.Base || jp.Candidate != "" || jp.Version != version || jp.Expect != "" {
		t.Fatalf("read-back snapshot = %+v, %v", jp, err)
	}

	fresh := t.TempDir()
	gitTest(t, fresh, "init", "--bare")
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	gitTest(t, fresh, "-c", "http.extraHeader=Authorization: Bearer exec-secret",
		"-c", "http.extraHeader=X-ClickVibe-Claim: "+j.Claim,
		"fetch", "--no-tags", server.URL+execPath+"git", ref+":"+ref)
	if got := gitTest(t, fresh, "rev-parse", ref); got != version {
		t.Fatalf("fetched snapshot %s, want %s", got, version)
	}
	for _, worker := range meta.Workers {
		if got := gitTest(t, fresh, "show", worker.Head+":"+worker.Member+".txt"); got != worker.Member {
			t.Fatalf("Worker contents = %q", got)
		}
	}
	dropped := meta
	dropped.Workers = dropped.Workers[:1]
	post(dropped, dropped.Parents(), version, http.StatusUnprocessableEntity, "pending")
	legacy := p.ProgressCommitMeta{Candidate: left, Base: j.Base, Digest: j.Digest, Sources: []string{left}}
	post(legacy, legacy.Parents(), version, http.StatusUnprocessableEntity, "v1 upload cannot replace v2")

	// A status-only handoff advances the metadata version without changing code.
	meta.Workers[0].HandedBack = true
	post(meta, meta.Parents(), version, http.StatusUnprocessableEntity, "handoff")
	if err := s.Log(t.Context(), j.Claim, p.Event{
		ID: "done-left", Kind: "done", Agent: "left", Role: "worker",
		Session: session, Delegation: 1, Commits: []string{left},
	}); err != nil {
		t.Fatal(err)
	}
	next := post(meta, meta.Parents(), version, http.StatusOK, "")
	post(meta, meta.Parents(), version, http.StatusPreconditionFailed, "ref changed")
	if got := gitTest(t, pr.Path, "rev-parse", ref); got != next || next == version {
		t.Fatalf("progress ref after replay = %s, want %s (previous %s)", got, next, version)
	}
	gitTest(t, repo, "checkout", "--detach", j.Base)
	meta.Candidate = progressCommitFile(t, repo, "candidate.txt", "integrated")
	next = post(meta, meta.Parents(), next, http.StatusOK, "")
	fresh = t.TempDir()
	gitTest(t, fresh, "init", "--bare")
	gitTest(t, fresh, "-c", "http.extraHeader=Authorization: Bearer exec-secret",
		"-c", "http.extraHeader=X-ClickVibe-Claim: "+j.Claim,
		"fetch", "--no-tags", server.URL+execPath+"git", ref+":"+ref)
	if got := gitTest(t, fresh, "rev-parse", ref); got != next {
		t.Fatalf("fetched snapshot %s, want %s", got, next)
	}
	for oid, file := range map[string]string{meta.Candidate: "candidate", left: "left", right: "right"} {
		if got := gitTest(t, fresh, "show", oid+":"+file+".txt"); got == "" {
			t.Fatalf("snapshot did not contain %s", file)
		}
	}

	// Two valid writers present the same confirmed version with distinct
	// descendants. Prepare their bundles before starting either request.
	var versions []string
	var requests []*http.Request
	for _, file := range []string{"candidate-a.txt", "candidate-b.txt"} {
		gitTest(t, repo, "checkout", "--detach", meta.Candidate)
		update := meta
		update.Start = meta.Candidate
		update.Candidate = progressCommitFile(t, repo, file, file)
		tip := parallelProgressCommit(t, repo, update, update.Parents())
		bundle := progressBundleBytes(t, repo, "refs/clickvibe/bundle", tip, j.Base)
		upload := progressUploadFor(t, j, update, tip, next)
		upload.Progress.Start = update.Start
		versions = append(versions, tip)
		requests = append(requests, progressRequest(t, j.Claim, upload, bundle))
	}
	type result struct {
		version string
		code    int
		body    string
	}
	results := make(chan result, len(requests))
	for i, req := range requests {
		go func() {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			results <- result{versions[i], w.Code, w.Body.String()}
		}()
	}
	var winner string
	for range requests {
		r := <-results
		switch r.code {
		case http.StatusOK:
			if winner != "" {
				t.Fatal("both competing progress writes succeeded")
			}
			winner = r.version
		case http.StatusPreconditionFailed:
		default:
			t.Fatalf("competing progress upload: HTTP %d %q", r.code, r.body)
		}
	}
	if got := gitTest(t, pr.Path, "rev-parse", ref); winner == "" || got != winner {
		t.Fatalf("progress ref after competition = %s, want %s", got, winner)
	}

	if got := gitTest(t, pr.Path, "for-each-ref", "--format=%(objectname)", "refs/heads/"+j.Branch); got != "" {
		t.Fatalf("progress moved task branch to %s", got)
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Handoff != nil || d.Delivery != nil || f.pr.ID != "" || s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatalf("progress touched delivery or lease: %+v, %v", d, err)
	}

	// The request gets past the initial claim check, then the claim
	// expires during transfer. The save must recheck under the issue lock.
	meta.Start = meta.Candidate
	meta.Candidate = progressCommitFile(t, repo, "late.txt", "late")
	tip := parallelProgressCommit(t, repo, meta, meta.Parents())
	bundle := progressBundleBytes(t, repo, "refs/clickvibe/bundle", tip, j.Base)
	upload := progressUploadFor(t, j, meta, tip, winner)
	upload.Progress.Start = meta.Start
	req := progressRequest(t, j.Claim, upload, bundle)
	req.Body = &expireProgressBody{ReadCloser: req.Body, expire: func() {
		s.leases.Lock()
		defer s.leases.Unlock()
		s.active[j.Claim].Until = s.now().Add(-time.Second)
	}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusConflict || w.Header().Get("X-ClickVibe-Lease-Expired") != "1" {
		t.Fatalf("expired in-flight upload: HTTP %d %v %q", w.Code, w.Header(), w.Body)
	}
	if got := gitTest(t, pr.Path, "rev-parse", ref); got != winner {
		t.Fatalf("expired upload changed %s to %s", winner, got)
	}
	if err := exec.Command("git", "-C", pr.Path, "cat-file", "-e", tip).Run(); err == nil {
		t.Fatal("expired upload installed its new snapshot")
	}
}

type expireProgressBody struct {
	io.ReadCloser
	expire func()
}

func (b *expireProgressBody) Read(data []byte) (int, error) {
	if b.expire != nil {
		b.expire()
		b.expire = nil
	}
	return b.ReadCloser.Read(data)
}

func TestExecGitDeliveryRejectsProgressAncestor(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v, %v", j, err)
	}
	repo := progressClone(t, pr, j.Base)
	meta := p.ProgressCommitMeta{Start: j.Base, Base: j.Base, Digest: j.Digest}
	version := parallelProgressCommit(t, repo, meta, meta.Parents())
	head := gitTest(t, repo, "commit-tree", j.Base+"^{tree}", "-p", version, "-m", "ordinary child")
	// The submitted review baseline itself can be an internal object
	// already present on the server. It cannot hide that history.
	gitTest(t, pr.Path, "fetch", repo, version)
	bundle := progressBundleBytes(t, repo, "refs/clickvibe/bundle", head, version)
	result := p.Result{Head: head, Status: "ready",
		Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: version, Digest: j.Digest},
	}
	w := httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, gitBundleRequest(t, j.Claim, result, bundle))
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "internal development progress") {
		t.Fatalf("formal upload: HTTP %d %q", w.Code, w.Body)
	}
	if err := exec.Command("git", "-C", pr.Path, "cat-file", "-e", head).Run(); err == nil {
		t.Fatal("rejected formal upload installed candidate objects")
	}
	if f.pr.ID != "" || s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatalf("formal rejection touched delivery or lease: %+v", f.pr)
	}
}

func TestReadProgressRefRejectsBrokenExactRef(t *testing.T) {
	t.Parallel()
	_, _, pr, _ := setup(t, false)
	ref, _ := p.ProgressRef("opaque")
	path := gitTest(t, pr.Path, "rev-parse", "--path-format=absolute", "--git-path", ref)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"broken value\n", "ref: refs/heads/missing\n"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := readProgressRef(t.Context(), pr.Path, ref); err == nil || got != "" {
			t.Fatalf("broken exact ref read as %q, %v", got, err)
		}
	}
}
