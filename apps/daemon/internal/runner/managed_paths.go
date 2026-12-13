package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

const (
	agentTempRoot    = "agent-tmp"
	taskTempName     = "task"
	agentCacheRoot   = "cache"
	goBuildCacheName = "go-build"
)

var (
	managedOwnerPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)
	// reviewPathPattern matches the detached review scratch under .reviews:
	// the leaf of the task workspace it reviews (issue-<n> for the first
	// round, issue-<n>-r<k> for a continued round) plus MkdirTemp's numeric
	// suffix. The issue number stays the storage key across rounds.
	reviewPathPattern = regexp.MustCompile(`^issue-([1-9][0-9]*)(?:-r(?:[2-9]|[1-9][0-9]+))?-([0-9]+)$`)
)

type managedPaths struct {
	goCache string
	tempDir string
}

type managedCheckout struct {
	repoKey string
	issue   string
	temp    string
	// workRoot is the single work root selected for this checkout and rel
	// the validated checkout suffix below it, so the traversal walks exactly
	// what identity validated. When the configured worktrees root is a
	// symlink the walk opens workRoot at its canonical target; ordinary and
	// missing roots are walked beneath the pinned state root.
	workRoot  string
	rel       string
	symlinked bool
}

func managedRepoKey(repo config.Repo) (string, error) {
	owner, name := repoOwner(repo), repoName(repo)
	if !managedOwnerPattern.MatchString(owner) || !safeNameRe.MatchString(name) {
		return "", errors.New("invalid repository identity for managed agent paths")
	}
	return repoKey(owner, name), nil
}

func managedRepoFromKey(key string) (config.Repo, bool) {
	owner, name, _ := strings.Cut(key, "__")
	repo := config.Repo{Repo: owner + "/" + name}
	canonical, err := managedRepoKey(repo)
	return repo, err == nil && canonical == key
}

func managedIssueNumber(number string) (int, bool) {
	n, err := strconv.Atoi(number)
	return n, err == nil && n > 0 && strconv.Itoa(n) == number
}

// resolveManagedWorkRoot selects the single canonical work root that
// Worktrees.Prepare accepts: the worktrees directory below the canonical
// state directory, resolved once per launch. An ordinary or missing root is
// reached through the pinned state root; a configured symlink root is
// resolved to its canonical target here. Unexpected Lstat and resolution
// failures (dangling alias, links beyond the limit) are surfaced instead of
// silently falling back to the unresolved location.
func resolveManagedWorkRoot(state *os.Root) (string, bool, error) {
	joined := filepath.Join(state.Name(), "worktrees")
	info, err := state.Lstat("worktrees")
	if errors.Is(err, os.ErrNotExist) {
		return joined, false, nil
	}
	if err != nil {
		return "", false, managedPathError(config.Proxy{}, "inspect managed worktrees root", joined, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return joined, false, nil
	}
	canonical, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", false, managedPathError(config.Proxy{}, "resolve managed worktrees root", joined, err)
	}
	return canonical, true, nil
}

// The persisted Lead, Worker and Reviewer paths all come from Worktrees.
// Match them against the single canonical work root, lexically rebasing the
// configured state and worktrees alias spellings onto it. Only the state and
// worktrees aliases are resolved, never candidate checkout components.
func identifyManagedCheckout(state *os.Root, stateDir, workDir string) (managedCheckout, string, error) {
	invalid := errors.New("invalid managed agent checkout identity")
	if workDir == "" {
		return managedCheckout{}, "", invalid
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return managedCheckout{}, "", err
	}
	if configured, err := filepath.Abs(stateDir); err == nil && within(configured, abs) {
		rel, err := filepath.Rel(configured, abs)
		if err != nil {
			return managedCheckout{}, "", err
		}
		abs = filepath.Join(state.Name(), rel)
	}
	workRoot, symlinked, err := resolveManagedWorkRoot(state)
	if err != nil {
		return managedCheckout{}, "", err
	}
	rel := ""
	if within(filepath.Join(state.Name(), "worktrees"), abs) {
		rel, err = filepath.Rel(filepath.Join(state.Name(), "worktrees"), abs)
	} else {
		rel, err = filepath.Rel(workRoot, abs)
	}
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return managedCheckout{}, "", invalid
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 3 || len(parts) > 4 || parts[1] != "worktrees" {
		return managedCheckout{}, "", invalid
	}
	key := parts[0]
	if _, ok := managedRepoFromKey(key); !ok {
		return managedCheckout{}, "", invalid
	}
	var number string
	temp := taskTempName
	leaf := parts[len(parts)-1]
	switch {
	case len(parts) == 4 && parts[2] == ".reviews":
		match := reviewPathPattern.FindStringSubmatch(leaf)
		if match == nil {
			return managedCheckout{}, "", invalid
		}
		number, temp = match[1], leaf
	case len(parts) == 3:
		var ok bool
		if parsed, _, parsedOK := parseTaskWorktreeLeaf(leaf); parsedOK {
			// A continued round's task leaf issue-<n>-r<k> shares the
			// issue's identity and temp storage with round 1.
			number, ok = strconv.Itoa(parsed), true
		}
		if !ok {
			var id string
			number, id, ok = strings.Cut(leaf, "-sub-")
			if !ok || !subtaskRe.MatchString(id) {
				return managedCheckout{}, "", invalid
			}
		}
	default:
		return managedCheckout{}, "", invalid
	}
	if _, ok := managedIssueNumber(number); !ok {
		return managedCheckout{}, "", invalid
	}
	return managedCheckout{
		repoKey: key, issue: "issue-" + number, temp: temp,
		workRoot: workRoot, rel: rel, symlinked: symlinked,
	}, filepath.Join(workRoot, rel), nil
}

