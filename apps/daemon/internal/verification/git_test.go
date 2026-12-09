package verification

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

var testDigest = strings.Repeat("a", 64)

func gitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeTest(t *testing.T, dir, name, content string) {
	t.Helper()
	dest := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func gitFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitTest(t, dir, "init", "--object-format=sha1")
	gitTest(t, dir, "config", "user.name", "Verification Test")
	gitTest(t, dir, "config", "user.email", "verification@example.invalid")
	writeTest(t, dir, "scope/file", "initial")
	writeTest(t, dir, "-flag", "literal path")
	gitTest(t, dir, "add", "--", ".")
	gitTest(t, dir, "commit", "-m", "initial")
	return dir
}

func localEvidence(t *testing.T, dir string, scopes ...string) Evidence {
	t.Helper()
	binding, err := Capture(t.Context(), dir, testDigest, scopes)
	if err != nil {
		t.Fatal(err)
	}
	return Evidence{Source: SourceWorker, Identifier: "scoped tests", Command: "./test-scope",
		Result: ResultPass, Scopes: scopes, Binding: binding}
}

func assertEvaluation(t *testing.T, got Evaluation, status Status, cause string) {
	t.Helper()
	if got.Status != status || !strings.Contains(got.Cause, cause) {
		t.Fatalf("evaluation = %+v, want %s with cause containing %q", got, status, cause)
	}
}

func TestLocalEvidenceAcrossCherryPick(t *testing.T) {
	lead := gitFixture(t)
	workerRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(workerRoot, "worker")
	gitTest(t, lead, "worktree", "add", "--detach", worker, "HEAD")
	writeTest(t, worker, "scope/file", "tested")
	gitTest(t, worker, "commit", "-am", "worker change")
	evidence := localEvidence(t, worker, "scope/file", "scope")
	root := localEvidence(t, worker, "-flag", ".")
	if evidence.Binding.Dirty || len(evidence.Binding.Objects) != 2 ||
		evidence.Binding.Objects[0].Mode != "040000" || evidence.Binding.Objects[1].Mode != "100644" ||
		evidence.Binding.Objects[1].OID != gitTest(t, worker, "rev-parse", "HEAD:scope/file") {
		t.Fatalf("unexpected local capture: %+v", evidence.Binding)
	}

	writeTest(t, lead, "independent", "outside covered content")
	gitTest(t, lead, "add", ".")
	gitTest(t, lead, "commit", "-m", "independent Lead change")
	gitTest(t, lead, "cherry-pick", evidence.Binding.ObservedCommit)
	candidate := Candidate{gitTest(t, lead, "rev-parse", "HEAD"), testDigest}
	if candidate.Commit == evidence.Binding.ObservedCommit {
		t.Fatal("fixture did not change the commit SHA")
	}
	assertEvaluation(t, EvaluateLocal(t.Context(), lead, candidate, &evidence), ValidLocal, "")
	assertEvaluation(t, EvaluateLocal(t.Context(), lead, candidate, &root), Stale, "covered content")

	changedContract := candidate
	changedContract.IssueDigest = strings.Repeat("b", 64)
	assertEvaluation(t, EvaluateLocal(t.Context(), lead, changedContract, &evidence), Stale, "Issue digest changed")
	failed := evidence
	failed.Result = ResultFail
	assertEvaluation(t, EvaluateLocal(t.Context(), lead, candidate, &failed), Stale, "execution failed")
	dirty := evidence
	dirty.Binding.Dirty = true
	assertEvaluation(t, EvaluateLocal(t.Context(), lead, candidate, &dirty), Stale, "worktree was dirty")

	gitTest(t, lead, "update-index", "--chmod=+x", "scope/file")
	gitTest(t, lead, "commit", "-m", "change file mode")
	modeCandidate := Candidate{gitTest(t, lead, "rev-parse", "HEAD"), testDigest}
	assertEvaluation(t, EvaluateLocal(t.Context(), lead, modeCandidate, &evidence), Stale, "covered content or mode")

	writeTest(t, lead, "scope/file", "rewritten")
	gitTest(t, lead, "commit", "-am", "covered file rewritten")
	assertEvaluation(t, EvaluateLocal(t.Context(), lead, candidate, &evidence), ValidLocal, "")
	candidate.Commit = gitTest(t, lead, "rev-parse", "HEAD")
	assertEvaluation(t, EvaluateLocal(t.Context(), lead, candidate, &evidence), Stale, "covered content")
}

