package server

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaimArtifactDownload(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil {
		t.Fatalf("missing shared archive %v", e)
	}
	if err := os.MkdirAll(s.artifactDir(j.Project.Name, j.Issue.ID), 0700); err != nil {
		t.Fatal(err)
	}
	s.EnableConsoleLogin()
	h := s.Handler("runner", "admin", "secret", http.NotFoundHandler())
	data := "browser evidence\x00\x01"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	if err := os.WriteFile(filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), digest), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	get := func(auth bool, issue, name string) *httptest.ResponseRecorder {
		q := url.Values{"project": {j.Project.Name}, "issue": {issue}, "digest": {name}}
		r := httptest.NewRequest("GET", "/api/logs/artifact?"+q.Encode(), nil)
		if auth {
			r.SetBasicAuth("admin", "secret")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if got := get(true, j.Issue.ID, digest); got.Code != 200 || got.Body.String() != data || !strings.HasPrefix(got.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("bad download %d %q", got.Code, got.Body.String())
	}
	if get(false, j.Issue.ID, digest).Code != 401 || get(true, "other", digest).Code != 404 || get(true, j.Issue.ID, "../"+digest).Code != 404 {
		t.Fatal("artifact not scoped to authenticated issue")
	}
}
