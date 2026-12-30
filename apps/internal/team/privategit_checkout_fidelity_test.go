package team

// Checkout-fidelity and pack round-trip tests for the private clone
// lifecycle (Windows Runner stage 2, #904 C): a member copy must represent
// its commit exactly, the pack pipe must carry binary content, unicode
// paths and modes byte-exactly in both directions, and the fidelity
// refusals themselves are pinned per platform in
// privategit_checkout_fidelity_{unix,windows}_test.go. No global Git
// configuration is touched.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stage2GitOutput runs one isolated-config git command and returns its
// stdout bytes; err is non-nil on a nonzero exit.
func stage2GitOutput(t *testing.T, dir string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Dir = dir
	cmd.Env = stage2GitEnv(t)
	return cmd.Output()
}

// stage2PlumbingCommit builds a commit from an mktree spec with plumbing, so
// the fixture works on every volume and needs no special filesystem
// privilege (no real symlink creation, no executable-bit filesystem).
func stage2PlumbingCommit(t *testing.T, repo, msg, spec string) string {
	t.Helper()
	tree := stage2Mktree(t, repo, spec)
	cmd := exec.Command("git", "-C", repo, "commit-tree", tree, "-m", msg)
	cmd.Env = stage2GitEnv(t)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("commit-tree: %v (%s)", err, out)
	}
	return strings.TrimSpace(string(out))
}

func stage2Mktree(t *testing.T, repo, spec string) string {
	t.Helper()
	tree := exec.Command("git", "-C", repo, "mktree")
	tree.Stdin = strings.NewReader(spec)
	tree.Env = stage2GitEnv(t)
	out, err := tree.Output()
	if err != nil {
		t.Fatalf("mktree: %v (%s)", err, out)
	}
	return strings.TrimSpace(string(out))
}

// stage2Blob writes one blob into the repository and returns its hash.
func stage2Blob(t *testing.T, repo, content string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "hash-object", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(content)
	cmd.Env = stage2GitEnv(t)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("hash-object: %v (%s)", err, out)
	}
	return strings.TrimSpace(string(out))
}

// stage2CaseConflictSpec is the mktree spec for a.txt and A.txt with
// different content: two tree entries a case-insensitive volume collapses
// into one file.
func stage2CaseConflictSpec(t *testing.T, repo string) string {
	t.Helper()
	return fmt.Sprintf("100644 blob %s\ta.txt\n100644 blob %s\tA.txt\n",
		stage2Blob(t, repo, "one\n"), stage2Blob(t, repo, "two\n"))
}

// stage2SameContentCaseConflictSpec is the mktree spec for a.txt and A.txt
// holding identical bytes, which a quiet git status can misread as clean.
func stage2SameContentCaseConflictSpec(t *testing.T, repo string) string {
	t.Helper()
	blob := stage2Blob(t, repo, "identical\n")
	return fmt.Sprintf("100644 blob %s\ta.txt\n100644 blob %s\tA.txt\n", blob, blob)
}

// stage2ParentAliasSpec is the mktree spec for two directories differing
// only in case, each holding a distinct file.
func stage2ParentAliasSpec(t *testing.T, repo string) string {
	t.Helper()
	left := stage2Mktree(t, repo, fmt.Sprintf("100644 blob %s\ta.txt\n", stage2Blob(t, repo, "left\n")))
	right := stage2Mktree(t, repo, fmt.Sprintf("100644 blob %s\tb.txt\n", stage2Blob(t, repo, "right\n")))
	return fmt.Sprintf("040000 tree %s\tDir\n040000 tree %s\tdir\n", left, right)
}

// stage2SymlinkSpec is the mktree spec for one symlink entry (mode 120000)
// pointing at target.txt, next to an ordinary file.
func stage2SymlinkSpec(t *testing.T, repo string) string {
	t.Helper()
	return fmt.Sprintf("100644 blob %s\tplain.txt\n120000 blob %s\tlink.txt\n",
		stage2Blob(t, repo, "plain\n"), stage2Blob(t, repo, "target.txt\n"))
}

// stage2SharedClone produces the production-shaped private clone: shared
// objects, no checkout, no remote.
func stage2SharedClone(t *testing.T, repo string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	stage2Git(t, "", "clone", "--shared", "--no-checkout", "--", repo, wt)
	t.Cleanup(func() { _ = os.RemoveAll(wt) })
	return wt
}

func TestCheckoutFidelityAcceptsOrdinaryTrees(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	os.WriteFile(filepath.Join(repo, "plain.txt"), []byte("plain\n"), 0o644)
	stage2Git(t, repo, "add", "-A")
	stage2Git(t, repo, "commit", "-qm", "plain tree")
	base := headSHA(t, repo)

	wt := stage2SharedClone(t, repo)
	if err := preparePrivateRepo(t.Context(), repo, wt, base); err != nil {
		t.Fatalf("ordinary checkout failed the fidelity check: %v", err)
	}
	// The fidelity decision leaves no probe or scratch file behind.
	entries, err := os.ReadDir(wt)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".cvcaseprobe") || strings.HasPrefix(e.Name(), ".CVCASEPROBE") {
			t.Fatalf("fidelity probe left %s in the private copy", e.Name())
		}
	}
}

