// Issue #1198 wave 2: the Team side of the Runner→Team development-tool
// directory contract. The Runner freezes one immutable snapshot of the
// effective development-tool directories at dispatch time — the console's
// currently pushed toolchain entries first, in pushed order, then the
// Runner's local toolchain_paths declarations, in configured order — and
// hands it over with the job (Job.ToolchainDirs). Within one active Team
// the job snapshot is only the compatibility default for a run with no
// live source (an older Runner, or a Runner that never received a pushed
// configuration): every new execution — a new Worker, a Reviewer, a formal
// check — reads the Runner's latest effective configuration through the
// same consumption entry, so a downlink update or clear that arrives
// mid-run applies to the executions after it.
//
// The live source is the Runner-published file Team.ToolchainDirsFile in
// the Runner's runtime root — the parent of this run's claim directory,
// the same Runner→Team shared boundary the run already uses for its
// team-local fallback caches. It is Runner-owned spool space outside the
// member workspace and outside the sandbox's writable set, so a workspace
// can never forge development-tool directories to gain extra sandbox
// access: the file is written only by the Runner, and the Team reads it
// as handed-over, deriving no grant and no path of its own.
//
// Publication and consumption are each atomic: the Runner replaces the
// file by rename (a reader sees either the whole previous file or the
// whole next one), and the Team gates every live read by revision — a
// missing, unreadable, malformed or strictly older live file never
// rolls the applied state back, so a cleared entry can never be
// resurrected by stale data, and a revision is applied exactly once.
// This wave still delivers the data connection only: the snapshot carries
// no probe results and no versions; tool enumeration, candidate selection,
// version validation, launch verification and sandbox access are
// explicitly out of scope here. AI CLI paths never appear in the snapshot.
package team

import (
	"encoding/json"
	"os"
	"path/filepath"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ToolchainDirsFile names the Runner-published live development-tool
// directory snapshot, written into the Runner's runtime root (the parent
// of every claim directory). Both sides derive the path from state they
// already share — the Runner from its runtime root, the Team from its
// claim directory — so no new channel or protocol travels between them.
const ToolchainDirsFile = "toolchain_dirs.json"

// maxToolchainDirs bounds one live snapshot: the Runner's own snapshot is
// bounded by its validated downlink and configuration, and the bound here
// keeps a corrupt or hand-planted file from growing the applied state.
const maxToolchainDirs = 64

// toolchainDirs returns the development-tool directories currently in
// effect, in the Runner's precedence order, or nil when none apply. Every
// call is one consumption point for one execution: it re-reads the
// Runner's live publication, applies the newest revision it carries, and
// returns the state in effect after that read. The returned slice is a
// copy: a caller may never mutate the run's applied snapshot.
func (t *team) toolchainDirs() []string {
	t.toolchainMu.Lock()
	defer t.toolchainMu.Unlock()
	t.refreshToolchainDirsLocked()
	if len(t.toolchainDirsLive) == 0 {
		return nil
	}
	out := make([]string, len(t.toolchainDirsLive))
	copy(out, t.toolchainDirsLive)
	return out
}

// toolchainDirsRevision reports the pushed-configuration revision the
// applied state was taken under; 0 means only local declarations apply.
func (t *team) toolchainDirsRevision() int64 {
	t.toolchainMu.Lock()
	defer t.toolchainMu.Unlock()
	t.refreshToolchainDirsLocked()
	return t.toolchainRev
}

// refreshToolchainDirsLocked advances the run's applied state to the
// newest revision the Runner has published. The job snapshot seeds the
// state exactly once — the compatibility default for a run whose Runner
// publishes nothing live — and afterwards only a live revision that is
// not older than the applied one may replace it: a missing or unreadable
// file (the Runner publishes nothing, or has not yet rewritten it after a
// restart) keeps the applied state as it is, so a clear already read by
// an execution is never overwritten by the frozen job data again.
func (t *team) refreshToolchainDirsLocked() {
	if !t.toolchainSeeded {
		t.toolchainSeeded = true
		t.toolchainRev = toolchainJobRevision(t.job)
		t.toolchainDirsLive = toolchainJobDirs(t.job)
	}
	snap := readToolchainDirsLive(filepath.Join(filepath.Dir(t.dir), ToolchainDirsFile))
	if snap == nil || snap.Revision < t.toolchainRev {
		return
	}
	t.toolchainRev = snap.Revision
	t.toolchainDirsLive = snap.Dirs
}

// toolchainJobDirs copies the job's frozen snapshot for seeding; nil when
// the Runner handed over none (an older Runner, or no directories at all).
func toolchainJobDirs(job p.Job) []string {
	if job.ToolchainDirs == nil || len(job.ToolchainDirs.Dirs) == 0 {
		return nil
	}
	out := make([]string, len(job.ToolchainDirs.Dirs))
	copy(out, job.ToolchainDirs.Dirs)
	return out
}

// toolchainJobRevision reports the pushed-configuration revision the job
// snapshot was frozen under; 0 means only local declarations applied.
func toolchainJobRevision(job p.Job) int64 {
	if job.ToolchainDirs == nil {
		return 0
	}
	return job.ToolchainDirs.Revision
}

// readToolchainDirsLive reads one Runner publication. Any failure — a
// missing file, an unreadable one, a malformed body — returns nil and
// leaves the run's applied state untouched: the Team never fabricates
// directories from a source it could not fully read. Absolute entries
// only are kept, bounded by maxToolchainDirs; a relative entry contributes
// nothing.
func readToolchainDirsLive(path string) *p.ToolchainDirs {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return nil
	}
	var snap p.ToolchainDirs
	if err := json.Unmarshal(b, &snap); err != nil {
		return nil
	}
	if snap.Revision < 0 {
		return nil
	}
	dirs := make([]string, 0, len(snap.Dirs))
	for _, d := range snap.Dirs {
		if len(dirs) >= maxToolchainDirs {
			break
		}
		if !filepath.IsAbs(d) {
			continue
		}
		dirs = append(dirs, d)
	}
	snap.Dirs = dirs
	return &snap
}
