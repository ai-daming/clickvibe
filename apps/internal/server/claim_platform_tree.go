package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
)

// The exact tree the checks will run on (#1022): a queue re-verification
// integrates the carried candidate onto the current target in a private
// clone and re-runs every configured check on that synthesized tree
// (team.QueueVerify), so the dispatch-time platform match must read the
// proved facts of that same tree — reading the bare target tip would miss
// platform conditions the candidate adds and would wrongly enforce ones
// the candidate removes.
//
// The synthesis is reproduced without executing anything: a disposable
// bare repository whose only object source is the project's own object
// directory through alternates, initialized from the empty template with
// no system, global or local configuration. Git never runs a custom merge
// driver in a bare repository (checked against the production wording:
// an in-tree .gitattributes naming a driver, defined in the repository
// config or in global config, is not invoked by `merge-tree` there), and
// the neutralized configuration cannot name one either. Objects the
// synthesis writes land in the disposable directory only — the project
// object store is never written. Nothing executes, no ref is created and
// the candidate is never touched.
//
// A merge conflict, an unsupported git or any other read failure reports
// the wrapped, redacted cause and the caller treats the dispatch-time
// facts as undetermined: the target tip's conditions are never passed off
// as the synthesized tree's proof (the candidate may have lifted exactly
// those), so an undetermined synthesis proves nothing and blocks nothing.
// The synthesized tree is readable only inside the disposable repository
// that produced it, so the caller derives its facts there and lets the
// cleanup drop the directory afterwards.

// claimFactsTree names the exact object the dispatch-time platform facts
// are derived from, together with the repository that can read it. Queue
// dispatch reproduces the synthesis tree inside a fresh disposable bare
// repository; when the synthesis cannot be reproduced without executing
// anything, no tree is named and the caller proves nothing. An ordinary
// dispatch runs its checks on the candidate's actual head when one exists
// and on the selected baseline for fresh work — read from the project
// repository itself, no disposable repository created.
func claimFactsTree(ctx context.Context, dir, base, head string, synth bool) (string, string, func(), error) {
	if !synth {
		if head != "" {
			return dir, head, nil, nil
		}
		return dir, base, nil, nil
	}
	tmp, err := os.MkdirTemp("", "cv-synth-")
	if err != nil {
		return "", "", nil, err
	}
	cleanup := func() { os.RemoveAll(tmp) }
	gitdir, err := git(ctx, dir, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	if err := os.MkdirAll(filepath.Join(tmp, "objects", "info"), 0o755); err != nil {
		cleanup()
		return "", "", nil, err
	}
	if err := os.WriteFile(filepath.Join(tmp, "objects", "info", "alternates"),
		[]byte(filepath.Join(gitdir, "objects")+"\n"), 0o644); err != nil {
		cleanup()
		return "", "", nil, err
	}
	// An empty-template bare repository: no hooks, no configuration of its
	// own, and the project store mounted read-only through alternates.
	if _, err := synthGit(ctx, tmp, "init", "--bare", "--quiet", "--template="); err != nil {
		cleanup()
		return "", "", nil, err
	}
	out, err := synthGit(ctx, tmp, "--no-replace-objects",
		"merge-tree", "--write-tree", base, head)
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	line := out
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	tree := strings.TrimSpace(line)
	b, err := hex.DecodeString(tree)
	if err != nil || (len(b) != 20 && len(b) != 32) {
		cleanup()
		return "", "", nil, errors.New("merge-tree answered no object id")
	}
	return tmp, tree, cleanup, nil
}

// synthTreeSHA reproduces the merge of head onto base without executing
// anything and returns the resulting tree object id, dropping the
// disposable repository that holds it. Judgments that need to read the
// synthesized content use claimFactsTree directly. A conflict, an
// unsupported git or any other read failure reports the wrapped, redacted
// cause.
func synthTreeSHA(ctx context.Context, dir, base, head string) (string, error) {
	_, tree, cleanup, err := claimFactsTree(ctx, dir, base, head, true)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return "", err
	}
	return tree, nil
}

// synthGit runs one read-only Git command inside the disposable bare
// repository. The configuration gitexec.Command already neutralizes — no
// system config, no global config, no prompts, no replace objects, no
// lazy fetch — plus the empty-template bare repository and the alternates
// object source set up by synthTreeSHA leave nothing for an in-tree
// merge= attribute to resolve to: the driver never executes, and any
// failure it would have masked reports as a conflict or an error.
func synthGit(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := gitexec.Command(ctx, append([]string{"-C", dir}, args...)...)
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diag
	start := time.Now()
	err := cmd.Run()
	obs.External(ctx, "git "+args[0], "", start, err)
	label := "git"
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			label = "git " + a
			break
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%s: %w (%s)", label, err, Safe(errors.New(diag.String())))
	}
	return strings.TrimSpace(out.String()), nil
}
