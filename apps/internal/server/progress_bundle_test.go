package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func progressClone(t *testing.T, pr p.Project, base string) string {
	t.Helper()
	clone := t.TempDir()
	gitTest(t, clone, "clone", "--", pr.Path, ".")
	gitTest(t, clone, "checkout", "--detach", base)
	return clone
}

func progressCommitFile(t *testing.T, clone, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(clone, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, clone, "add", name)
	gitTest(t, clone, "commit", "-m", "integrated "+name)
	return gitTest(t, clone, "rev-parse", "HEAD")
}

func progressMetaCommit(t *testing.T, clone string, meta p.ProgressCommitMeta, tree string, extraParents ...string) string {
	t.Helper()
	if tree == "" {
		tree = p.EmptyTreeOID
	}
	args := []string{"commit-tree", tree, "-p", meta.Candidate}
	for _, parent := range extraParents {
		args = append(args, "-p", parent)
	}
	args = append(args, "-m", p.ProgressCommitMessage(meta))
	return gitTest(t, clone, args...)
}

func progressBundleBytes(t *testing.T, clone, ref, oid string, excludes ...string) []byte {
	t.Helper()
	gitTest(t, clone, "update-ref", ref, oid)
	path := filepath.Join(t.TempDir(), "candidate.bundle")
	args := []string{"bundle", "create", path, ref}
	for _, exclude := range excludes {
		if exclude != "" {
			args = append(args, "^"+exclude)
		}
	}
	gitTest(t, clone, args...)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func progressUploadFor(t *testing.T, j p.Job, meta p.ProgressCommitMeta, version, expect string) p.ProgressUpload {
	t.Helper()
	ref, err := p.ProgressRef(j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	return p.ProgressUpload{Progress: p.JobProgress{
		Ref: ref, Candidate: meta.Candidate, Base: meta.Base, Target: meta.Target,
		Digest: meta.Digest, Sources: meta.Sources, Version: version, Expect: expect,
	}}
}

func progressRequest(t *testing.T, claim string, upload p.ProgressUpload, bundle []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	meta, err := form.CreateFormField(p.ExecBundleProgressPart)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(meta).Encode(upload); err != nil {
		t.Fatal(err)
	}
	if bundle != nil {
		part, err := form.CreateFormFile("bundle", "candidate.bundle")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(bundle); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := gitRequest(http.MethodPost, "bundle", claim, &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	return req
}

func progressBundleRequestWithParts(t *testing.T, claim string, upload p.ProgressUpload, bundle []byte, trailingField string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	meta, err := form.CreateFormField(p.ExecBundleProgressPart)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(meta).Encode(upload); err != nil {
		t.Fatal(err)
	}
	if trailingField != "" {
		field, err := form.CreateFormField(trailingField)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := field.Write([]byte(`{"status":"failed"}`)); err != nil {
			t.Fatal(err)
		}
	} else if bundle != nil {
		part, err := form.CreateFormFile("bundle", "candidate.bundle")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(bundle); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := gitRequest(http.MethodPost, "bundle", claim, &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	return req
}

// A saved integrated candidate lives only on the progress ref: the formal
// branch, job head, Handoff, delivery record and lease stay untouched, a
// later save compare-and-swaps against the confirmed version, and a replay
// with the old expectation is refused with 412 without overwriting the new
// version. The saved ref is fetchable through the existing Smart HTTP Git
// channel with the claim.
func TestExecGitProgressSaveReclaimAndFetch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v", err)
	}
	h := acc639Handler(t, s)
	ref, err := p.ProgressRef(j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}

	clone := progressClone(t, pr, j.Base)
	candidate := progressCommitFile(t, clone, "feature.txt", "integrated work\n")
	meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
	version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
	bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base)
	upload := progressUploadFor(t, j, meta, version, "")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Fatalf("progress upload: HTTP %d %q", w.Code, w.Body)
	}
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version {
		t.Fatalf("progress ref = %s, want %s", got, version)
	}
	if got := gitTest(t, pr.Path, "show", "-s", "--format=%T %P", version); got != p.EmptyTreeOID+" "+candidate {
		t.Fatalf("progress commit shape = %q", got)
	}
	if got := gitTest(t, pr.Path, "show", candidate+":feature.txt"); got != "integrated work" {
		t.Fatalf("candidate contents = %q", got)
	}
	if got := gitTest(t, pr.Path, "for-each-ref", "--format=%(objectname)", "refs/heads/"+j.Branch); got != "" {
		t.Fatalf("progress moved the formal task branch: %q", got)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Handoff != nil || d.Delivery != nil || d.Hold != "" || d.Ready != nil {
		t.Fatalf("progress changed formal decision state: %+v, %v", d, err)
	}
	if f.pr.ID != "" || f.merges != 0 || f.closes != 0 || s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatalf("progress touched delivery or lease: PR %+v merges=%d closes=%d owner=%q", f.pr, f.merges, f.closes, s.owner(pr.Name, j.Issue.ID))
	}

	jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID)
	if err != nil || jp == nil || jp.Ref != ref || jp.Candidate != candidate || jp.Base != j.Base ||
		jp.Target != "" || jp.Digest != j.Digest || jp.Version != version || jp.Expect != "" ||
		len(jp.Sources) != 1 || jp.Sources[0] != candidate {
		t.Fatalf("readJobProgress = %+v, %v", jp, err)
	}

	// The saved progress ref and exact version are retrievable through the
	// existing Git Smart HTTP channel under the live claim.
	httpd := httptest.NewServer(h)
	defer httpd.Close()
	cache := t.TempDir()
	gitTest(t, cache, "init", "--bare")
	gitTest(t, cache, "-c", "http.extraHeader=Authorization: Bearer exec-secret",
		"-c", "http.extraHeader=X-ClickVibe-Claim: "+j.Claim,
		"fetch", "--no-tags", httpd.URL+execPath+"git", ref+":refs/clickvibe/fetched")
	if got := gitTest(t, cache, "rev-parse", "refs/clickvibe/fetched"); got != version {
		t.Fatalf("fetched progress ref = %s, want %s", got, version)
	}
	if got := gitTest(t, cache, "rev-parse", "refs/clickvibe/fetched^"); got != candidate {
		t.Fatalf("fetched progress parent = %s, want %s", got, candidate)
	}
	exact := t.TempDir()
	gitTest(t, exact, "init", "--bare")
	gitTest(t, exact, "-c", "http.extraHeader=Authorization: Bearer exec-secret",
		"-c", "http.extraHeader=X-ClickVibe-Claim: "+j.Claim,
		"fetch", "--no-tags", httpd.URL+execPath+"git", version+":refs/clickvibe/exact")
	if got := gitTest(t, exact, "rev-parse", "refs/clickvibe/exact"); got != version {
		t.Fatalf("fetched exact progress version = %s, want %s", got, version)
	}

	// A later integrated candidate advances the same ref with CAS.
	candidate2 := progressCommitFile(t, clone, "feature.txt", "second integrated work\n")
	meta2 := p.ProgressCommitMeta{Candidate: candidate2, Base: j.Base, Digest: j.Digest, Sources: []string{candidate, candidate2}}
	version2 := progressMetaCommit(t, clone, meta2, p.EmptyTreeOID)
	bundle2 := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version2, candidate)
	upload2 := progressUploadFor(t, j, meta2, version2, version)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, progressRequest(t, j.Claim, upload2, bundle2))
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Fatalf("second progress upload: HTTP %d %q", w.Code, w.Body)
	}
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version2 {
		t.Fatalf("progress ref after CAS = %s, want %s", got, version2)
	}
	jp, err = readJobProgress(ctx, pr.Path, j.Issue.ID)
	if err != nil || jp == nil || jp.Candidate != candidate2 || jp.Version != version2 || jp.Expect != "" ||
		len(jp.Sources) != 2 || jp.Sources[0] != candidate || jp.Sources[1] != candidate2 {
		t.Fatalf("readJobProgress after CAS = %+v, %v", jp, err)
	}
	if got := gitTest(t, pr.Path, "for-each-ref", "--format=%(objectname)", "refs/heads/"+j.Branch); got != "" {
		t.Fatalf("second progress moved the formal task branch: %q", got)
	}
	if s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatal("progress upload released or changed the lease")
	}

	// A late replay of the original create-only upload must not overwrite
	// the confirmed newer version.
	for _, tc := range []struct {
		name   string
		upload p.ProgressUpload
		bundle []byte
	}{
		{"stale absent expectation", upload, bundle},
		{"stale old expectation", upload2, bundle2},
	} {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, progressRequest(t, j.Claim, tc.upload, tc.bundle))
		if w.Code != http.StatusPreconditionFailed {
			t.Fatalf("%s: HTTP %d %q", tc.name, w.Code, w.Body)
		}
		if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version2 {
			t.Fatalf("%s overwrote progress ref: %s, want %s", tc.name, got, version2)
		}
	}
}

