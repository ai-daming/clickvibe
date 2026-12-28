package server

import (
	"context"
	"encoding/hex"
	"strings"
)

// The exact tree the checks will run on (#1022): a queue re-verification
// integrates the carried candidate onto the current target in a private
// clone and re-runs every configured check on that synthesized tree
// (team.QueueVerify), so the dispatch-time platform match must read the
// proved facts of that same tree — reading the bare target tip would miss
// platform conditions the candidate adds and would wrongly enforce ones
// the candidate removes. The synthesis is reproduced read-only with
// `git merge-tree --write-tree`: no worktree, no code execution, no ref is
// created and the candidate is never touched. A merge conflict or any
// external read failure keeps the original semantics — the facts fall back
// to the target tip under the usual fail-open advisory recognition.

// synthTreeSHA reproduces the merge of head onto base read-only and returns
// the resulting tree object id. A conflict, an unsupported git or any other
// read failure reports not-ok, and the caller keeps its original
// single-commit semantics.
func synthTreeSHA(ctx context.Context, dir, base, head string) (string, bool) {
	out, err := git(ctx, dir, nil, "--no-replace-objects",
		"merge-tree", "--write-tree", base, head)
	if err != nil {
		return "", false
	}
	line := out
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	tree := strings.TrimSpace(line)
	b, err := hex.DecodeString(tree)
	if err != nil || (len(b) != 20 && len(b) != 32) {
		return "", false
	}
	return tree, true
}

// claimFactsTree names the exact object the dispatch-time platform facts
// are derived from. Queue dispatch reproduces the synthesis tree; when the
// synthesis cannot be reproduced precisely, the facts stay on the target
// tip (unknown-keeping original semantics, never the candidate alone).
// An ordinary dispatch runs its checks on the candidate's actual head when
// one exists and on the selected baseline for fresh work.
func claimFactsTree(ctx context.Context, dir, base, head string, synth bool) string {
	if !synth {
		if head != "" {
			return head
		}
		return base
	}
	if tree, ok := synthTreeSHA(ctx, dir, base, head); ok {
		return tree
	}
	return base
}
