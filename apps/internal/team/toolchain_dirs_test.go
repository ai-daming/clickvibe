package team

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The Team reads the Runner's frozen snapshot read-only: the precedence
// order the Runner froze comes back exactly, the revision travels with it,
// a caller's mutation never reaches the run's snapshot, and a job without
// a snapshot (an older Runner, or no directories at all) reads as none.
func TestTeamToolchainDirsReadOnly(t *testing.T) {
	job := p.Job{ToolchainDirs: &p.ToolchainDirs{Revision: 7, Dirs: []string{"/console/jdk/bin", "/opt/local/bin"}}}
	tm := &team{job: job}
	got := tm.toolchainDirs()
	if !reflect.DeepEqual(got, []string{"/console/jdk/bin", "/opt/local/bin"}) {
		t.Fatalf("toolchainDirs() = %q", got)
	}
	if tm.toolchainDirsRevision() != 7 {
		t.Fatalf("revision = %d, want 7", tm.toolchainDirsRevision())
	}
	got[0] = "/mutated"
	if again := tm.toolchainDirs(); again[0] != "/console/jdk/bin" {
		t.Fatalf("a caller mutation reached the snapshot: %q", again)
	}
	if job.ToolchainDirs.Dirs[0] != "/console/jdk/bin" {
		t.Fatalf("a caller mutation reached the job: %q", job.ToolchainDirs.Dirs)
	}
}

func TestTeamToolchainDirsAbsent(t *testing.T) {
	tm := &team{job: p.Job{}}
	if got := tm.toolchainDirs(); got != nil {
		t.Fatalf("toolchainDirs() = %q, want nil without a snapshot", got)
	}
	if tm.toolchainDirsRevision() != 0 {
		t.Fatalf("revision = %d, want 0 without a snapshot", tm.toolchainDirsRevision())
	}
	empty := &team{job: p.Job{ToolchainDirs: &p.ToolchainDirs{Revision: 4}}}
	if got := empty.toolchainDirs(); got != nil {
		t.Fatalf("toolchainDirs() = %q, want nil for an empty snapshot", got)
	}
	if empty.toolchainDirsRevision() != 4 {
		t.Fatalf("revision = %d, want 4", empty.toolchainDirsRevision())
	}
}

// Issue #1198 wave 2: within one active Team, every new execution reads the
// Runner's latest effective configuration through the same consumption
// entry. One team, one entry, three sequential reads against real Runner
// publications: the downlink update adds directories, the downlink clear
// removes them, and a later read never resurrects a cleared entry — not
// from the live file, not from the frozen job snapshot.
func TestTeamToolchainDirsLiveRefreshPerExecution(t *testing.T) {
	runtime := t.TempDir()
	dir := filepath.Join(runtime, "claim-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(runtime, ToolchainDirsFile)
	job := p.Job{ToolchainDirs: &p.ToolchainDirs{Revision: 5, Dirs: []string{"/console/jdk/bin"}}}
	tm := &team{job: job, dir: dir}

	// No live publication yet — the frozen job snapshot is the compatibility
	// default for a run whose Runner publishes nothing.
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/console/jdk/bin"}) {
		t.Fatalf("first execution read = %q", got)
	}

	// Real downlink update: revision 6 pushes the Gradle console entry.
	if err := os.WriteFile(live, []byte(`{"revision":6,"dirs":["/console/jdk/bin","/console/gradle/bin","/opt/local"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/console/jdk/bin", "/console/gradle/bin", "/opt/local"}) {
		t.Fatalf("read after downlink update = %q", got)
	}
	if rev := tm.toolchainDirsRevision(); rev != 6 {
		t.Fatalf("revision = %d, want 6", rev)
	}

	// Real downlink clear: revision 7 removes every pushed entry; only the
	// local declaration keeps applying. The cleared entries never come back.
	if err := os.WriteFile(live, []byte(`{"revision":7,"dirs":["/opt/local"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("read after downlink clear = %q", got)
	}

	// The live source disappears (a Runner restart that has not republished
	// yet): the applied clear stands — the frozen revision-5 job data may
	// never overwrite it.
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("read without a live file = %q", got)
	}
	if rev := tm.toolchainDirsRevision(); rev != 7 {
		t.Fatalf("revision without a live file = %d, want 7", rev)
	}

	// A malformed publication changes nothing, and a lagging revision — an
	// older Runner's stale file — never rolls the applied state back.
	if err := os.WriteFile(live, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("read after malformed publication = %q", got)
	}
	if err := os.WriteFile(live, []byte(`{"revision":6,"dirs":["/console/jdk/bin"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("read after a lagging revision = %q", got)
	}
}

// A live snapshot lists absolute directories only, bounded; a hand-planted
// or corrupt file can never smuggle in a relative path or an unbounded list.
func TestTeamToolchainDirsLiveSanitized(t *testing.T) {
	runtime := t.TempDir()
	dir := filepath.Join(runtime, "claim-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dirs := make([]string, 0, maxToolchainDirs+8)
	for i := 0; i < maxToolchainDirs+8; i++ {
		dirs = append(dirs, fmt.Sprintf("/opt/tool-%d", i))
	}
	dirs[maxToolchainDirs] = "relative/escape"
	body, err := json.Marshal(p.ToolchainDirs{Revision: 9, Dirs: dirs})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtime, ToolchainDirsFile), body, 0o600); err != nil {
		t.Fatal(err)
	}
	tm := &team{dir: dir}
	got := tm.toolchainDirs()
	if len(got) != maxToolchainDirs {
		t.Fatalf("read %d directories, want the %d cap", len(got), maxToolchainDirs)
	}
	for _, d := range got {
		if !filepath.IsAbs(d) {
			t.Fatalf("a relative entry was applied: %q", d)
		}
	}
}

// A Team whose claim directory does not sit under a readable runtime root
// (a constructed team in a test) still reads its frozen snapshot: the live
// read fails harmlessly and the seeded job data applies.
func TestTeamToolchainDirsNoRuntimeRoot(t *testing.T) {
	job := p.Job{ToolchainDirs: &p.ToolchainDirs{Revision: 3, Dirs: []string{"/opt/local"}}}
	tm := &team{job: job, dir: filepath.Join(t.TempDir(), "missing", "claim")}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("read = %q, want the seeded snapshot", got)
	}
}
