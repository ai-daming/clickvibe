package node

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func pushedConfig(rev int64, paths ...p.ExpectedPath) *p.ExpectedPathConfig {
	return &p.ExpectedPathConfig{Revision: rev, Paths: paths}
}

func tcPath(index int, path string) p.ExpectedPath {
	return p.ExpectedPath{Kind: p.PathKindToolchain, Index: index, Path: path}
}

func cliPath(index int, path string) p.ExpectedPath {
	return p.ExpectedPath{Kind: p.PathKindCLI, Index: index, Path: path}
}

// Ordering: the console's current toolchain entries come first in their
// pushed order, the local declarations follow in configured order, and
// home-anchored declarations resolve against the Runner's home.
func TestToolchainDirsSnapshotOrdering(t *testing.T) {
	cfg := Config{ToolchainPaths: []string{"~/tools/local-jdk/bin", "/opt/local/bin"}}
	pushed := pushedConfig(7,
		tcPath(0, "/console/first"),
		cliPath(0, "/console/cli"),
		tcPath(1, "~/tools/console-jdk/bin"),
	)
	home := "/home/runner"
	got := toolchainDirsSnapshot(cfg, pushed, home)
	want := []string{"/console/first", "/home/runner/tools/console-jdk/bin", "/home/runner/tools/local-jdk/bin", "/opt/local/bin"}
	if got == nil || got.Revision != 7 || !reflect.DeepEqual(got.Dirs, want) {
		t.Fatalf("snapshot = %+v, want revision 7 dirs %q", got, want)
	}
}

// No pushed configuration: only the local declarations apply, revision 0.
func TestToolchainDirsSnapshotNoConfig(t *testing.T) {
	cfg := Config{ToolchainPaths: []string{"/opt/local/bin"}}
	got := toolchainDirsSnapshot(cfg, nil, "/home/runner")
	if got == nil || got.Revision != 0 || !reflect.DeepEqual(got.Dirs, []string{"/opt/local/bin"}) {
		t.Fatalf("snapshot = %+v, want revision 0 local dirs only", got)
	}
	if got.Dirs == nil {
		t.Fatal("snapshot dirs must be non-nil for a local-only configuration")
	}
}

// Console clear: a newer revision with an empty Paths list removes only the
// console entries; the local declarations keep applying under the new
// revision.
func TestToolchainDirsSnapshotClear(t *testing.T) {
	cfg := Config{ToolchainPaths: []string{"/opt/local/bin"}}
	c := NewClient("http://127.0.0.1:1", "t", "", t.TempDir())
	c.pathsCfg.Store(pushedConfig(3, tcPath(0, "/console/jdk/bin")))
	if got := c.toolchainDirs(cfg); !reflect.DeepEqual(got.Dirs, []string{"/console/jdk/bin", "/opt/local/bin"}) || got.Revision != 3 {
		t.Fatalf("before clear: snapshot = %+v", got)
	}
	// The console clears its entries: revision advances, console
	// contributes nothing, local declarations survive.
	c.pathsCfg.Store(pushedConfig(4))
	got := c.toolchainDirs(cfg)
	if got.Revision != 4 || !reflect.DeepEqual(got.Dirs, []string{"/opt/local/bin"}) {
		t.Fatalf("after clear: snapshot = %+v, want revision 4 local-only", got)
	}
}

// Update: a newer revision replaces the console entries; the snapshot a
// fresh dispatch reads reflects the latest revision only.
func TestToolchainDirsSnapshotUpdate(t *testing.T) {
	cfg := Config{ToolchainPaths: []string{"/opt/local/bin"}}
	c := NewClient("http://127.0.0.1:1", "t", "", t.TempDir())
	c.pathsCfg.Store(pushedConfig(1, tcPath(0, "/console/old/bin")))
	got := c.toolchainDirs(cfg)
	want := []string{"/console/old/bin", "/opt/local/bin"}
	if got.Revision != 1 || !reflect.DeepEqual(got.Dirs, want) {
		t.Fatalf("old revision snapshot = %+v", got)
	}
	c.pathsCfg.Store(pushedConfig(2, tcPath(0, "/console/new-jdk/bin"), tcPath(1, "/console/new-mvn/bin")))
	got = c.toolchainDirs(cfg)
	want = []string{"/console/new-jdk/bin", "/console/new-mvn/bin", "/opt/local/bin"}
	if got.Revision != 2 || !reflect.DeepEqual(got.Dirs, want) {
		t.Fatalf("updated snapshot = %+v, want revision 2 dirs %q", got, want)
	}
}

