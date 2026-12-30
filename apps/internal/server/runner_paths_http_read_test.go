package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #1088: the admin GET must return the exact valid stored configured
// paths — absolute paths with slashes and tilde/space paths included —
// while still scrubbing any stored path that carries a Server credential
// (for example data written before a credential rotation). Path and report
// privacy elsewhere is untouched: the list endpoint still names no path,
// and a non-admin is still refused.
func TestRunnerPathsAdminGetExactPaths1088(t *testing.T) {
	t.Parallel()
	s, _, h := pathTestServer(t)
	id := nodeID("paths-admin-get-exact")
	absolute := "/opt/custom/bin"
	tildeSpace := "~/my tools/pi/bin"

	w := pathPut(t, h, id, `{"paths":[
		{"kind":"toolchain","path":"/opt/custom/bin"},
		{"kind":"cli","path":"~/my tools/pi/bin"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	get := pathAdminRequest(t, h, "GET", "/api/runners/paths/"+id, "")
	if get.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", get.Code, get.Body.String())
	}
	var view struct {
		Paths []struct {
			Kind  string `json:"kind"`
			Index int    `json:"index"`
			Path  string `json:"path"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Paths) != 2 ||
		view.Paths[0].Kind != p.PathKindToolchain || view.Paths[0].Path != absolute ||
		view.Paths[1].Kind != p.PathKindCLI || view.Paths[1].Path != tildeSpace {
		t.Fatalf("admin GET must return the exact stored paths verbatim: %s", get.Body.String())
	}

	// A stored path that carries a credential — written here as if before a
	// credential rotation, bypassing the PUT-side refusal — is redacted on
	// read, never echoed to the admin response.
	if _, err := s.SetRunnerPaths(context.Background(), id, []RunnerPathInput{
		{Kind: p.PathKindToolchain, Path: "/srv/exec-secret/bin"},
		{Kind: p.PathKindCLI, Path: tildeSpace}}); err != nil {
		t.Fatal(err)
	}
	get = pathAdminRequest(t, h, "GET", "/api/runners/paths/"+id, "")
	if !strings.Contains(get.Body.String(), "[redacted]") || strings.Contains(get.Body.String(), "exec-secret") {
		t.Fatalf("credential-bearing stored path must be redacted on read: %s", get.Body.String())
	}
	// The neighbouring clean path in the same configuration is untouched.
	if !strings.Contains(get.Body.String(), `"path":"~/my tools/pi/bin"`) {
		t.Fatalf("clean sibling path must stay verbatim: %s", get.Body.String())
	}

	// Privacy elsewhere: the list endpoint never carries a path, and an
	// unauthenticated read is refused.
	list := pathAdminRequest(t, h, "GET", "/api/runners/paths", "")
	if strings.Contains(list.Body.String(), "/opt/custom/bin") || strings.Contains(list.Body.String(), "[redacted]") {
		t.Fatalf("list must not carry configured paths: %s", list.Body.String())
	}
	r := httptest.NewRequest("GET", "/api/runners/paths/"+id, nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("non-admin GET: %d", w.Code)
	}
}
