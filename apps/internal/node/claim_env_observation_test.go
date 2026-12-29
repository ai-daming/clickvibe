package node

// Issue #1025 wave 2: real Client claim polls carry the optional
// ClaimPoll body with a valid EnvObservation bound to the Runner process's
// actual runtime platform; legacy Servers that ignore the body keep their
// decision flow. The cache token is derived from the managed tool cache's
// actual published release material, so installing or removing a release
// changes it — the recovery signal a same-runner re-verification needs.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fixtureToolCache builds a managed tool cache root with the given
// published release directory names for one family on this platform.
func fixtureToolCache(t *testing.T, tool string, releases ...string) string {
	t.Helper()
	root := t.TempDir()
	return writeFixtureReleases(t, root, tool, releases...)
}

func writeFixtureReleases(t *testing.T, root, tool string, releases ...string) string {
	dir := filepath.Join(root, gocache.ToolchainTopDir, tool, runtime.GOOS+"-"+runtime.GOARCH)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("fixture cache: %v", err)
	}
	for _, r := range releases {
		if err := os.Mkdir(filepath.Join(dir, r), 0o755); err != nil {
			t.Fatalf("fixture release %s: %v", r, err)
		}
	}
	return root
}

func TestClaimPollsCarryEnvObservation(t *testing.T) {
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c := NewClient(server.URL, "token", "", t.TempDir())
	// The configured build cache names a .../go-build layout, so the
	// managed tool cache root is its sibling .../tools.
	buildCache := filepath.Join(t.TempDir(), "go-build")
	writeFixtureReleases(t, gocache.ToolCacheRoot(buildCache), "go", "1.27.4", "1.27.5")
	c.setRunner(Config{Runtime: t.TempDir(), GoBuildCache: buildCache})
	for _, op := range []string{p.ClaimAny, p.ClaimWork, p.ClaimQueue} {
		if _, err := c.Claim(t.Context(), op, true); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
	}
	if len(bodies) != 3 {
		t.Fatalf("expected 3 claim bodies, got %d", len(bodies))
	}
	for i, op := range []string{p.ClaimAny, p.ClaimWork, p.ClaimQueue} {
		var poll p.ClaimPoll
		if err := json.Unmarshal([]byte(bodies[i]), &poll); err != nil {
			t.Fatalf("%s: body %q is not a claim poll: %v", op, bodies[i], err)
		}
		obs := poll.EnvObservation
		if !obs.Valid() {
			t.Fatalf("%s: observation invalid: %+v", op, obs)
		}
		if want := (p.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}); obs.Platform != want {
			t.Fatalf("%s: platform %+v, want %+v", op, obs.Platform, want)
		}
		var goFact *p.EnvToolFact
		for j := range obs.Tools {
			f := obs.Tools[j]
			if f.Tool != "go" && f.Tool != "node" {
				t.Fatalf("%s: unexpected family %q", op, f.Tool)
			}
			if f.Tool == "go" {
				goFact = &obs.Tools[j]
			}
		}
		if goFact == nil {
			t.Fatalf("%s: no go family fact: %+v", op, obs.Tools)
		}
		if goFact.Cache == "" {
			t.Fatalf("%s: go cache token missing although the fixture cache holds releases: %+v", op, goFact)
		}
	}
}

func TestLegacyServerIgnoresUnknownClaimBody(t *testing.T) {
	// A Server that neither reads nor rejects the poll body keeps the
	// ordinary claim decision flow (204 unknown/wait, no job).
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c := NewClient(server.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	for _, op := range []string{p.ClaimAny, p.ClaimWork, p.ClaimQueue} {
		job, err := c.Claim(t.Context(), op, true)
		if err != nil || job.Claim != "" {
			t.Fatalf("%s: legacy wait response changed: %+v %v", op, job, err)
		}
	}
}

func TestToolchainCacheTokenTracksMaterialChanges(t *testing.T) {
	root := fixtureToolCache(t, "node", "26.13.0")
	if tok := toolchainCacheToken(root, "node"); tok == "" {
		t.Fatalf("published release produced no token")
	} else if tok2 := toolchainCacheToken(root, "node"); tok2 != tok {
		t.Fatalf("token not stable across unchanged material: %s vs %s", tok, tok2)
	} else if tok == toolchainCacheToken(root, "go") {
		t.Fatalf("node token collided with the empty go family")
	}
	// Recovery: a same-version release appearing in the cache (an install
	// into an empty cache, or a repaired cache refill) changes the token.
	empty := fixtureToolCache(t, "node")
	if tok := toolchainCacheToken(empty, "node"); tok != "" {
		t.Fatalf("empty cache reported token %q, want absence", tok)
	}
	fresh := fixtureToolCache(t, "node", "26.13.0", "26.12.0")
	a := toolchainCacheToken(fresh, "node")
	if err := os.Mkdir(filepath.Join(fresh, gocache.ToolchainTopDir, "node", runtime.GOOS+"-"+runtime.GOARCH, "26.14.0"), 0o755); err != nil {
		t.Fatalf("add release: %v", err)
	}
	if b := toolchainCacheToken(fresh, "node"); b == a {
		t.Fatalf("token unchanged after a release was provisioned")
	}
	// Trimming the only release away returns to proven absence.
	other := fixtureToolCache(t, "node", "26.13.0")
	if err := os.RemoveAll(filepath.Join(other, gocache.ToolchainTopDir)); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if tok := toolchainCacheToken(other, "node"); tok != "" {
		t.Fatalf("cache without releases reported token %q", tok)
	}
	// An unconfigured cache root is proven absence, never a token.
	if tok := toolchainCacheToken(filepath.Join(t.TempDir(), "missing"), "go"); tok != "" {
		t.Fatalf("unreadable cache root reported token %q", tok)
	}
}

func TestEnvObservationMemoizedAcrossPolls(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	calls := 0
	c.observeOverride = func() p.EnvObservation {
		calls++
		return p.EnvObservation{Platform: p.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}}
	}
	c.claimPollBody()
	c.claimPollBody()
	if calls != 1 {
		t.Fatalf("observation derived %d times within one TTL, want 1", calls)
	}
	c.envObsMu.Lock()
	c.envObsAt = time.Now().Add(-2 * envObservationTTL)
	c.envObsMu.Unlock()
	c.claimPollBody()
	if calls != 2 {
		t.Fatalf("expired memo not refreshed (calls=%d)", calls)
	}
}

func TestInvalidObservationSendsNoBody(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	c.observeOverride = func() p.EnvObservation {
		return p.EnvObservation{} // unknown platform: never sent
	}
	if body := c.claimPollBody(); body != nil {
		t.Fatalf("invalid observation marshalled a body: %s", body)
	}
}
