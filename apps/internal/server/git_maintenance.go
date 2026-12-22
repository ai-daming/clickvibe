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
//     worktree checkout, an active lease, a protected branch — still
//     needs it. The delete is a compare-and-swap on the tip, so a branch
//     that moved in between survives, and a refusal is counted as a
//     failure, never a success.
//   - A Team integrate worktree registration is removed only when the
//     registration names the Team's real scratch layout
//     (<runtime>/<48-hex claim>/integrate-<6-hex>) and ends exactly in
//     /.git, a trusted origin record binds that claim to this project
//     and its issue, the issue's decision record proves a fully
//     delivered round, the working directory is really gone (a dangling
//     symlink is not absence), the recorded HEAD is a detached commit
//     merged into the current baseline, the registration is unlocked,
//     its commondir, index and reflog carry nothing undelivered, and no
//     lease is live. Removal goes through `git worktree remove --`,
//     which refuses anything uncertain; a refusal is a counted failure.
//     There is no blanket prune.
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
// last report is also the only persistent maintenance state: the weekly
// schedule reads it, so a restart within the week never re-runs a round,
// and consecutive failure counts survive restarts.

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

// MaintainGit runs one maintenance round only when the last report is a
// week old or missing, then weekly for the life of the Server's context.
// The report file is the persistent schedule state, so a restart never
// re-runs a recent round and never double-frees. A failing round never
// stops the loop and never blocks claims or deliveries.
func (s *Server) MaintainGit(ctx context.Context) {
	var inMemory time.Time
	for {
		wait := s.gitRoundDelay(&inMemory)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		s.maintainGitRound(ctx)
		inMemory = s.now()
	}
}

// gitRoundDelay returns how long to wait before the next round: never
// less than the gap between now and the last round actually run or last
// reported, whichever is later.
func (s *Server) gitRoundDelay(inMemory *time.Time) time.Duration {
	if !inMemory.IsZero() {
		if d := gitRoundInterval - s.now().Sub(*inMemory); d > 0 {
			return d
		}
		return 0
	}
	if last, ok := s.lastGitReport(); ok {
		if d := gitRoundInterval - s.now().Sub(last.At); d > 0 {
			return d
		}
	}
	return 0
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

// lastGitReport reads the latest round result from the shared report
// state: the newest timestamp is the "last ran" fact. Untrusted state
// means "no schedule": the round runs.
func (s *Server) lastGitReport() (gitMaintenanceReport, bool) {
	var last gitMaintenanceReport
	for _, r := range s.readGitReports() {
		if r.At.After(last.At) {
			last = r
		}
	}
	if last.At.IsZero() {
		return gitMaintenanceReport{}, false
	}
	return last, true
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
	// A failed report write must still surface: the report is the only
	// persistent maintenance state, so losing it silently would re-run
	// rounds and lose failure counts across restarts. The diagnostic is
	// bounded and redacted; the next round retries the write.
	if err := os.MkdirAll(filepath.Join(s.root, "storage"), 0o700); err != nil {
		slog.Error("git maintenance report unavailable", "err", Safe(err))
	} else if path, err := s.gitReportPath(); err != nil {
		// The storage directory itself is not trusted — most notably a
		// symlink — so the write is refused and nothing outside is ever
		// reached through it.
		slog.Error("git maintenance report path untrusted", "err", Safe(err))
	} else if err := s.atomicWrite(path, reports); err != nil {
		slog.Error("git maintenance report write failed", "err", Safe(err))
	}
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
			Reason: "project busy: maintenance skipped under the project lock"}
	}
	defer lk.Unlock()
	rl := s.repoLock(pr)
	if !rl.TryLock() {
		return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: before + 1,
			Reason: "repository busy: maintenance skipped under the repository refresh lock"}
	}
	defer rl.Unlock()

	pctx, cancel := context.WithTimeout(ctx, gitProjectBudget)
	defer cancel()

	// An active lease defers every mutation for this project, the
	// commit-graph build included: a vanished worktree could belong to
	// the lease and only reads are safe.
	deferMutations := s.hasActiveLease(name)

	fail := func(cause string) gitMaintenanceReport {
		return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: before + 1, Reason: cause}
	}
	realGitDir, err := repoLayout(pctx, pr)
	if err != nil {
		return fail("repository layout untrusted: maintenance stopped")
	}
	// A live lease short-circuits the whole round: scanning hundreds of
	// decision records only to defer every mutation would hold the
	// project's lock for nothing and delay a waiting delivery.
	if deferMutations {
		return gitMaintenanceReport{At: s.now(), ConsecutiveFailures: 0,
			Reason: "active lease: mutations deferred"}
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
	wtFreed, wtNotes, wtRefused, err := s.removeStaleWorktreeRegistrations(pctx, pr, name, evidence, baseTip, realGitDir, !deferMutations)
	if err != nil {
		return fail("worktree registrations unreadable: maintenance stopped")
	}
	var freed int64
	if wtFreed > 0 {
		freed = wtFreed
	}
	notes = append(notes, wtNotes...)
	delNotes, delRefused, err := s.deleteDeliveredBranches(pctx, pr, evidence.byBranch, evidence.held, baseTip, !deferMutations)
	if err != nil {
		return fail("local branches unreadable: maintenance stopped")
	}
	notes = append(notes, delNotes...)
	if pctx.Err() != nil {
		return fail("maintenance budget exhausted: remaining work deferred")
	}
	if _, err := git(pctx, pr.Path, nil, "-c", "gc.auto=0", "maintenance", "run", "--task=commit-graph"); err != nil {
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
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		content, err := git(ctx, pr.Path, nil, "cat-file", "blob", fields[0])
		if err != nil {
			return set, err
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
// a branch another record holds, a refused update — keeps the branch,
// reports a reason category, and counts a refusal as a round failure.
func (s *Server) deleteDeliveredBranches(ctx context.Context, pr p.Project, delivered map[string]gitEvidence, held map[string]bool, baseTip string, allow bool) ([]string, bool, error) {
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
		if !allow {
			notes = append(notes, "kept "+name+": active lease")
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

// hasActiveLease reports whether the project currently holds any live
// lease: a vanished worktree could belong to it.
func (s *Server) hasActiveLease(name string) bool {
	s.leases.Lock()
	defer s.leases.Unlock()
	for _, l := range s.active {
		if s.now().Before(l.Until) && l.Job.Project.Name == name {
			return true
		}
	}
	return false
}
