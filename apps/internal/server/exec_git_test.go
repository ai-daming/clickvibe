package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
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

func gitRequest(method, path, claim string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, execPath+p.ExecGitPath+path, body)
	r.Header.Set("Authorization", "Bearer exec-secret")
	r.Header.Set("X-ClickVibe-Claim", claim)
	return r
}

func TestExecGitClaimFetchesExactUnadvertisedCommit(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	other := testRepo(t)
	gitTest(t, other, "commit", "--allow-empty", "-m", "different project")
	foreign := gitTest(t, other, "rev-parse", "HEAD")
	handler := acc639Handler(t, s)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, execPath+p.ClaimAny, nil)
	req.Header.Set("Authorization", "Bearer exec-secret")
	handler.ServeHTTP(w, req)
	var j p.Job
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &j) != nil || j.Claim == "" {
		t.Fatalf("claim: %d %s", w.Code, w.Body.String())
	}
	if j.Project.Path != "" || bytes.Contains(w.Body.Bytes(), []byte(`"path":`)) || bytes.Contains(w.Body.Bytes(), []byte(pr.Path)) {
		t.Fatal("claim response serialized the Server checkout")
	}

	s.projects["other"] = p.Project{Name: "other", Path: other, Base: "main"}
	// This commit has no ref and no advertised descendant.
	tip := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", j.Base, "-m", "unadvertised exact revision")
	httpd := httptest.NewServer(handler)
	defer httpd.Close()
	for _, version := range []string{"0", "2"} {
		cache := t.TempDir()
		gitTest(t, cache, "init", "--bare")
		gitTest(t, cache, "-c", "http.extraHeader=Authorization: Bearer exec-secret",
			"-c", "http.extraHeader=X-ClickVibe-Claim: "+j.Claim, "-c", "protocol.version="+version,
			"fetch", "--no-tags", httpd.URL+execPath+"git", tip+":refs/heads/cached")
		if got := gitTest(t, cache, "rev-parse", "refs/heads/cached"); got != tip {
			t.Fatalf("Git protocol v%s fetched %s, want %s", version, got, tip)
		}
		cmd := exec.CommandContext(t.Context(), "git", "-C", cache,
			"-c", "http.extraHeader=Authorization: Bearer exec-secret",
			"-c", "http.extraHeader=X-ClickVibe-Claim: "+j.Claim, "-c", "protocol.version="+version,
			"fetch", "--no-tags", httpd.URL+execPath+"git", foreign)
		if err := cmd.Run(); err == nil {
			t.Fatalf("Git protocol v%s fetched an object from another configured project", version)
		}
	}

	for _, tc := range []struct {
		name, method, endpoint, key string
		status                      int
	}{
		{"read-only", http.MethodGet, "info/refs?service=git-receive-pack", j.Claim, http.StatusForbidden},
		{"no receive-pack route", http.MethodPost, "git-receive-pack", j.Claim, http.StatusNotFound},
		{"revoked", http.MethodGet, "info/refs?service=git-upload-pack", "unknown", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, gitRequest(tc.method, tc.endpoint, tc.key, nil))
			if w.Code != tc.status || (tc.status == http.StatusConflict && w.Header().Get("X-ClickVibe-Lease-Expired") != "1") {
				t.Fatalf("HTTP %d %v %s", w.Code, w.Header(), w.Body)
			}
		})
	}
}

func gitBundleRequest(t *testing.T, claim string, r p.Result, bundle []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	meta, err := form.CreateFormField("result")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(meta).Encode(r); err != nil {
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

func TestExecGitBundleRefusesBeforeMovingProjectRefs(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v", err)
	}
	clone := t.TempDir()
	gitTest(t, clone, "clone", "--", pr.Path, ".")
	gitTest(t, clone, "commit", "--allow-empty", "-m", "Runner candidate")
	head := gitTest(t, clone, "rev-parse", "HEAD")
	path := filepath.Join(t.TempDir(), "candidate.bundle")
	gitTest(t, clone, "bundle", "create", path, "HEAD", "^"+j.Base)
	bundle, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	res := p.Result{Head: head, Status: "ready", Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: j.Base, Digest: j.Digest}}
	h := acc639Handler(t, s)
	refs := gitTest(t, pr.Path, "show-ref")
	for _, tc := range []struct {
		name   string
		bundle []byte
		status int
	}{
		{"missing", nil, http.StatusUnprocessableEntity},
		{"truncated", bundle[:len(bundle)-8], http.StatusUnprocessableEntity},
		{"oversized", bundle, http.StatusRequestEntityTooLarge},
		{"expired", bundle, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gitBundleRequest(t, j.Claim, res, tc.bundle)
			if tc.name == "oversized" {
				r.ContentLength = p.MaxGitBundleBytes + p.MaxGitResultBytes + (64 << 10) + 1
			}
			if tc.name == "expired" {
				now := s.now
				s.now = func() time.Time { return now().Add(2 * ttl) }
				t.Cleanup(func() { s.now = now })
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || (w.Code == http.StatusConflict && w.Header().Get("X-ClickVibe-Lease-Expired") != "1") {
				t.Fatalf("HTTP %d %v %s", w.Code, w.Header(), w.Body)
			}
			if strings.Contains(w.Body.String(), j.Claim) || strings.Contains(w.Body.String(), pr.Path) {
				t.Fatalf("diagnostic disclosed execution credentials or checkout: %s", w.Body)
			}
			if got := gitTest(t, pr.Path, "show-ref"); got != refs {
				t.Fatalf("rejected bundle changed project refs: %q", got)
			}
			if err := exec.Command("git", "-C", pr.Path, "cat-file", "-e", head).Run(); err == nil {
				t.Fatal("rejected bundle installed candidate objects")
			}
		})
	}
	// Simulate a branch created after dispatch. The validated bundle may
	// never overwrite it, even when its original expected value was absent.
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, j.Base)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, gitBundleRequest(t, j.Claim, res, bundle))
	if w.Code != http.StatusUnprocessableEntity || f.pr.ID != "" || gitTest(t, pr.Path, "rev-parse", "refs/heads/"+j.Branch) != j.Base {
		t.Fatalf("unexpected ref update after concurrent write: HTTP %d, %s", w.Code, w.Body)
	}
	gitTest(t, pr.Path, "update-ref", "-d", "refs/heads/"+j.Branch, j.Base)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, gitBundleRequest(t, j.Claim, res, bundle))
	if w.Code != http.StatusOK || f.pr.Head != head || gitTest(t, pr.Path, "rev-parse", "refs/heads/"+j.Branch) != head {
		t.Fatalf("verified bundle did not publish: HTTP %d, %s", w.Code, w.Body)
	}
}
