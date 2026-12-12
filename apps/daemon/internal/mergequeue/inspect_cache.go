// Persistent inspection-cache support for Inspect. The daemon-owned resolver
// (Git.OpenInspectionCache) owns cache creation and validation; this file
// proves ancestry with hardened local Git reads and stages the target branch
// onto a stable per-target private ref. The cache is never mutated beyond
// the private ref and object store updates that an ordinary fetch performs.

package mergequeue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// inspectRefPrefix hosts the stable per-branch private refs inside the
// persistent inspection cache. The trailing path component is a hash of the
// exact remote plus the qualified branch, so one cache can serve many
// targets without contention on shared refs.
const inspectRefPrefix = "refs/mergequeue/inspect/"

// inspectProofEnv hardens ancestry proofs inside a trusted local cache:
// replacement refs and grafts cannot forge ancestry, and no lazy fetch may
// silently complete a truncated history from the network.
var inspectProofEnv = []string{
	"GIT_NO_REPLACE_OBJECTS=1",
	"GIT_GRAFT_FILE=/dev/null",
	"GIT_NO_LAZY_FETCH=1",
}

// inspectWithCache proves the candidate against the authoritative persistent
// cache. Any resolver error, identity mismatch, or malformed proof input
// fails closed; only a genuine object-format incompatibility may use the
// isolated temporary path, still under the configured transfer context.
func (g Git) inspectWithCache(ctx context.Context, opts InspectOptions, remote, qual, tip, candidateHead string) (string, bool, error) {
	if tip != "" && !validOID(tip) {
		return "", false, fmt.Errorf("mergequeue: remote tip %q is not a full commit SHA", g.diagnostic(tip))
	}
	if g.OpenInspectionCache == nil {
		return "", false, errors.New("mergequeue: no inspection cache resolver is configured")
	}
	cacheDir, err := g.OpenInspectionCache(ctx, opts.Repo, remote)
	if err != nil {
		return "", false, fmt.Errorf("mergequeue: resolve inspection cache: %w", err)
	}

	// Only a genuine object-format incompatibility between the cache and
	// the live target OID width falls back to the isolated temporary path.
	format, err := g.git(ctx, cacheDir, "rev-parse", "--show-object-format")
	if err != nil {
		return "", false, fail(err, "read inspection cache object format")
	}
	if oidFormat(tip) != strings.TrimSpace(format) {
		return g.inspectTemporary(ctx, remote, qual, candidateHead, opts.FetchTimeout)
	}

	// Fast path: prove against the current cache contents without any
	// transfer. An unproven tip object means the caller fetches.
	gotTip, contains, settled, err := g.proveInspection(ctx, cacheDir, tip, candidateHead)
	if err != nil {
		return "", false, err
	}
	if settled {
		return gotTip, contains, nil
	}

	// Before any persistent transfer, verify the exact remote still resolves
	// identically from inside the cache: a repo-local URL rewrite must not
	// silently retarget the fetch. ls-remote --get-url is a local lookup.
	outside, err := g.git(ctx, "", "ls-remote", "--get-url", "--", remote)
	if err != nil {
		return "", false, fail(err, "resolve remote URL")
	}
	inside, err := g.git(ctx, cacheDir, "ls-remote", "--get-url", "--", remote)
	if err != nil {
		return "", false, fail(err, "resolve remote URL in inspection cache")
	}
	if strings.TrimSpace(outside) != strings.TrimSpace(inside) {
		return "", false, errors.New("mergequeue: remote resolves differently inside the inspection cache")
	}

	// Transfer: fetch only the target branch into the stable per-branch
	// private ref, serialized per target against other inspecting processes.
	ref := inspectRefPrefix + inspectTargetHash(remote, qual)
	lockFile, err := g.lockInspectionTarget(ctx,
		filepath.Join(cacheDir, "mergequeue-inspect-"+inspectTargetHash(remote, qual)+".lock"))
	if err != nil {
		return "", false, err
	}
	defer lockFile.Close()

	// A forced refspec staged only onto the private ref; no refmap, no tag
	// or prune side effects, no fetch head, no maintenance, no hooks. The
	// shared bounded read retry applies; like the candidate fetch, attempts
	// carry no fixed cutoff and rely on the shared transport stall, with the
	// caller's fetch budget as the hard bound. The SHA-256 re-init path of
	// g.fetch is never valid on a persistent cache, and the cache is never
	// re-inited.
	args := []string{
		"-c", "core.hooksPath=/dev/null",
		"fetch", "--no-tags", "--refmap=", "--no-prune", "--no-prune-tags",
		"--no-write-fetch-head", "--no-recurse-submodules", "--no-auto-maintenance",
		remote, "+" + qual + ":" + ref,
	}
	fetchCtx, stopFetch := context.WithTimeout(ctx, opts.FetchTimeout)
	_, ferr := g.gitRead(fetchCtx, 0, cacheDir, args...)
	stopFetch()
	if ferr != nil {
		if !errors.Is(ferr, context.Canceled) && !errors.Is(ferr, context.DeadlineExceeded) && isMissingRemoteRef(ferr, qual) {
			return "", false, nil
		}
		return "", false, fail(ferr, "fetch inspection target into cache")
	}

	// The exact fetched tip is authoritative if the branch moved between the
	// probe and the transfer; ^{commit} rejects refs that are not commits.
	out, rerr := g.git(ctx, cacheDir, "rev-parse", "--verify", ref+"^{commit}")
	if rerr != nil {
		return "", false, fail(rerr, "resolve fetched inspection tip")
	}
	fetchedTip := strings.TrimSpace(out)
	if !validOID(fetchedTip) {
		return "", false, fmt.Errorf("mergequeue: fetched inspection tip %q is not a full commit SHA", g.diagnostic(fetchedTip))
	}

	gotTip, contains, settled, perr := g.proveInspection(ctx, cacheDir, fetchedTip, candidateHead)
	if perr != nil {
		return "", false, perr
	}
	if !settled {
		return "", false, fmt.Errorf("mergequeue: fetched inspection tip %s is missing after fetch", g.diagnostic(fetchedTip))
	}
	return gotTip, contains, nil
}

