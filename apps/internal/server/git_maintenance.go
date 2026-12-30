package server

// Weekly, safe Git maintenance for managed projects.
//
// The Server is the single writer of every project repository it hosts,
// so this is the only component allowed to tidy Git state. The round is
// deliberately conservative:
//
//   - It never prunes the whole repository, never touches remotes, never
//     expires objects, and never deletes a user or baseline branch. The
//     only object work is a commit-graph build with gc.auto disabled, and
//     even that is skipped while a lease is live or a Git lock file is
//     present, so unreferenced objects and shared-clone dependencies
//     stay usable.
//   - A local task branch is removed only when a closed, fully delivered
//     decision record binds the exact issue to exactly that derived
//     branch at exactly the tip the ref still carries, the record's base
//     is a real baseline commit SHA inside the protected baseline's
//     history (refs/heads/<base> for a local project,
//     refs/remotes/origin/<base> for a hosted one, never fetched), the
//     tip is an ancestor of the current baseline, and nothing else —
//     another decision record holding the branch, a symbolic ref, a
//     worktree checkout, an active lease naming that branch, a protected
//     branch — still needs it. The delete is a compare-and-swap on the
//     tip, so a branch that moved in between survives, and a refusal is
//     counted as a failure, never a success. A lease live on another
//     branch never shields a delivered branch: the branch of every live
//     lease is excluded by name and the rest of the round proceeds.
//   - A Team integrate worktree registration is removed only when the
//     registration names the Team's real scratch layout
//     (<runtime>/<48-hex claim>/integrate-<6-hex>) and ends exactly in
//     /.git, a trusted origin record binds that claim to this project
//     and its issue, the issue's decision record proves a fully
//     delivered round, the working directory is really gone (a dangling
//     symlink is not absence), the recorded HEAD is a detached commit
//     merged into the current baseline, the registration is unlocked,
//     its commondir, index and reflog carry nothing undelivered, and no
//     lease is live on the project: the removal is project-idle-only,
//     deferred with the commit-graph build while a lease is live and
//     retried on the idle follow-up. Removal goes through
//     `git worktree remove --`, which refuses anything uncertain; a
//     refusal is a counted failure. There is no blanket prune.
//   - The commit-graph build is the one project-wide mutation: it runs
//     only while no lease is live. While a lease defers it — together
//     with the project-idle-only worktree registration removal — the
//     round still reclaims delivered branches, and the scheduler re-runs the
//     project after a short backoff instead of spending the weekly
//     cycle, so a busy project is never starved of its full round. The
//     short retry runs only the projects that are due: an unrelated
//     project keeps its own weekly schedule and is not re-run early.
//   - Any uncertainty — lock contention, a moved tip, an unreadable or
//     forged record, a path outside the Team layout, a locked or live
//     worktree, a budget overrun — keeps the state and reports a
//     redacted reason category.
//
// Every Git operation runs under the project's own serialization lock,
// within a fixed per-project time budget, so maintenance can never
// interleave with a delivery or block business indefinitely.
//
// The result of every round is written atomically by this single writer
// to data_dir/storage/git.json, one top-level object keyed by project
// name; views only read it and filter to projects they may show. The
// last report of each project is also the only persistent maintenance
// state: the schedule reads it — weekly, or the short retry backoff for a
// round that a live lease deferred or a busy lock skipped — so a restart
// within the interval never re-runs a round, and consecutive failure
// counts survive restarts.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// gitRoundInterval is the maintenance cadence; the report's
	// timestamp is the authoritative "last ran" fact across restarts.
	gitRoundInterval = 7 * 24 * time.Hour
	// gitProjectBudget bounds all Git work for one project under its
	// lock, far inside the maintenance TTL, so maintenance can never
	// hold a project or delay a delivery hostage for long.
	gitProjectBudget = 10 * time.Second
	// gitDeferredRetry is the short backoff before a round that was
	// deferred by a live lease — the project-wide commit-graph build
	// waits for an idle project — is re-run, so a continuously busy
	// project never waits a whole weekly cycle for its full round.
	gitDeferredRetry = time.Hour
)

// gitClaimWorktree matches the Team's real integrate worktree layout:
// <runtime>/<48-hex claim>/integrate-<6-hex>. The claim hex is the only
// ownership key; any other path shape is unrecognized and kept.
var gitClaimWorktree = regexp.MustCompile(`^/.*/([0-9a-f]{48})/integrate-[0-9a-f]{6}$`)

