package node

import (
	"bytes"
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

type progressFixture struct {
	t     *testing.T
	repo  string
	tmp   string
	token string
	claim string
	base  string

	backend http.Handler
	srv     *httptest.Server

	mu       sync.Mutex
	uploads  []p.ProgressUpload
	bundles  [][]byte
	gitReads int
	failGit  int
	ticks    int
	results  []p.Result
	onUpload func(f *progressFixture, up p.ProgressUpload, bundle []byte) (status int, body string, handled bool)
}

func runGitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_TERMINAL_PROMPT=0")
	// Stdout only: on a managed host the shim /usr/bin/git can emit xcrun
	// cache warnings on stderr even when it succeeds, which must never enter
	// a consumed SHA or path. On failure the stderr is appended to the error
	// so callers and assertions keep the cause.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && stderr.Len() > 0 {
		return string(out), fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return string(out), err
}

func newProgressFixture(t *testing.T, repo, token, claim, base string) *progressFixture {
	t.Helper()
	f := &progressFixture{t: t, repo: repo, tmp: t.TempDir(), token: token, claim: claim, base: base}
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

func (f *progressFixture) authorized(r *http.Request) bool {
	return r.Header.Get("Authorization") == "Bearer "+f.token && r.Header.Get("X-ClickVibe-Claim") == f.claim
}

func (f *progressFixture) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v1/exec/tick":
		f.mu.Lock()
		f.ticks++
		f.mu.Unlock()
		if !f.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	case "/api/v1/exec/event":
		if !f.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	case "/api/v1/exec/result":
		if !f.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var res p.Result
		if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
			http.Error(w, "bad result", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.results = append(f.results, res)
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	case "/api/v1/exec/base":
		if !f.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(f.base)
		return
	case "/api/v1/exec/git/bundle":
		if !f.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		f.handleBundle(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/exec/git/") {
		if !f.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.gitReads++
		fail := f.failGit
		f.mu.Unlock()
		if fail != 0 {
			http.Error(w, "git read refused", fail)
			return
		}
		r.URL.Path = "/" + filepath.Base(f.repo) + strings.TrimPrefix(r.URL.Path, "/api/v1/exec/git")
		f.backend.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

func (f *progressFixture) handleBundle(w http.ResponseWriter, r *http.Request) {
	reader, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "invalid multipart", http.StatusBadRequest)
		return
	}
	first, err := reader.NextPart()
	if err != nil || first.FormName() != p.ExecBundleProgressPart {
		http.Error(w, "missing progress part", http.StatusBadRequest)
		return
	}
	var upload p.ProgressUpload
	dec := json.NewDecoder(io.LimitReader(first, p.MaxGitResultBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&upload); err != nil {
		http.Error(w, "invalid progress upload", http.StatusBadRequest)
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		http.Error(w, "trailing progress upload", http.StatusBadRequest)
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
		http.Error(w, "trailing bundle part", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.uploads = append(f.uploads, upload)
	f.bundles = append(f.bundles, data)
	hook := f.onUpload
	f.mu.Unlock()
	status, body, handled := 0, "", false
	if hook != nil {
		status, body, handled = hook(f, upload, data)
	}
	if !handled {
		status, body = f.apply(upload, data)
	}
	if status == http.StatusOK {
		w.WriteHeader(http.StatusOK)
		return
	}
	if body == "" {
		body = fmt.Sprintf("server status %d", status)
	}
	http.Error(w, body, status)
}

func (f *progressFixture) apply(up p.ProgressUpload, bundle []byte) (int, string) {
	if !strings.HasPrefix(up.Progress.Ref, p.ProgressRefNamespace) {
		return http.StatusUnprocessableEntity, "progress ref outside namespace"
	}
	if err := up.Progress.Valid(); err != nil {
		return http.StatusUnprocessableEntity, err.Error()
	}
	tmp, err := os.CreateTemp(f.tmp, "upload-*.bundle")
	if err != nil {
		return http.StatusInternalServerError, "stage bundle"
	}
	path := tmp.Name()
	if _, err := tmp.Write(bundle); err != nil {
		tmp.Close()
		os.Remove(path)
		return http.StatusInternalServerError, "stage bundle"
	}
	tmp.Close()
	defer os.Remove(path)
	heads, err := runGitOut(f.repo, "bundle", "list-heads", path)
	if err != nil {
		return http.StatusUnprocessableEntity, "invalid bundle"
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(heads), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 {
		return http.StatusUnprocessableEntity, "bundle must advertise exactly one head"
	}
	fields := strings.Fields(lines[0])
	if len(fields) != 2 || fields[0] != up.Progress.Version {
		return http.StatusUnprocessableEntity, "bundle head must be the uploaded version"
	}
	if _, err := runGitOut(f.repo, "bundle", "unbundle", path); err != nil {
		return http.StatusUnprocessableEntity, "bundle prerequisites or objects invalid"
	}
	current, err := runGitOut(f.repo, "for-each-ref", "--format=%(objectname)", up.Progress.Ref)
	if err != nil {
		return http.StatusInternalServerError, "read progress ref"
	}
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

func (f *progressFixture) uploadsSnapshot() []p.ProgressUpload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]p.ProgressUpload(nil), f.uploads...)
}

func (f *progressFixture) bundleSnapshot() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]byte, len(f.bundles))
	for i := range f.bundles {
		out[i] = append([]byte(nil), f.bundles[i]...)
	}
	return out
}