// With an existing formal task head, saved progress still only moves the
// progress ref: the task branch stays at the formal head and the saved
// candidate is usable as the next integration starting point.
func TestExecGitProgressKeepsExistingTaskHead(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	b := branch("opaque")
	head := gitTest(t, pr.Path, "commit-tree", f.base+"^{tree}", "-p", f.base, "-m", "existing formal head")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+b, head)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Head != head || j.Base != f.base {
		t.Fatalf("claim: %+v, %v", j, err)
	}
	clone := progressClone(t, pr, j.Head)
	candidate := progressCommitFile(t, clone, "feature.txt", "resumed work\n")
	meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
	version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
	bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base, j.Head)
	upload := progressUploadFor(t, j, meta, version, "")

	w := httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
	if w.Code != http.StatusOK {
		t.Fatalf("progress upload with formal head: HTTP %d %q", w.Code, w.Body)
	}
	ref, _ := p.ProgressRef(j.Issue.ID)
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version {
		t.Fatalf("progress ref = %s, want %s", got, version)
	}
	if got := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+j.Branch); got != head {
		t.Fatalf("formal task head moved: %s, want %s", got, head)
	}
	jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID)
	if err != nil || jp == nil || jp.Candidate != candidate || jp.Base != j.Base {
		t.Fatalf("readJobProgress = %+v, %v", jp, err)
	}
}

