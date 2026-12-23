package node

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestParallelProgressClaimCapability(t *testing.T) {
	requests := make(chan [2]string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- [2]string{r.URL.Path, r.Header.Get(p.ProgressCapabilityHeader)}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c := NewClient(server.URL, "token", "", t.TempDir())
	for _, tc := range []struct {
		op     string
		optIn  bool
		header string
	}{
		{p.ClaimAny, false, ""},
		{p.ClaimAny, true, p.ProgressFormatV2},
		{p.ClaimWork, true, p.ProgressFormatV2},
		{p.ClaimQueue, true, ""},
	} {
		if _, err := c.Claim(t.Context(), tc.op, tc.optIn); err != nil {
			t.Fatal(err)
		}
		if got := <-requests; got != [2]string{"/api/v1/exec/" + tc.op, tc.header} {
			t.Fatalf("request = %v for %s opt-in %t", got, tc.op, tc.optIn)
		}
	}
}

func TestParallelProgressTransfersIndependentHeadsAndReconcilesHandoff(t *testing.T) {
	token, claim := "progress-secret-token", strings.Repeat("ab", 24)
	serverRepo := initGitRepo(t, t.TempDir())
	base := headSHAOf(t, serverRepo)
	local := cloneClaimRepo(t, serverRepo)
	commitCode := func(name string) string {
		t.Helper()
		gitRun(t, local, "checkout", "--detach", base)
		if err := os.WriteFile(filepath.Join(local, name+".txt"), []byte(name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		gitRun(t, local, "add", name+".txt")
		gitRun(t, local, "commit", "-qm", name)
		return headSHAOf(t, local)
	}
	workerA, workerB := commitCode("alice"), commitCode("bob")
	meta := p.ProgressCommitMeta{Start: base, Base: base, Digest: strings.Repeat("d", 64),
		Workers: []p.ProgressWorker{
			{Session: p.RunSession(claim), Member: "alice", Delegation: 1, Start: base, Head: workerA},
			{Session: p.RunSession(claim), Member: "bob", Delegation: 2, Start: base, Head: workerB},
		}}
	f := newProgressFixture(t, serverRepo, token, claim, base)
	writer := NewClient(f.srv.URL, token, claim, t.TempDir())
	job := p.Job{Issue: p.Issue{ID: "801"}, ProgressFormat: p.ProgressFormatV2}
	writer.initProgress(job)
	if err := writer.SaveProgress(t.Context(), local, meta, ""); err != nil {
		t.Fatal(err)
	}
	first := f.uploadsSnapshot()[0].Progress

	f.onUpload = func(f *progressFixture, upload p.ProgressUpload, bundle []byte) (int, string, bool) {
		if status, body := f.apply(upload, bundle); status != http.StatusOK {
			return status, body, true
		}
		return http.StatusServiceUnavailable, "response lost after write", true
	}
	meta.Workers[0].HandedBack = true
	if err := writer.SaveProgress(t.Context(), local, meta, ""); err != nil {
		t.Fatal(err)
	}
	uploads := f.uploadsSnapshot()
	if len(uploads) != 2 {
		t.Fatalf("readback should confirm the write without retry, got %d uploads", len(uploads))
	}
	second := uploads[1].Progress
	if second.Start != base || second.Candidate != "" || second.Expect != first.Version || second.Version == first.Version {
		t.Fatalf("handback-only upload: first %+v, second %+v", first, second)
	}
	if got := headSHAOf(t, serverRepo); got != base {
		t.Fatalf("formal head moved to %s", got)
	}
	fresh := t.TempDir()
	gitRun(t, fresh, "init", "--bare", "-q")
	for _, oid := range []string{workerA, workerB} {
		if _, err := runGitOut(fresh, "cat-file", "-t", oid); err == nil {
			t.Fatalf("fixture already has Worker %s", oid)
		}
	}
	newClaim := strings.Repeat("cd", 24)
	readFixture := newProgressFixture(t, serverRepo, token, newClaim, base)
	reader := NewClient(readFixture.srv.URL, token, newClaim, t.TempDir())
	second.Expect = ""
	job.Progress = &second
	reader.initProgress(job)
	got, version, err := reader.LoadProgress(t.Context(), fresh)
	if err != nil || version != second.Version || got.Start != base || got.Candidate != "" || !slices.Equal(got.Workers, meta.Workers) {
		t.Fatalf("LoadProgress = %+v %q %v", got, version, err)
	}
	parents := strings.Fields(gitRun(t, fresh, "show", "-s", "--format=%P", version))
	if !slices.Equal(parents, []string{base, workerA, workerB}) {
		t.Fatalf("direct parents = %v", parents)
	}

	wrong := second
	wrong.Start = workerA
	job.Progress = &wrong
	reader.initProgress(job)
	if _, _, err := reader.LoadProgress(t.Context(), fresh); err == nil {
		t.Fatal("accepted a summary that differs from the fetched message")
	}
	job.Progress = &first
	reader.initProgress(job)
	if _, _, err := reader.LoadProgress(t.Context(), fresh); !errors.Is(err, p.ErrProgressExpectMismatch) {
		t.Fatalf("expected claimed version conflict, got %v", err)
	}

	job.Progress = nil
	reader.initProgress(job)
	reads := readFixture.gitReadCount()
	if _, _, err := reader.LoadProgress(t.Context(), fresh); !errors.Is(err, p.ErrProgressAbsent) {
		t.Fatalf("expected acknowledged absence, got %v", err)
	}
	if readFixture.gitReadCount() != reads {
		t.Fatal("acknowledged absence queried the repository")
	}

	// An unknown write with an unreadable ref cannot reset the expected
	// version or retry without first establishing what the Server accepted.
	f.onUpload = func(_ *progressFixture, _ p.ProgressUpload, _ []byte) (int, string, bool) {
		return http.StatusServiceUnavailable, "upload outcome unknown", true
	}
	f.setFailGit(http.StatusServiceUnavailable)
	meta.Candidate = commitCode("candidate")
	if err := writer.SaveProgress(t.Context(), local, meta, ""); err == nil || !strings.Contains(err.Error(), "read back") {
		t.Fatalf("expected a readback failure, got %v", err)
	}
	if got := progressRefValue(t, serverRepo, second.Ref); got != second.Version || len(f.uploadsSnapshot()) != 3 {
		t.Fatalf("failed readback changed the saved ref or retried: ref %s, uploads %d", got, len(f.uploadsSnapshot()))
	}
	f.setFailGit(0)
	f.onUpload = nil
	if err := writer.SaveProgress(t.Context(), local, meta, ""); err != nil {
		t.Fatal(err)
	}
	third := f.uploadsSnapshot()[3].Progress
	if third.Expect != second.Version || third.Candidate != meta.Candidate {
		t.Fatalf("save after failed readback did not keep the confirmed version: %+v", third)
	}
	empty := t.TempDir()
	gitRun(t, empty, "init", "--bare", "-q")
	third.Expect = ""
	job.Progress = &third
	reader.initProgress(job)
	if restored, _, err := reader.LoadProgress(t.Context(), empty); err != nil || restored.Candidate != meta.Candidate ||
		!slices.Equal(restored.Workers, meta.Workers) || !slices.Equal(restored.Parents(), []string{meta.Candidate, workerA, workerB}) {
		t.Fatalf("empty cache failed to recover integrated and pending heads: %+v %v", restored, err)
	}
	for name, oid := range map[string]string{"alice": workerA, "bob": workerB, "candidate": meta.Candidate} {
		if got := gitRun(t, empty, "show", oid+":"+name+".txt"); got != name+"\n" {
			t.Fatalf("restored work at %s: %q", oid, got)
		}
	}
}

func TestParallelProgressRejectsInvalidAncestryAndParents(t *testing.T) {
	token, claim := "progress-secret-token", strings.Repeat("ac", 24)
	repo, base, source, candidate := newProgressHistory(t)
	other := strings.TrimSpace(gitRun(t, repo, "commit-tree", base+"^{tree}", "-p", base, "-m", "other branch"))
	f := newProgressFixture(t, repo, token, claim, base)
	c := NewClient(f.srv.URL, token, claim, t.TempDir())
	job := p.Job{Issue: p.Issue{ID: "801"}, ProgressFormat: p.ProgressFormatV2}
	c.initProgress(job)
	worker := p.ProgressWorker{
		Session: p.RunSession(claim), Member: "dev", Delegation: 1, Start: base, Head: source, HandedBack: true,
	}
	meta := p.ProgressCommitMeta{Start: base, Base: base, Candidate: candidate, Digest: strings.Repeat("d", 64)}
	for _, tc := range []struct {
		name   string
		edit   func(*p.ProgressCommitMeta)
		reason string
	}{
		{"candidate_start", func(m *p.ProgressCommitMeta) { m.Start = other }, "start is not an ancestor"},
		{"worker_start", func(m *p.ProgressCommitMeta) { m.Workers[0].Start = other }, "Worker 0 start is not an ancestor"},
		{"adoption", func(m *p.ProgressCommitMeta) { m.Workers[0].AdoptedBy = base }, "Worker 0 head is not an ancestor"},
		{"adoption_candidate", func(m *p.ProgressCommitMeta) {
			m.Workers[0].Head, m.Workers[0].AdoptedBy = other, other
		}, "Worker 0 adoption is not an ancestor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := meta
			invalid.Workers = []p.ProgressWorker{worker}
			tc.edit(&invalid)
			if err := c.SaveProgress(t.Context(), repo, invalid, ""); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("SaveProgress = %v, want %q", err, tc.reason)
			}
		})
	}
	if len(f.uploadsSnapshot()) != 0 {
		t.Fatal("invalid progress reached the upload endpoint")
	}

	ref, err := p.ProgressRef(job.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	meta.Workers = []p.ProgressWorker{worker}
	for _, tc := range []struct {
		name, tree string
		parents    []string
		reason     string
	}{
		{"non_empty_tree", base + "^{tree}", []string{candidate, source}, "empty tree"},
		{"missing_worker_parent", p.EmptyTreeOID, []string{candidate}, "parents differ"},
		{"unsolicited_parent", p.EmptyTreeOID, []string{candidate, source, other}, "parents differ"},
		{"parent_order", p.EmptyTreeOID, []string{source, candidate}, "parents differ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"commit-tree", tc.tree, "-m", p.ProgressCommitMessage(meta)}
			for _, parent := range tc.parents {
				args = append(args, "-p", parent)
			}
			version := strings.TrimSpace(gitRun(t, repo, args...))
			gitRun(t, repo, "update-ref", ref, version)
			job.Progress = &p.JobProgress{Ref: ref, Version: version, Start: base, Candidate: candidate, Base: base, Digest: meta.Digest}
			c.initProgress(job)
			fresh := t.TempDir()
			gitRun(t, fresh, "init", "--bare", "-q")
			if _, _, err := c.LoadProgress(t.Context(), fresh); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("LoadProgress = %v, want %q", err, tc.reason)
			}
		})
	}
}