// gitReportBranch is a branch name safe to echo into the report: the
// derived task-branch shape. Anything else is private and stays unnamed.
var gitReportBranch = regexp.MustCompile(`^clickvibe/[0-9a-f]{24}$`)

// gitMaintenanceReport is the per-project round result in
// data_dir/storage/git.json. The freed and reclaimable byte counts are
// null when unknown: a reference removal alone frees nothing measurable,
// because the objects stay reachable and protected.
type gitMaintenanceReport struct {
	At                  time.Time `json:"at"`
	FreedBytes          *int64    `json:"freed_bytes"`
	ReclaimableBytes    *int64    `json:"reclaimable_bytes"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	Reason              string    `json:"reason"`
	// Deferred marks a round that was incomplete for a transient reason —
	// a live lease deferred the project-wide steps, or the project or
	// repository lock was busy so the round was skipped. It keeps its
	// timestamp and reason for the report, and the scheduler re-runs the
	// project after the short gitDeferredRetry backoff instead of the
	// weekly interval, so a busy project or a busy lock never spends the
	// week. A report written before this field existed reads as not
	// deferred.
	Deferred bool `json:"deferred,omitempty"`
}

// gitReportReadLimit caps the aggregated report read: it must hold every
// managed project's round result, but it is not a content store. A larger
// file is never trusted, never parsed.
const gitReportReadLimit = 1 << 20

// gitReasonLimit bounds one report reason in bytes: the reason is a
// bounded, single-line diagnostic, never a log of every kept branch.
const gitReasonLimit = 400

// gitEvidence is the delivery fact one closed decision record proves.
type gitEvidence struct {
	issue, branch, head string
}

// gitEvidenceSet is the delivery proof a project's decision refs carry,
// indexed both ways so a worktree origin and a branch ref can each find
// the same fact, plus every branch some other live record still
// references — a spec binding, a partial marker, a lane slot, a backoff
// wait, a pending stage, or a record awaiting approval or merge that only
// carries Delivery.PR.Branch — such a branch is never a candidate.
type gitEvidenceSet struct {
	byBranch, byIssue map[string]gitEvidence
	held              map[string]bool
}

// MaintainGit runs each project's maintenance round when its own last
// report is due: a week old or missing for a complete round, or the short
// gitDeferredRetry backoff for a round a live lease deferred. Only the
// projects that are due run; the others keep their previous report. The
// report file is the persistent schedule state, so a restart never
// re-runs a recent round and never double-frees. A failing round never
// stops the loop and never blocks claims or deliveries.
func (s *Server) MaintainGit(ctx context.Context) {
	// pending holds projects whose last round could not be persisted
	// (the report write failed) with the time of that attempt: they are
	// skipped until their next due time instead of spinning the loop.
	pending := map[string]time.Time{}
	for {
		wait := s.gitRoundDelay(pending)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		ran, written := s.maintainGitDue(ctx, pending)
		for _, name := range ran {
			if written {
				delete(pending, name)
			} else {
				pending[name] = s.now()
			}
		}
		if len(ran) == 0 {
			// Nothing was due when the round ran (a clock step between
			// the wait and the scan): wait briefly instead of spinning.
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}
}

// gitRoundDue reports when one project's next round is due. A report
// written before the request carries no deferred flag and keeps the
// weekly interval; a round a live lease deferred is due after the short
// gitDeferredRetry backoff, so the deferred project-wide steps complete
// once the project is idle. A project whose last round could not be
// persisted is due by its attempt time and retried after the same short
// backoff — its round ran, only the report write failed, so the retry
// re-attempts cheaply instead of losing a weekly cycle over a failed
// write.
func gitRoundDue(report gitMaintenanceReport, ok bool, attempt time.Time) time.Time {
	if !ok && attempt.IsZero() {
		return time.Time{}
	}
	at := report.At
	interval := gitRoundInterval
	if ok && report.Deferred {
		interval = gitDeferredRetry
	}
	if attempt.After(at) {
		at = attempt
		interval = gitDeferredRetry
	}
	return at.Add(interval)
}

// gitRoundDelay returns how long to wait before the next round is due:
// the earliest due time across every managed project, never negative. A
// project without a trusted report (or without any report) is due now, so
// a missing or untrusted schedule runs the round. A deferred project does
// not mask another project's weekly schedule, and the weekly projects are
// not re-run by a deferred project's short retry: each only runs when its
// own due time arrives.
func (s *Server) gitRoundDelay(pending map[string]time.Time) time.Duration {
	names := s.Projects()
	if len(names) == 0 {
		return gitRoundInterval
	}
	reports := s.readGitReports()
	now := s.now()
	var next time.Time
	for _, name := range names {
		report, ok := reports[name]
		due := gitRoundDue(report, ok, pending[name])
		if due.IsZero() {
			return 0
		}
		if next.IsZero() || due.Before(next) {
			next = due
		}
	}
	if d := next.Sub(now); d > 0 {
		return d
	}
	return 0
}

// gitRoundSkipped reports whether a project, in the middle of a round,
// stays untouched because its own due time has not arrived. A deferred
// project waits the short backoff; every other project waits the weekly
// interval; a project whose last attempt could not be persisted is due
// by its attempt time.
func gitRoundSkipped(report gitMaintenanceReport, ok bool, attempt, now time.Time) bool {
	due := gitRoundDue(report, ok, attempt)
	return !due.IsZero() && now.Before(due)
}

// gitReportPath resolves the report file only when the storage directory
// itself is a real directory: a symlinked, missing or special storage
// directory is an untrusted path — reads and writes must never follow it
// elsewhere.
func (s *Server) gitReportPath() (string, error) {
	dir := filepath.Join(s.root, "storage")
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return "", fmt.Errorf("storage directory untrusted")
	}
	return filepath.Join(dir, "git.json"), nil
}

// readGitReports loads the previous round's report — the schedule state
// and the failure-count continuity — through one bounded, non-blocking,
// no-follow read (readRegFileLimit over O_NOFOLLOW|O_NONBLOCK, a single
// owned descriptor, regular files only, capped at gitReportReadLimit).
// A symlinked, special, oversized or corrupted report is no trusted
// state: the round runs, and the single writer replaces the file. Both
// the scheduler delay and the round read the state through this one
// mechanism only.
func (s *Server) readGitReports() map[string]gitMaintenanceReport {
	path, err := s.gitReportPath()
	if err != nil {
		return nil
	}
	data, err := readRegFileLimit(path, gitReportReadLimit)
	if err != nil {
		return nil
	}
	var all map[string]gitMaintenanceReport
	if json.Unmarshal(data, &all) != nil || len(all) == 0 {
		return nil
	}
	return all
}

// writeGitReports persists the aggregated per-project report through the
// one bounded, no-follow storage path. A failed report write must still
// surface: the report is the only persistent maintenance state, so losing
// it silently would re-run rounds and lose failure counts across
// restarts. The diagnostic is bounded and redacted; the next round
// retries the write. It reports whether the write landed.
func (s *Server) writeGitReports(reports map[string]gitMaintenanceReport) bool {
	if err := os.MkdirAll(filepath.Join(s.root, "storage"), 0o700); err != nil {
		slog.Error("git maintenance report unavailable", "err", Safe(err))
		return false
	}
	path, err := s.gitReportPath()
	if err != nil {
		// The storage directory itself is not trusted — most notably a
		// symlink — so the write is refused and nothing outside is ever
		// reached through it.
		slog.Error("git maintenance report path untrusted", "err", Safe(err))
		return false
	}
	if err := s.atomicWrite(path, reports); err != nil {
		slog.Error("git maintenance report write failed", "err", Safe(err))
		return false
	}
	return true
}

// maintainGitRound maintains every managed project and atomically writes
// the single aggregated report file.
func (s *Server) maintainGitRound(ctx context.Context) {
	prev := s.readGitReports()
	reports := map[string]gitMaintenanceReport{}
	for _, name := range s.Projects() {
		var before int
		if prev != nil {
			before = prev[name].ConsecutiveFailures
		}
		reports[name] = s.maintainGitProject(ctx, name, before)
	}
	s.writeGitReports(reports)
}

// maintainGitDue runs the round for the projects whose own due time has
// arrived and carries every other project's previous report forward
// untouched, so a deferred project's short retry never re-runs the
// expensive idle steps of an unrelated project. It returns the names that
// ran and whether the report write landed.
func (s *Server) maintainGitDue(ctx context.Context, pending map[string]time.Time) ([]string, bool) {
	prev := s.readGitReports()
	now := s.now()
	reports := map[string]gitMaintenanceReport{}
	var ran []string
	for _, name := range s.Projects() {
		report, ok := prev[name]
		if gitRoundSkipped(report, ok, pending[name], now) {
			reports[name] = report
			continue
		}
		ran = append(ran, name)
		var before int
		if ok {
			before = report.ConsecutiveFailures
		}
		reports[name] = s.maintainGitProject(ctx, name, before)
	}
	if len(ran) == 0 {
		return nil, true
	}
	return ran, s.writeGitReports(reports)
}

// baselineRef is the protected baseline ref of a project: the local
// branch for a local checkout, the already-fetched remote-tracking ref
// for a hosted one. Maintenance never fetches.
func baselineRef(pr p.Project) string {
	if pr.Kind == "github" {
		return "refs/remotes/origin/" + pr.Base
	}
	return "refs/heads/" + pr.Base
}

// repoLayout resolves the repository's real git directory and verifies
// that its object store cannot escape or be redirected before the
// commit-graph write and every later change. objects itself must be a real
// directory; objects/pack, objects/info, objects/info/commit-graphs and the
// target file objects/info/commit-graph are checked with Lstat: a symlink
// (dangling included), a wrong file type, or any state that is not provably
// absent by ENOENT is untrusted and stops the round. Only a normally
// missing optional subdirectory is allowed, because Git recreates it.
// objects itself is verified before its children: if the object store is
// not a real directory, none of its contents can be trusted.
func repoLayout(ctx context.Context, pr p.Project) (string, error) {
	gitDir, err := git(ctx, pr.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil || gitDir == "" {
		return "", err
	}
	realGitDir, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		return "", err
	}
	if untrusted(realGitDir, "objects", false, true) {
		return "", errLayout
	}
	for _, sub := range []struct {
		path     string
		optional bool
		wantDir  bool
	}{{filepath.Join("objects", "pack"), true, true},
		{filepath.Join("objects", "info"), true, true},
		{filepath.Join("objects", "info", "commit-graphs"), true, true},
		{filepath.Join("objects", "info", "commit-graph"), true, false}} {
		if untrusted(realGitDir, sub.path, sub.optional, sub.wantDir) {
			return "", errLayout
		}
	}
	return realGitDir, nil
}

// untrusted reports whether one managed layout entry must not be written
// through: Lstat only, so a symlink — a dangling one included — is a
// redirection, a wrong type is corrupted state, and any non-ENOENT error
// (an unreadable path) is as untrustworthy as a hit. A directory entry
// must be a real directory; a non-directory entry (the commit-graph target
// file) must be a regular file, so a FIFO or device is rejected.
func untrusted(root, sub string, optional, wantDir bool) bool {
	fi, err := os.Lstat(filepath.Join(root, sub))
	if err != nil {
		return !os.IsNotExist(err) || !optional
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if wantDir {
		return !fi.IsDir()
	}
	return !fi.Mode().IsRegular()
}

// gitLocksPresent reports live Git lock files in the repository: while
// one exists, no maintenance operation may touch the project. Lstat only:
// any state that is not provably absent — a lock, a symlink, an unreadable
// path — is treated as a live lock.
func gitLocksPresent(gitDir string) bool {
	for _, lock := range []string{"index.lock", "packed-refs.lock"} {
		if _, err := os.Lstat(filepath.Join(gitDir, lock)); err == nil || !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

// maintainGitProject runs the safe round for one project under its own
// serialization lock, the shared repository refresh lock, and a fixed time
// budget, so maintenance never interleaves with a delivery or baseline
// refresh and never holds a project indefinitely. The lock order matches
// every other repository caller: project lock, then repository lock.
func (s *Server) maintainGitProject(ctx context.Context, name string, before int) gitMaintenanceReport {
	pr := s.projects[name]
	lk := s.pl(name)
	if !lk.TryLock() {
		return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: before + 1,
			Reason: "project busy: maintenance skipped under the project lock", Deferred: true}
	}
	defer lk.Unlock()
	rl := s.repoLock(pr)
	if !rl.TryLock() {
		return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: before + 1,
			Reason: "repository busy: maintenance skipped under the repository refresh lock", Deferred: true}
	}
	defer rl.Unlock()

	pctx, cancel := context.WithTimeout(ctx, gitProjectBudget)
	defer cancel()

	// The live leases of this project, keyed by issue, and every branch
	// they name. A lease shields only its own branch; unrelated delivered
	// branches are reclaimed even while the project is busy. The project-
	// wide mutations — stale worktree registration removal and the
	// commit-graph build — wait for an idle project and are retried by
	// the short deferred follow-up.
	_, leaseBranches, liveLease := s.activeLeaseTargets(name)
	deferred := liveLease

	fail := func(cause string) gitMaintenanceReport {
		return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: before + 1, Reason: cause}
	}
	realGitDir, err := repoLayout(pctx, pr)
	if err != nil {
		return fail("repository layout untrusted: maintenance stopped")
	}
	if gitLocksPresent(realGitDir) {
		return fail("git lock files present: maintenance skipped")
	}
	baseTip, err := git(pctx, pr.Path, nil, "rev-parse", baselineRef(pr))
	if err != nil || baseTip == "" {
		return fail("baseline ref unreadable: maintenance stopped")
	}
	evidence, err := s.deliveredEvidence(pctx, pr, baseTip)
	if err != nil {
		return fail("decision records unreadable: maintenance stopped")
	}
	var notes []string
	wtFreed, wtNotes, wtRefused, err := s.removeStaleWorktreeRegistrations(pctx, pr, name, evidence, baseTip, realGitDir, !deferred)
	if err != nil {
		return fail("worktree registrations unreadable: maintenance stopped")
	}
	var freed int64
	if wtFreed > 0 {
		freed = wtFreed
	}
	notes = append(notes, wtNotes...)
	delNotes, delRefused, err := s.deleteDeliveredBranches(pctx, pr, evidence.byBranch, evidence.held, leaseBranches, baseTip)
	if err != nil {
		return fail("local branches unreadable: maintenance stopped")
	}
	notes = append(notes, delNotes...)
	if pctx.Err() != nil {
		// A refusal recorded before the budget expired must survive the
		// failure report: the next round and the operator need both causes.
		if wtRefused || delRefused {
			notes = append(notes, "maintenance budget exhausted: remaining work deferred")
			return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: before + 1,
				Reason: s.capReason(notes)}
		}
		return fail("maintenance budget exhausted: remaining work deferred")
	}
	if deferred {
		// The project-wide commit-graph build needs an idle project: a
		// live lease may still be using a worktree whose objects are
		// being written. The round reports the deferral as due for a
		// short-backoff re-run, never as a failure and never as a spent
		// weekly cycle.
		notes = append(notes, "active lease: project-wide mutations deferred")
		// A refusal from Git is a failure of the round even while the
		// round is deferred: the short-backoff re-run still counts it and
		// the report still carries the refusal reason, so a refused delete
		// is never reported as a clean deferral.
		rep := gitMaintenanceReport{At: s.now(), Reason: s.capReason(notes), Deferred: true}
		if wtRefused || delRefused {
			rep.ConsecutiveFailures = before + 1
		}
		return rep
	}
	if _, err := git(pctx, pr.Path, nil, "-c", "gc.auto=0", "maintenance", "run", "--task=commit-graph"); err != nil {
		// A refusal recorded earlier must not be swallowed by the idle
		// commit-graph failure: both causes reach the report.
		if wtRefused || delRefused {
			notes = append(notes, "commit-graph build failed: maintenance stopped")
			return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: before + 1,
				Reason: s.capReason(notes)}
		}
		return fail("commit-graph build failed: maintenance stopped")
	}
	// A refusal from Git is a failure of the round, never a success.
	if wtRefused || delRefused {
		return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: before + 1,
			Reason: s.capReason(notes)}
	}
	if freed == 0 {
		// Nothing measurable was freed; report unknown, never a fake zero.
		return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: 0, Reason: s.capReason(notes)}
	}
	return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: 0, FreedBytes: &freed,
		Reason: s.capReason(notes)}
}

// gitReasonCritical reports whether a keep note records an operation
// failure. Such notes are the first tier of the diagnostic payload.
func gitReasonCritical(note string) bool {
	for _, m := range []string{"refused", "unreadable", "corrupted", "untrusted",
		"unavailable", "exhausted", "stopped", "failed"} {
		if strings.Contains(note, m) {
			return true
		}
	}
	return false
}

// gitReasonImportant reports whether a keep note records a critical
// protection that is not an operation failure — a branch that moved past
// the delivered tip, live Git lock files, or a held worktree-registration
// lock (its kept-cause wordings: an index.lock or HEAD.lock present and a
// registration locked). These notes sit between the failures and the
// ordinary keeps so a flood of ordinary notes can never drown them.
func gitReasonImportant(note string) bool {
	for _, m := range []string{"branch moved", "lock files present", ".lock present", "registration locked"} {
		if strings.Contains(note, m) {
			return true
		}
	}
	return false
}

// capReason dedups the round's notes, drops any embedded newline, orders
// the joined reason as operation failures first, critical protections
// (branch moved, live Git and registration locks) next, ordinary keeps last, and caps the
// joined reason at gitReasonLimit bytes: a bounded, single-line report
// field where a large managed project's many normal keep reasons can
// never swamp the failures. Branch and registration names in notes are
// already redacted by safeBranchName and the claim-free note wording.
func (s *Server) capReason(notes []string) string {
	seen := map[string]bool{}
	var critical, important, normal []string
	for _, n := range notes {
		n = strings.ReplaceAll(n, "\r\n", " ")
		n = strings.ReplaceAll(n, "\r", " ")
		n = strings.ReplaceAll(n, "\n", " ")
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		switch {
		case gitReasonCritical(n):
			critical = append(critical, n)
		case gitReasonImportant(n):
			important = append(important, n)
		default:
			normal = append(normal, n)
		}
	}
	parts := critical
	parts = append(parts, important...)
	parts = append(parts, normal...)
	if len(parts) == 0 {
		return ""
	}
	var b strings.Builder
	for i, n := range parts {
		sep := ""
		if i > 0 {
			sep = "; "
		}
		if b.Len()+len(sep)+len(n) > gitReasonLimit {
			break
		}
		b.WriteString(sep)
		b.WriteString(n)
	}
	if b.Len() == 0 {
		// A single oversized note is truncated, never dropped silently.
		b.WriteString(parts[0][:gitReasonLimit])
	}
	return b.String()
}

// deliveredEvidence scans every decision ref and returns the fully
// delivered rounds it proves, plus every branch some other live record
// still references. A delivered round requires: the decision is closed,
// its merge is confirmed, its recorded base is a 40-hex commit inside
// the current baseline's history, its branch is exactly the branch its
// issue derives to, and nothing — pending stage, partial marker, merge
// lane, backoff wait — still holds the work. The record must sit under
// its own issue's decision ref: a record stored elsewhere or naming a
// different issue proves nothing and contributes no evidence. Corrupt
// records never contribute evidence and never authorize a removal.
func (s *Server) deliveredEvidence(ctx context.Context, pr p.Project, baseTip string) (gitEvidenceSet, error) {
	set := gitEvidenceSet{byBranch: map[string]gitEvidence{}, byIssue: map[string]gitEvidence{}, held: map[string]bool{}}
	out, err := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname) %(refname)", "refs/clickvibe/decisions/")
	if err != nil {
		return set, err
	}
	isHex := func(s string) bool { return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == "" }
	// Read every record's blob in one cat-file --batch process: the
	// close-time cleanup (#1127) runs this scan on every terminal close,
	// and hundreds of per-record Git processes would eat the cleanup
	// budget. Identical records share one blob and still belong to their
	// own ref lines.
	var lines [][]string
	var shas []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		lines = append(lines, fields)
		if !seen[fields[0]] {
			seen[fields[0]] = true
			shas = append(shas, fields[0])
		}
	}
	blobs := map[string]string{}
	if len(shas) > 0 {
		blobs, err = readBlobs(ctx, pr.Path, shas)
		if err != nil {
			return set, err
		}
	}
	for _, fields := range lines {
		content, ok := blobs[fields[0]]
		if !ok {
			return set, fmt.Errorf("decision record unreadable: %s", Safe(errors.New(fields[1])))
		}
		var d decision
		// A corrupted record is never skipped: it may be the only proof a
		// removal would rest on. The project's maintenance stops instead.
		if err := json.Unmarshal([]byte(content), &d); err != nil {
			return set, fmt.Errorf("decode decision record %s: %w", Safe(errors.New(fields[1])), err)
		}
		x := d.Delivery
		delivered := false
		// Any live record that still references a branch holds it:
		// a spec branch binding, a partial marker, a merge-lane slot,
		// a backoff wait, a pending stage, or a record awaiting approval
		// or merge that only carries Delivery.PR.Branch. A record only
		// releases its branch when it fully proves a delivered round.
		holdBranch := func(b string) {
			if b != "" {
				set.held[b] = true
			}
		}
		if d.Hold == "closed" && x != nil && x.PR.Merged && x.Pending == "" &&
			x.Issue != "" && d.Partial == "" && d.Lane == nil && d.Wait == nil &&
			x.PR.Branch != "" && x.PR.Head != "" && x.PR.Base != "" &&
			decisionRef(x.Issue) == fields[1] && branch(x.Issue) == x.PR.Branch &&
			isHex(x.PR.Base) {
			// The verified base must be a real 40-hex commit inside the
			// current baseline's history — a branch name or a foreign
			// line proves nothing.
			if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", x.PR.Base+"^{commit}", baseTip+"^{commit}"); err == nil {
				delivered = true
				ev := gitEvidence{issue: x.Issue, branch: x.PR.Branch, head: x.PR.Head}
				set.byBranch[ev.branch] = ev
				set.byIssue[ev.issue] = ev
			}
		}
		if !delivered {
			holdBranch(d.Branch)
			if x != nil {
				holdBranch(x.PR.Branch)
			}
			if d.Lane != nil {
				holdBranch(d.Lane.Branch)
			}
			if d.Wait != nil && x != nil {
				holdBranch(branch(x.Issue))
			}
			if d.Partial != "" && x != nil {
				holdBranch(branch(x.Issue))
			}
		} else if d.Branch != "" && d.Branch != x.PR.Branch {
			// A delivered record releases only the delivery PR's own branch:
			// an independent d.Branch binding — a spec binding on another
			// branch — stays live even after the delivery is confirmed.
			holdBranch(d.Branch)
		}
	}
	return set, nil
}

// gitBranchState is one candidate branch and its current tip.
type gitBranchState struct {
	ref, branch, tip string
}

// localBranches lists every local branch ref with its current tip.
func localBranches(ctx context.Context, pr p.Project) ([]gitBranchState, error) {
	out, err := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/")
	if err != nil {
		return nil, err
	}
	var branches []gitBranchState
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		branches = append(branches, gitBranchState{ref: fields[1], branch: strings.TrimPrefix(fields[1], "refs/heads/"), tip: fields[0]})
	}
	return branches, nil
}

// checkedOutBranches returns the branches any worktree has checked out;
// such a branch is never a maintenance candidate.
func checkedOutBranches(ctx context.Context, pr p.Project) (map[string]bool, error) {
	out, err := git(ctx, pr.Path, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	checkedOut := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if b, ok := strings.CutPrefix(line, "branch "); ok {
			checkedOut[strings.TrimPrefix(b, "refs/heads/")] = true
		}
	}
	return checkedOut, nil
}

// protectedBranchNames collects everything a local branch must never be
// deleted by: the project's baseline and protected branches, the default
// branch HEAD resolves to, and the target of every symbolic branch ref —
// a symbolic ref's target is as live as the ref itself.
func protectedBranchNames(ctx context.Context, pr p.Project) (map[string]bool, error) {
	protected := map[string]bool{pr.Base: true}
	for _, b := range pr.ProtectedBranches {
		protected[b] = true
	}
	if head, err := git(ctx, pr.Path, nil, "symbolic-ref", "HEAD"); err == nil {
		protected[strings.TrimPrefix(strings.TrimSpace(head), "refs/heads/")] = true
	}
	out, err := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(refname) %(symref)", "refs/heads/")
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		// Both the symbolic ref itself and the branch it resolves to are
		// as live as any real branch: deleting either damages someone's
		// checkout or alias.
		protected[strings.TrimPrefix(fields[0], "refs/heads/")] = true
		protected[strings.TrimPrefix(fields[1], "refs/heads/")] = true
	}
	return protected, nil
}

// safeBranchName only echoes the derived task-branch shape into the
// report; a private branch name stays unnamed.
func safeBranchName(name string) string {
	if gitReportBranch.MatchString(name) {
		return name
	}
	return "[unnamed branch]"
}

// deleteDeliveredBranches removes each local task branch whose tip still
// equals the delivered evidence and whose delivered commit is an ancestor
// of the current baseline, through a compare-and-swap delete that fails
// safely if the ref moved. Any mismatch — a moved tip, a protected name,
// a branch another record holds, a branch a live lease names (leased),
// a refused update — keeps the branch, reports a reason category, and
// counts a refusal as a round failure. A lease shields only the branches
// it names, so unrelated delivered history is reclaimed while the project
// stays busy.
func (s *Server) deleteDeliveredBranches(ctx context.Context, pr p.Project, delivered map[string]gitEvidence, held map[string]bool, leased map[string]bool, baseTip string) ([]string, bool, error) {
	branches, err := localBranches(ctx, pr)
	if err != nil {
		return nil, false, err
	}
	checkedOut, err := checkedOutBranches(ctx, pr)
	if err != nil {
		return nil, false, err
	}
	protected, err := protectedBranchNames(ctx, pr)
	if err != nil {
		return nil, false, err
	}
	sort.Slice(branches, func(i, j int) bool { return branches[i].branch < branches[j].branch })
	var notes []string
	var refused bool
	for _, b := range branches {
		name := safeBranchName(b.branch)
		if protected[b.branch] {
			notes = append(notes, "kept "+name+": protected branch")
			continue
		}
		if checkedOut[b.branch] {
			notes = append(notes, "kept "+name+": checked out in a worktree")
			continue
		}
		if leased[b.branch] {
			notes = append(notes, "kept "+name+": active lease")
			continue
		}
		if held[b.branch] {
			notes = append(notes, "kept "+name+": another record still references the branch")
			continue
		}
		ev, ok := delivered[b.branch]
		if !ok {
			notes = append(notes, "kept "+name+": no confirmed delivered record")
			continue
		}
		if ev.head != b.tip {
			notes = append(notes, "kept "+name+": branch moved past the delivered tip")
			continue
		}
		if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", b.tip+"^{commit}", baseTip+"^{commit}"); err != nil {
			notes = append(notes, "kept "+name+": delivered commit not on the protected baseline")
			continue
		}
		if ctx.Err() != nil {
			notes = append(notes, "kept "+name+": maintenance budget exhausted")
			continue
		}
		if _, err := git(ctx, pr.Path, nil, "update-ref", "--no-deref", "-d", b.ref, b.tip); err != nil {
			refused = true
			notes = append(notes, "kept "+name+": reference update refused")
			continue
		}
		notes = append(notes, "removed delivered branch "+name)
	}
	return notes, refused, nil
}

// dirSize measures the on-disk size of a directory tree before it is
// removed: the only honestly measurable freed bytes in a round.
func dirSize(root string) int64 {
	var total int64
	filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// activeLeaseTargets returns the issue IDs of the project's live leases
// and every task branch a live lease can be working on: the job's own
// submission branch, its prior PR branch, the issue's derived branch and
// the branch a partial-delivery rework derives from the job head. Only
// these branches are shielded by a lease; everything else the round
// proves delivered is reclaimed while the project is busy. The live
// flag reports whether the project holds any live lease at all: the
// project-wide mutations (stale worktree registration removal and the
// commit-graph build) wait for a fully idle project. An expired or
// released lease shields nothing.
func (s *Server) activeLeaseTargets(name string) (map[string]bool, map[string]bool, bool) {
	s.leases.Lock()
	defer s.leases.Unlock()
	now := s.now()
	issues := map[string]bool{}
	branches := map[string]bool{}
	live := false
	for _, l := range s.active {
		if l == nil || l.Released || !now.Before(l.Until) || l.Job.Project.Name != name {
			continue
		}
		live = true
		if id := l.Job.Issue.ID; id != "" {
			issues[id] = true
			branches[branch(id)] = true
			if l.Job.Head != "" {
				branches[branch(id+"-"+l.Job.Head)] = true
			}
		}
		if b := l.Job.Branch; b != "" {
			branches[b] = true
		}
		if p := l.Job.PriorPR.Branch; p != "" {
			branches[p] = true
		}
	}
	return issues, branches, live
}