// proveInspection is the single proof helper for the inspection cache. It
// types the tip and the candidate via hardened cat-file, proves a commit
// candidate with merge-base --is-ancestor, and settles a reliable negative
// with a full rev-list traversal of the tip. A missing tip object reports
// settled=false so the caller fetches; any traversal corruption or
// non-commit input fails closed.
func (g Git) proveInspection(ctx context.Context, dir, tip, candidateHead string) (string, bool, bool, error) {
	tipType, err := g.objectType(ctx, dir, tip)
	if err != nil {
		return "", false, false, err
	}
	if tipType == "" {
		// The tip object is absent from the cache: the caller must fetch.
		return tip, false, false, nil
	}
	if tipType != "commit" {
		return "", false, false, fmt.Errorf("mergequeue: remote tip %s is a %s, not a commit; refusing to inspect", tip, tipType)
	}
	candType, err := g.objectType(ctx, dir, candidateHead)
	if err != nil {
		return "", false, false, err
	}
	if candType != "" && candType != "commit" {
		return "", false, false, fmt.Errorf("mergequeue: candidate %s is a %s, not a commit; refusing to inspect", candidateHead, candType)
	}
	if candType == "commit" {
		ok, perr := g.proveCandidate(ctx, dir, candidateHead, tip)
		if perr != nil {
			return "", false, false, perr
		}
		if ok {
			return tip, true, true, nil
		}
	}
	// A negative proof only settles when the tip's full history is
	// traversable and complete; otherwise the transfer must settle it
	// or the traversal error fails closed.
	if terr := g.validateTraversableHistory(ctx, dir, tip); terr != nil {
		return "", false, false, terr
	}
	return tip, false, true, nil
}