// Isolation: pushed CLI paths never enter the toolchain snapshot, whatever
// the local declarations hold.
func TestToolchainDirsSnapshotCLIIsolation(t *testing.T) {
	cfg := Config{CLIPaths: []string{"/local/cli-dir"}, ToolchainPaths: []string{"/local/jdk/bin"}}
	pushed := pushedConfig(5, cliPath(0, "/console/cli-dir"), tcPath(0, "/console/jdk/bin"))
	got := toolchainDirsSnapshot(cfg, pushed, "/home/runner")
	want := []string{"/console/jdk/bin", "/local/jdk/bin"}
	if got.Revision != 5 || !reflect.DeepEqual(got.Dirs, want) {
		t.Fatalf("snapshot = %+v, want %q (no CLI paths)", got, want)
	}
}

// Unresolvable declarations contribute nothing; a resolvable but
// nonexistent directory still appears — the snapshot never depends on the
// probe's results.
func TestToolchainDirsSnapshotResolution(t *testing.T) {
	cfg := Config{ToolchainPaths: []string{"relative/bin", "~other/x", "", "/abs/missing/bin"}}
	pushed := pushedConfig(2, tcPath(0, "~"), tcPath(1, "not-absolute"))
	got := toolchainDirsSnapshot(cfg, pushed, "/home/runner")
	want := []string{"/home/runner", "/abs/missing/bin"}
	if !reflect.DeepEqual(got.Dirs, want) {
		t.Fatalf("snapshot = %q, want %q", got.Dirs, want)
	}
}

// The snapshot owns its slices: mutating a returned snapshot or the
// configuration later never changes one already handed out.
func TestToolchainDirsSnapshotImmutable(t *testing.T) {
	cfg := Config{ToolchainPaths: []string{"/opt/local/bin"}}
	pushed := pushedConfig(1, tcPath(0, "/console/jdk/bin"))
	got := toolchainDirsSnapshot(cfg, pushed, "/home/runner")
	got.Dirs[0] = "/mutated"
	if pushed.Paths[0].Path != "/console/jdk/bin" {
		t.Fatalf("snapshot mutation reached the pushed configuration: %+v", pushed)
	}
	fresh := toolchainDirsSnapshot(cfg, pushed, "/home/runner")
	if fresh.Dirs[0] != "/console/jdk/bin" {
		t.Fatalf("fresh snapshot = %q, want the unmutated configuration", fresh.Dirs)
	}
}

