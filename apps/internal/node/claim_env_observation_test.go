package node

// Issue #1025 wave 2: real Client claim polls carry the optional
// ClaimPoll body with a valid EnvObservation bound to the Runner process's
// actual runtime platform; legacy Servers that ignore the body keep their
// decision flow. The cache token is derived from the managed tool cache's
// actual published release material, so installing or removing a release
// changes it — the recovery signal a same-runner re-verification needs.

import (
	"encoding/json"
	"os/exec"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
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
		// The host go is real (the suite builds with it): the probed family
		// must also carry the bounded sibling-entry token beside it.
		if _, err := exec.LookPath("go"); err == nil && goFact.Version != "" && goFact.Sibling == "" {
			t.Fatalf("%s: probed host go carries no sibling token: %+v", op, goFact)
		}
	}
}

func TestSiblingTokenTracksSiblingRepair(t *testing.T) {
	// Repair shape: gofmt appears beside an unchanged host go. The token
	// changes with no version change, is stable while unchanged, and stays
	// family-scoped.
	before := siblingToken(toolenv.Go, nil)
	after := siblingToken(toolenv.Go, []string{"gofmt"})
	if before == "" || after == "" {
		t.Fatalf("sibling tokens must always be bounded digests, got %q / %q", before, after)
	}
	if before == after {
		t.Fatalf("token unchanged although gofmt was repaired beside the host go")
	}
	if siblingToken(toolenv.Go, []string{"gofmt"}) != after {
		t.Fatalf("token not stable across unchanged sibling material")
	}
	if siblingToken(toolenv.Node, nil) == before {
		t.Fatalf("node family token collided with the go family token")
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
	if tok := toolchainCacheToken(root, toolenv.Node); tok == "" {
		t.Fatalf("published release produced no token")
	} else if tok2 := toolchainCacheToken(root, toolenv.Node); tok2 != tok {
		t.Fatalf("token not stable across unchanged material: %s vs %s", tok, tok2)
	} else if tok == toolchainCacheToken(root, toolenv.Go) {
		t.Fatalf("node token collided with the other family's state")
	}
	// Recovery: a same-version release appearing in the cache (an install
	// into an empty cache, or a repaired cache refill) changes the token.
	empty := fixtureToolCache(t, "node")
	if tok := toolchainCacheToken(empty, toolenv.Node); tok == "" {
		t.Fatalf("configured empty cache reported no token, want the empty-list digest")
	}
	fresh := fixtureToolCache(t, "node", "26.13.0", "26.12.0")
	a := toolchainCacheToken(fresh, toolenv.Node)
	if err := os.Mkdir(filepath.Join(fresh, gocache.ToolchainTopDir, "node", runtime.GOOS+"-"+runtime.GOARCH, "26.14.0"), 0o755); err != nil {
		t.Fatalf("add release: %v", err)
	}
	if b := toolchainCacheToken(fresh, toolenv.Node); b == a {
		t.Fatalf("token unchanged after a release was provisioned")
	}
	// Trimming the only release away returns to the proved configured-empty
	// digest: still a token, still distinct from absence.
	other := fixtureToolCache(t, "node", "26.13.0")
	if err := os.RemoveAll(filepath.Join(other, gocache.ToolchainTopDir, "node", runtime.GOOS+"-"+runtime.GOARCH, "26.13.0")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if tok := toolchainCacheToken(other, toolenv.Node); tok != toolchainCacheToken(empty, toolenv.Node) {
		t.Fatalf("trimmed cache token %q is not the proved configured-empty digest", tok)
	}
	// An unconfigured cache root stays absence: nothing was proved.
	if tok := toolchainCacheToken(filepath.Join(t.TempDir(), "missing"), toolenv.Go); tok != "" {
		t.Fatalf("unreadable cache root reported token %q", tok)
	}
}

// writeFixtureReleaseEntry writes one release directory with the named
// executables under its bin/ directory (plain executable files; the
// observation only ever checks presence, never runs them).
func writeFixtureReleaseEntry(t *testing.T, root, tool, release string, entries ...string) {
	t.Helper()
	rel := filepath.Join(root, gocache.ToolchainTopDir, tool, runtime.GOOS+"-"+runtime.GOARCH, release)
	if err := os.MkdirAll(filepath.Join(rel, "bin"), 0o755); err != nil {
		t.Fatalf("fixture release dir: %v", err)
	}
	for _, e := range entries {
		if err := os.WriteFile(filepath.Join(rel, "bin", e), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("fixture entry %s: %v", e, err)
		}
	}
}

func TestToolchainCacheTokenTracksCachedSiblingRepair(t *testing.T) {
	// Repair shape: an existing version's release directory shipped node
	// but its npm sibling was missing; putting npm back in place changes
	// the token with no release added or removed.
	root := fixtureToolCache(t, "node", "26.13.0")
	writeFixtureReleaseEntry(t, root, "node", "26.13.0", "node")
	broken := toolchainCacheToken(root, toolenv.Node)
	if broken == "" {
		t.Fatalf("cache with a release produced no token")
	}
	writeFixtureReleaseEntry(t, root, "node", "26.13.0", "npm")
	if repaired := toolchainCacheToken(root, toolenv.Node); repaired == broken {
		t.Fatalf("token unchanged after the release's npm sibling was repaired in place")
	}
	// A release without any supported entry executable digests differently
	// from one with them, so a missing-entry repair is also visible.
	bare := fixtureToolCache(t, "go", "1.27.4")
	bareWithoutEntries := toolchainCacheToken(bare, toolenv.Go)
	writeFixtureReleaseEntry(t, bare, "go", "1.27.4", "go", "gofmt")
	if toolchainCacheToken(bare, toolenv.Go) == bareWithoutEntries {
		t.Fatalf("entry executables did not change the family token")
	}
}

func TestToolchainCacheTokenFailsOpenOnOverflow(t *testing.T) {
	// A platform directory with more releases than the bound is never
	// digested: the observation claims neither presence nor absence so an
	// unchanged environment cannot be claimed falsely from a prefix.
	root := fixtureToolCache(t, "node")
	dir := filepath.Join(root, gocache.ToolchainTopDir, "node", runtime.GOOS+"-"+runtime.GOARCH)
	for i := 0; i <= envObservationMaxReleases; i++ {
		if err := os.Mkdir(filepath.Join(dir, fmt.Sprintf("26.13.%03d", i)), 0o755); err != nil {
			t.Fatalf("add release %d: %v", i, err)
		}
	}
	if tok := toolchainCacheToken(root, toolenv.Node); tok != "" {
		t.Fatalf("overflow cache reported token %q, want unproved absence", tok)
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