// proveCandidate runs the only accepted ancestry proof: merge-base
// --is-ancestor under hardened environment, rejecting non-commit tips.
func (g Git) proveCandidate(ctx context.Context, dir, candidateHead, tip string) (bool, error) {
	code, err := g.gitCodeEnv(ctx, dir, inspectProofEnv,
		"-c", "core.commitGraph=false", "merge-base", "--is-ancestor", candidateHead, tip)
	if err != nil {
		return false, fail(err, "check candidate ancestry in inspection cache")
	}
	return code == 0, nil
}

// validateTraversableHistory proves the tip's ancestry is fully traversable
// with no missing objects; any traversal failure is a proof failure.
func (g Git) validateTraversableHistory(ctx context.Context, dir, tip string) error {
	if _, err := g.gitEnv(ctx, dir, inspectProofEnv, []string{"-c", "core.commitGraph=false", "rev-list", "--count", tip}); err != nil {
		return fail(err, "validate complete history for inspection")
	}
	return nil
}

// objectType reports the Git object type of sha via one read-only hardened
// cat-file --batch-check; an absent object reports an empty type, and
// malformed output is an error rather than a silent absence.
func (g Git) objectType(ctx context.Context, dir, sha string) (string, error) {
	cmd := g.command(ctx, dir, "git", "cat-file", "--batch-check")
	cmd.Env = append(cmd.Env, inspectProofEnv...)
	cmd.Stdin = strings.NewReader(sha + "\n")
	_, out, err := g.runGit(ctx, cmd, "cat-file")
	if err != nil {
		return "", fail(err, "check object presence")
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		switch {
		case len(fields) == 3 && strings.EqualFold(fields[0], sha) && validObjectType(fields[1]):
			return fields[1], nil
		case len(fields) == 2 && strings.EqualFold(fields[0], sha) && fields[1] == "missing":
			return "", nil
		}
	}
	return "", fmt.Errorf("mergequeue: malformed object-type output for %s: %s", sha, g.diagnostic(out))
}

// validObjectType accepts only real Git object types.
func validObjectType(t string) bool {
	switch t {
	case "commit", "tag", "blob", "tree":
		return true
	}
	return false
}

// oidFormat maps an OID width to its Git object-format name.
func oidFormat(sha string) string {
	if len(sha) == 64 {
		return "sha256"
	}
	return "sha1"
}

// gitCodeEnv runs one git command with extra environment and reports its
// exit code, treating exit 1 as an ordinary negative plumbing result.
func (g Git) gitCodeEnv(ctx context.Context, dir string, extraEnv []string, args ...string) (int, error) {
	code, _, err := g.gitCodeAll(ctx, dir, extraEnv, args)
	if err == nil {
		return code, nil
	}
	var ge *gitError
	if errors.As(err, &ge) && ge.code == 1 {
		return 1, nil
	}
	return code, err
}

// inspectTargetHash derives the stable per-target path component from the
// exact remote plus the qualified branch.
func inspectTargetHash(remote, qual string) string {
	sum := sha256.Sum256([]byte(remote + "\x00" + qual))
	return hex.EncodeToString(sum[:])[:32]
}

// lockInspectionTarget takes a cross-process per-target advisory lock via
// polling flock on one held file descriptor, so the persistent private ref
// update and its snapshot read are serialized without any repo-wide network
// lock. The caller releases the lock by closing the returned file.
func (g Git) lockInspectionTarget(ctx context.Context, path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: open inspection lock: %w", err)
	}
	for {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, fmt.Errorf("mergequeue: lock inspection target: %w", err)
		}
		lerr := sysproc.TryLock(f)
		if lerr == nil {
			return f, nil
		}
		if !errors.Is(lerr, sysproc.ErrLockBusy) {
			f.Close()
			return nil, fmt.Errorf("mergequeue: lock inspection target: %w", lerr)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("mergequeue: lock inspection target: %w", ctx.Err())
		case <-time.After(inspectLockPoll):
		}
	}
}