// Each permanent refusal answers 422, leaves every ref and the claimed
// progress unchanged, installs no candidate object and keeps the original
// lease alive so a plain Finish or a corrected upload can still proceed.
func TestExecGitProgressRefusals(t *testing.T) {
	t.Parallel()
	type refusalCase struct {
		name       string
		mutate     func(t *testing.T, c *progressRefusalState)
		wantStatus int
		wantText   string
	}
	cases := []refusalCase{
		{name: "wrong ref", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.upload.Progress.Ref = "refs/heads/clickvibe/other"
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "ref does not match"},
		{name: "digest mismatch", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.upload.Progress.Digest = "another-issue-version"
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "digest does not match"},
		{name: "target not empty", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.upload.Progress.Target = c.j.Base
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "target field empty"},
		{name: "empty sources", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.upload.Progress.Sources = nil
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "at least one contribution source"},
		{name: "duplicate source", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.upload.Progress.Sources = []string{c.candidate, c.candidate}
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "duplicate contribution source"},
		{name: "too many sources", mutate: func(_ *testing.T, c *progressRefusalState) {
			many := make([]string, 33)
			for i := range many {
				many[i] = fmt.Sprintf("%040x", i+1)
			}
			c.upload.Progress.Sources = many
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "too many contribution sources"},
		{name: "invalid source revision", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.upload.Progress.Sources = []string{"not-an-oid"}
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "not a valid revision"},
		{name: "candidate is baseline", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.upload.Progress.Candidate = c.j.Base
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "candidate is the baseline"},
		{name: "missing bundle", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.bundle = nil
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "requires its Git bundle"},
		{name: "truncated bundle", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.bundle = c.bundle[:len(c.bundle)-12]
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "progress:"},
		{name: "trailing formal result part", mutate: func(_ *testing.T, c *progressRefusalState) {
			c.trailingField = "result"
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "invalid Git bundle part"},
		{name: "bundle advertises wrong head", mutate: func(t *testing.T, c *progressRefusalState) {
			c.bundle = progressBundleBytes(t, c.clone, "refs/clickvibe/candidate", c.candidate, c.j.Base)
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "must advertise exactly"},
		{name: "version is real code commit", mutate: func(t *testing.T, c *progressRefusalState) {
			c.upload.Progress.Version = c.candidate
			c.bundle = progressBundleBytes(t, c.clone, "refs/clickvibe/candidate", c.candidate, c.j.Base)
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "empty-tree commit"},
		{name: "metadata commit has non-empty tree", mutate: func(t *testing.T, c *progressRefusalState) {
			tree := gitTest(t, c.clone, "show", "-s", "--format=%T", c.candidate)
			c.upload.Progress.Version = progressMetaCommit(t, c.clone, c.meta, tree)
			c.bundle = progressBundleBytes(t, c.clone, "refs/clickvibe/progress/fixture", c.upload.Progress.Version, c.j.Base)
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "empty-tree commit"},
		{name: "metadata commit has two parents", mutate: func(t *testing.T, c *progressRefusalState) {
			c.upload.Progress.Version = progressMetaCommit(t, c.clone, c.meta, p.EmptyTreeOID, c.j.Base)
			c.bundle = progressBundleBytes(t, c.clone, "refs/clickvibe/progress/fixture", c.upload.Progress.Version, c.j.Base)
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "exactly the candidate as parent"},
		{name: "metadata message has extra trailer", mutate: func(t *testing.T, c *progressRefusalState) {
			msg := p.ProgressCommitMessage(c.meta) + "free text\n"
			c.upload.Progress.Version = gitTest(t, c.clone, "commit-tree", p.EmptyTreeOID, "-p", c.candidate, "-m", msg)
			c.bundle = progressBundleBytes(t, c.clone, "refs/clickvibe/progress/fixture", c.upload.Progress.Version, c.j.Base)
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "not a valid progress metadata message"},
		{name: "commit metadata differs from upload", mutate: func(t *testing.T, c *progressRefusalState) {
			bad := c.meta
			bad.Digest = "different-digest"
			c.upload.Progress.Version = progressMetaCommit(t, c.clone, bad, p.EmptyTreeOID)
			c.bundle = progressBundleBytes(t, c.clone, "refs/clickvibe/progress/fixture", c.upload.Progress.Version, c.j.Base)
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "metadata does not match"},
		{name: "source is not ancestor", mutate: func(t *testing.T, c *progressRefusalState) {
			bad := strings.Repeat("a", 40)
			c.meta.Sources = []string{bad}
			c.upload.Progress.Sources = []string{bad}
			c.upload.Progress.Version = progressMetaCommit(t, c.clone, c.meta, p.EmptyTreeOID)
			c.bundle = progressBundleBytes(t, c.clone, "refs/clickvibe/progress/fixture", c.upload.Progress.Version, c.j.Base)
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "not an ancestor"},
		{name: "declared base absent from project", mutate: func(t *testing.T, c *progressRefusalState) {
			clone2 := progressClone(t, c.pr, c.j.Base)
			base2 := progressCommitFile(t, clone2, "target2.txt", "new target not fetched\n")
			cand2 := progressCommitFile(t, clone2, "feature.txt", "work on new target\n")
			c.meta = p.ProgressCommitMeta{Candidate: cand2, Base: base2, Digest: c.j.Digest, Sources: []string{cand2}}
			c.upload.Progress.Version = progressMetaCommit(t, clone2, c.meta, p.EmptyTreeOID)
			c.upload.Progress.Candidate, c.upload.Progress.Base, c.upload.Progress.Sources = cand2, base2, c.meta.Sources
			c.bundle = progressBundleBytes(t, clone2, "refs/clickvibe/progress/fixture", c.upload.Progress.Version, c.j.Base)
			c.candidate = cand2
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "baseline commit is absent"},
		{name: "declared base outside claimed history", mutate: func(t *testing.T, c *progressRefusalState) {
			base2 := gitTest(t, c.pr.Path, "commit-tree", c.j.Base+"^{tree}", "-m", "unrelated root target")
			gitTest(t, c.pr.Path, "update-ref", "refs/heads/unrelated-target", base2)
			clone2 := t.TempDir()
			gitTest(t, clone2, "clone", "--", c.pr.Path, ".")
			gitTest(t, clone2, "checkout", "--detach", base2)
			cand2 := progressCommitFile(t, clone2, "feature.txt", "work on unrelated target\n")
			gitTest(t, c.pr.Path, "update-ref", "-d", "refs/heads/unrelated-target")
			c.meta = p.ProgressCommitMeta{Candidate: cand2, Base: base2, Digest: c.j.Digest, Sources: []string{cand2}}
			c.upload.Progress.Version = progressMetaCommit(t, clone2, c.meta, p.EmptyTreeOID)
			c.upload.Progress.Candidate, c.upload.Progress.Base, c.upload.Progress.Sources = cand2, base2, c.meta.Sources
			c.bundle = progressBundleBytes(t, clone2, "refs/clickvibe/progress/fixture", c.upload.Progress.Version, base2)
			c.candidate = cand2
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "outside the claimed target history"},
		{name: "candidate does not build on declared base", mutate: func(t *testing.T, c *progressRefusalState) {
			base2 := gitTest(t, c.pr.Path, "commit-tree", c.j.Base+"^{tree}", "-p", c.j.Base, "-m", "advanced target not integrated")
			c.meta.Base = base2
			c.upload.Progress.Base = base2
			c.upload.Progress.Version = progressMetaCommit(t, c.clone, c.meta, p.EmptyTreeOID)
			c.bundle = progressBundleBytes(t, c.clone, "refs/clickvibe/progress/fixture", c.upload.Progress.Version, c.j.Base)
		}, wantStatus: http.StatusUnprocessableEntity, wantText: "does not build on its declared baseline"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, f, pr, _ := setup(t, false)
			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatalf("claim: %v", err)
			}
			clone := progressClone(t, pr, j.Base)
			candidate := progressCommitFile(t, clone, "feature.txt", "integrated work\n")
			meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
			version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
			c := &progressRefusalState{
				t: t, s: s, f: f, pr: pr, j: j, clone: clone, candidate: candidate,
				meta: meta, bundle: progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base),
			}
			c.upload = progressUploadFor(t, j, meta, version, "")
			tc.mutate(t, c)
			before := gitTest(t, pr.Path, "show-ref")
			req := progressRequest(t, j.Claim, c.upload, c.bundle)
			if c.trailingField != "" {
				req = progressBundleRequestWithParts(t, j.Claim, c.upload, nil, c.trailingField)
			}
			w := httptest.NewRecorder()
			acc639Handler(t, s).ServeHTTP(w, req)
			cause := strings.TrimSpace(w.Body.String())
			if w.Code != tc.wantStatus || !strings.Contains(cause, tc.wantText) {
				t.Fatalf("HTTP %d %q, want %d containing %q", w.Code, cause, tc.wantStatus, tc.wantText)
			}
			if strings.Contains(cause, pr.Path) || strings.Contains(cause, j.Claim) || strings.Contains(cause, "\n") {
				t.Fatalf("unsafe progress refusal diagnostic: %q", cause)
			}
			if got := gitTest(t, pr.Path, "show-ref"); got != before {
				t.Fatalf("refusal changed refs:\n%s\nwant:\n%s", got, before)
			}
			if s.owner(pr.Name, j.Issue.ID) != j.Claim {
				t.Fatal("progress refusal lost the live lease")
			}
			d, err := readDecision(ctx, pr, j.Issue.ID)
			if err != nil || d.Handoff != nil || d.Delivery != nil || d.Hold != "" {
				t.Fatalf("progress refusal changed decision state: %+v, %v", d, err)
			}
		})
	}
}

type progressRefusalState struct {
	t             *testing.T
	s             *Server
	f             *fixture
	pr            p.Project
	j             p.Job
	clone         string
	candidate     string
	meta          p.ProgressCommitMeta
	bundle        []byte
	upload        p.ProgressUpload
	trailingField string
}

// Malformed progress requests are permanent 422 refusals (or 413 when the
// request itself exceeds the endpoint's fixed size limit); they never touch
// any ref or install objects.
func TestExecGitProgressMalformedRequests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		body   string
		length int64
		status int
		text   string
	}{
		{name: "invalid JSON", body: "not-json", status: http.StatusUnprocessableEntity, text: "invalid development progress upload"},
		{name: "trailing JSON", body: `{"progress":{}} {}`, status: http.StatusUnprocessableEntity, text: "trailing development progress upload"},
		{name: "oversized request", length: p.MaxGitBundleBytes + p.MaxGitResultBytes + (64 << 10) + 1, status: http.StatusRequestEntityTooLarge, text: "exceeds size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, _, pr, _ := setup(t, false)
			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatalf("claim: %v", err)
			}
			before := gitTest(t, pr.Path, "show-ref")
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			part, err := form.CreateFormField(p.ExecBundleProgressPart)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = part.Write([]byte(tc.body))
			if err := form.Close(); err != nil {
				t.Fatal(err)
			}
			req := gitRequest(http.MethodPost, "bundle", j.Claim, &body)
			req.Header.Set("Content-Type", form.FormDataContentType())
			if tc.length > 0 {
				req.ContentLength = tc.length
			}
			w := httptest.NewRecorder()
			acc639Handler(t, s).ServeHTTP(w, req)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.text) {
				t.Fatalf("HTTP %d %q, want %d containing %q", w.Code, w.Body, tc.status, tc.text)
			}
			if got := gitTest(t, pr.Path, "show-ref"); got != before {
				t.Fatalf("malformed request changed refs: %s", got)
			}
		})
	}
}

// A candidate that drops the claimed formal head is refused even when it
// descends from the claimed baseline.
func TestExecGitProgressPreservesClaimedHead(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	head := gitTest(t, pr.Path, "commit-tree", f.base+"^{tree}", "-p", f.base, "-m", "existing formal head")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+branch("opaque"), head)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Head != head {
		t.Fatalf("claim: %+v, %v", j, err)
	}
	clone := progressClone(t, pr, j.Base)
	candidate := progressCommitFile(t, clone, "feature.txt", "diverged work\n")
	meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
	version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
	bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base)
	upload := progressUploadFor(t, j, meta, version, "")
	before := gitTest(t, pr.Path, "show-ref")
	w := httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "does not preserve the claimed starting commit") {
		t.Fatalf("HTTP %d %q", w.Code, w.Body)
	}
	if after := gitTest(t, pr.Path, "show-ref"); after != before {
		t.Fatalf("refusal changed refs: %s", after)
	}
}

