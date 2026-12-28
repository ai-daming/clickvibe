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

func TestClaimContextCarriesPlatformDeclaration(t *testing.T) {
	t.Parallel()
	plat, ok := claimPlatformOf(claimContext(context.Background(), "linux/amd64"))
	if !ok || plat.GOOS != "linux" || plat.GOARCH != "amd64" {
		t.Fatalf("declared: %+v %v", plat, ok)
	}
	// A direct Server claim without a declaration reads as unknown.
	if _, ok := claimPlatformOf(context.Background()); ok {
		t.Fatal("a plain context must read as unknown")
	}
	// Malformed and hostile header values degrade to unknown, never trusted.
	for _, header := range []string{
		"", "linux", "linux/", "/amd64", "linux/amd64/extra", "Linux/amd64",
		"linux/amd 64", "linux/amd64\nX-Evil: 1",
	} {
		if _, ok := claimPlatformOf(claimContext(context.Background(), header)); ok {
			t.Fatalf("header %q must read as unknown", header)
		}
	}
}

// The claim entry keeps its existing authenticated behavior with and
// without the optional platform declaration: older and newer Runners hand
// out jobs identically, and a broken declaration never breaks the claim.
func TestClaimEntryPlatformCompat(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	h := s.Handler("private", "admin", "pass",
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	call := func(op, platform string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/exec/"+op, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer private")
		r.Header.Set("X-ClickVibe-Claim", "compat")
		if platform != "" {
			r.Header.Set(p.ClaimPlatformHeader, platform)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	// An ordinary claim still hands out a job through the same transport.
	w := call(p.ClaimAny, "linux/amd64")
	if w.Code != http.StatusOK {
		t.Fatalf("declared claim: %d %s", w.Code, w.Body.String())
	}
	var j p.Job
	if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil || j.Claim == "" {
		t.Fatalf("declared claim handout: %v %s", err, w.Body.String())
	}
	for _, c := range []struct{ op, platform string }{
		{p.ClaimAny, ""},
		{p.ClaimAny, "not-a-platform"},
		{p.ClaimAny, "linux/amd64/extra"},
		{p.ClaimWork, "linux/amd64"},
		{p.ClaimWork, ""},
		{p.ClaimQueue, "linux/amd64"},
		{p.ClaimQueue, ""},
	} {
		w := call(c.op, c.platform)
		if w.Code == http.StatusInternalServerError {
			t.Fatalf("%s with platform %q: unexpected server error: %s", c.op, c.platform, w.Body.String())
		}
		if w.Code == http.StatusUnauthorized {
			t.Fatalf("%s with platform %q: authorization must not depend on the declaration", c.op, c.platform)
		}
	}
}