func (f *progressFixture) resultsSnapshot() []p.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]p.Result(nil), f.results...)
}

func (f *progressFixture) gitReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gitReads
}

func (f *progressFixture) setFailGit(status int) {
	f.mu.Lock()
	f.failGit = status
	f.mu.Unlock()
}

func cloneClaimRepo(t *testing.T, serverRepo string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "claim")
	parent := filepath.Dir(dst)
	if err := os.MkdirAll(parent, 0700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, parent, "clone", "-q", "--no-local", serverRepo, dst)
	return dst
}

func progressRefAt(t *testing.T, repo string) string {
	t.Helper()
	out, err := runGitOut(repo, "for-each-ref", "--format=%(objectname)", p.ProgressRefNamespace)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func progressRefValue(t *testing.T, repo, ref string) string {
	t.Helper()
	out, err := runGitOut(repo, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// Fixture history: base -> source -> candidate. candidate is the integrated
// code candidate, source is its contributed commit, base is the target it
// was integrated on.
func newProgressHistory(t *testing.T) (repo, base, source, candidate string) {
	t.Helper()
	repo = initGitRepo(t, t.TempDir())
	base = headSHAOf(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "worker.txt"), []byte("worker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "worker.txt")
	gitRun(t, repo, "commit", "-qm", "worker contribution")
	source = headSHAOf(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "integrated.txt"), []byte("integrated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "integrated.txt")
	gitRun(t, repo, "commit", "-qm", "integrated candidate")
	candidate = headSHAOf(t, repo)
	return repo, base, source, candidate
}

func progressMeta(candidate, base, source, digest string) p.ProgressCommitMeta {
	return p.ProgressCommitMeta{
		Candidate: candidate,
		Base:      base,
		Digest:    digest,
		Sources:   []string{source},
	}
}

func TestSaveProgressPacksEmptyTreeCommitAndAdvancesInternalCAS(t *testing.T) {
	token := "progress-secret-token"
	claim := strings.Repeat("ab", 24)
	repo, base, source, candidate := newProgressHistory(t)
	f := newProgressFixture(t, repo, token, claim, base)
	local := cloneClaimRepo(t, repo)
	ref, err := p.ProgressRef("689")
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(f.srv.URL, token, claim, t.TempDir())
	c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
	meta := progressMeta(candidate, base, source, "digest-one")
	if err := c.SaveProgress(t.Context(), local, meta, ""); err != nil {
		t.Fatalf("first SaveProgress: %v", err)
	}
	uploads := f.uploadsSnapshot()
	if len(uploads) != 1 {
		t.Fatalf("uploads = %d, want 1", len(uploads))
	}
	up := uploads[0].Progress
	if up.Ref != ref || up.Candidate != candidate || up.Base != base || up.Target != "" ||
		up.Digest != "digest-one" || !slices.Equal(up.Sources, []string{source}) || up.Expect != "" {
		t.Fatalf("uploaded progress = %+v", up)
	}
	if up.Valid() != nil {
		t.Fatalf("upload invalid: %v", up.Valid())
	}
	if got := progressRefValue(t, repo, ref); got != up.Version {
		t.Fatalf("server progress ref = %s, want %s", got, up.Version)
	}
	// The metadata commit is an empty-tree commit whose only parent is the
	// real candidate, and its message parses back to the exact metadata.
	tree := strings.TrimSpace(gitRun(t, repo, "rev-parse", up.Version+"^{tree}"))
	if tree != p.EmptyTreeOID {
		t.Fatalf("progress tree = %s, want empty tree %s", tree, p.EmptyTreeOID)
	}
	parents := strings.Fields(gitRun(t, repo, "rev-list", "--parents", "-n", "1", up.Version))
	if len(parents) != 2 || parents[1] != candidate {
		t.Fatalf("progress parents = %v, want only candidate %s", parents, candidate)
	}
	msg := gitRun(t, repo, "show", "-s", "--format=%B", up.Version)
	gotMeta, ok := p.ParseProgressCommitMessage(msg)
	if !ok || gotMeta.Candidate != meta.Candidate || gotMeta.Base != meta.Base ||
		gotMeta.Digest != meta.Digest || !slices.Equal(gotMeta.Sources, meta.Sources) || gotMeta.Target != "" {
		t.Fatalf("progress message mismatch: ok=%v meta=%+v\n%s", ok, gotMeta, msg)
	}
	header := strings.Split(string(f.bundleSnapshot()[0]), "\n\n")[0]
	if !strings.Contains(header, up.Version+" refs/clickvibe/") || !strings.Contains(header, "-"+base) {
		t.Fatalf("bundle header must carry single version head relative to base: %q", header)
	}

	// Second save keeps the caller's claim-initial empty expect while Node
	// internally advances the CAS old value to the first confirmed version.
	if err := os.WriteFile(filepath.Join(local, "next.txt"), []byte("next\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, local, "add", "next.txt")
	gitRun(t, local, "commit", "-qm", "next candidate")
	nextCandidate := headSHAOf(t, local)
	nextMeta := p.ProgressCommitMeta{
		Candidate: nextCandidate,
		Base:      base,
		Digest:    "digest-two",
		Sources:   []string{source, nextCandidate},
	}
	if err := c.SaveProgress(t.Context(), local, nextMeta, ""); err != nil {
		t.Fatalf("second SaveProgress: %v", err)
	}
	uploads = f.uploadsSnapshot()
	if len(uploads) != 2 {
		t.Fatalf("uploads = %d, want 2", len(uploads))
	}
	second := uploads[1].Progress
	if second.Expect != up.Version {
		t.Fatalf("second expect = %s, want previous confirmed version %s", second.Expect, up.Version)
	}
	if second.Version == up.Version {
		t.Fatalf("second version must advance: %s", second.Version)
	}
	secondParents := strings.Fields(gitRun(t, local, "rev-list", "--parents", "-n", "1", second.Version))
	if len(secondParents) != 2 || secondParents[1] != nextCandidate {
		t.Fatalf("second progress commit got parents %v, want candidate %s", secondParents, nextCandidate)
	}
	if got := progressRefValue(t, repo, ref); got != second.Version {
		t.Fatalf("server progress ref = %s, want %s", got, second.Version)
	}
	// The local claim repo keeps no staging ref or bundle file behind, and
	// the formal task branches were never touched.
	if pins := strings.TrimSpace(gitRun(t, local, "for-each-ref", progressPinRef)); pins != "" {
		t.Fatalf("progress staging ref left behind: %s", pins)
	}
	if matches, _ := filepath.Glob(filepath.Join(c.dir, "progress-*.bundle")); len(matches) != 0 {
		t.Fatalf("progress bundle staging left behind: %v", matches)
	}
}

func TestSaveProgressUnknownOr412ReconcilesByExactReadback(t *testing.T) {
	token := "progress-secret-token"
	claim := strings.Repeat("cd", 24)
	ref, _ := p.ProgressRef("689")

	t.Run("500 after landing confirms the exact version", func(t *testing.T) {
		repo, base, source, candidate := newProgressHistory(t)
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			status, body := f.apply(up, bundle)
			if status == http.StatusOK {
				return http.StatusInternalServerError, "confirmation lost after applying", true
			}
			return status, body, true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		if err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d1"), ""); err != nil {
			t.Fatalf("SaveProgress: %v", err)
		}
		ups := f.uploadsSnapshot()
		if len(ups) != 1 {
			t.Fatalf("uploads = %d, want 1", len(ups))
		}
		if got := progressRefValue(t, repo, ref); got != ups[0].Progress.Version {
			t.Fatalf("ref = %s, want landed version %s", got, ups[0].Progress.Version)
		}
		if f.gitReadCount() == 0 {
			t.Fatal("unknown outcome must read the progress ref through the Git channel")
		}
	})

	t.Run("transport abort after landing confirms the exact version", func(t *testing.T) {
		repo, base, source, candidate := newProgressHistory(t)
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			status, body := f.apply(up, bundle)
			if status == http.StatusOK {
				panic(http.ErrAbortHandler)
			}
			return status, body, true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		if err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "dabort"), ""); err != nil {
			t.Fatalf("SaveProgress after aborted response: %v", err)
		}
		ups := f.uploadsSnapshot()
		if len(ups) != 1 {
			t.Fatalf("uploads = %d, want 1", len(ups))
		}
		if got := progressRefValue(t, repo, ref); got != ups[0].Progress.Version {
			t.Fatalf("ref = %s, want landed version %s", got, ups[0].Progress.Version)
		}
		if f.gitReadCount() == 0 {
			t.Fatal("transport abort must trigger exact Git readback")
		}
	})

	t.Run("transient 503 is read back then retried with the same expected old value", func(t *testing.T) {
		repo, base, source, candidate := newProgressHistory(t)
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		attempts := 0
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			attempts++
			if attempts == 1 {
				return http.StatusServiceUnavailable, "not applied yet", true
			}
			status, body := f.apply(up, bundle)
			return status, body, true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		if err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d2"), ""); err != nil {
			t.Fatalf("SaveProgress: %v", err)
		}
		ups := f.uploadsSnapshot()
		if len(ups) != 2 {
			t.Fatalf("uploads = %d, want 2", len(ups))
		}
		for i, up := range ups {
			if up.Progress.Expect != "" {
				t.Fatalf("attempt %d changed expected old value: %q", i+1, up.Progress.Expect)
			}
		}
		if f.gitReadCount() == 0 {
			t.Fatal("retry after unknown result must read back first")
		}
		if got := progressRefValue(t, repo, ref); got != ups[1].Progress.Version {
			t.Fatalf("ref = %s, want %s", got, ups[1].Progress.Version)
		}
	})

	t.Run("timeout before applying is read back then retried", func(t *testing.T) {
		repo, base, source, candidate := newProgressHistory(t)
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		attempts := 0
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			attempts++
			if attempts == 1 {
				return http.StatusRequestTimeout, "request timed out", true
			}
			status, body := f.apply(up, bundle)
			return status, body, true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		if err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d2t"), ""); err != nil {
			t.Fatalf("SaveProgress: %v", err)
		}
		if n := len(f.uploadsSnapshot()); n != 2 {
			t.Fatalf("uploads = %d, want 2", n)
		}
	})

	t.Run("bounded retries stop after confirmed transient failures", func(t *testing.T) {
		repo, base, source, candidate := newProgressHistory(t)
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			return http.StatusServiceUnavailable, "temporarily unavailable", true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d3"), "")
		if err == nil {
			t.Fatal("persistent unknown failure must not report saved")
		}
		if n := len(f.uploadsSnapshot()); n != progressMaxAttempts {
			t.Fatalf("uploads = %d, want bounded %d", n, progressMaxAttempts)
		}
		if got := progressRefValue(t, repo, ref); got != "" {
			t.Fatalf("failed saves must not create progress: %s", got)
		}
		if f.gitReadCount() < progressMaxAttempts {
			t.Fatalf("readbacks = %d, want one per unknown attempt", f.gitReadCount())
		}
		assertRedactedProgressError(t, err, token, claim, f.srv.URL, c.dir)
	})

	t.Run("412 with another new version never overwrites", func(t *testing.T) {
		repo, base, source, candidate := newProgressHistory(t)
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			if _, err := runGitOut(f.repo, "update-ref", up.Progress.Ref, candidate); err != nil {
				return http.StatusInternalServerError, "fixture advance failed", true
			}
			return http.StatusPreconditionFailed, "progress ref moved", true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d4"), "")
		if !errors.Is(err, p.ErrProgressExpectMismatch) {
			t.Fatalf("error = %v, want ErrProgressExpectMismatch", err)
		}
		if n := len(f.uploadsSnapshot()); n != 1 {
			t.Fatalf("412 must not retry blindly: uploads=%d", n)
		}
		if got := progressRefValue(t, repo, ref); got != candidate {
			t.Fatalf("other version overwritten: ref=%s want %s", got, candidate)
		}
		assertRedactedProgressError(t, err, token, claim, f.srv.URL, c.dir)
	})

	t.Run("412 after an earlier landing confirms the exact version", func(t *testing.T) {
		repo, base, source, candidate := newProgressHistory(t)
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			if status, body := f.apply(up, bundle); status != http.StatusOK {
				return status, body, true
			}
			return http.StatusPreconditionFailed, "move race", true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		if err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d5"), ""); err != nil {
			t.Fatalf("matching version on 412 readback must count as saved: %v", err)
		}
		ups := f.uploadsSnapshot()
		if len(ups) != 1 {
			t.Fatalf("uploads = %d, want 1", len(ups))
		}
		if got := progressRefValue(t, repo, ref); got != ups[0].Progress.Version {
			t.Fatalf("ref = %s, want %s", got, ups[0].Progress.Version)
		}
	})

	t.Run("readback failure is reported without retry", func(t *testing.T) {
		repo, base, source, candidate := newProgressHistory(t)
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			f.setFailGit(http.StatusInternalServerError)
			return http.StatusInternalServerError, "apply outcome unknown", true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d6"), "")
		if err == nil {
			t.Fatal("failed readback must not report saved")
		}
		if n := len(f.uploadsSnapshot()); n != 1 {
			t.Fatalf("unknown readback must not retry: uploads=%d", n)
		}
		if !strings.Contains(err.Error(), "read back") {
			t.Fatalf("diagnostic must name the read-back phase: %v", err)
		}
		assertRedactedProgressError(t, err, token, claim, f.srv.URL, c.dir)
	})
}

func TestSaveProgressPermanentFailuresAndRedaction(t *testing.T) {
	token := "progress-secret-token"
	claim := strings.Repeat("ef", 24)
	repo, base, source, candidate := newProgressHistory(t)

	t.Run("422 is permanent and redacted", func(t *testing.T) {
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		dir := t.TempDir()
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			body := token + "\n" + claim + "\n" + f.srv.URL + "\n" + dir + "\n" + strings.Repeat("padding ", 80) + "incompatible progress"
			return http.StatusUnprocessableEntity, body, true
		}
		c := NewClient(f.srv.URL, token, claim, dir)
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d1"), "")
		if err == nil {
			t.Fatal("422 must fail")
		}
		if n := len(f.uploadsSnapshot()); n != 1 {
			t.Fatalf("422 must not retry: uploads=%d", n)
		}
		if f.gitReadCount() != 0 {
			t.Fatalf("422 is a definitive rejection, no readback expected: reads=%d", f.gitReadCount())
		}
		if !strings.Contains(err.Error(), "incompatible progress") {
			t.Fatalf("trailing cause lost: %v", err)
		}
		assertRedactedProgressError(t, err, token, claim, f.srv.URL, dir)
		if len([]rune(err.Error())) > 500 {
			t.Fatalf("diagnostic is not bounded: %q", err.Error())
		}
	})

	t.Run("409 revocation is definitive", func(t *testing.T) {
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			return http.StatusConflict, "execution claim is not active", true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d2"), "")
		if !errors.Is(err, ErrRevoked) {
			t.Fatalf("error = %v, want ErrRevoked", err)
		}
		if n := len(f.uploadsSnapshot()); n != 1 {
			t.Fatalf("409 must not retry: uploads=%d", n)
		}
		if f.gitReadCount() != 0 {
			t.Fatalf("409 is definitive, no readback expected: reads=%d", f.gitReadCount())
		}
	})

	t.Run("413 is permanent", func(t *testing.T) {
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
			return http.StatusRequestEntityTooLarge, "too large", true
		}
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		if err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "d3"), ""); err == nil {
			t.Fatal("413 must fail")
		}
		if n := len(f.uploadsSnapshot()); n != 1 {
			t.Fatalf("413 must not retry: uploads=%d", n)
		}
	})

	t.Run("canceled context uploads nothing", func(t *testing.T) {
		f := newProgressFixture(t, repo, token, claim, base)
		local := cloneClaimRepo(t, repo)
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := c.SaveProgress(ctx, local, progressMeta(candidate, base, source, "d4"), ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if n := len(f.uploadsSnapshot()); n != 0 {
			t.Fatalf("canceled save uploaded %d times", n)
		}
	})
}

