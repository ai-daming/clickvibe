//go:build !windows

package team

// Pins the unchanged non-Windows behavior (#904 C): a case-conflicting tree
// and a symlink entry keep git's own checkout semantics — no new refusal,
// no extra command, no probe. The fixtures are plumbing-only, so they need
// no volume or symlink privilege.

import (
	"context"
	"os"
	"testing"
)

func TestCheckoutFidelityKeepsOriginalSemantics(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())

	// A case-conflicting tree checks out as git always did: no new refusal
	// and no probe is added on this platform.
	conflict := stage2PlumbingCommit(t, repo, "case conflict", stage2CaseConflictSpec(t, repo))
	wt := stage2SharedClone(t, repo)
	if err := preparePrivateRepo(t.Context(), repo, wt, conflict); err != nil {
		t.Fatalf("the original case-conflict checkout must stay unchanged: %v", err)
	}

	// A symlink entry materializes as a real symlink and no fidelity
	// verdict is added on this platform.
	symlink := stage2PlumbingCommit(t, repo, "symlink entry", stage2SymlinkSpec(t, repo))
	wt2 := stage2SharedClone(t, repo)
	if err := preparePrivateRepo(context.Background(), repo, wt2, symlink); err != nil {
		t.Fatalf("the original symlink checkout must stay unchanged: %v", err)
	}
	fi, err := os.Lstat(wt2 + "/link.txt")
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink entry did not materialize as a symlink: %v %v", fi, err)
	}
}