// diagnosticTargetBudget bounds the managed path a single-line diagnostic
// embeds. The absolute state root, agent-tmp segments and issue leaf
// together fill a whole summary budget at production path lengths, evicting
// the cause that follows the path, so the middle is elided instead: the
// state root head and the issue leaf stay visible to operators while the
// cause keeps its share of the line.
const diagnosticTargetBudget = 120

// boundDiagnosticTarget keeps target inside diagnosticTargetBudget runes by
// eliding its middle. The caller passes an already redacted single line: an
// elision must never cut through a credential that the redaction still has
// to recognise.
func boundDiagnosticTarget(target string) string {
	runes := []rune(target)
	if len(runes) <= diagnosticTargetBudget {
		return target
	}
	head := diagnosticTargetBudget * 2 / 3
	tail := diagnosticTargetBudget - head - 1 // the elision marker rune
	return string(runes[:head]) + "…" + string(runes[len(runes)-tail:])
}

func managedPathError(proxy config.Proxy, action, target string, err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return fmt.Errorf("runner: %s %s: %s", action,
		boundDiagnosticTarget(summarizeExecutionError(proxy.RedactURLCredentials(target))),
		summarizeExecutionError(proxy.RedactURLCredentials(err.Error())))
}

func openManagedState(stateDir string, proxy config.Proxy) (*os.Root, error) {
	target, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, managedPathError(proxy, "resolve agent state directory", stateDir, err)
	}
	canonical, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil, managedPathError(proxy, "resolve agent state directory", target, err)
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, managedPathError(proxy, "open agent state directory", canonical, err)
	}
	return root, nil
}

// Step one component at a time. The opened root pins the checked directory
// for subsequent operations. Lstat and SameFile prevent redirecting even to
// siblings that os.Root would otherwise allow.
func openManagedDir(parent *os.Root, name string, create bool, proxy config.Proxy) (*os.Root, error) {
	target := filepath.Join(parent.Name(), name)
	if create {
		if err := parent.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, managedPathError(proxy, "mkdir managed directory", target, err)
		}
	}
	before, err := parent.Lstat(name)
	if err != nil {
		if !create && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, managedPathError(proxy, "inspect managed directory", target, err)
	}
	if before.Mode()&os.ModeSymlink != 0 {
		return nil, managedPathError(proxy, "reject symlink at managed directory", target, syscall.ELOOP)
	}
	if !before.IsDir() {
		return nil, managedPathError(proxy, "open managed directory", target, syscall.ENOTDIR)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, managedPathError(proxy, "open managed directory", target, err)
	}
	opened, err := child.Stat(".")
	if err == nil {
		var after os.FileInfo
		after, err = parent.Lstat(name)
		if err == nil && (!os.SameFile(before, opened) || !os.SameFile(after, opened)) {
			err = errors.New("directory changed while opening")
		}
	}
	if err != nil {
		child.Close()
		return nil, managedPathError(proxy, "verify managed directory", target, err)
	}
	return child, nil
}

func openManagedTempRepo(ctx context.Context, state *os.Root, key string, create bool, proxy config.Proxy) (*os.Root, *os.File, error) {
	temp, err := openManagedDir(state, agentTempRoot, create, proxy)
	if err != nil || temp == nil {
		return nil, nil, err
	}
	defer temp.Close()
	repo, err := openManagedDir(temp, key, create, proxy)
	if err != nil || repo == nil {
		return nil, nil, err
	}
	// Lock the repo directory itself. Leave it in place when removing issues
	// so launch and cleanup always lock the same inode.
	lock, err := repo.Open(".")
	if err == nil {
		err = waitRepoLock(ctx, lock)
		if err == nil {
			return repo, lock, nil
		}
		lock.Close()
	}
	repo.Close()
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	return nil, nil, managedPathError(proxy, "lock managed temp repository", repo.Name(), err)
}

