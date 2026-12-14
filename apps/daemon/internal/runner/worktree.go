package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// ErrNoChanges is returned by Commit when the workspace has no changes
// relative to its original base.
var ErrNoChanges = errors.New("runner: no changes relative to base")

var (
	safeNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	subtaskRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// Worktrees manages per-repo bare caches and isolated task worktrees.
type Worktrees struct {
	// Root is the work root; caches live at <Root>/<owner>__<name>/repo.git.
	Root string
	// StateDir enables lifecycle cleanup of managed agent temporary directories.
	StateDir string
	// Env supplies per-repo environment (e.g. GH_CONFIG_DIR) for git/gh runs.
	Env   func(config.Repo) []string
	Proxy config.Proxy

	// resolveURL is an unexported test hook overriding the clone URL.
	resolveURL func(config.Repo) string

	// fetchRetryDelays overrides the fetchBaseRef backoffs; tests point it at
	// fast delays so the retry path is exercised without slowing the suite.
	// Nil keeps the production defaults.
	fetchRetryDelays *[2]time.Duration

	// fetchAttemptTimeout overrides the per-attempt fetch deadline in tests.
	// Production keeps no fixed per-attempt cutoff on the bulk base fetch.
	fetchAttemptTimeout time.Duration

	// transportStall overrides the sustained lack of progress Git's HTTP
	// transport tolerates before aborting a stalled transfer on its own
	// (gitexec.TransportStallEnv). Zero uses gitexec.DefaultTransportStall.
	transportStall time.Duration
}

// Workspace identifies one task worktree.
type Workspace struct {
	Dir     string
	Branch  string // empty for detached subtask worktrees
	BaseSHA string // merge base against the repo default branch
}

// WorkerRoot is outside Git and stays at the same path across Lead resumes.
func (ws Workspace) WorkerRoot() string {
	return filepath.Join(filepath.Dir(ws.Dir), ".cv-worker", filepath.Base(ws.Dir))
}

func repoOwner(r config.Repo) string {
	owner, _, _ := strings.Cut(r.Repo, "/")
	return strings.ToLower(owner)
}
func repoName(r config.Repo) string {
	_, name, _ := strings.Cut(r.Repo, "/")
	return strings.ToLower(name)
}

func repoKey(owner, name string) string { return owner + "__" + name }

func sanitize(s, what string) (string, error) {
	if !safeNameRe.MatchString(s) || s == "." || s == ".." || strings.ContainsAny(s, "/\\") {
		return "", fmt.Errorf("runner: invalid %s %q", what, s)
	}
	return s, nil
}

func (w *Worktrees) root() (string, error) {
	if w.Root == "" {
		return "", errors.New("runner: Worktrees.Root is empty")
	}
	root, err := filepath.Abs(w.Root)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("runner: create work root: %w", err)
	}
	return filepath.EvalSymlinks(root)
}

func (w *Worktrees) cloneURL(repo config.Repo) string {
	if w.resolveURL != nil {
		return w.resolveURL(repo)
	}
	// A queue-configured remote determines the clone URL for its opt-in
	// repo; the test override above still wins.
	if q := repo.GitMergeQueue; q != nil && strings.TrimSpace(q.Remote) != "" {
		return q.Remote
	}
	return fmt.Sprintf("https://github.com/%s/%s.git", repoOwner(repo), repoName(repo))
}

func (w *Worktrees) cacheDir(root, owner, name string) string {
	return filepath.Join(root, repoKey(owner, name), "repo.git")
}

func worktreesDir(cache string) string { return filepath.Join(filepath.Dir(cache), "worktrees") }

// operationEnv uses per-repo credentials when available and clears Git
// overrides before setting the environment shared by Git invocations.
func (w *Worktrees) operationEnv(repo *config.Repo) []string {
	base := os.Environ()
	if w.Env != nil && repo != nil {
		base = w.Env(*repo)
	}
	env := make([]string, 0, len(base)+3)
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "GIT_CONFIG_") || strings.HasPrefix(key, "GIT_TRACE") {
			continue
		}
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_TERMINAL_PROMPT", "GIT_ASKPASS",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE":
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C")
	return w.Proxy.ApplyEnv(env)
}

type gitResult struct {
	stdout         string
	detail         string // bounded redacted local summary of the invocation's stderr
	transientFetch bool   // pre-summary classification on the same proxy-sanitized input as before
	code           int
	Capture        github.ProcessCapture // Exported so fmt can use its Formatter.
	mode           string
	attempt        int
}

// gitExitError keeps the local summary separate from the audit evidence.
type gitExitError struct {
	command string
	mode    string
	attempt int
	code    int
	capture github.ProcessCapture
	detail  string
}

func (e gitExitError) Error() string {
	return fmt.Sprintf("git %s: exit %d: %s", e.command, e.code, e.detail)
}

// Format pins every verb to the bounded redacted Error text.
func (e gitExitError) Format(s fmt.State, verb rune) {
	fmt.Fprintf(s, fmt.FormatString(s, verb), e.Error())
}

func (e gitExitError) Mode() string          { return e.mode }
func (e gitExitError) Attempt() int          { return e.attempt }
func (e gitExitError) StderrState() string   { return e.capture.State() }
func (e gitExitError) ExitCode() (int, bool) { return e.code, true }
func (e gitExitError) Cancelled() error      { return nil }