func TestParallelProgressRenewsExpiredLeaseBeforeRetry(t *testing.T) {
	token, claim := "progress-secret-token", strings.Repeat("ad", 24)
	repo, base, head, _ := newProgressHistory(t)
	f := newProgressFixture(t, repo, token, claim, base)
	var uploads, reads atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/git/bundle":
			if uploads.Add(1) == 1 {
				w.Header().Set("X-ClickVibe-Lease-Expired", "1")
				http.Error(w, "expired before upload", http.StatusConflict)
				return
			}
		case "/api/v1/exec/git/info/refs":
			if reads.Add(1) == 1 {
				w.Header().Set("X-ClickVibe-Lease-Expired", "1")
				http.Error(w, "expired before read", http.StatusConflict)
				return
			}
		}
		f.serve(w, r)
	}))
	defer api.Close()
	c := NewClient(api.URL, token, claim, t.TempDir())
	job := p.Job{Issue: p.Issue{ID: "801"}, ProgressFormat: p.ProgressFormatV2}
	c.initProgress(job)
	meta := p.ProgressCommitMeta{Start: base, Base: base, Digest: strings.Repeat("d", 64),
		Workers: []p.ProgressWorker{{Session: p.RunSession(claim), Member: "dev", Delegation: 1, Start: base, Head: head}},
	}
	if err := c.SaveProgress(t.Context(), repo, meta, ""); err != nil {
		t.Fatal(err)
	}
	received := f.uploadsSnapshot()
	if uploads.Load() != 2 || len(received) != 1 || received[0].Progress.Expect != "" {
		t.Fatalf("unexpected upload retries or changed CAS: %d %+v", uploads.Load(), received)
	}
	job.Progress = &received[0].Progress
	c.initProgress(job)
	fresh := t.TempDir()
	gitRun(t, fresh, "init", "--bare", "-q")
	if _, version, err := c.LoadProgress(t.Context(), fresh); err != nil || version != job.Progress.Version {
		t.Fatalf("load after renewal = %s %v", version, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ticks != 2 {
		t.Fatalf("expected one renewal per expired operation, got %d", f.ticks)
	}
}