func TestCIEvidenceIsCandidateBoundAndIndependent(t *testing.T) {
	candidate := Candidate{strings.Repeat("a", 40), testDigest}
	e := Evidence{Source: SourceCI, Identifier: "build", Result: ResultPass,
		Binding: Binding{ObservedCommit: candidate.Commit, IssueDigest: candidate.IssueDigest}}
	assertEvaluation(t, EvaluateCI(candidate, nil), Missing, "")
	assertEvaluation(t, EvaluateCI(candidate, &e), ValidCI, "")
	assertEvaluation(t, EvaluateLocal(t.Context(), "", candidate, &e), Missing, "")
	assertEvaluation(t, EvaluateLocal(t.Context(), "", candidate, nil), Missing, "")
	otherCandidate := Candidate{strings.Repeat("b", 40), testDigest}
	assertEvaluation(t, EvaluateCI(otherCandidate, &e), Stale, "candidate")
	e.Result = ResultFail
	assertEvaluation(t, EvaluateCI(candidate, &e), Stale, "check failed")
	e.Source = SourceWorker
	e.Result = ResultPass
	assertEvaluation(t, EvaluateCI(candidate, &e), Missing, "")
}

func assertCaptureCause(t *testing.T, dir string, scopes []string, cause string) {
	t.Helper()
	_, err := Capture(t.Context(), dir, testDigest, scopes)
	if err == nil || !strings.Contains(err.Error(), "verification ") || !strings.Contains(err.Error(), cause) {
		t.Fatalf("capture returned %v, want phase and %q", err, cause)
	}
	assertSafeCause(t, err.Error(), dir)
}

func assertSafeCause(t *testing.T, cause, dir string) {
	t.Helper()
	for _, forbidden := range []string{"\r", "\n", dir, "ghp_privateSecret", "private:/vector"} {
		if strings.Contains(cause, forbidden) {
			t.Fatalf("unsafe cause %q", cause)
		}
	}
	if len(cause) > 240 {
		t.Fatalf("unbounded cause: %d bytes", len(cause))
	}
}

func TestCaptureRejectsDirtyAndHiddenIndex(t *testing.T) {
	dir := gitFixture(t)
	writeTest(t, dir, "ghp_privateSecret", "untracked outside scope")
	assertCaptureCause(t, dir, []string{"scope"}, "worktree is dirty")
	gitTest(t, dir, "clean", "-fd")
	writeTest(t, dir, "scope/file", "unstaged")
	assertCaptureCause(t, dir, []string{"scope"}, "worktree is dirty")
	gitTest(t, dir, "add", "scope/file")
	assertCaptureCause(t, dir, []string{"scope"}, "worktree is dirty")
	gitTest(t, dir, "reset", "--hard", "HEAD")
	for _, flag := range []string{"assume-unchanged", "skip-worktree"} {
		gitTest(t, dir, "update-index", "--"+flag, "scope/file")
		assertCaptureCause(t, dir, []string{"scope"}, "hidden from status")
		gitTest(t, dir, "update-index", "--no-"+flag, "scope/file")
	}
}

func TestCaptureRejectsInvalidAndUnsafeScopes(t *testing.T) {
	dir := gitFixture(t)
	for _, scope := range []string{"", "/outside", "scope/../../outside", "scope/../file", "scope//file", "scope/./file",
		"./scope", "scope/", ".git/config", "scope/.GiT/index", "scope/git~1/config", "C:\\private",
		"ghp_privateSecret\npath", ":(glob)*", strings.Repeat("x", 4097), string([]byte{0xff})} {
		assertCaptureCause(t, dir, []string{scope}, "invalid repository-relative path")
	}
	assertCaptureCause(t, dir, []string{"scope", "scope"}, "duplicate path")
	assertCaptureCause(t, dir, nil, "expected 1 to 64 paths")
	assertCaptureCause(t, dir, []string{"scope/missing"}, "absent")
	assertCaptureCause(t, filepath.Join(dir, "scope"), []string{"."}, "expected a worktree root")

	if err := os.Symlink("/outside", filepath.Join(dir, "scope", "link")); err != nil {
		t.Fatal(err)
	}
	gitTest(t, dir, "add", "scope/link")
	gitTest(t, dir, "commit", "-m", "unsafe symlink")
	for _, scope := range []string{"scope/link", "scope", "."} {
		assertCaptureCause(t, dir, []string{scope}, "unsafe or invalid committed scope entry")
	}
	assertCaptureCause(t, dir, []string{"scope/link/child"}, "absent")
	gitTest(t, dir, "rm", "scope/link")
	gitTest(t, dir, "update-index", "--add", "--cacheinfo", "160000", gitTest(t, dir, "rev-parse", "HEAD"), "scope/submodule")
	gitTest(t, dir, "commit", "-m", "unsafe gitlink")
	if err := os.Mkdir(filepath.Join(dir, "scope", "submodule"), 0700); err != nil {
		t.Fatal(err)
	}
	assertCaptureCause(t, dir, []string{"scope"}, "unsafe or invalid committed scope entry")
}

