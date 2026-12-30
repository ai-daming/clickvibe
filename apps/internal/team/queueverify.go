package team

// The merge queue's mechanical re-verification. A claimed job with
// QueueVerify turns this execution into a no-model Runner job: integrate the
// exact carried candidate onto the dispatch baseline inside a private clone,
// prove the synthesis carries nothing beyond the reviewed patch, re-run
// every configured project check on the synthesized commit, and keep its
// objects in the claim-local repository for delivery.
//
// Invariants:
//   - No model runs and no approval is implied; the Server keeps gating the
//     synthesized candidate exactly like any delivered candidate.
//   - The recorded review is echoed back untouched. Rewriting its Head or
//     Base onto the synthesized commit would forge the reviewer's judgment;
//     the Server binds the synthesis through its own provenance proof.
//   - The private clone never updates source refs. The synthesized commit
//     travels to the Server in a bundle. The project branch is moved by
//     the Server alone — one compare-and-swap from the
//     expected tip after the evidence is verified. An interrupted, stale or
//     diverging job therefore leaves the reviewed candidate in place.
//   - Every configured check runs on the exact synthesized commit and the
//     checkout must still be clean afterwards: a check that tampers with
//     the tree fails the job exactly like a team round's guard.
//   - A conflict, a divergence beyond the reviewed patch (renamed paths,
//     line-level merges, deletions, directory conflicts) or a failed check
//     imports nothing and the failure cause travels back redacted and
//     one-line.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// QueueVerify executes one merge-queue re-verification job. dir is the
// claim's private runtime directory, including its local repository.
func QueueVerify(ctx context.Context, job protocol.Job, models protocol.Models, dir string, sink protocol.Sink) (protocol.Result, error) {
	if err := sandboxPreflight(); err != nil {
		return protocol.Result{}, err
	}
	if sink == nil {
		return protocol.Result{}, fmt.Errorf("queue verify: nil sink")
	}
	qv := job.Queue
	if qv == nil {
		return protocol.Result{}, fmt.Errorf("queue verify: job carries no queue directive")
	}
	if job.Base == "" || job.Head == "" || qv.Base == "" || qv.CandidateBase == "" || qv.Review.Head == "" {
		return protocol.Result{}, fmt.Errorf("queue verify: job has no candidate, baseline or candidate baseline")
	}
	if job.Base != qv.Base {
		return protocol.Result{}, fmt.Errorf("queue verify: stale dispatch baseline %s, expected %s", short(job.Base), short(qv.Base))
	}
	// The carried candidate's baseline is the reviewed baseline on the
	// first synthesis. A composite re-verification carries an earlier
	// accepted synthesis instead; its faithfulness is proven in the private
	// clone below, before anything integrates onto the dispatch baseline.
	branch := job.Branch
	if branch == "" || !strings.HasPrefix(branch, "clickvibe/") || branch == job.Project.Base || slices.Contains(job.Project.ProtectedBranches, branch) {
		return protocol.Result{}, fmt.Errorf("queue verify: refusing branch %q", branch)
	}
	t := &team{
		job: job, models: models, dir: dir, sink: sink, repo: job.LocalRepo,
		session: protocol.RunSession(job.Claim), base: job.Base, branch: branch,
		cachePath: gocache.FromContext(ctx),
		members:   map[string]*member{}, inbox: map[string][]msg{}, busy: map[string]bool{},
	}
	if t.repo == "" {
		return protocol.Result{}, errors.New("queue verify: missing Runner repository")
	}
	if t.session == "" {
		t.session = hexID(8)
	}
	t.wctx, t.cancel = context.WithCancel(ctx)
	defer t.cancel()
	defer t.releaseCacheLease()

	// The claim journal (#637, #642): queue verification attaches the same
	// production durable journal a team run attaches, so its project-check
	// evidence archives into the claim's shared original store under the
	// same system initiator, and a previous crash's open spools recover
	// here exactly as a team round's would — the per-record ledger keeps
	// every replay idempotent, so no recovery or archive is duplicated.
	attachLaunchJournal(t)

	// Work in a private clone of the project repository: no source ref is
	// touched, ever.
	wt, err := t.verifyWorktree(ctx, job.Base)
	if err != nil {
		return protocol.Result{}, err
	}
	defer func() {
		forgetClone(wt)
		_ = os.RemoveAll(wt)
		forgetTrustedClone(wt)
		forgetCLIStateSources(wt)
	}()

	// A composite re-verification carries an earlier accepted synthesis of
	// the recorded review; its faithfulness is proven first — the reviewed
	// patch must be carried unchanged onto the candidate baseline — before
	// anything integrates onto the dispatch baseline.
	if qv.Review.Base != qv.CandidateBase {
		if err := verifyPatchIdentity(ctx, wt, qv.Review.Base, qv.Review.Head, qv.CandidateBase, job.Head); err != nil {
			return protocol.Result{}, err
		}
	}

	synth, err := t.verifyIntegrate(ctx, wt, job.Head)
	if err != nil {
		return protocol.Result{}, err
	}
	// The synthesized commit materialized the merge into this copy; the
	// checks below run on its worktree, so the materialization must still
	// represent the synthesis exactly (Windows checkout fidelity, #904 C).
	if err := verifyPrivateCheckout(ctx, wt); err != nil {
		return protocol.Result{}, fmt.Errorf("queue verify: %v", err)
	}
	// The synthesis must carry exactly the reviewed patch: the tree delta
	// from the candidate baseline to the candidate must equal the delta
	// from the dispatch baseline to the synthesis. A clean git merge that
	// still diverges — renamed paths, line-level merges, deletions,
	// directory conflicts — is refused here before any check runs.
	if err := verifyPatchIdentity(ctx, wt, qv.CandidateBase, job.Head, job.Base, synth); err != nil {
		return protocol.Result{}, err
	}

	// Every configured check re-runs on the exact synthesized commit through
	// the same check phase a team round uses, and the checkout must still be
	// clean afterwards: a check that tampers with the tree fails the job
	// exactly like a team round's guard. A typed pre-start missing-tool fact
	// is preserved through the failure return so the queue report below can
	// prove it; every other failure keeps the ordinary failure path.
	if err := t.checks(ctx, wt, "queue-verify"); err != nil {
		if cm, ok := errorsAsCheckMissing(err); ok {
			if res, produced := t.queueEnvMissingResult(ctx, wt, job, synth, cm); produced {
				return res, nil
			}
		}
		return protocol.Result{}, err
	}
	// The typed classification survives wrapping (%w): a typed transient
	// exhaustion stays decidable upstream, and a permanent failure keeps
	// its real cause for the queue report.
	if err := t.verifyCandidate(ctx, wt, synth); err != nil {
		return protocol.Result{}, fmt.Errorf("queue verify: %w", err)
	}
	if t.checksDesc == "" {
		t.checksDesc = "checks: none configured"
	}

	// Keep the synthesized objects for the Runner to bundle.
	// Publishing it to the task branch is the Server's compare-and-swap.
	if err := importPrivateCommits(ctx, t.repo, wt, job.Base, synth); err != nil {
		return protocol.Result{}, fmt.Errorf("queue verify: import: %v", err)
	}
	if err := t.logf(ctx, "team", "system", "candidate", "", "imported "+synth+" for the Server's verified publish"); err != nil {
		return protocol.Result{}, err
	}

	ev := []string{
		"merge queue re-verification on " + short(job.Base),
		"synthesized " + short(synth) + " from candidate " + short(job.Head),
	}
	ev = append(ev, strings.Split(strings.TrimSpace(t.checksDesc), "\n")...)
	res := protocol.Result{
		Status: "ready", Summary: "合并队列重验通过：" + oneLine(qv.Review.Message),
		Head: synth, Review: qv.Review,
		IssueTitle: job.Issue.Title, IssueBody: job.Issue.Body,
		Evidence: strings.Join(ev, "\n"),
	}
	return res, nil
}