// An expired lease, a re-claimed issue's old claim and a merge-queue
// verification cannot save progress; only the live ordinary claim may.
func TestExecGitProgressLeaseAndQueueRejection(t *testing.T) {
	t.Parallel()
	t.Run("expired lease", func(t *testing.T) {
		ctx := t.Context()
		s, _, pr, _ := setup(t, false)
		j, err := s.Claim(ctx)
		if err != nil || j.Claim == "" {
			t.Fatalf("claim: %v", err)
		}
		clone := progressClone(t, pr, j.Base)
		candidate := progressCommitFile(t, clone, "feature.txt", "work\n")
		meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
		version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
		bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base)
		upload := progressUploadFor(t, j, meta, version, "")
		now := s.now
		s.now = func() time.Time { return now().Add(2 * ttl) }
		t.Cleanup(func() { s.now = now })
		w := httptest.NewRecorder()
		acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
		if w.Code != http.StatusConflict || w.Header().Get("X-ClickVibe-Lease-Expired") != "1" {
			t.Fatalf("expired progress upload: HTTP %d %v %q", w.Code, w.Header(), w.Body)
		}
		ref, _ := p.ProgressRef(j.Issue.ID)
		if got := gitTest(t, pr.Path, "for-each-ref", "--format=%(objectname)", ref); got != "" {
			t.Fatalf("expired upload wrote progress ref: %q", got)
		}
	})

	t.Run("old claim after release", func(t *testing.T) {
		ctx := t.Context()
		s, _, pr, _ := setup(t, false)
		j1, err := s.Claim(ctx)
		if err != nil || j1.Claim == "" {
			t.Fatalf("claim 1: %v", err)
		}
		clone := progressClone(t, pr, j1.Base)
		candidate1 := progressCommitFile(t, clone, "feature.txt", "first\n")
		meta1 := p.ProgressCommitMeta{Candidate: candidate1, Base: j1.Base, Digest: j1.Digest, Sources: []string{candidate1}}
		version1 := progressMetaCommit(t, clone, meta1, p.EmptyTreeOID)
		bundle1 := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version1, j1.Base)
		w := httptest.NewRecorder()
		acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j1.Claim, progressUploadFor(t, j1, meta1, version1, ""), bundle1))
		if w.Code != http.StatusOK {
			t.Fatalf("initial progress: HTTP %d %q", w.Code, w.Body)
		}
		now := s.now
		s.now = func() time.Time { return now().Add(ttl + time.Second) }
		t.Cleanup(func() { s.now = now })
		j2, err := s.Claim(ctx)
		if err != nil || j2.Claim == "" || j2.Claim == j1.Claim {
			t.Fatalf("re-claim: %+v, %v", j2, err)
		}
		candidate2 := progressCommitFile(t, clone, "feature.txt", "second\n")
		meta2 := p.ProgressCommitMeta{Candidate: candidate2, Base: j2.Base, Digest: j2.Digest, Sources: []string{candidate1, candidate2}}
		version2 := progressMetaCommit(t, clone, meta2, p.EmptyTreeOID)
		bundle2 := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version2, candidate1)
		upload2 := progressUploadFor(t, j2, meta2, version2, version1)

		// The old claim is late and must not advance the confirmed version.
		w = httptest.NewRecorder()
		acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j1.Claim, upload2, bundle2))
		if w.Code != http.StatusConflict || w.Header().Get("X-ClickVibe-Lease-Expired") != "1" {
			t.Fatalf("old claim progress: HTTP %d %v %q", w.Code, w.Header(), w.Body)
		}
		ref, _ := p.ProgressRef(j1.Issue.ID)
		if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version1 {
			t.Fatalf("old claim overwrote progress ref: %s, want %s", got, version1)
		}
		// The new claim can save its newer candidate against the confirmed old
		// version.
		w = httptest.NewRecorder()
		acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j2.Claim, upload2, bundle2))
		if w.Code != http.StatusOK {
			t.Fatalf("new claim progress: HTTP %d %q", w.Code, w.Body)
		}
		if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version2 {
			t.Fatalf("new claim progress ref = %s, want %s", got, version2)
		}
	})

	t.Run("queue verification", func(t *testing.T) {
		ctx := t.Context()
		s, _, pr, _ := setup(t, false)
		j, err := s.Claim(ctx)
		if err != nil || j.Claim == "" {
			t.Fatalf("claim: %v", err)
		}
		clone := progressClone(t, pr, j.Base)
		candidate := progressCommitFile(t, clone, "feature.txt", "work\n")
		meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
		version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
		bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base)
		s.leases.Lock()
		s.active[j.Claim].Job.Queue = &p.QueueVerify{}
		s.leases.Unlock()
		w := httptest.NewRecorder()
		acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, progressUploadFor(t, j, meta, version, ""), bundle))
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "queue verification") {
			t.Fatalf("queue progress upload: HTTP %d %q", w.Code, w.Body)
		}
		ref, _ := p.ProgressRef(j.Issue.ID)
		if got := gitTest(t, pr.Path, "for-each-ref", "--format=%(objectname)", ref); got != "" {
			t.Fatalf("queue progress upload wrote ref: %q", got)
		}
	})
}