func (e gitExitError) Stderr() (string, bool) { return e.capture.Source() }

// FailureClass reports the external-failure class the captured stderr
// proves. Only a real exit with a complete capture holds evidence; a
// signal-ended process or a truncated capture proves nothing, so waiting
// never masks an uncertain failure.
func (e gitExitError) FailureClass() (gitexec.FailureClass, bool) {
	if e.code <= 0 {
		return gitexec.FailureDeterministic, false
	}
	source, complete := e.Stderr()
	if !complete {
		return gitexec.FailureDeterministic, false
	}
	return gitexec.ClassifyEvidence(source), true
}

// PersistLabel identifies the Git subcommand and exit without stderr text.
func (e gitExitError) PersistLabel() string {
	command, _, _ := strings.Cut(e.command, " ")
	return fmt.Sprintf("git %s attempt=%d exit=%d stderr=%s",
		command, e.attempt, e.code, e.capture.Token())
}

var _ github.Diagnostic = (*gitExitError)(nil)

func (res gitResult) exitError(command string) error {
	detail := res.detail
	if detail == "" {
		detail = "no diagnostic on stderr"
	}
	return &gitExitError{
		command: command, mode: res.mode, attempt: res.attempt,
		code: res.code, capture: res.Capture, detail: detail,
	}
}

// gitCommandTimeout covers every worktree Git command, including a remote
// fetch or push. A slow but healthy route answers in tens of seconds, so one
// attempt keeps two minutes instead of cutting off a request about to succeed.
const gitCommandTimeout = 2 * time.Minute

func (w *Worktrees) gitRun(ctx context.Context, repo *config.Repo, dir string, args ...string) (gitResult, error) {
	ctx, cancel := context.WithTimeout(ctx, gitCommandTimeout)
	defer cancel()
	return w.runGit(ctx, repo, dir, args...)
}

func (w *Worktrees) runGit(ctx context.Context, repo *config.Repo, dir string, args ...string) (gitResult, error) {
	var stdout bytes.Buffer
	var stderr github.StderrCapture
	prefix := []string{"-c", "core.hooksPath=/dev/null", "-c", "credential.helper=",
		"-c", "credential.https://github.com.helper=!gh auth git-credential"}
	cmd := gitexec.Command(ctx, append(prefix, args...)...)
	cmd.Dir = dir
	env := w.operationEnv(repo)
	if len(args) > 0 && gitexec.IsRemoteVerb(args[0]) {
		// The shared transport stall: a transfer that stops moving aborts
		// itself with concrete waitable evidence instead of running to a
		// fixed cutoff. Local verbs ignore the configuration.
		env = append(env, gitexec.TransportStallEnv(w.stall())...)
	}
	cmd.Env = env
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		// A remote command a deadline ended resolves by waiting, so its
		// failure carries the waitable class; cancellation keeps the bare
		// context error, and no error text changes.
		if len(args) > 0 && gitexec.IsRemoteVerb(args[0]) {
			return gitResult{}, gitexec.WaitableDeadline(ctx.Err())
		}
		return gitResult{}, ctx.Err()
	}
	res := gitResult{
		stdout:  strings.TrimSpace(stdout.String()),
		mode:    github.ModeSingle,
		attempt: 1,
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			res.code = ee.ExitCode()
			res.Capture = stderr.Capture(res.code < 0)
			raw := stderr.Output()
			res.detail = summarizeExecutionError(github.RedactDiagnostic(raw))
			if len(args) > 0 && args[0] == "fetch" {
				res.transientFetch = gitexec.IsTransientReadFailure(github.RedactDiagnostic(w.Proxy.RedactURLCredentials(raw)))
			}
			return res, nil
		}
		return res, fmt.Errorf("git %s: %w", args[0], err)
	}
	return res, nil
}

// stall returns the sustained lack of progress one Git transfer tolerates.
func (w *Worktrees) stall() time.Duration {
	if w.transportStall > 0 {
		return w.transportStall
	}
	return gitexec.DefaultTransportStall
}

func (w *Worktrees) git(ctx context.Context, repo *config.Repo, dir string, args ...string) (string, error) {
	res, err := w.gitRun(ctx, repo, dir, args...)
	if err != nil {
		return "", err
	}
	if res.code != 0 {
		return "", res.exitError(strings.Join(args, " "))
	}
	return res.stdout, nil
}