func (cli CLI) prepareManagedPaths(ctx context.Context, workDir string) (managedPaths, string, error) {
	state, err := openManagedState(cli.StateDir, cli.Proxy)
	if err != nil {
		return managedPaths{}, "", err
	}
	defer state.Close()
	checkout, dir, err := identifyManagedCheckout(state, cli.StateDir, workDir)
	if err != nil {
		return managedPaths{}, "", managedPathError(cli.Proxy, "identify agent checkout", workDir, err)
	}
	// Walk the exact root and suffix identity validated; the configured
	// root is never resolved twice.
	parent, walk := state, filepath.Join("worktrees", checkout.rel)
	if checkout.symlinked {
		work, err := os.OpenRoot(checkout.workRoot)
		if err != nil {
			return managedPaths{}, "", managedPathError(cli.Proxy, "open managed worktrees root", checkout.workRoot, err)
		}
		defer work.Close()
		parent, walk = work, checkout.rel
	}
	for _, part := range strings.Split(walk, string(filepath.Separator)) {
		child, err := openManagedDir(parent, part, false, cli.Proxy)
		if err != nil {
			return managedPaths{}, "", err
		}
		if child == nil {
			return managedPaths{}, "", managedPathError(cli.Proxy, "open agent checkout", filepath.Join(parent.Name(), part), os.ErrNotExist)
		}
		defer child.Close()
		parent = child
	}
	cache, err := openManagedDir(state, agentCacheRoot, true, cli.Proxy)
	if err != nil {
		return managedPaths{}, "", err
	}
	defer cache.Close()
	goBuild, err := openManagedDir(cache, goBuildCacheName, true, cli.Proxy)
	if err != nil {
		return managedPaths{}, "", err
	}
	defer goBuild.Close()

	repo, lock, err := openManagedTempRepo(ctx, state, checkout.repoKey, true, cli.Proxy)
	if err != nil {
		return managedPaths{}, "", err
	}
	defer repo.Close()
	defer lock.Close()
	issue, err := openManagedDir(repo, checkout.issue, true, cli.Proxy)
	if err != nil {
		return managedPaths{}, "", err
	}
	defer issue.Close()
	temp, err := openManagedDir(issue, checkout.temp, true, cli.Proxy)
	if err != nil {
		return managedPaths{}, "", err
	}
	defer temp.Close()

	now := time.Now()
	if err := issue.Chtimes(".", now, now); err != nil {
		return managedPaths{}, "", managedPathError(cli.Proxy, "refresh managed issue temp directory", issue.Name(), err)
	}
	return managedPaths{goCache: goBuild.Name(), tempDir: temp.Name()}, dir, nil
}

func (w *Worktrees) removeManagedTemp(ctx context.Context, state *os.Root, key, issueName, review string, eligible func(os.FileInfo) (bool, error)) (bool, error) {
	return w.removeManagedTempWith(ctx, state, key, issueName, review, eligible, removeManagedEntry)
}

func (w *Worktrees) removeManagedTempWith(ctx context.Context, state *os.Root, key, issueName, review string, eligible func(os.FileInfo) (bool, error), remove func(*os.Root, string) error) (bool, error) {
	repo, lock, err := openManagedTempRepo(ctx, state, key, false, w.Proxy)
	if err != nil || repo == nil {
		return false, err
	}
	defer repo.Close()
	defer lock.Close()

	parent, leaf := repo, issueName
	if review != "" {
		issue, err := openManagedDir(repo, issueName, false, w.Proxy)
		if err != nil || issue == nil {
			return false, err
		}
		defer issue.Close()
		parent, leaf = issue, review
	}
	target := filepath.Join(parent.Name(), leaf)
	info, err := parent.Lstat(leaf)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, managedPathError(w.Proxy, "inspect managed agent temp", target, err)
	}
	if eligible != nil {
		remove, err := eligible(info)
		if err != nil || !remove {
			return false, err
		}
		current, err := parent.Lstat(leaf)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, managedPathError(w.Proxy, "recheck managed agent temp", target, err)
		}
		if !os.SameFile(info, current) || !info.ModTime().Equal(current.ModTime()) {
			return false, nil
		}
	} else if !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		return false, managedPathError(w.Proxy, "inspect managed agent temp", target, syscall.ENOTDIR)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := remove(parent, leaf); err != nil {
		return false, managedPathError(w.Proxy, "remove managed agent temp", target, err)
	}
	return true, nil
}