func TestSaveProgressValidatesCandidateBaseAndSourcesBeforeUpload(t *testing.T) {
	token := "progress-secret-token"
	claim := strings.Repeat("12", 24)
	repo, base, source, candidate := newProgressHistory(t)
	// A sibling contribution on another branch is not an ancestor of candidate.
	gitRun(t, repo, "checkout", "-q", "-b", "other", base)
	if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "other.txt")
	gitRun(t, repo, "commit", "-qm", "unrelated sibling")
	unrelated := headSHAOf(t, repo)
	gitRun(t, repo, "checkout", "-q", "-")
	otherBase := strings.Repeat("9", 40)

	cases := []struct {
		name string
		meta p.ProgressCommitMeta
	}{
		{"missing sources", p.ProgressCommitMeta{Candidate: candidate, Base: base, Digest: "d"}},
		{"invalid source OID", p.ProgressCommitMeta{Candidate: candidate, Base: base, Digest: "d", Sources: []string{"zzzz"}}},
		{"source not ancestor", progressMeta(candidate, base, unrelated, "d")},
		{"missing candidate", progressMeta(strings.Repeat("8", 40), base, source, "d")},
		{"base not ancestor", progressMeta(candidate, otherBase, source, "d")},
		{"candidate equals base", progressMeta(base, base, source, "d")},
		{"missing digest", p.ProgressCommitMeta{Candidate: candidate, Base: base, Sources: []string{source}}},
		{"too many sources", p.ProgressCommitMeta{Candidate: candidate, Base: base, Digest: "d", Sources: []string{
			"1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222",
			"3333333333333333333333333333333333333333", "4444444444444444444444444444444444444444",
			"5555555555555555555555555555555555555555", "6666666666666666666666666666666666666666",
			"7777777777777777777777777777777777777777", "8888888888888888888888888888888888888888",
			"9999999999999999999999999999999999999999", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccccccccccc",
			"dddddddddddddddddddddddddddddddddddddddd", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
			"ffffffffffffffffffffffffffffffffffffffff", "1010101010101010101010101010101010101010",
			"2020202020202020202020202020202020202020", "3030303030303030303030303030303030303030",
			"4040404040404040404040404040404040404040", "5050505050505050505050505050505050505050",
			"6060606060606060606060606060606060606060", "7070707070707070707070707070707070707070",
			"8080808080808080808080808080808080808080", "9090909090909090909090909090909090909090",
			"a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2",
			"c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3", "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4",
			"e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5", "f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6",
			"1717171717171717171717171717171717171717", "2828282828282828282828282828282828282828",
			"3939393939393939393939393939393939393939",
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgressFixture(t, repo, token, claim, base)
			local := cloneClaimRepo(t, repo)
			c := NewClient(f.srv.URL, token, claim, t.TempDir())
			c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
			err := c.SaveProgress(t.Context(), local, tc.meta, "")
			if err == nil {
				t.Fatal("invalid progress metadata must be rejected")
			}
			if n := len(f.uploadsSnapshot()); n != 0 {
				t.Fatalf("invalid metadata uploaded %d times", n)
			}
			assertRedactedProgressError(t, err, token, claim, f.srv.URL, c.dir)
		})
	}
}