// When update-ref fails because another process holds the ref lock, the
// read-back still shows the expected old version: the Server answers 500
// (temporary, retryable only after the caller reads the ref back) and after
// the lock clears the same upload succeeds against the same old version.
func TestExecGitProgressRetryAfterLockedRef(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _, pr, _ := setup(t, false)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v", err)
	}
	clone := progressClone(t, pr, j.Base)
	candidate := progressCommitFile(t, clone, "feature.txt", "first\n")
	meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
	version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
	bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base)
	ref, _ := p.ProgressRef(j.Issue.ID)
	w := httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, progressUploadFor(t, j, meta, version, ""), bundle))
	if w.Code != http.StatusOK {
		t.Fatalf("initial progress: HTTP %d %q", w.Code, w.Body)
	}

	candidate2 := progressCommitFile(t, clone, "feature.txt", "second\n")
	meta2 := p.ProgressCommitMeta{Candidate: candidate2, Base: j.Base, Digest: j.Digest, Sources: []string{candidate, candidate2}}
	version2 := progressMetaCommit(t, clone, meta2, p.EmptyTreeOID)
	bundle2 := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version2, candidate)
	upload2 := progressUploadFor(t, j, meta2, version2, version)

	refPath := gitTest(t, pr.Path, "rev-parse", "--path-format=absolute", "--git-path", ref)
	lockPath := refPath + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, upload2, bundle2))
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "temporarily locked") {
		if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		t.Fatalf("locked ref update: HTTP %d %q", w.Code, w.Body)
	}
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version {
		t.Fatalf("locked write changed ref: %s, want %s", got, version)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, upload2, bundle2))
	if w.Code != http.StatusOK {
		t.Fatalf("retry after lock released: HTTP %d %q", w.Code, w.Body)
	}
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version2 {
		t.Fatalf("retried progress ref = %s, want %s", got, version2)
	}
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
}

