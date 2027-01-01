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
// whole next one) and serializes every publication under its install
// lock, and the Team applies every whole, successful read as the current
// effective state — the file is the single effective boundary. A missing,
// unreadable or malformed publication keeps the applied state as it is,
// so a cleared entry can never be resurrected from the frozen job data;
// the job snapshot seeds the state only while no live file has ever been
// read. A publication whose revision reset (a restarted Runner's local
// declaration republish, or a Server whose revision numbering restarted)
// therefore applies instead of being rejected forever.
// This wave still delivers the data connection only: the snapshot carries
// no probe results and no versions; tool enumeration, candidate selection,
// version validation, launch verification and sandbox access are
// explicitly out of scope here. AI CLI paths never appear in the snapshot.
package team

import (
	"encoding/json"
	"io"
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
// Runner's current publication. The job snapshot seeds the state exactly
// once — the compatibility default for a run whose Runner publishes
// nothing live — and afterwards every whole, successful live read is the
// applied state: the Runner is the runtime root's only writer and replaces
// the file by rename, so any file the Team reads whole is its current
// publication, not stale data. That includes a post-restart publication
// whose revision reset — a restarted Runner republishing its local
// declarations as revision 0, or a Server whose revision numbering
// restarted — and a lower revision after a publish failure's repair; the
// previous applied state keeps standing only while no readable file exists
// (a missing, unreadable or malformed publication), never as a revision
// gate that could reject the Runner's current source indefinitely.
func (t *team) refreshToolchainDirsLocked() {
	if !t.toolchainSeeded {
		t.toolchainSeeded = true
		t.toolchainRev = toolchainJobRevision(t.job)
		t.toolchainDirsLive = toolchainJobDirs(t.job)
	}
	snap := readToolchainDirsLive(filepath.Join(filepath.Dir(t.dir), ToolchainDirsFile))
	if snap == nil {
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

// readToolchainDirsLive reads one Runner publication, whole. Any failure —
// a missing file, an unreadable one, a malformed body — returns nil and
// leaves the run's applied state untouched: the Team never fabricates
// directories from a source it could not fully read, and it never applies
// a partial one. Absolute entries only are kept; a relative entry
// contributes nothing.
//
// There is deliberately no byte cap. The protocol bounds one downlink path
// (maxExpectedPathBytes), but neither the pushed list's length nor the
// Runner's local toolchain_paths declarations are bounded, so a valid
// effective configuration can produce a publication of any size; a fixed
// read-side cap would make the Runner's successful publication of such a
// configuration invisible to every Team read forever. Corruption is caught
// by the whole-body JSON validation and the whole-or-nothing application
// instead: the runtime root is Runner-owned spool space whose only writer
// is the Runner, and the file is replaced by rename.
func readToolchainDirsLive(path string) *p.ToolchainDirs {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	b, err := io.ReadAll(f)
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
		if !filepath.IsAbs(d) {
			continue
		}
		dirs = append(dirs, d)
	}
	snap.Dirs = dirs
	return &snap
}