func TestLoadProgressFetchesRealCandidateAndTracksObservedVersion(t *testing.T) {
	token := "progress-secret-token"
	claim := strings.Repeat("34", 24)
	repo, base, source, candidate := newProgressHistory(t)
	f := newProgressFixture(t, repo, token, claim, base)
	ref, _ := p.ProgressRef("689")
	writerRepo := cloneClaimRepo(t, repo)
	writer := NewClient(f.srv.URL, token, claim, t.TempDir())
	writer.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
	meta := progressMeta(candidate, base, source, "loaded-digest")
	if err := writer.SaveProgress(t.Context(), writerRepo, meta, ""); err != nil {
		t.Fatalf("seed SaveProgress: %v", err)
	}
	seedVersion := progressRefValue(t, repo, ref)
	if seedVersion == "" {
		t.Fatal("seed save did not write progress ref")
	}

	// A fresh claim repository starts with no progress objects or refs.
	fresh := filepath.Join(t.TempDir(), "team")
	if err := os.MkdirAll(fresh, 0700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, fresh, "init", "-q")
	reader := NewClient(f.srv.URL, token, claim, t.TempDir())
	reader.initProgress(p.Job{Issue: p.Issue{ID: "689"}, Progress: &p.JobProgress{
		Ref: ref, Candidate: candidate, Base: base, Digest: meta.Digest, Version: seedVersion,
	}})
	got, version, err := reader.LoadProgress(t.Context(), fresh)
	if err != nil {
		t.Fatalf("LoadProgress: %v", err)
	}
	if version != seedVersion {
		t.Fatalf("version = %s, want %s", version, seedVersion)
	}
	if got.Candidate != candidate || got.Base != base || got.Digest != meta.Digest ||
		!slices.Equal(got.Sources, meta.Sources) || got.Target != "" {
		t.Fatalf("loaded meta = %+v", got)
	}
	if kind := strings.TrimSpace(gitRun(t, fresh, "cat-file", "-t", got.Candidate)); kind != "commit" {
		t.Fatalf("candidate object missing from team repo: %q", kind)
	}
	if kind := strings.TrimSpace(gitRun(t, fresh, "cat-file", "-t", got.Base)); kind != "commit" {
		t.Fatalf("baseline object missing from team repo: %q", kind)
	}
	if tip := progressRefValue(t, fresh, ref); tip != seedVersion {
		t.Fatalf("team repo progress ref = %s, want %s", tip, seedVersion)
	} else if tip == "" {
		t.Fatal("progress ref not materialized")
	}
	t.Run("negotiated reader accepts an existing v1 snapshot", func(t *testing.T) {
		negotiated := NewClient(f.srv.URL, token, claim, t.TempDir())
		negotiated.initProgress(p.Job{Issue: p.Issue{ID: "689"}, ProgressFormat: p.ProgressFormatV2, Progress: &p.JobProgress{
			Ref: ref, Candidate: candidate, Base: base, Digest: meta.Digest, Version: seedVersion, Sources: meta.Sources,
		}})
		empty := t.TempDir()
		gitRun(t, empty, "init", "--bare", "-q")
		got, version, err := negotiated.LoadProgress(t.Context(), empty)
		if err != nil || version != seedVersion || got.ResumeHead() != candidate || !slices.Equal(got.Sources, meta.Sources) {
			t.Fatalf("load v1 after negotiation = %+v %s %v", got, version, err)
		}
	})

	// Node now knows the observed version as its CAS old value even though
	// the claim's initial Job.Progress carried the earlier seed version.
	if err := os.WriteFile(filepath.Join(writerRepo, "after.txt"), []byte("after\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, writerRepo, "add", "after.txt")
	gitRun(t, writerRepo, "commit", "-qm", "second candidate")
	nextCandidate := headSHAOf(t, writerRepo)
	if err := writer.SaveProgress(t.Context(), writerRepo, p.ProgressCommitMeta{
		Candidate: nextCandidate, Base: base, Digest: "next", Sources: []string{source, nextCandidate},
	}, ""); err != nil {
		t.Fatalf("seed second SaveProgress: %v", err)
	}
	nextVersion := progressRefValue(t, repo, ref)
	if nextVersion == seedVersion || nextVersion == "" {
		t.Fatalf("seed advance failed: %s -> %s", seedVersion, nextVersion)
	}
	got2, version2, err := reader.LoadProgress(t.Context(), fresh)
	if err != nil {
		t.Fatalf("second LoadProgress: %v", err)
	}
	if version2 != nextVersion || got2.Candidate != nextCandidate || got2.Digest != "next" {
		t.Fatalf("second load = %+v version=%s", got2, version2)
	}
	// Saving through the reader after the observed load uses the newer
	// observed version, not the claim's earlier initial version.
	tree := strings.TrimSpace(gitRun(t, fresh, "rev-parse", nextCandidate+"^{tree}"))
	readerCandidate := strings.TrimSpace(gitRun(t, fresh, "commit-tree", tree, "-p", nextCandidate, "-m", "reader candidate"))
	if err := reader.SaveProgress(t.Context(), fresh, p.ProgressCommitMeta{
		Candidate: readerCandidate, Base: base, Digest: "reader", Sources: []string{readerCandidate},
	}, seedVersion); err != nil {
		t.Fatalf("reader SaveProgress: %v", err)
	}
	ups := f.uploadsSnapshot()
	last := ups[len(ups)-1].Progress
	if last.Expect != nextVersion {
		t.Fatalf("reader save expect = %s, want observed %s", last.Expect, nextVersion)
	}
}

func TestLoadProgressAbsentAndFailureAreDistinct(t *testing.T) {
	token := "progress-secret-token"
	claim := strings.Repeat("56", 24)
	repo, base, _, _ := newProgressHistory(t)
	f := newProgressFixture(t, repo, token, claim, base)
	ref, _ := p.ProgressRef("689")

	t.Run("absent ref is the normal absent state", func(t *testing.T) {
		fresh := filepath.Join(t.TempDir(), "team")
		if err := os.MkdirAll(fresh, 0700); err != nil {
			t.Fatal(err)
		}
		gitRun(t, fresh, "init", "-q")
		c := NewClient(f.srv.URL, token, claim, t.TempDir())
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
		_, _, err := c.LoadProgress(t.Context(), fresh)
		if !errors.Is(err, p.ErrProgressAbsent) {
			t.Fatalf("error = %v, want ErrProgressAbsent", err)
		}
	})

	t.Run("git read failure is reported and never absent", func(t *testing.T) {
		f.setFailGit(http.StatusServiceUnavailable)
		defer f.setFailGit(0)
		fresh := filepath.Join(t.TempDir(), "team")
		if err := os.MkdirAll(fresh, 0700); err != nil {
			t.Fatal(err)
		}
		gitRun(t, fresh, "init", "-q")
		dir := t.TempDir()
		c := NewClient(f.srv.URL, token, claim, dir)
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}, Progress: &p.JobProgress{
			Ref: ref, Candidate: strings.Repeat("1", 40), Base: base, Digest: "d", Version: strings.Repeat("2", 40),
		}})
		_, _, err := c.LoadProgress(t.Context(), fresh)
		if err == nil || errors.Is(err, p.ErrProgressAbsent) {
			t.Fatalf("known progress read failure must not look absent: %v", err)
		}
		if !strings.Contains(err.Error(), "progress load") {
			t.Fatalf("missing phase: %v", err)
		}
		assertRedactedProgressError(t, err, token, claim, f.srv.URL, dir)
	})

	t.Run("malformed or non-progress tip fails closed", func(t *testing.T) {
		f.setFailGit(0)
		fresh := filepath.Join(t.TempDir(), "team")
		if err := os.MkdirAll(fresh, 0700); err != nil {
			t.Fatal(err)
		}
		gitRun(t, fresh, "init", "-q")
		candidate := strings.TrimSpace(gitRun(t, repo, "rev-parse", "HEAD"))
		// Point the progress ref at a real code commit, not a metadata tip.
		gitRun(t, repo, "update-ref", ref, candidate)
		defer gitRun(t, repo, "update-ref", "-d", ref)
		dir := t.TempDir()
		c := NewClient(f.srv.URL, token, claim, dir)
		c.initProgress(p.Job{Issue: p.Issue{ID: "689"}, Progress: &p.JobProgress{
			Ref: ref, Candidate: candidate, Base: base, Digest: "d", Version: strings.Repeat("2", 40),
		}})
		_, _, err := c.LoadProgress(t.Context(), fresh)
		if err == nil || errors.Is(err, p.ErrProgressAbsent) {
			t.Fatalf("invalid progress tip must be reported: %v", err)
		}
		if !strings.Contains(err.Error(), "progress load") {
			t.Fatalf("missing phase: %v", err)
		}
		assertRedactedProgressError(t, err, token, claim, f.srv.URL, dir)
	})
}