// readJobProgress distinguishes absent progress from damaged or invalid
// progress: absent is (nil, nil), while a ref pointing at code or broken
// metadata is an error so the caller never treats it as no progress.
func TestReadJobProgressValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _, pr, _ := setup(t, false)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v", err)
	}
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err != nil || jp != nil {
		t.Fatalf("absent progress = %+v, %v; want nil, nil", jp, err)
	}
	clone := progressClone(t, pr, j.Base)
	candidate := progressCommitFile(t, clone, "feature.txt", "work\n")
	meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
	version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
	bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base)
	upload := progressUploadFor(t, j, meta, version, "")
	w := httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
	if w.Code != http.StatusOK {
		t.Fatalf("seed progress: HTTP %d %q", w.Code, w.Body)
	}
	jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID)
	if err != nil || jp == nil || jp.Expect != "" || jp.Version != version || jp.Candidate != candidate {
		t.Fatalf("valid progress = %+v, %v", jp, err)
	}

	ref, _ := p.ProgressRef(j.Issue.ID)
	restore := func() {
		gitTest(t, pr.Path, "update-ref", ref, version)
	}
	// The candidate is an actual code commit: a ref pointing at it must not
	// parse as progress metadata.
	gitTest(t, pr.Path, "update-ref", ref, candidate)
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err == nil || jp != nil {
		t.Fatalf("code commit readback = %+v, %v; want error", jp, err)
	}
	restore()
	// A metadata commit with a non-empty tree is rejected even with a valid
	// progress message and parent.
	tree := gitTest(t, pr.Path, "show", "-s", "--format=%T", candidate)
	badTree := gitTest(t, pr.Path, "commit-tree", tree, "-p", candidate, "-m", p.ProgressCommitMessage(meta))
	gitTest(t, pr.Path, "update-ref", ref, badTree)
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err == nil || jp != nil {
		t.Fatalf("non-empty progress tree readback = %+v, %v; want error", jp, err)
	}
	restore()
	// Metadata with a Second parent is not a progress commit.
	twoParents := gitTest(t, pr.Path, "commit-tree", p.EmptyTreeOID, "-p", candidate, "-p", j.Base, "-m", p.ProgressCommitMessage(meta))
	gitTest(t, pr.Path, "update-ref", ref, twoParents)
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err == nil || jp != nil {
		t.Fatalf("two-parent progress readback = %+v, %v; want error", jp, err)
	}
	restore()
	// Metadata whose message disagrees with the commit parent is rejected.
	otherParent := gitTest(t, pr.Path, "commit-tree", p.EmptyTreeOID, "-p", j.Base, "-m", p.ProgressCommitMessage(meta))
	gitTest(t, pr.Path, "update-ref", ref, otherParent)
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err == nil || jp != nil {
		t.Fatalf("parent-mismatch progress readback = %+v, %v; want error", jp, err)
	}
	restore()
	// Empty sources violate the current contract.
	noSources := meta
	noSources.Sources = nil
	noSourceCommit := gitTest(t, pr.Path, "commit-tree", p.EmptyTreeOID, "-p", candidate, "-m", p.ProgressCommitMessage(noSources))
	gitTest(t, pr.Path, "update-ref", ref, noSourceCommit)
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err == nil || jp != nil {
		t.Fatalf("empty-source progress readback = %+v, %v; want error", jp, err)
	}
	restore()
	// A non-empty Target is not allowed in this wave.
	withTarget := meta
	withTarget.Target = j.Base
	targetCommit := gitTest(t, pr.Path, "commit-tree", p.EmptyTreeOID, "-p", candidate, "-m", p.ProgressCommitMessage(withTarget))
	gitTest(t, pr.Path, "update-ref", ref, targetCommit)
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err == nil || jp != nil {
		t.Fatalf("target progress readback = %+v, %v; want error", jp, err)
	}
	restore()
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err != nil || jp == nil || jp.Version != version {
		t.Fatalf("restored progress = %+v, %v", jp, err)
	}
	// A nested ref below the issue's progress ref is a different ref: its
	// presence must not make a missing progress ref look present.
	gitTest(t, pr.Path, "update-ref", "-d", ref)
	gitTest(t, pr.Path, "update-ref", ref+"/nested", version)
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err != nil || jp != nil {
		t.Fatalf("nested ref spoofed absent progress = %+v, %v; want nil, nil", jp, err)
	}
}