// lockRepo serializes cache init/fetch per repo across goroutines and processes.
func lockRepo(ctx context.Context, lockPath string) (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("runner: open repo lock: %w", err)
	}
	if err := waitRepoLock(ctx, f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func waitRepoLock(ctx context.Context, f *os.File) error {
	for {
		err := sysproc.TryLock(f)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sysproc.ErrLockBusy) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (w *Worktrees) ensureCache(ctx context.Context, repo *config.Repo, cache, url string) error {
	if _, err := os.Stat(filepath.Join(cache, "HEAD")); err == nil {
		got, err := w.git(ctx, repo, cache, "config", "--get", "remote.origin.url")
		if err != nil {
			return err
		}
		if got != url {
			// Fail closed on owner__repo delimiter collisions.
			return fmt.Errorf("runner: cache origin mismatch (%s)", filepath.Base(filepath.Dir(cache)))
		}
		return nil
	}
	if _, err := os.Lstat(cache); !os.IsNotExist(err) {
		return fmt.Errorf("runner: existing cache is not a Git repository")
	}
	parent := filepath.Dir(cache)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("runner: create cache parent: %w", err)
	}
	tmp, err := os.MkdirTemp(parent, "clone-")
	if err != nil {
		return fmt.Errorf("runner: mktemp clone dir: %w", err)
	}
	defer os.RemoveAll(tmp)

	if _, err := w.git(ctx, repo, tmp, "init", "--bare"); err != nil {
		return err
	}
	if _, err := w.git(ctx, repo, tmp, "remote", "add", "origin", url); err != nil {
		return err
	}
	if err := os.Rename(tmp, cache); err != nil {
		return fmt.Errorf("runner: finalize cache: %w", err)
	}
	return nil
}

func refExists(ctx context.Context, w *Worktrees, repo *config.Repo, dir, ref string) bool {
	_, err := w.git(ctx, repo, dir, "rev-parse", "--verify", "--quiet", ref)
	return err == nil
}

// OpenInspectionCache resolves the per-repo bare inspection cache for the
// merge queue's Git layer. It validates the canonical owner/name shape and
// the exact requested remote (initializing the bare cache if missing), then
// releases the per-repo lock before returning so the caller's fetches run
// outside it. No network access happens here; priming only occurs later in
// the Git layer.
func (w *Worktrees) OpenInspectionCache(ctx context.Context, repoName, remote string) (string, error) {
	if strings.TrimSpace(remote) == "" || strings.ContainsAny(remote, "\n\r") ||
		remote != strings.TrimSpace(remote) || strings.HasPrefix(remote, "-") {
		return "", errors.New("runner: inspection cache requires a bounded remote URL")
	}
	owner, name, ok := strings.Cut(repoName, "/")
	if !ok {
		return "", errors.New("runner: inspection cache requires the canonical owner/name repo")
	}
	owner, err := sanitize(strings.ToLower(owner), "owner")
	if err != nil {
		return "", err
	}
	name, err = sanitize(strings.ToLower(name), "repo")
	if err != nil {
		return "", err
	}
	root, err := w.root()
	if err != nil {
		return "", err
	}
	cache := w.cacheDir(root, owner, name)
	if err := os.MkdirAll(filepath.Dir(cache), 0o700); err != nil {
		return "", err
	}
	// Identity-only repo scope for the local origin/init checks below.
	rp := config.Repo{Repo: owner + "/" + name}
	gate, err := lockRepo(ctx, filepath.Join(root, repoKey(owner, name), "cache.lock"))
	if err != nil {
		return "", err
	}
	defer gate.Close()
	if err := w.ensureCache(ctx, &rp, cache, remote); err != nil {
		return "", err
	}
	// Proof input: never trust a non-bare or shallow folder here. The
	// combined rev-parse flags yield one status line per flag.
	out, err := w.git(ctx, &rp, cache, "rev-parse", "--is-bare-repository", "--is-shallow-repository")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", fmt.Errorf("runner: inspection cache status check: %w", ctxErr)
		}
		return "", fmt.Errorf("runner: inspection cache status check: %w", err)
	}
	flags := strings.Split(strings.TrimSpace(out), "\n")
	if len(flags) != 2 || flags[0] != "true" || flags[1] != "false" {
		return "", errors.New("runner: inspection cache must be a bare, non-shallow repository")
	}
	return cache, nil
}

// taskDeliveryRound reports the delivery round a task is in. The round
// comes from the task's delivery history — one finished partial round per
// entry, so the current round is len(history)+1 and a task without history
// runs its first round.
func taskDeliveryRound(task *store.Task) int {
	if task == nil || len(task.DeliveryHistory) == 0 {
		return 1
	}
	return len(task.DeliveryHistory) + 1
}

// taskLeafPattern matches a managed task worktree leaf: issue-<n> for the
// first round, issue-<n>-r<k> with k >= 2 for a continued round. A suffix
// that names no real round (issue-<n>-r0, -r01, -r1, -rx) and trailing
// components stay invalid, so a foreign directory can never pass as a
// managed checkout.
var taskLeafPattern = regexp.MustCompile(`^issue-([1-9][0-9]*)(?:-r([2-9]|[1-9][0-9]+))?$`)

// parseTaskWorktreeLeaf splits a managed task worktree leaf into its issue
// number and delivery round (1 without a round suffix). ok is false for
// anything the leaf of a task worktree cannot be named.
func parseTaskWorktreeLeaf(leaf string) (number, round int, ok bool) {
	match := taskLeafPattern.FindStringSubmatch(leaf)
	if match == nil {
		return 0, 0, false
	}
	number, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, 0, false
	}
	round = 1
	if match[2] != "" {
		parsed, err := strconv.Atoi(match[2])
		if err != nil {
			return 0, 0, false
		}
		round = parsed
	}
	return number, round, true
}