func TestExecuteProgressIsIndependentOfResultDeliveryAndLeaseRenewal(t *testing.T) {
	token := "progress-secret-token"
	claim := strings.Repeat("78", 24)
	repo, base, source, candidate := newProgressHistory(t)
	f := newProgressFixture(t, repo, token, claim, base)
	original := errors.New("model session failed")
	var savedErr error
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := Execute(ctx, Config{Server: f.srv.URL, Runtime: t.TempDir()}, token,
		p.Job{Claim: claim, Project: p.Project{Name: "demo", Base: "main"},
			Issue: p.Issue{ID: "689"}, Branch: "clickvibe/test", Base: base, Head: candidate},
		func(ctx context.Context, job p.Job, _ p.Models, _ string, sink p.Sink, _ ...team.RunOption) (p.Result, error) {
			saver, ok := sink.(p.ProgressSaver)
			if !ok {
				t.Error("raw node client must implement protocol.ProgressSaver")
				return p.Result{}, original
			}
			before := f.gitReadCount()
			savedErr = saver.SaveProgress(ctx, job.LocalRepo, progressMeta(candidate, base, source, "exec-digest"), "")
			if after := f.gitReadCount(); after != before {
				t.Errorf("progress save on HTTP 200 performed unexpected Git readback: %d -> %d", before, after)
			}
			// A failed result carrying the candidate head must be reported
			// through the plain result route with the original error intact;
			// progress is only ever written through SaveProgress.
			return p.Result{Status: "failed", Summary: "original failure", Head: candidate}, original
		})
	if savedErr != nil {
		t.Fatalf("SaveProgress through sink: %v", savedErr)
	}
	if !errors.Is(err, original) {
		t.Fatalf("Execute error = %v, want original run failure", err)
	}
	if len(f.uploadsSnapshot()) != 1 {
		t.Fatalf("progress saves = %d, want 1", len(f.uploadsSnapshot()))
	}
	results := f.resultsSnapshot()
	if len(results) != 1 {
		t.Fatalf("plain results = %d, want 1", len(results))
	}
	if results[0].Status != "failed" || !strings.Contains(results[0].Summary, "model session failed") || results[0].Head != candidate {
		t.Fatalf("result lost original failure: %+v", results[0])
	}
}

