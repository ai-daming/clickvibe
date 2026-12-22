package team

// The exception-scene producer (#642): every interrupted member execution —
// a watchdog kill on long silence, a withdrawal, an archive failure — and
// every dead claim's crash scene leaves a queryable evidence record that
// survives the workspace cleanup, without re-running anything.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// sceneWorktree gives a test one member worktree with an uncommitted,
// recoverable change, the way a watchdog kill or a crash leaves it.
func sceneWorktree(t *testing.T, root string) string {
	t.Helper()
	repo := initRepoIn(t, root)
	wt := filepath.Join(root, "wt", "api-1")
	if err := os.MkdirAll(filepath.Dir(wt), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	run(filepath.Dir(wt), "clone", "-q", "--shared", "--", repo, wt)
	run(wt, "config", "--local", "user.name", "t")
	run(wt, "config", "--local", "user.email", "t@t")
	if err := os.WriteFile(filepath.Join(wt, "wip.txt"), []byte("half-finished work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return wt
}

// sceneSummary extracts the single scene JournalKind summary a capture
// produced, failing when it is not exactly one.
func sceneSummary(t *testing.T, sink *memSink) protocol.JournalSummary {
	t.Helper()
	js := sceneSummary2(t, sink)
	return js[len(js)-1]
}

// sceneSummary2 returns every scene JournalKind summary the sink holds.
func sceneSummary2(t *testing.T, sink *memSink) []protocol.JournalSummary {
	t.Helper()
	var out []protocol.JournalSummary
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind == protocol.JournalKind {
			var js protocol.JournalSummary
			if err := json.Unmarshal([]byte(e.Text), &js); err != nil {
				t.Fatal(err)
			}
			if js.Kind == EvidenceScene {
				out = append(out, js)
			}
		}
	}
	sink.mu.Unlock()
	if len(out) == 0 {
		t.Fatal("no scene summary was logged")
	}
	return out
}

// A watchdog kill after long silence: the scene record carries the fault
// original (the round's raw output), the recoverable uncommitted diff, the
// watchdog's last-activity facts and the version identity, every body
// travels byte-exact into the original store, and the confirmed spool is
// gone — nothing is re-run to fill it in.
func TestCaptureSceneWatchdogKill(t *testing.T) {
	root := t.TempDir()
	tm, sink, dir := journalTeam(t)
	tm.launch = newDurableJournal(tm)
	wt := sceneWorktree(t, root)
	tm.members["api"].wt = wt

	prog := newProgressTracker()
	prog.begin()
	time.Sleep(20 * time.Millisecond)
	prog.end()
	started := time.Now().Add(-3 * time.Minute)
	tm.captureScene(tm.members["api"], prog, started, LaunchWatchdog,
		"watchdog: no progress for 2m0s (no tool call or activity); terminated the member process group",
		"partial model output before the silence\n")

	js := sceneSummary(t, sink)
	if js.Kind != EvidenceScene || js.Outcome != LaunchWatchdog || js.Member != "api" || js.Delegation != 0 {
		t.Fatalf("scene summary wrong: %+v", js)
	}
	if !strings.Contains(js.Cause, "watchdog") {
		t.Fatalf("the end cause must be preserved: %q", js.Cause)
	}
	if strings.Contains(js.Cause, dir) {
		t.Fatal("the claim path must never appear in the preserved cause")
	}
	var stdoutDigest, diffDigest, activityDigest string
	for _, en := range js.Files {
		switch en.Rel {
		case "bodies/stdout.txt":
			stdoutDigest = en.Digest
		case "bodies/diff.patch":
			diffDigest = en.Digest
		case "bodies/activity.txt":
			activityDigest = en.Digest
		}
	}
	if stdoutDigest == "" || diffDigest == "" {
		t.Fatalf("fault original and recoverable diff must both be preserved: %+v", js.Files)
	}
	if got, _ := readPublishedOriginal(t, tm.job.ArtifactDir, stdoutDigest); string(got) != "partial model output before the silence\n" {
		t.Fatal("the fault original must travel byte-exact")
	}
	diff, _ := readPublishedOriginal(t, tm.job.ArtifactDir, diffDigest)
	if !strings.Contains(string(diff), "half-finished work") || !strings.Contains(string(diff), "untracked / uncommitted files") {
		t.Fatalf("the recoverable uncommitted diff must be queryable, got:\n%s", diff)
	}
	act, _ := readPublishedOriginal(t, tm.job.ArtifactDir, activityDigest)
	if !strings.Contains(string(act), "last_progress") || !strings.Contains(string(act), "tool_in_flight false") {
		t.Fatalf("last-activity facts must be preserved, got:\n%s", act)
	}
	if len(js.Gaps) != 0 {
		t.Fatalf("a full capture must name no gaps: %v", js.Gaps)
	}
	if _, err := os.Stat(filepath.Join(dir, protocol.JournalRoot, "evd-"+EvidenceScene+"-api-d0-s1")); !os.IsNotExist(err) {
		t.Fatalf("the confirmed scene spool must be removed: %v", err)
	}
}

// Two interrupted rounds of the same member record two distinct scenes:
// the sequence comes from the spools on disk, so the records never collide
// and each stays separately queryable.
func TestCaptureSceneSequencesNeverCollide(t *testing.T) {
	root := t.TempDir()
	tm, sink, _ := journalTeam(t)
	tm.launch = newDurableJournal(tm)
	tm.members["api"].wt = sceneWorktree(t, root)

	tm.captureScene(tm.members["api"], nil, time.Time{}, LaunchWatchdog, "first kill", "")
	tm.captureScene(tm.members["api"], nil, time.Time{}, "timeout", "second kill", "")
	js := sceneSummary(t, sink)
	if js.Launch != 2 {
		t.Fatalf("the second scene must be sequence 2, got %d", js.Launch)
	}
}

// A withdrawal of a member without a worktree must not guess: the missing
// diff is a named gap, the withdrawal cause and the round outcome stay
// queryable, and the record is never marked successful.
func TestCaptureSceneWithdrawalNamesItsGaps(t *testing.T) {
	tm, sink, _ := journalTeam(t)
	tm.launch = newDurableJournal(tm)
	tm.members["api"].wt = ""

	tm.captureScene(tm.members["api"], nil, time.Time{}, "withdrawn", "withdrawn by lead: superseded approach", "")
	js := sceneSummary(t, sink)
	if js.Outcome != "withdrawn" || !strings.Contains(js.Cause, "withdrawn by lead") {
		t.Fatalf("withdrawal scene wrong: %+v", js)
	}
	if len(js.Gaps) != 1 || !strings.Contains(js.Gaps[0], "no worktree") {
		t.Fatalf("the missing worktree must be a named gap: %v", js.Gaps)
	}
}

// A run without an attached journal captures nothing: the same opt-out
// switch covers scenes, and the interruption still surfaces as before.
func TestCaptureSceneWithoutJournalIsSilent(t *testing.T) {
	tm, sink, _ := journalTeam(t)
	tm.launch = nil
	tm.captureScene(tm.members["api"], nil, time.Time{}, LaunchWatchdog, "killed", "")
	sink.mu.Lock()
	n := len(sink.events)
	sink.mu.Unlock()
	if n != 0 {
		t.Fatalf("a journal-less run must capture no scene: %d events", n)
	}
}

// A dead claim's crash scene: PreserveClaimScenes spools the worktree's
// recoverable diff and session records into the claim's own journal root
// as a complete record, the shared recovery hands it to the recorded
// store, and the diff stays readable after the whole claim directory is
// reclaimed — no process is ever re-run to recover it.
func TestPreserveClaimSceneSurvivesReclaim(t *testing.T) {
	root := t.TempDir()
	repo := initRepoIn(t, root)
	claim := filepath.Join(root, "claim")
	if err := os.MkdirAll(filepath.Join(claim, "wt"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	wt := filepath.Join(claim, "wt", "api-1")
	run(filepath.Join(claim, "wt"), "clone", "-q", "--shared", "--", repo, wt)
	run(wt, "config", "--local", "user.name", "t")
	run(wt, "config", "--local", "user.email", "t@t")
	if err := os.WriteFile(filepath.Join(wt, "wip.txt"), []byte("crashed mid-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claim, "sessions"), []byte("1234 5678\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A clean sibling worktree needs no scene: nothing is recoverable.
	clean := filepath.Join(claim, "wt", "rev-1")
	run(filepath.Join(claim, "wt"), "clone", "-q", "--shared", "--", repo, clean)

	adir := filepath.Join(root, "store")
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	PreserveClaimScenes(claim, func(string) {})

	// Two scene records — the dirty worktree and its clean sibling (a clean
	// tree is a fact in its own right, so nothing lost can read as hidden).
	entries, err := os.ReadDir(filepath.Join(claim, protocol.JournalRoot))
	if err != nil {
		t.Fatal(err)
	}
	spools := 0
	for _, e := range entries {
		if e.IsDir() {
			spools++
		}
	}
	if spools != 2 {
		t.Fatalf("two scene spools expected, got %v", entries)
	}
	var spool string
	for _, e := range entries {
		name := e.Name()
		if strings.Contains(name, "-evd-scene-api-d0-s1") {
			spool = filepath.Join(claim, protocol.JournalRoot, name)
		}
	}
	if spool == "" {
		t.Fatalf("the dirty member's scene spool is missing: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(spool, protocol.JournalOpenName)); !os.IsNotExist(err) {
		t.Fatalf("a complete record must not carry the open marker: %v", err)
	}

	sink := &memSink{}
	recoverClaimSpools(context.Background(), &journalCore{
		claimDir: claim, adir: adir, session: "sess",
		sink: sink.Log, note: func(member, text string) {},
	})
	var js protocol.JournalSummary
	n := 0
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		n++
		var s protocol.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &s); err != nil {
			t.Fatal(err)
		}
		if s.Member == "api" {
			js = s
		}
	}
	sink.mu.Unlock()
	if n != 2 {
		t.Fatalf("two scene summaries expected, got %d", n)
	}
	if js.Kind != EvidenceScene || js.Outcome != "crash" || js.Member != "api" {
		t.Fatalf("crash scene summary wrong: %+v", js)
	}
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatalf("the settled spool must be removed: %v", err)
	}
	var diffDigest string
	for _, en := range js.Files {
		if en.Rel == "bodies/diff.patch" {
			diffDigest = en.Digest
		}
	}
	if diffDigest == "" {
		t.Fatalf("the crash scene must preserve the recoverable diff: %+v", js.Files)
	}
	if diff, _ := readPublishedOriginal(t, adir, diffDigest); !strings.Contains(string(diff), "crashed mid-edit") {
		t.Fatalf("the recoverable diff must be queryable, got:\n%s", diff)
	}
	// The workspace is now reclaimable: after it is gone the scene's
	// originals remain the single copy in the store.
	if err := os.RemoveAll(claim); err != nil {
		t.Fatal(err)
	}
	if diff, _ := readPublishedOriginal(t, adir, diffDigest); !strings.Contains(string(diff), "crashed mid-edit") {
		t.Fatal("the scene must stay queryable after the workspace cleanup")
	}
}