// taskBranchName is the Git branch of an issue's task in the given delivery
// round. Round 1 keeps the historical branch name byte-for-byte; a later
// round suffixes the round, so every round owns a distinct head and a
// merged partial delivery's branch is never reused or reset.
func taskBranchName(number, round int) string {
	if round <= 1 {
		return fmt.Sprintf("clickvibe/issue-%d", number)
	}
	return fmt.Sprintf("clickvibe/issue-%d-r%d", number, round)
}

// taskWorktreeLeaf is the managed worktree leaf of an issue's task in the
// given delivery round, matching taskBranchName.
func taskWorktreeLeaf(number, round int) string {
	if round <= 1 {
		return fmt.Sprintf("issue-%d", number)
	}
	return fmt.Sprintf("issue-%d-r%d", number, round)
}

// isIssueTaskWorktreeLeaf reports whether a worktree leaf is the task
// checkout of the issue in any round: issue-<n> or issue-<n>-r<k> (k >= 2).
func isIssueTaskWorktreeLeaf(leaf string, number int) bool {
	parsed, _, ok := parseTaskWorktreeLeaf(leaf)
	return ok && parsed == number
}

// Prepare ensures the bare cache, fetches, and materializes the isolated
// worktree and task branch for the given issue in its delivery round.
func (w *Worktrees) Prepare(ctx context.Context, repo config.Repo, number, round int) (Workspace, error) {
	owner, err := sanitize(repoOwner(repo), "owner")
	if err != nil {
		return Workspace{}, err
	}
	name, err := sanitize(repoName(repo), "repo")
	if err != nil {
		return Workspace{}, err
	}
	if number <= 0 {
		return Workspace{}, fmt.Errorf("runner: invalid issue number %d", number)
	}
	if round < 1 {
		return Workspace{}, fmt.Errorf("runner: invalid delivery round %d", round)
	}
	root, err := w.root()
	if err != nil {
		return Workspace{}, err
	}
	cache := w.cacheDir(root, owner, name)
	lockPath := filepath.Join(root, repoKey(owner, name), "cache.lock")
	rp := repo

	if err := os.MkdirAll(filepath.Dir(cache), 0o700); err != nil {
		return Workspace{}, err
	}
	gate, err := lockRepo(ctx, lockPath)
	if err != nil {
		return Workspace{}, err
	}
	defer gate.Close()

	url := w.cloneURL(repo)
	if url == "" {
		return Workspace{}, errors.New("runner: repo has no clone URL")
	}
	if err := w.ensureCache(ctx, &rp, cache, url); err != nil {
		return Workspace{}, err
	}
	defaultSHA, err := w.fetchBaseRef(ctx, &rp, cache)
	if err != nil {
		return Workspace{}, err
	}

	branch := taskBranchName(number, round)
	wtDir := filepath.Join(worktreesDir(cache), taskWorktreeLeaf(number, round))

	if _, err := os.Stat(wtDir); err == nil {
		// Existing worktree: validate identity, never reset. Round 1 reuses
		// the retained worktree of earlier runs; a later round can only ever
		// find its own round's leaf here, because every round names its
		// worktree and branch afresh — an earlier round's retained worktree
		// and branch are never reused or reset, and a later round's first
		// preparation always creates its worktree from the fetched base tip.
		got, err := w.git(ctx, &rp, wtDir, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return Workspace{}, fmt.Errorf("runner: inspect worktree: %w", err)
		}
		if got != branch {
			return Workspace{}, fmt.Errorf("runner: worktree branch identity mismatch: %q != %q", got, branch)
		}
		common, err := w.git(ctx, &rp, wtDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Workspace{}, err
		}
		if err != nil || filepath.Clean(common) != filepath.Clean(cache) {
			return Workspace{}, fmt.Errorf("runner: worktree does not belong to cache %s", cache)
		}
	} else {
		if err := os.MkdirAll(worktreesDir(cache), 0o755); err != nil {
			return Workspace{}, err
		}
		if refExists(ctx, w, &rp, cache, "refs/heads/"+branch) {
			// Retained branch: reuse, do not reset.
			if _, err := w.git(ctx, &rp, cache, "worktree", "add", wtDir, branch); err != nil {
				return Workspace{}, fmt.Errorf("runner: attach worktree to existing branch: %w", err)
			}
		} else {
			if _, err := w.git(ctx, &rp, cache, "worktree", "add", "-b", branch, wtDir, defaultSHA); err != nil {
				return Workspace{}, fmt.Errorf("runner: create worktree: %w", err)
			}
		}
	}

	base, err := w.git(ctx, &rp, wtDir, "merge-base", "HEAD", defaultSHA)
	if err != nil {
		return Workspace{}, fmt.Errorf("runner: compute merge base: %w", err)
	}
	return Workspace{Dir: wtDir, Branch: branch, BaseSHA: base}, nil
}

// baseFetchBudget is the bulk base fetch's phase bound. The value keeps the
// legacy ladder's room (three two-minute attempts plus the default backoff
// and the pipe wait), which the attempt-timeout test hook still exercises;
// production attempts end by the transport stall or the budget itself.
const baseFetchBudget = 3*gitCommandTimeout + 10*time.Second