func TestLocalEvaluationFailsClosedOnMissingAndOverwrittenObjects(t *testing.T) {
	dir := gitFixture(t)
	e := localEvidence(t, dir, "scope")
	candidate := Candidate{e.Binding.ObservedCommit, testDigest}
	blob := gitTest(t, dir, "rev-parse", "HEAD:scope/file")
	loose := func(oid string) string { return filepath.Join(dir, ".git", "objects", oid[:2], oid[2:]) }
	blobBytes, err := os.ReadFile(loose(blob))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(loose(blob)); err != nil {
		t.Fatal(err)
	}
	got := EvaluateLocal(t.Context(), dir, candidate, &e)
	assertEvaluation(t, got, Stale, "committed object missing")
	assertSafeCause(t, got.Cause, dir)
	writeTest(t, filepath.Dir(loose(blob)), filepath.Base(loose(blob)), string(blobBytes))

	writeTest(t, dir, "scope/file", "different committed contents")
	gitTest(t, dir, "commit", "-am", "different tree")
	replacement := gitTest(t, dir, "rev-parse", "HEAD:scope")
	raw, err := os.ReadFile(loose(replacement))
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, dir, "checkout", "--detach", candidate.Commit)
	original := loose(e.Binding.Objects[0].OID)
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Dir(original), filepath.Base(original), string(raw))
	got = EvaluateLocal(t.Context(), dir, candidate, &e)
	assertEvaluation(t, got, Stale, "object hash mismatch")
	assertSafeCause(t, got.Cause, dir)
}

func wrapGit(t *testing.T, body string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	path := filepath.Join(bin, "git")
	writeTest(t, bin, "git", "#!/bin/sh\nreal_git="+strconv.Quote(realGit)+"\n"+body+"\nexec \"$real_git\" \"$@\"\n")
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestCaptureDetectsChangesDuringGitRead(t *testing.T) {
	t.Run("HEAD", func(t *testing.T) {
		dir := gitFixture(t)
		gitTest(t, dir, "commit", "--allow-empty", "-m", "same tree, new HEAD")
		newHead := gitTest(t, dir, "rev-parse", "HEAD")
		gitTest(t, dir, "reset", "--hard", "HEAD^")
		wrapGit(t, `case " $* " in *" cat-file "*) "$real_git" update-ref HEAD `+newHead+` || exit 1;; esac`)
		assertCaptureCause(t, dir, []string{"scope"}, "HEAD changed during capture")
	})
	t.Run("dirtiness", func(t *testing.T) {
		dir := gitFixture(t)
		wrapGit(t, `case " $* " in *" cat-file "*) printf dirty >ghp_privateSecret;; esac`)
		assertCaptureCause(t, dir, []string{"scope"}, "worktree is dirty")
	})
}

func TestGitFailuresKeepPhaseAndStripStderrAndEnvironment(t *testing.T) {
	dir := gitFixture(t)
	t.Setenv("GIT_DIR", "/outside/private")
	t.Setenv("GIT_INDEX_FILE", "/outside/index")
	_ = localEvidence(t, dir, "scope")
	wrapGit(t, `printf '%s\n' 'https://user:ghp_privateSecret@example.invalid/private:/vector' "$PWD" >&2
exit 42`)
	assertCaptureCause(t, dir, []string{"scope"}, "inspect worktree root: Git exited with status 42")

	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errors.New("ghp_privateSecret"))
	_, err := Capture(ctx, dir, testDigest, []string{"scope"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("capture cancellation = %v", err)
	}
	assertSafeCause(t, err.Error(), dir)
}

func TestGitObjectFailureIncludesOnlySanitizedExitDetail(t *testing.T) {
	dir := gitFixture(t)
	wrapGit(t, `case " $* " in *" cat-file "*)
		printf '%s\n' 'decoder diagnostic ghp_privateSecret' >&2
		printf '%s\n' 'bad object header'
		exit 42
	esac`)
	assertCaptureCause(t, dir, []string{"scope"}, "committed object missing, unreadable or wrong type")

	ctx := WithGitDiagnostic(t.Context(), func(raw string) string {
		if !strings.Contains(raw, "decoder diagnostic") {
			return ""
		}
		return "decoder diagnostic [redacted]"
	})
	_, err := Capture(ctx, dir, testDigest, []string{"scope"})
	if err == nil || !strings.Contains(err.Error(), "committed object missing, unreadable or wrong type") ||
		!strings.Contains(err.Error(), "decoder diagnostic [redacted]") {
		t.Fatalf("capture error = %v, want both the parsing cause and the safe diagnostic", err)
	}
	assertSafeCause(t, err.Error(), dir)
}

func TestGitReadLimits(t *testing.T) {
	var output gitBuffer
	source := io.LimitReader(strings.NewReader(strings.Repeat("x", maxGitListing+1)), maxGitListing+1)
	if _, err := io.Copy(&output, source); !errors.Is(err, errGitOutputLimit) || output.buffer.Len() != maxGitListing {
		t.Fatalf("oversized listing: stored %d bytes, %v", output.buffer.Len(), err)
	}

	dir := gitFixture(t)
	wrapGit(t, "exec sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := Capture(ctx, dir, testDigest, []string{"scope"})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "verification capture") {
		t.Fatalf("capture deadline = %v", err)
	}
}
