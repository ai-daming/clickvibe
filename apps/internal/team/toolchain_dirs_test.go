package team

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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

	// A malformed publication changes nothing. A publication whose revision
	// reset — a restarted Runner republishing its local declarations as
	// revision 0, or a Server whose revision numbering restarted — applies
	// whole: the live file is the single effective boundary, and a revision
	// gate could otherwise reject the Runner's current source forever.
	if err := os.WriteFile(live, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("read after malformed publication = %q", got)
	}
	if err := os.WriteFile(live, []byte(`{"revision":6,"dirs":["/console/jdk/bin"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/console/jdk/bin"}) {
		t.Fatalf("read after a revision-reset publication = %q", got)
	}
	if rev := tm.toolchainDirsRevision(); rev != 6 {
		t.Fatalf("revision after a reset publication = %d, want 6", rev)
	}
	// And a frozen job snapshot never re-seeds over a live state, whatever
	// the live file now holds.
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/console/jdk/bin"}) {
		t.Fatalf("read without a live file = %q", got)
	}
}

// A live snapshot lists absolute directories only, without any silent
// truncation; a relative entry contributes nothing.
func TestTeamToolchainDirsLiveSanitized(t *testing.T) {
	runtime := t.TempDir()
	dir := filepath.Join(runtime, "claim-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(runtime, ToolchainDirsFile)

	// No cap: every absolute entry of a long but legitimate publication
	// applies, in the Runner's order.
	const many = 100
	dirs := make([]string, 0, many+1)
	for i := 0; i < many; i++ {
		dirs = append(dirs, fmt.Sprintf("/opt/tool-%d", i))
	}
	dirs = append(dirs, "relative/escape")
	body, err := json.Marshal(p.ToolchainDirs{Revision: 9, Dirs: dirs})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, body, 0o600); err != nil {
		t.Fatal(err)
	}
	tm := &team{dir: dir}
	got := tm.toolchainDirs()
	if len(got) != many {
		t.Fatalf("read %d directories, want all %d absolute ones", len(got), many)
	}
	for _, d := range got {
		if !filepath.IsAbs(d) {
			t.Fatalf("a relative entry was applied: %q", d)
		}
	}
}

// A valid publication has no size cap: the protocol bounds one downlink
// path, not the total, so an effective configuration can legitimately
// produce a body well over any fixed bound. One team, one consumption
// entry, three sequential oversized Runner publications — an update, a
// further update and a clear — each apply whole: the Runner's successful
// publication is never invisible to the Team's read, and a clear is never
// resurrected from the frozen job snapshot.
func TestTeamToolchainDirsLiveOversizeAppliesWhole(t *testing.T) {
	runtime := t.TempDir()
	dir := filepath.Join(runtime, "claim-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(runtime, ToolchainDirsFile)
	// The frozen job snapshot: the compatibility default a later clear must
	// not resurrect.
	job := p.Job{ToolchainDirs: &p.ToolchainDirs{Revision: 1, Dirs: []string{"/console/jdk/bin"}}}
	tm := &team{job: job, dir: dir}

	// A long but legitimate publication: every pushed path carries the
	// protocol's maximum length, so the body is far over the fixed bound a
	// reader might otherwise invent.
	overseaDirs := func(prefix string) []string {
		dirs := make([]string, 0, 140)
		for i := 0; i < 140; i++ {
			dirs = append(dirs, prefix+strings.Repeat("d", 480)+fmt.Sprintf("-%d", i))
		}
		return dirs
	}
	write := func(rev int64, dirs []string) {
		t.Helper()
		body, err := json.Marshal(p.ToolchainDirs{Revision: rev, Dirs: dirs})
		if err != nil {
			t.Fatal(err)
		}
		if len(dirs) > 0 && len(body) <= 64<<10 {
			t.Fatalf("fixture body is %d bytes, want a publication over 64 KiB", len(body))
		}
		if err := os.WriteFile(live, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// The oversized update applies whole, in the Runner's order.
	first := overseaDirs("/console/a/")
	write(2, first)
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, first) {
		t.Fatalf("oversized update read %d directories, want all %d", len(got), len(first))
	}
	if rev := tm.toolchainDirsRevision(); rev != 2 {
		t.Fatalf("revision = %d, want 2", rev)
	}

	// A further oversized update replaces the applied state whole.
	second := overseaDirs("/console/b/")
	write(3, second)
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, second) {
		t.Fatalf("oversized second update read %d directories, want all %d", len(got), len(second))
	}

	// The downlink clear: an empty list clears everything, and the cleared
	// entries never come back from the frozen job data.
	write(4, []string{})
	if got := tm.toolchainDirs(); got != nil {
		t.Fatalf("read after the oversized clear = %q, want none", got)
	}
	if rev := tm.toolchainDirsRevision(); rev != 4 {
		t.Fatalf("revision after the clear = %d, want 4", rev)
	}
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); got != nil {
		t.Fatalf("a missing publication resurrected cleared entries: %q", got)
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

// A restarted Runner republishes its local declarations as revision 0
// before any downlink returns. An already-running Team must apply that
// publication — the live file is the single effective boundary, not its
// own remembered revision — so the local declarations take effect instead
// of the Team rejecting the source until the next heartbeat, or forever
// when the new source's revision numbering has reset.
func TestTeamToolchainDirsRestartLocalOnlyPublication(t *testing.T) {
	runtime := t.TempDir()
	dir := filepath.Join(runtime, "claim-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(runtime, ToolchainDirsFile)
	job := p.Job{ToolchainDirs: &p.ToolchainDirs{Revision: 5, Dirs: []string{"/console/jdk/bin"}}}
	tm := &team{job: job, dir: dir}

	// Before the restart the Team had applied revision 5, either from the
	// frozen job data or from a live publication.
	if err := os.WriteFile(live, []byte(`{"revision":5,"dirs":["/console/jdk/bin"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/console/jdk/bin"}) {
		t.Fatalf("pre-restart read = %q", got)
	}

	// The restart's startup publication: only the local declarations, at
	// revision 0. It applies whole — the revoked console entry stops
	// applying at once, without waiting for the next heartbeat resend.
	if err := os.WriteFile(live, []byte(`{"revision":0,"dirs":["/opt/local"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/opt/local"}) {
		t.Fatalf("post-restart read = %q, want the local declarations only", got)
	}
	if rev := tm.toolchainDirsRevision(); rev != 0 {
		t.Fatalf("post-restart revision = %d, want 0", rev)
	}

	// The Server resends its configuration afterwards: the downlink
	// applies again, whatever revision numbering the new source uses.
	if err := os.WriteFile(live, []byte(`{"revision":1,"dirs":["/console/jdk/bin","/opt/local"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tm.toolchainDirs(); !reflect.DeepEqual(got, []string{"/console/jdk/bin", "/opt/local"}) {
		t.Fatalf("read after the resend = %q", got)
	}
}