// fetchBaseRef fetches the exact branch into the cache's FETCH_HEAD, then
// refreshes the tracking ref shared by the managed worktrees. The caller
// holds the per-repo cache lock across both operations. Only the remote
// fetch retries transient Git exits and per-attempt timeouts.
func (w *Worktrees) fetchBaseRef(ctx context.Context, repo *config.Repo, cache string) (string, error) {
	baseRef := "refs/heads/" + repo.BaseBranch
	if _, err := w.git(ctx, repo, cache, "check-ref-format", baseRef); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", fmt.Errorf("runner: invalid base branch")
	}
	// An empty refmap suppresses configured tracking updates. Disable pruning
	// and submodule recursion so repository config cannot broaden this fetch.
	fetchArgs := []string{"fetch", "--no-tags", "--no-prune", "--no-prune-tags",
		"--no-recurse-submodules", "--refmap=", "origin", baseRef}
	var delays []time.Duration
	if w.fetchRetryDelays != nil {
		delays = w.fetchRetryDelays[:]
	}
	// The bulk base fetch carries no fixed per-attempt cutoff: the shared
	// transport stall (command env) ends a transfer that has stopped moving
	// with concrete waitable evidence, and a transfer that keeps moving runs
	// within the phase budget, so the same point is never cut twice. A hang
	// the transport cannot observe — a blackhole connect, a non-HTTP
	// transport — runs to the phase budget once and fails waitable; the
	// bounded retry happens only on a later attempt with a fresh budget.
	// Tests point fetchAttemptTimeout at a cutoff to exercise the ladder
	// against such hangs in milliseconds.
	attemptTimeout := w.fetchAttemptTimeout
	fetchCtx, stopFetch := context.WithTimeout(ctx, baseFetchBudget)
	err := gitexec.RetryReadWithAttemptTimeout(fetchCtx, attemptTimeout, delays, func(attemptCtx context.Context, attempt int) (bool, error) {
		res, err := w.runGit(attemptCtx, repo, cache, fetchArgs...)
		res.mode, res.attempt = github.ModeRead, attempt
		if err == nil && res.code == 0 {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("runner: fetch base branch: %w", err)
		}
		return res.transientFetch, fmt.Errorf("runner: fetch base branch: %w", res.exitError("fetch"))
	})
	budgetExhausted := fetchCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
	stopFetch()
	if err != nil {
		if budgetExhausted && errors.Is(err, context.DeadlineExceeded) {
			// A fetch whose whole budget ran out resolves by waiting, so the
			// exhausted-budget error carries the waitable class.
			return "", gitexec.WaitableDeadline(fmt.Errorf("runner: fetch base branch: total budget %s exhausted: %w", baseFetchBudget, context.DeadlineExceeded))
		}
		return "", err
	}
	sha, err := w.resolveFetchSnapshot(ctx, repo, cache)
	if err != nil {
		return "", err
	}
	if err := w.refreshBaseTrackingRef(ctx, repo, cache, sha); err != nil {
		return "", err
	}
	return sha, nil
}

// refreshBaseTrackingRef runs after a successful exact fetch. Git cannot hold
// both a ref and its strict ancestor or descendant, so those historical
// tracking refs are stale for this branch namespace. Remove them before
// publishing the snapshot for linked worktrees.
func (w *Worktrees) refreshBaseTrackingRef(ctx context.Context, repo *config.Repo, cache, sha string) error {
	const originRefs = "refs/remotes/origin/"
	tracking := originRefs + repo.BaseBranch
	family, _, _ := strings.Cut(repo.BaseBranch, "/")
	run := func(args ...string) (string, error) {
		res, err := w.gitRun(ctx, repo, cache, args...)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err == nil && res.code != 0 {
			// Keep ref names out of the diagnostic command label.
			err = res.exitError(args[0])
		}
		if err != nil {
			return "", fmt.Errorf("runner: fetch base branch: refresh tracking ref: %w", err)
		}
		return res.stdout, nil
	}
	refs, err := run("for-each-ref", "--format=%(refname) %(objectname) %(symref)", originRefs+family)
	if err != nil {
		return err
	}
	for line := range strings.Lines(refs) {
		fields := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 3)
		if len(fields) < 2 {
			return errors.New("runner: fetch base branch: refresh tracking ref: invalid tracking ref listing")
		}
		ref := fields[0]
		if !strings.HasPrefix(ref, tracking+"/") && !strings.HasPrefix(tracking, ref+"/") {
			continue
		}
		if len(fields) == 3 && fields[2] != "" {
			return errors.New("runner: fetch base branch: refresh tracking ref: conflicting symbolic tracking ref")
		}
		if _, err := run("update-ref", "--no-deref", "-d", ref, fields[1]); err != nil {
			return err
		}
	}
	_, err = run("update-ref", "--no-deref", tracking, sha)
	return err
}

// resolveFetchSnapshot returns the commit captured by the most recent fetch
// in the bare cache. The refspec only ever requests the configured base, so
// FETCH_HEAD's first (and only) entry is exactly that base's fetched tip;
// rev-parse resolves the first entry. It deliberately ignores the shared
// tracking ref, which a foreign fetch may have moved meanwhile.
func (w *Worktrees) resolveFetchSnapshot(ctx context.Context, repo *config.Repo, cache string) (string, error) {
	sha, err := w.git(ctx, repo, cache, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("runner: resolve base branch: %w", err)
	}
	return sha, nil
}