func TestPrivatePackRoundTripsBinaryUnicodeAndModes(t *testing.T) {
	repo, wt, base := stage2PrivateFixture(t)
	ctx := t.Context()

	// The worker commits binary content, a Chinese and space-bearing path
	// and an executable script inside its private clone.
	binary := bytes.Repeat([]byte{0x00, 0x01, 0xFE, 0xFF, '\n'}, 256)
	if err := os.WriteFile(filepath.Join(wt, "binary.bin"), binary, 0o644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(wt, "中文 目录", "带 空格 的名字.txt")
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("中文内容\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "run.sh"), []byte("echo ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := privateGit(ctx, wt, "", "add", "-A"); err != nil {
		t.Fatalf("worker add: %v", err)
	}
	// The executable bit is recorded through git itself, so the fixture
	// does not depend on filesystem permission bits (Windows has none).
	if _, err := privateGit(ctx, wt, "", "update-index", "--chmod=+x", "run.sh"); err != nil {
		t.Fatalf("chmod +x: %v", err)
	}
	if _, err := privateGit(ctx, wt, "", "commit", "-qm", "worker change"); err != nil {
		t.Fatalf("worker commit: %v", err)
	}
	out, err := privateGit(ctx, wt, "", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(out)
	if !fullGitSHA(head) {
		t.Fatalf("worker commit produced no full SHA: %q", head)
	}

	// Import worker → repository: the tree travels byte-exactly, ancestry
	// holds and the repository gains nothing beyond the commit.
	if err := importPrivateCommits(ctx, repo, wt, base, head); err != nil {
		t.Fatalf("import: %v", err)
	}
	if ok, err := gitIsAncestor(ctx, repo, base, head); err != nil || !ok {
		t.Fatalf("imported head ancestry broken: %v %v", ok, err)
	}
	wtTree, err := privateGit(ctx, wt, "", "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	// The imported tree is judged in the trusted repository itself, never
	// through the clone's shared alternates.
	repoTree, err := stage2GitOutput(t, repo, "rev-parse", head+"^{tree}")
	if err != nil {
		t.Fatalf("repo tree: %v", err)
	}
	if strings.TrimSpace(wtTree) != strings.TrimSpace(string(repoTree)) {
		t.Fatalf("imported tree differs from the worker tree: %s vs %s", strings.TrimSpace(wtTree), strings.TrimSpace(string(repoTree)))
	}
	// -z keeps every raw path byte intact (no core.quotePath escaping), so
	// the unicode path and the executable mode are judged verbatim.
	raw, err := stage2GitOutput(t, repo, "ls-tree", "-r", "-z", "--no-abbrev", head)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("100755 blob")) {
		t.Fatalf("executable mode lost in the imported tree:\n%s", raw)
	}
	if !bytes.Contains(raw, []byte("带 空格 的名字.txt")) {
		t.Fatalf("unicode/space path lost in the imported tree:\n%s", raw)
	}
	got, err := stage2GitOutput(t, repo, "cat-file", "blob", head+":binary.bin")
	if err != nil || !bytes.Equal(got, binary) {
		t.Fatalf("binary content damaged by the import: %v (%d bytes)", err, len(got))
	}

	// Reverse direction repository → a second private clone. The clone
	// shares the repository's objects, so after the import its alternates
	// pointer is removed: everything the verification reads below must come
	// from the objects the import deposited in this clone alone.
	wt2 := filepath.Join(t.TempDir(), "wt2")
	stage2Git(t, "", "clone", "--shared", "--no-checkout", "--", repo, wt2)
	recordTrustedClone(repo, wt2)
	stage2Git(t, wt2, "remote", "remove", "origin")
	stage2Git(t, wt2, "checkout", "--detach", base)
	t.Cleanup(func() { _ = os.RemoveAll(wt2) })
	if err := importBaselineCommits(ctx, repo, wt2, base, head); err != nil {
		t.Fatalf("baseline import: %v", err)
	}
	if err := os.Remove(filepath.Join(wt2, ".git", "objects", "info", "alternates")); err != nil {
		t.Fatalf("remove alternates: %v", err)
	}
	if st, err := privateGit(ctx, wt2, "", "rev-parse", head); err != nil || strings.TrimSpace(st) != head {
		t.Fatalf("reverse import did not deposit the baseline commit in the clone's own store: %q %v", st, err)
	}
	got, err = stage2GitOutput(t, wt2, "cat-file", "blob", head+":binary.bin")
	if err != nil || !bytes.Equal(got, binary) {
		t.Fatalf("binary content damaged by the reverse import: %v (%d bytes)", err, len(got))
	}
}
