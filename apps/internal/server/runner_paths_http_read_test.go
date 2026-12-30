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

// The read-side credential gates must cover both the generic secret-shaped
// patterns (preserved from the old snapshotText grammar, now via the shared
// protocol predicate) and the write-side guard's exact check against the
// credentials currently configured on this Server. A stored value is
// redacted only when it matches a current credential — an arbitrary
// historical secret value is unidentifiable to the read side and a valid
// path that merely looks similar stays verbatim. Whitespace and length are
// preserved exactly: repeated spaces and a full 512-byte protocol-valid
// path are echoed unchanged, because the refusal gate must never use a
// whitespace-collapsing or truncating redaction result as the path.
func TestRunnerPathsAdminGetCredentialGates1088(t *testing.T) {
	t.Parallel()
	s, _, h := pathTestServer(t)
	id := nodeID("paths-admin-get-gates")
	spaces := "~/my  tools  with  double  spaces/bin"
	long := "/opt/" + strings.Repeat("d/", 250) + "bin" // 508 bytes, protocol-valid
	// Written in one configuration: two generic secret-shaped paths and one
	// path carrying the Server's current runner credential, alongside the
	// legitimate paths — as a bypassing or pre-rotation write could leave
	// them stored.
	generic1 := "sk-abcdefghijklmnop1234567890"
	generic2 := "/opt/ghp_abcdefghijklmnopqrstuvwxyz0123456789/bin"
	current := "/srv/exec-secret/bin"
	historical := "/srv/oldrotatedvalue9f8e7d6c/bin" // not configured anywhere now
	if _, err := s.SetRunnerPaths(context.Background(), id, []RunnerPathInput{
		{Kind: p.PathKindToolchain, Path: spaces},
		{Kind: p.PathKindCLI, Path: long},
		{Kind: p.PathKindToolchain, Path: generic1},
		{Kind: p.PathKindCLI, Path: generic2},
		{Kind: p.PathKindToolchain, Path: current},
		{Kind: p.PathKindCLI, Path: historical}}); err != nil {
		t.Fatal(err)
	}
	get := pathAdminRequest(t, h, "GET", "/api/runners/paths/"+id, "")
	if get.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", get.Code, get.Body.String())
	}
	body := get.Body.String()
	for _, leaked := range []string{generic1, generic2, current, "exec-secret"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("credential-shaped or current-credential path must be redacted: %s", body)
		}
	}
	if got := strings.Count(body, "[redacted]"); got != 3 {
		t.Fatalf("exactly the 3 refused paths are redacted, got %d: %s", got, body)
	}
	// The historical value is unidentifiable and stays verbatim; the
	// whitespace and long legitimate paths are preserved exactly.
	for _, keep := range []string{historical, spaces, long} {
		if !strings.Contains(body, keep) {
			t.Fatalf("legitimate stored path must stay verbatim (%q): %s", keep, body)
		}
	}

	// The write-side guard's exact form also applies on read with
	// credentials shorter than 4 characters: a stored path that embeds a
	// currently configured short credential is refused on read even though
	// the snapshot-word predicate would keep a 4-character floor. Written
	// here without credential arguments, as a bypassed or foreign write
	// would have been, so the read gate is what catches it.
	s2, _, _, _ := setup(t, false)
	h2 := s2.Handler("ab", "admin", "cd", &deskProbe{})
	id2 := nodeID("paths-admin-get-short")
	short := "/opt/ab-tool/bin"
	if _, err := s2.SetRunnerPaths(context.Background(), id2, []RunnerPathInput{
		{Kind: p.PathKindToolchain, Path: short}}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/runners/paths/"+id2, nil)
	r.SetBasicAuth("admin", "cd")
	w := httptest.NewRecorder()
	h2.ServeHTTP(w, r)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "ab-tool") || !strings.Contains(w.Body.String(), "[redacted]") {
		t.Fatalf("read must refuse a path embedding a short current credential: %d %s", w.Code, w.Body.String())
	}
}