// FetchBase fetches only the configured base branch into the repo cache and
// returns the exact fetched commit SHA. The workspace must belong to this
// repo's managed worktrees. The per-repo cache lock serializes with Prepare
// and other FetchBase calls sharing the bare cache, and the returned SHA is
// exactly the tip this call fetched. Credential handling, ambient Git env
// stripping, timeouts and cancellation follow the existing operation rules.
func (w *Worktrees) FetchBase(ctx context.Context, repo config.Repo, ws Workspace) (string, error) {
	if err := w.validateWorkspace(ctx, &repo, ws); err != nil {
		return "", err
	}
	return w.fetchTarget(ctx, repo)
}

func (w *Worktrees) fetchTarget(ctx context.Context, repo config.Repo) (string, error) {
	owner, err := sanitize(repoOwner(repo), "owner")
	if err != nil {
		return "", err
	}
	name, err := sanitize(repoName(repo), "repo")
	if err != nil {
		return "", err
	}
	root, err := w.root()
	if err != nil {
		return "", err
	}
	cache := w.cacheDir(root, owner, name)
	if err := os.MkdirAll(filepath.Dir(cache), 0o700); err != nil {
		return "", err
	}
	gate, err := lockRepo(ctx, filepath.Join(root, repoKey(owner, name), "cache.lock"))
	if err != nil {
		return "", err
	}
	defer gate.Close()

	rp := repo
	url := w.cloneURL(repo)
	if url == "" {
		return "", errors.New("runner: repo has no clone URL")
	}
	if err := w.ensureCache(ctx, &rp, cache, url); err != nil {
		return "", err
	}
	return w.fetchBaseRef(ctx, &rp, cache)
}

// ContainsBase reports whether the workspace HEAD already contains the given
// frozen base SHA. A merge-base exit status of 1 means "not an ancestor" and
// is reported as (false, nil); any other failure is an error. The base must
// be an exact commit SHA, never a mutable ref name, so the check can never
// silently follow a ref that moved after the SHA was frozen.
func (w *Worktrees) ContainsBase(ctx context.Context, ws Workspace, baseSHA string) (bool, error) {
	if err := w.validateWorkspace(ctx, nil, ws); err != nil {
		return false, err
	}
	if baseSHA == "" {
		return false, errors.New("runner: base must be an exact frozen commit SHA")
	}
	resolved, err := w.git(ctx, nil, ws.Dir, "rev-parse", "--verify", "--end-of-options", baseSHA+"^{commit}")
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	if err != nil || resolved != baseSHA {
		return false, errors.New("runner: base must be an exact frozen commit SHA")
	}
	res, err := w.gitRun(ctx, nil, ws.Dir, "merge-base", "--is-ancestor", baseSHA, "HEAD")
	if err != nil {
		return false, err
	}
	switch res.code {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		return false, res.exitError("merge-base --is-ancestor")
	}
}

// PrepareReview checks out the exact candidate in a temporary detached worktree.
func (w *Worktrees) PrepareReview(ctx context.Context, task Workspace, head string) (Workspace, error) {
	if task.Branch == "" {
		return Workspace{}, errors.New("runner: review requires a task branch")
	}
	if err := w.validateWorkspace(ctx, nil, task); err != nil {
		return Workspace{}, err
	}
	resolved, err := w.git(ctx, nil, task.Dir, "rev-parse", "--verify", "--end-of-options", head+"^{commit}")
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return Workspace{}, err
	}
	if err != nil || resolved != head {
		return Workspace{}, errors.New("runner: review requires an exact candidate SHA")
	}
	root := filepath.Join(filepath.Dir(task.Dir), ".reviews")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return Workspace{}, err
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return Workspace{}, errors.New("runner: review root must be a real directory")
	}
	dir, err := os.MkdirTemp(root, filepath.Base(task.Dir)+"-")
	if err != nil {
		return Workspace{}, err
	}
	ws := Workspace{Dir: dir, BaseSHA: task.BaseSHA}
	if _, err := w.git(ctx, nil, task.Dir, "worktree", "add", "--detach", dir, head); err != nil {
		// Git normally rolls back failed worktree creation. A cancelled
		// process may have left the checkout or its registration behind.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		removeErr := os.RemoveAll(dir)
		_, pruneErr := w.git(cleanupCtx, nil, task.Dir, "worktree", "prune", "--expire=now")
		return Workspace{}, errors.Join(err, removeErr, pruneErr)
	}
	return ws, nil
}

// validateReviewRemoval refuses any checkout that is not this task's
// detached review scratch: review worktrees live beside the task under
// .reviews and carry its name prefix.
func validateReviewRemoval(task, review Workspace) error {
	root := filepath.Join(filepath.Dir(task.Dir), ".reviews")
	if review.Branch != "" || filepath.Dir(review.Dir) != root ||
		!strings.HasPrefix(filepath.Base(review.Dir), filepath.Base(task.Dir)+"-") {
		return errors.New("runner: refusing to remove a non-review worktree")
	}
	return nil
}