func TestSaveProgressDoesNotBlockLeaseRenewal(t *testing.T) {
	token := "progress-secret-token"
	claim := strings.Repeat("9a", 24)
	repo, base, source, candidate := newProgressHistory(t)
	f := newProgressFixture(t, repo, token, claim, base)
	local := cloneClaimRepo(t, repo)
	started := make(chan struct{})
	release := make(chan struct{})
	f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
		close(started)
		<-release
		status, body := f.apply(up, bundle)
		return status, body, true
	}
	c := NewClient(f.srv.URL, token, claim, t.TempDir())
	c.initProgress(p.Job{Issue: p.Issue{ID: "689"}})
	done := make(chan error, 1)
	go func() {
		done <- c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "blocked"), "")
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("progress upload never started")
	}
	tickCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := c.tick(tickCtx); err != nil {
		t.Fatalf("lease renewal blocked by progress upload: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("SaveProgress after renewal: %v", err)
	}
}

func assertRedactedProgressError(t *testing.T, err error, token, claim, serverURL, dir string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\r\n") {
		t.Fatalf("diagnostic must be single-line: %q", msg)
	}
	for _, unsafe := range []string{token, claim, serverURL, dir} {
		if unsafe == "" {
			continue
		}
		if strings.Contains(msg, unsafe) {
			t.Fatalf("diagnostic leaked %q: %s", unsafe, msg)
		}
	}
	if len([]rune(msg)) > 600 {
		t.Fatalf("diagnostic is not bounded: %q", msg)
	}
}
