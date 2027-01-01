package team

import (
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