// openReviewManagedState resolves the shared task/review managed checkout
// identity that scopes review cleanup. It returns a nil state without error
// when no StateDir is configured; the caller closes a non-nil state.
func (w *Worktrees) openReviewManagedState(task, review Workspace) (*os.Root, managedCheckout, error) {
	if w.StateDir == "" {
		return nil, managedCheckout{}, nil
	}
	state, err := openManagedState(w.StateDir, w.Proxy)
	if err != nil {
		return nil, managedCheckout{}, err
	}
	taskID, _, taskErr := identifyManagedCheckout(state, w.StateDir, task.Dir)
	reviewID, _, reviewErr := identifyManagedCheckout(state, w.StateDir, review.Dir)
	// The managed identity is keyed by the issue across rounds, while the
	// task leaf of a continued round carries its round suffix.
	taskIssue, _, validTask := parseTaskWorktreeLeaf(filepath.Base(task.Dir))
	if taskErr != nil || reviewErr != nil || !validTask || taskID.temp != taskTempName ||
		taskID.issue != fmt.Sprintf("issue-%d", taskIssue) ||
		reviewID.repoKey != taskID.repoKey || reviewID.issue != taskID.issue || reviewID.temp == taskTempName {
		state.Close()
		return nil, managedCheckout{}, errors.New("runner: refusing to remove a review with an invalid managed checkout identity")
	}
	return state, reviewID, nil
}

// removeReviewManagedTemp finishes an interrupted CleanupReview whose Git
// worktree state is already gone. It applies the same review layout and
// managed identity validation as CleanupReview and removes only the scoped
// managed temp of the review checkout, without extra Git commands.
func (w *Worktrees) removeReviewManagedTemp(ctx context.Context, task, review Workspace) error {
	if err := validateReviewRemoval(task, review); err != nil {
		return err
	}
	state, checkout, err := w.openReviewManagedState(task, review)
	if err != nil {
		return err
	}
	if state == nil {
		return nil
	}
	defer state.Close()
	_, err = w.removeManagedTemp(ctx, state, checkout.repoKey, checkout.issue, checkout.temp, nil)
	return err
}

// CleanupReview discards build artifacts and unregisters the detached checkout.
func (w *Worktrees) CleanupReview(ctx context.Context, task, review Workspace) error {
	if err := validateReviewRemoval(task, review); err != nil {
		return err
	}
	state, checkout, err := w.openReviewManagedState(task, review)
	if err != nil {
		return err
	}
	if state != nil {
		defer state.Close()
	}
	_, err = w.git(ctx, nil, task.Dir, "worktree", "remove", "--force", review.Dir)
	_, pruneErr := w.git(ctx, nil, task.Dir, "worktree", "prune")
	if state == nil {
		return errors.Join(err, pruneErr)
	}
	_, tempErr := w.removeManagedTemp(ctx, state, checkout.repoKey, checkout.issue, checkout.temp, nil)
	return errors.Join(err, pruneErr, tempErr)
}

func (w *Worktrees) validateWorkspace(ctx context.Context, repo *config.Repo, ws Workspace) error {
	if ws.Dir == "" {
		return errors.New("runner: workspace dir is empty")
	}
	if repo != nil {
		owner, err := sanitize(repoOwner(*repo), "owner")
		if err != nil {
			return err
		}
		name, err := sanitize(repoName(*repo), "repo")
		if err != nil {
			return err
		}
		root, err := w.root()
		if err != nil {
			return err
		}
		cache := w.cacheDir(root, owner, name)
		if !within(worktreesDir(cache), ws.Dir) {
			return fmt.Errorf("runner: workspace dir %s outside managed worktrees", ws.Dir)
		}
		// The workspace's Git common dir must be this repo's managed cache, so
		// a worktree linked to a foreign repository cannot pass the pathname
		// check by being moved or symlinked into a managed pathname.
		common, err := w.git(ctx, repo, ws.Dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if err != nil || filepath.Clean(common) != filepath.Clean(cache) {
			return fmt.Errorf("runner: worktree does not belong to cache %s", cache)
		}
	}
	if _, err := w.git(ctx, repo, ws.Dir, "rev-parse", "--git-dir"); err != nil {
		return fmt.Errorf("runner: not a git worktree: %w", err)
	}
	{
		expected := ws.Branch
		if expected == "" {
			expected = "HEAD"
		}
		got, err := w.git(ctx, repo, ws.Dir, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			return err
		}
		if got != expected {
			return fmt.Errorf("runner: branch identity mismatch: %q != %q", got, expected)
		}
	}
	if ws.BaseSHA != "" {
		if _, err := w.git(ctx, repo, ws.Dir, "rev-parse", "--verify", "--quiet", ws.BaseSHA+"^{commit}"); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return fmt.Errorf("runner: invalid base SHA %s", ws.BaseSHA)
		}
	}
	return nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "."
}