// removeManagedEntry removes a managed temp entry through the confining root.
// Agents can leave directories without the owner write bit behind in a
// finished issue's temp storage, and the kernel then refuses to unlink their
// contents, so plain RemoveAll fails with EACCES forever. Such removals are
// retried once after adding the owner read, write and search bits to every
// real directory of the remaining entry, all within the root and never
// through a symlink. Removal first uses plain RemoveAll so the common case
// without read-only leftovers keeps its cost and no mode changes at all.
// Any other obstacle (foreign owner, busy entry, read-only filesystem) keeps
// failing with the caller's phase-named error, and the modes the walk already
// changed stay changed: the entry is a finished task's leftover.
func removeManagedEntry(root *os.Root, name string) error {
	err := root.RemoveAll(name)
	if err == nil || !managedPermissionObstacle(err) {
		return err
	}
	// Walk failures resurface when the retry hits the same obstacle again.
	makeManagedEntryWritable(root, name)
	return root.RemoveAll(name)
}

// managedPermissionObstacle reports the removal errors that missing write
// bits can cause. A retry cannot fix anything else.
func managedPermissionObstacle(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}

// managedEntryWalkDepth bounds how deep the writable walk descends. Each
// level holds one directory open; a tree past the bound keeps its obstacle
// and the retry reports it.
const managedEntryWalkDepth = 64

// makeManagedEntryWritable adds the owner bits every removal needs to the
// real directories of the entry below root/name. Files and symlinks need no
// write bit to be unlinked, so their modes stay untouched.
func makeManagedEntryWritable(root *os.Root, name string) {
	makeManagedTreeWritable(root, name, 0)
}

// makeManagedTreeWritable is the writable walk one level down. Every
// directory is opened first and recognized again before anything is changed,
// so the walk is anchored to the directory it inspected: an entry renamed or
// swapped for a symlink to a sibling between the two steps is left alone,
// and both the mode change and the descent address the open directory, never
// the name. The setuid, setgid and sticky bits of a directory survive the
// change. A walk that stops early leaves its obstacle to the retry.
func makeManagedTreeWritable(root *os.Root, name string, depth int) {
	if depth >= managedEntryWalkDepth {
		return
	}
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() {
		return
	}
	child, err := root.OpenRoot(name)
	if err != nil {
		return
	}
	defer child.Close()
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return
	}
	if mode := opened.Mode(); mode.Perm()&0o700 != 0o700 {
		keep := fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky | fs.ModePerm
		if err := child.Chmod(".", mode&keep|0o700); err != nil {
			return
		}
	}
	entries, err := fs.ReadDir(child.FS(), ".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		makeManagedTreeWritable(child, entry.Name(), depth+1)
	}
}

// CleanupStaleIssueTemp removes an existing issue temp directory older than
// cutoff if inactive confirms the issue has no live task or review. Both
// checks run under the same per-repo lock as launch preparation. Sweep callers
// can enumerate agent-tmp/<owner__repo>/issue-<N>, leaving repo directories
// in place, and should report each error before continuing with other issues.
// inactive should query current lifecycle state and must not reenter runner
// temp management for the same repository.
func (w *Worktrees) CleanupStaleIssueTemp(ctx context.Context, repo config.Repo, number int, cutoff time.Time, inactive func(context.Context) (bool, error)) (bool, error) {
	key, err := managedRepoKey(repo)
	if err != nil {
		return false, err
	}
	if number <= 0 || inactive == nil {
		return false, errors.New("stale agent temp cleanup requires a valid issue and inactivity check")
	}
	if w.StateDir == "" {
		return false, nil
	}
	state, err := openManagedState(w.StateDir, w.Proxy)
	if err != nil {
		return false, err
	}
	defer state.Close()
	return w.cleanupStaleIssueTemp(ctx, state, key, number, cutoff, inactive, removeManagedEntry)
}

func (w *Worktrees) cleanupStaleIssueTemp(ctx context.Context, state *os.Root, key string, number int, cutoff time.Time, inactive func(context.Context) (bool, error), remove func(*os.Root, string) error) (bool, error) {
	issue := fmt.Sprintf("issue-%d", number)
	return w.removeManagedTempWith(ctx, state, key, issue, "", func(info os.FileInfo) (bool, error) {
		if !info.IsDir() || !info.ModTime().Before(cutoff) {
			return false, nil
		}
		return inactive(ctx)
	}, remove)
}