// The job field crosses the Runner→team process boundary: the snapshot
// survives the JSON encode/decode of the hidden team handoff, and an older
// payload without the field decodes as absent.
func TestJobToolchainDirsJSONRoundTrip(t *testing.T) {
	j := p.Job{Claim: "c1", ToolchainDirs: &p.ToolchainDirs{Revision: 7, Dirs: []string{"/console/jdk/bin", "/opt/local/bin"}}}
	b, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	var out p.Job
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.ToolchainDirs == nil || out.ToolchainDirs.Revision != 7 || !reflect.DeepEqual(out.ToolchainDirs.Dirs, j.ToolchainDirs.Dirs) {
		t.Fatalf("round trip = %+v", out.ToolchainDirs)
	}
	var legacy p.Job
	if err := json.Unmarshal([]byte(`{"claim":"c1"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.ToolchainDirs != nil {
		t.Fatalf("legacy payload decoded a snapshot: %+v", legacy.ToolchainDirs)
	}
}

// Issue #1198 wave 2: the Runner publishes its effective snapshot to the
// shared Runner→Team live source — the runtime root — at startup, on every
// downlink update and on every downlink clear, always by atomic rename.
// One publish path, three real publications read back whole.
func TestNodePublishToolchainDirsUpdateAndClear(t *testing.T) {
	runtime := t.TempDir()
	c := NewClient("http://127.0.0.1:1", "t", "", runtime)
	c.setRunner(Config{Runtime: runtime, ToolchainPaths: []string{"/opt/local"}})
	live := filepath.Join(runtime, team.ToolchainDirsFile)
	// The live source sits in the Runner-owned runtime root — outside any
	// member workspace, so a workspace can never forge it.
	if filepath.Dir(live) != runtime {
		t.Fatalf("live source %q is not in the runtime root", live)
	}

	// Startup: no downlink installed yet, only local declarations apply.
	c.publishToolchainDirs()
	if got := readPublishedDirs(t, live); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("startup publication = %q", got)
	}

	// A real downlink update, applied the way the heartbeat applies it: the
	// console entry lands first, the local declaration follows, and the
	// revision travels.
	c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: 3, Paths: []p.ExpectedPath{
		{Kind: p.PathKindToolchain, Index: 0, Path: "/console/jdk"},
	}})
	if got := readPublishedDirs(t, live); !reflect.DeepEqual(got, []string{"/console/jdk", "/opt/local"}) {
		t.Fatalf("publication after the downlink update = %q", got)
	}
	if rev := readPublishedRevision(t, live); rev != 3 {
		t.Fatalf("publication revision = %d, want 3", rev)
	}

	// A real downlink clear: revision 4 removes every pushed entry and the
	// publication stops offering the cleared directory.
	c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: 4, Paths: []p.ExpectedPath{}})
	if got := readPublishedDirs(t, live); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("publication after the downlink clear = %q", got)
	}

	// A lagging resend never rewrites the publication: the clear stands.
	c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: 3, Paths: []p.ExpectedPath{
		{Kind: p.PathKindToolchain, Index: 0, Path: "/console/jdk"},
	}})
	if got := readPublishedDirs(t, live); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("publication after a lagging resend = %q", got)
	}
}

// The rename publication never leaves a reader a truncated mix: every
// concurrent read sees one whole file, either the previous body or the
// next one.
func TestNodePublishToolchainDirsAtomicRead(t *testing.T) {
	runtime := t.TempDir()
	c := NewClient("http://127.0.0.1:1", "t", "", runtime)
	c.setRunner(Config{Runtime: runtime})
	live := filepath.Join(runtime, team.ToolchainDirsFile)
	c.publishToolchainDirs()
	first := readPublishedDirs(t, live)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 64; i++ {
			c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: int64(i + 1), Paths: []p.ExpectedPath{
				{Kind: p.PathKindToolchain, Index: 0, Path: fmt.Sprintf("/opt/tool-%d", i)},
			}})
		}
	}()
	stop := time.After(200 * time.Millisecond)
	for {
		select {
		case <-done:
			got := readPublishedDirs(t, live)
			if len(got) != 1 || got[0] == "" {
				t.Fatalf("final publication = %q", got)
			}
			return
		case <-stop:
			snap := readPublishedDirs(t, live)
			if len(snap) > 1 {
				t.Fatalf("a concurrent read saw a mixed publication: %q (started at %q)", snap, first)
			}
		}
	}
}

// The write side has no size cap either: an effective configuration the
// protocol considers valid — 140 pushed paths of the maximum length, far
// over any fixed byte bound — installs and publishes whole, and a later
// downlink clear publishes as cleared, so the Runner's successful
// publication is never divergent from what a Team read can accept.
func TestNodePublishToolchainDirsOversizeValidConfig(t *testing.T) {
	runtime := t.TempDir()
	c := NewClient("http://127.0.0.1:1", "t", "", runtime)
	c.setRunner(Config{Runtime: runtime, ToolchainPaths: []string{"/opt/local"}})
	live := filepath.Join(runtime, team.ToolchainDirsFile)

	var paths []p.ExpectedPath
	for i := 0; i < 140; i++ {
		paths = append(paths, tcPath(i, "/console/"+strings.Repeat("d", 480)+fmt.Sprintf("-%d", i)))
	}
	c.applyExpectedConfig(pushedConfig(1, paths...))
	if c.pathsPublishDirty.Load() {
		t.Fatal("the oversized valid configuration must publish cleanly")
	}
	got := readPublishedDirs(t, live)
	if len(got) != 141 {
		t.Fatalf("published %d directories, want the 140 pushed ones plus the local one", len(got))
	}
	for i, d := range got[:140] {
		if d != paths[i].Path {
			t.Fatalf("published entry %d = %q, want the pushed path", i, d)
		}
	}
	if b, err := os.ReadFile(live); err != nil || len(b) <= 64<<10 {
		t.Fatalf("published body = %d bytes (err %v), want a publication over 64 KiB", len(b), err)
	}

	// The downlink clear: the pushed list empties (an empty, non-nil Paths
	// list — a nil one is refused), only the local declaration keeps
	// applying, under the new revision.
	c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: 2, Paths: []p.ExpectedPath{}})
	if got := readPublishedDirs(t, live); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("published dirs after the clear = %q", got)
	}
	if rev := readPublishedRevision(t, live); rev != 2 {
		t.Fatalf("published revision after the clear = %d, want 2", rev)
	}
}

func readPublishedDirs(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snap p.ToolchainDirs
	if err := json.Unmarshal(b, &snap); err != nil {
		t.Fatal(err)
	}
	return snap.Dirs
}

func readPublishedRevision(t *testing.T, path string) int64 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snap p.ToolchainDirs
	if err := json.Unmarshal(b, &snap); err != nil {
		t.Fatal(err)
	}
	return snap.Revision
}

// The single effective boundary: an install and its publication are one
// ordered step under pathsMu, so concurrent installs can never let an
// older capture rename over a newer one — the file always holds the
// snapshot of the newest installed configuration, and a failed write is
// the only way the file lags the install (and then it is repaired).
func TestNodePublishToolchainDirsSerializedUnderInstall(t *testing.T) {
	runtime := t.TempDir()
	c := NewClient("http://127.0.0.1:1", "t", "", runtime)
	c.setRunner(Config{Runtime: runtime})
	live := filepath.Join(runtime, team.ToolchainDirsFile)

	var wg sync.WaitGroup
	for rev := int64(1); rev <= 50; rev++ {
		wg.Add(1)
		go func(rev int64) {
			defer wg.Done()
			c.applyExpectedConfig(pushedConfig(rev, tcPath(0, fmt.Sprintf("/opt/tool-%d", rev))))
		}(rev)
	}
	wg.Wait()

	if c.pathsPublishDirty.Load() {
		t.Fatal("a successful publication must clear the dirty marker")
	}
	if installed, published := c.pathsCfg.Load().Revision, readPublishedRevision(t, live); installed != published {
		t.Fatalf("published revision = %d, want the installed revision %d", published, installed)
	}
}

// A publication failure after an install keeps the previous file in place
// but must not leave it in effect indefinitely: the owned revision's
// resend — and any later beat without a downlink — republishes until the
// write succeeds, so a since-revoked directory list is repaired instead of
// silently remaining the Teams' live source.
func TestNodePublishToolchainDirsFailureRepairsOnResendAndBeat(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "absent") // no such directory: every write fails
	c := NewClient("http://127.0.0.1:1", "t", "", broken)
	c.setRunner(Config{Runtime: broken, ToolchainPaths: []string{"/opt/local"}})
	rev1 := pushedConfig(1, tcPath(0, "/console/jdk"))

	// The first install's publication fails: the marker is set, no file
	// exists at all.
	c.applyExpectedConfig(rev1)
	if !c.pathsPublishDirty.Load() {
		t.Fatal("a failed publication must mark the dirty marker")
	}
	if _, err := os.Stat(filepath.Join(broken, team.ToolchainDirsFile)); !os.IsNotExist(err) {
		t.Fatalf("a failed publication must not leave a file: %v", err)
	}

	// The environment recovers; the same revision's resend repairs the
	// publication instead of returning as a bare no-op.
	c.dir = t.TempDir()
	c.applyExpectedConfig(rev1)
	if c.pathsPublishDirty.Load() {
		t.Fatal("the owned revision's resend must repair the publication")
	}
	if rev := readPublishedRevision(t, filepath.Join(c.dir, team.ToolchainDirsFile)); rev != 1 {
		t.Fatalf("repaired publication revision = %d, want 1", rev)
	}

	// A later publication failure is repaired by the next beat without a
	// downlink, the way every ordinary heartbeat arrives.
	c.dir = broken
	c.applyExpectedConfig(pushedConfig(2, tcPath(0, "/console/gradle")))
	if !c.pathsPublishDirty.Load() {
		t.Fatal("a failed publication must mark the dirty marker again")
	}
	c.dir = t.TempDir()
	c.applyExpectedConfig(nil)
	if c.pathsPublishDirty.Load() {
		t.Fatal("a beat without a downlink must repair the publication")
	}
	if got := readPublishedDirs(t, filepath.Join(c.dir, team.ToolchainDirsFile)); !reflect.DeepEqual(got, []string{"/console/gradle", "/opt/local"}) {
		t.Fatalf("repaired publication dirs = %q", got)
	}
}