// Head returns the current HEAD SHA of the workspace.
func (w *Worktrees) Head(ctx context.Context, ws Workspace) (string, error) {
	if ws.Dir == "" {
		return "", errors.New("runner: workspace dir is empty")
	}
	out, err := w.git(ctx, nil, ws.Dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return out, nil
}

// LeadWorkspaceClean reports whether the workspace tree is clean: no staged,
// tracked or untracked changes. The check is strictly read-only (git status
// --porcelain), so a no-change closure can verify the Lead's claim without
// staging, committing or discarding anything.
func (w *Worktrees) LeadWorkspaceClean(ctx context.Context, ws Workspace) (bool, error) {
	if err := w.validateWorkspace(ctx, nil, ws); err != nil {
		return false, err
	}
	out, err := w.git(ctx, nil, ws.Dir, "status", "--porcelain", "-z", "--untracked-files=normal")
	if err != nil {
		return false, fmt.Errorf("runner: inspect worktree status: %w", err)
	}
	return out == "", nil
}

// Diff returns the full diff of the workspace against its merge base.
func (w *Worktrees) Diff(ctx context.Context, ws Workspace) (string, error) {
	if ws.BaseSHA == "" {
		return "", errors.New("runner: workspace has no base SHA")
	}
	return w.git(ctx, nil, ws.Dir, "diff", "--no-ext-diff", "--full-index", ws.BaseSHA+"...HEAD", "--")
}

// ReviewedPaths lists both ends of a rename and keeps filenames intact.
func (w *Worktrees) ReviewedPaths(ctx context.Context, repo config.Repo, issue, round int, base, head string) ([]string, error) {
	if !merge.ValidCommitOID(base) || !merge.ValidCommitOID(head) {
		return nil, errors.New("runner: invalid reviewed Git range for changed paths")
	}
	ws, err := w.Prepare(ctx, repo, issue, round)
	if err != nil {
		return nil, err
	}
	out, err := w.git(ctx, &repo, ws.Dir, "diff", "--name-status", "--no-renames", "-z", base, head, "--")
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if out == "" {
		return nil, nil
	}
	if len(fields)%2 != 0 {
		return nil, errors.New("runner: incomplete changed paths from Git")
	}
	paths := make([]string, 0, len(fields)/2)
	for i := 1; i < len(fields); i += 2 {
		paths = append(paths, fields[i])
	}
	return paths, nil
}

// Push performs a safe (never forced) push of the task branch and returns
// the exact HEAD SHA after success.
func (w *Worktrees) Push(ctx context.Context, repo config.Repo, ws Workspace) (string, error) {
	if ws.Branch == "" {
		return "", errors.New("runner: cannot push detached workspace")
	}
	if err := w.validateWorkspace(ctx, &repo, ws); err != nil {
		return "", err
	}
	head, err := w.Head(ctx, ws)
	if err != nil {
		return "", err
	}
	if err := w.PushSHA(ctx, repo, ws, head); err != nil {
		return "", err
	}
	return head, nil
}

// PushSHA uses the exact SHA journaled by the caller, even if the local HEAD
// changes between recording the intention and starting git.
func (w *Worktrees) PushSHA(ctx context.Context, repo config.Repo, ws Workspace, expected string) error {
	if ws.Branch == "" || expected == "" {
		return errors.New("runner: push requires a branch and bound HEAD")
	}
	if err := w.validateWorkspace(ctx, &repo, ws); err != nil {
		return err
	}
	head, err := w.Head(ctx, ws)
	if err != nil {
		return err
	}
	if head != expected {
		return errors.New("runner: local HEAD moved before push")
	}
	_, err = w.git(ctx, &repo, ws.Dir, "push", w.cloneURL(repo), expected+":refs/heads/"+ws.Branch)
	return err
}

// issueNumber returns the issue-number key of a task branch: every round's
// branch of an issue maps to the same key, which names the issue-keyed
// sub-worktrees, review scratch and agent temp storage across rounds.
func issueNumber(branch string) string {
	leaf := strings.TrimPrefix(branch, "clickvibe/")
	if number, _, ok := parseTaskWorktreeLeaf(leaf); ok {
		return strconv.Itoa(number)
	}
	return strings.TrimPrefix(branch, "clickvibe/issue-")
}

// Commit stages all workspace changes on the dedicated branch and returns
// the resulting HEAD SHA. A clean workspace whose HEAD already diverged from
// base reuses the existing commit. ErrNoChanges is returned when the
// original base is unchanged.
func (w *Worktrees) Commit(ctx context.Context, ws Workspace) (string, error) {
	if err := w.validateWorkspace(ctx, nil, ws); err != nil {
		return "", err
	}
	if _, err := w.git(ctx, nil, ws.Dir, "add", "-A", "--", "."); err != nil {
		return "", fmt.Errorf("runner: stage changes: %w", err)
	}
	staged, err := w.gitRun(ctx, nil, ws.Dir, "diff", "--cached", "--quiet", "--")
	if err != nil {
		return "", err
	}
	// git diff --cached --quiet: 0 (identical) and 1 (differences) are
	// normal outcomes; any other status, including a negative one from a
	// signal-killed git, is an error.
	if staged.code != 0 && staged.code != 1 {
		return "", staged.exitError("diff --cached")
	}
	if staged.code == 1 {
		if _, err := w.git(ctx, nil, ws.Dir, identityArgs("commit", "--no-gpg-sign", "-m", "clickvibe: deliver issue")...); err != nil {
			return "", fmt.Errorf("runner: commit: %w", err)
		}
	}
	head, err := w.Head(ctx, ws)
	if err != nil {
		return "", err
	}
	if head == ws.BaseSHA {
		return "", ErrNoChanges
	}
	return head, nil
}

func identityArgs(args ...string) []string {
	return append([]string{"-c", "user.name=clickvibe", "-c", "user.email=clickvibe@localhost"}, args...)
}