// progressWriteUncertain handles every read-back outcome directly: a lost
// acknowledgement whose version landed succeeds, another confirmed version
// maps to the 412 mismatch sentinel, a still-expected ref with a temporary
// lock is retryable, and an unreadable ref is an unknown 500 outcome.
func TestProgressWriteUncertainOutcomes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	base := f.base
	one := gitTest(t, pr.Path, "commit-tree", base+"^{tree}", "-p", base, "-m", "one")
	two := gitTest(t, pr.Path, "commit-tree", base+"^{tree}", "-p", one, "-m", "two")
	three := gitTest(t, pr.Path, "commit-tree", base+"^{tree}", "-p", two, "-m", "three")
	ref := "refs/clickvibe/progress/uncertain"
	zero := strings.Repeat("0", len(one))

	gitTest(t, pr.Path, "update-ref", ref, three)
	err := s.progressWriteUncertain(ctx, pr, ref, one, two, errors.New("git update-ref failed"))
	if !errors.Is(err, p.ErrProgressExpectMismatch) {
		t.Fatalf("other confirmed version = %v, want ErrProgressExpectMismatch", err)
	}
	var outcome *progressOutcomeError
	broken := pr
	broken.Path = filepath.Join(t.TempDir(), "missing-repo")
	err = s.progressWriteUncertain(ctx, broken, ref, one, two, errors.New("git update-ref failed"))
	if !errors.As(err, &outcome) {
		t.Fatalf("unreadable ref = %v, want progressOutcomeError", err)
	}
	gitTest(t, pr.Path, "update-ref", "-d", ref)
	// A transient lock conflict leaves the old value in place and the lock
	// file on disk; the classifier probes the filesystem, not the wording.
	lockPath := gitTest(t, pr.Path, "rev-parse", "--path-format=absolute", "--git-path", ref) + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lockErr := errors.New("git update-ref: cannot lock ref: Unable to create lock: File exists")
	err = s.progressWriteUncertain(ctx, pr, ref, one, zero, lockErr)
	var retry *progressRetryableError
	if !errors.As(err, &retry) {
		t.Fatalf("absent ref with lock error = %v, want progressRetryableError", err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	err = s.progressWriteUncertain(ctx, pr, ref, one, zero, lockErr)
	if errors.As(err, &retry) {
		t.Fatalf("lock error without a lock file = %v, want permanent", err)
	}
	gitTest(t, pr.Path, "update-ref", ref, one)
	err = s.progressWriteUncertain(ctx, pr, ref, one, zero, errors.New("ack lost"))
	if err != nil {
		t.Fatalf("lost acknowledgement whose version landed = %v, want nil", err)
	}
}

// execGitError pins the progress HTTP status mapping: 412 for CAS mismatch,
// 409 only for an inactive lease, 500 for unknown/retryable write outcomes,
// 408 for timeouts, 413 for oversize, and 422 for permanent validation.
func TestProgressErrorStatusMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		err    error
		status int
		header string
	}{
		{"expect mismatch", fmt.Errorf("progress: %w", p.ErrProgressExpectMismatch), http.StatusPreconditionFailed, ""},
		{"unknown outcome", &progressOutcomeError{cause: errors.New("progress: unknown")}, http.StatusInternalServerError, ""},
		{"retryable", &progressRetryableError{cause: errors.New("progress: locked")}, http.StatusInternalServerError, ""},
		{"permanent refusal", errors.New("progress: invalid upload"), http.StatusUnprocessableEntity, ""},
		{"stale lease", ErrStale, http.StatusConflict, "1"},
		{"oversized", &http.MaxBytesError{Limit: 1}, http.StatusRequestEntityTooLarge, ""},
		{"timeout", context.DeadlineExceeded, http.StatusRequestTimeout, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			log := &requestLog{ResponseWriter: rec, secrets: []string{"secret-path"}}
			execGitError(log, fmt.Errorf("%w: secret-path", tc.err))
			if rec.Code != tc.status || rec.Header().Get("X-ClickVibe-Lease-Expired") != tc.header {
				t.Fatalf("HTTP %d %v, want %d header %q, body %q", rec.Code, rec.Header(), tc.status, tc.header, rec.Body)
			}
			body := strings.TrimSpace(rec.Body.String())
			if strings.Contains(body, "secret-path") || strings.Contains(body, "\n") {
				t.Fatalf("unsafe error body: %q", rec.Body)
			}
		})
	}
}