// verifyPatchIdentity proves the tree delta from→cand equals the tree
// delta to→synth: identical paths, modes and blob hashes on both sides.
// The raw, rename-free, full-hash diff is the safe form — rename detection
// or path collapsing could hide a synthesis that moves reviewed work onto
// paths or content the reviewer never judged.
func verifyPatchIdentity(ctx context.Context, wt, from, cand, to, synth string) error {
	old, err := privateGit(ctx, wt, "", "diff", "--no-renames", "--raw", "-z", "--no-abbrev", from, cand, "--")
	if err != nil {
		return fmt.Errorf("queue verify: candidate patch: %v", err)
	}
	new, err := privateGit(ctx, wt, "", "diff", "--no-renames", "--raw", "-z", "--no-abbrev", to, synth, "--")
	if err != nil {
		return fmt.Errorf("queue verify: synthesized patch: %v", err)
	}
	if old != new {
		return errors.New("queue verify: synthesis diverges from the reviewed patch; refusing to judge a renamed, merged or deleted state mechanically")
	}
	return nil
}

// verifyWorktree prepares a detached private clone at the baseline, exactly
// like a member worktree but without any branch reservation.
func (t *team) verifyWorktree(ctx context.Context, at string) (string, error) {
	root := filepath.Join(t.dir, "wt")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("queue verify: worktree: %v", err)
	}
	wt, err := os.MkdirTemp(root, "queue-")
	if err != nil {
		return "", fmt.Errorf("queue verify: worktree: %v", err)
	}
	if _, err := runCmd(ctx, []string{"git", "clone", "--shared", "--no-checkout", "--", t.repo, wt}, t.dir, ""); err != nil {
		_ = os.RemoveAll(wt)
		return "", fmt.Errorf("queue verify: worktree: %v", err)
	}
	if err := preparePrivateRepo(ctx, t.repo, wt, at); err != nil {
		_ = os.RemoveAll(wt)
		return "", fmt.Errorf("queue verify: worktree: %v", err)
	}
	return wt, nil
}

// verifyIntegrate merges the candidate into the baseline checkout. A
// conflict refuses the whole re-verification with the conflicted files;
// resolution is delegated to a real team round, never attempted here.
func (t *team) verifyIntegrate(ctx context.Context, wt, cand string) (string, error) {
	if _, err := privateGit(ctx, wt, "", "merge", "--no-ff", "--no-edit", cand); err != nil {
		files, _ := privateGit(ctx, wt, "", "diff", "--name-only", "--diff-filter=U")
		if strings.TrimSpace(files) != "" {
			return "", fmt.Errorf("queue verify: %w between %s and %s: %s", errConflict, short(t.base), short(cand), redactSecrets(oneLine(files)))
		}
		return "", fmt.Errorf("queue verify: merge %s: %v", short(cand), err)
	}
	out, err := privateGit(ctx, wt, "", "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("queue verify: integrate head: %v", err)
	}
	return strings.TrimSpace(out), nil
}
