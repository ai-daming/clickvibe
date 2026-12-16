package runner

// Issue #425 regression: the review entry must not attach any patch text to
// the reviewer's first turn. The prompt carries the review gate's authoritative
// frozen base and candidate head, and the detached reviewer reads the exact
// committed change on demand through the fixed explicit Git range inside its
// scratch checkout. The fixture below commits a real synthetic diff larger
// than the hosted Codex single-turn input limit (1,048,576 characters) and
// drives the actual Engine review entry through the detached session-start
// seam, so the assertions see exactly what the provider would receive.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// codexTurnInputLimit is the hosted Codex single-turn input limit that
// rejected the v1.8.0 production review turn (issue #425).
const codexTurnInputLimit = 1_048_576

// The designated changed file carries a marker that exists ONLY inside the
// committed diff: a prompt containing it would mean raw patch text rode along,
// and the fake reviewer can only see it by reading the committed content.
const (
	gitRangeChangedFile    = "docs/designated-change.md"
	gitRangeChangedMarker  = "DESIGNATED-CHANGE-MARKER-425-only-in-committed-file"
	gitRangeBulkDir        = "bulk"
	gitRangeBulkLinePrefix = "bulk synthetic line 425 padding padding padding "
)

// gitRangeReviewer is the fake detached reviewer session. Send is the actual
// session-start seam: the daemon hands the first-turn prompt to the provider
// here, so the size and content assertions observe the real turn input. The
// fake reviewer then acts like the real one: it inventories the changed paths
// with the explicit two-dot range, reads the designated changed file from the
// candidate scratch, and returns a verdict bound to the frozen head.
type gitRangeReviewer struct {
	t       *testing.T
	events  chan SessionEvent
	session string

	starts   int
	sent     int
	prompt   string
	workDir  string
	baseSHA  string
	headSHA  string
	sawRange bool
}

func (s *gitRangeReviewer) Start(_ context.Context, cfg SessionConfig) error {
	s.starts++
	s.workDir = cfg.WorkDir
	return nil
}

func (s *gitRangeReviewer) Send(_ context.Context, content string, _ SendMode) error {
	s.sent++
	s.prompt = content
	// The prompt must carry the exact frozen endpoints the review is judged on.
	for _, field := range []string{"Frozen base SHA: ", "Frozen head SHA: "} {
		line, ok := cutPromptLine(s.prompt, field)
		if !ok {
			s.t.Fatalf("reviewer prompt is missing %q", field)
		}
		sha := strings.TrimSpace(strings.TrimPrefix(line, field))
		if len(sha) != 40 || strings.IndexFunc(sha, func(r rune) bool {
			return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
		}) >= 0 {
			s.t.Fatalf("prompt field %q does not name a full SHA: %q", field, sha)
		}
		if field == "Frozen base SHA: " {
			s.baseSHA = sha
		} else {
			s.headSHA = sha
		}
	}
	// Inventory the changed paths exactly as the prompt instructs, then read
	// the designated changed file through the fixed explicit range.
	out := gitRangeGit(s.t, s.workDir, "diff", "--name-status", "-M", s.baseSHA, s.headSHA, "--")
	if !strings.Contains(out, gitRangeChangedFile) || !strings.Contains(out, gitRangeBulkDir+"/") {
		s.t.Fatalf("changed-path inventory over the frozen range missed the committed files: %s", out)
	}
	fileContent := gitRangeGit(s.t, s.workDir, "show", s.headSHA+":"+gitRangeChangedFile)
	if strings.Contains(fileContent, gitRangeChangedMarker) {
		s.sawRange = true
	}
	verdict := fmt.Sprintf(`{"decision":"APPROVE","baseline":%q,"breakerState":"NORMAL","scopeAudit":"COMPLETE","summary":"verified the designated change via the frozen Git range","decisionBrief":"ok"}`, s.headSHA)
	s.events <- SessionEvent{Kind: SessionTurnFinished, Text: verdict, SessionID: s.session}
	return nil
}

func (s *gitRangeReviewer) Abort(context.Context) error { return nil }
func (s *gitRangeReviewer) Close() error                { return nil }
func (s *gitRangeReviewer) Events() <-chan SessionEvent { return s.events }
func (s *gitRangeReviewer) SessionID() string           { return s.session }
func (s *gitRangeReviewer) ProcessInfo() (int, string)  { return 0, "" }
func (s *gitRangeReviewer) SetTurnAnchor(string)        {}
func (s *gitRangeReviewer) Detach() error               { return nil }

func cutPromptLine(prompt, field string) (string, bool) {
	index := strings.Index(prompt, field)
	if index < 0 {
		return "", false
	}
	line := prompt[index:]
	if end := strings.IndexAny(line, "\r\n"); end >= 0 {
		line = line[:end]
	}
	return line, true
}

// gitRangeGit runs a strictly read-only git command inside the scratch
// checkout, like a real reviewer would.
func gitRangeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
	}
	return string(out)
}

// commitOversizedCandidate writes the designated changed file plus a synthetic
// bulk file whose committed diff alone exceeds the hosted turn input limit,
// commits on the retained issue branch, and returns the candidate head.
func commitOversizedCandidate(t *testing.T, f *strictFixture, ws Workspace) string {
	t.Helper()
	git := f.git
	if err := os.MkdirAll(filepath.Join(ws.Dir, gitRangeBulkDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws.Dir, filepath.Dir(gitRangeChangedFile)), 0o700); err != nil {
		t.Fatal(err)
	}
	// >1,048,576 characters of committed new content: the old eager diff
	// attachment pushed the whole first turn past the provider input limit.
	var bulk strings.Builder
	for i := 0; i < 42000; i++ {
		fmt.Fprintf(&bulk, "%s%06d\n", gitRangeBulkLinePrefix, i)
	}
	if err := os.WriteFile(filepath.Join(ws.Dir, gitRangeBulkDir, "payload.txt"), []byte(bulk.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws.Dir, gitRangeChangedFile), []byte("# designated change\n\n"+gitRangeChangedMarker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(ws.Dir, "add", ".")
	git(ws.Dir, "commit", "-m", "oversized synthetic candidate")
	head := git(ws.Dir, "rev-parse", "HEAD")
	git(ws.Dir, "push", "origin", "refs/heads/"+strictIssueBranch+":refs/heads/"+strictIssueBranch)
	return head
}

func gitRangeCommittedDiffSize(t *testing.T, f *strictFixture, ws Workspace, base, head string) int {
	t.Helper()
	return len(gitRangeGit(t, ws.Dir, "diff", "--no-ext-diff", "--full-index", base, head, "--"))
}

// runGitRangeReview seeds a Reviewing task for the oversized candidate and
// drives the actual Engine review entry through the detached reviewer seam.
func runGitRangeReview(t *testing.T, f *strictFixture, queue bool, priorReport string) (*gitRangeReviewer, store.Task, string, string, Workspace) {
	t.Helper()
	if queue {
		f.repo.GitMergeQueue = &config.GitMergeQueue{}
	}
	frozen := f.originBase()
	ws, err := f.engine.Worktrees.Prepare(f.ctx, f.repo, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	head := commitOversizedCandidate(t, f, ws)
	f.seedPR17()
	if queue {
		// A queue repo reviews against the pinned merge-base while the
		// hosted checks are still pending and the platform base may move.
		f.host.pr.ChecksGreen, f.host.pr.ChecksPending = false, true
	}
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedBaseSHA, task.ResumeState = frozen, store.Reviewing
		if priorReport != "" {
			task.ReviewReport, task.ReviewRounds = priorReport, 1
		}
	})
	task := f.claimQueued()
	if queue {
		// The platform target moves after Done froze the merge-base; the
		// queue review record stays pinned to the frozen base.
		f.advanceOrigin("queue target moves")
		f.engine.CIWaitLimit = 50 * time.Millisecond
		f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }
	}
	session := &gitRangeReviewer{t: t, events: make(chan SessionEvent, 1), session: "sess-git-range"}
	f.engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return session }}
	if err := f.engine.review(f.ctx, &task, f.repo); err != nil {
		t.Fatalf("review entry: %v", err)
	}
	if queue {
		parked := taskOf(t, f, task.ID)
		if parked.CIWait == nil || parked.CIWait.DeferredReview == nil || parked.ReviewedSHA != "" {
			t.Fatalf("pending queue review lost its deferred verdict: %s", parked.State)
		}
		f.host.pr.ChecksGreen, f.host.pr.ChecksPending = true, false
		f.engine.CIWaitLimit = 5 * time.Second
		task = f.claimDueCIWait(parked)
		if err := f.engine.review(f.ctx, &task, f.repo); err != nil {
			t.Fatal(err)
		}
		if session.sent != 1 {
			t.Fatalf("green resume dispatched %d reviews", session.sent)
		}
	}
	return session, task, frozen, head, ws
}

// TestDetachedReviewerFirstTurnReadsGitRangeNotPatch reproduces issue #425
// end to end: with the eager diff attachment, the first reviewer turn exceeded
// the hosted Codex input limit and never ran. The review entry now prompts
// from the frozen base and head only, and the reviewer reads the committed
// change on demand from its detached scratch through the fixed range.
func TestDetachedReviewerFirstTurnReadsGitRangeNotPatch(t *testing.T) {
	f := newStrictFixture(t, "manual")
	const priorFinding = "PRIOR-FINDING-425 reproduce the earlier blocker first"
	prior := fmt.Sprintf(`{"decision":"CHANGES_REQUIRED","baseline":%q,"summary":%q,
		"breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED"}`, "0000000000000000000000000000000000000000", priorFinding)
	session, task, frozen, head, ws := runGitRangeReview(t, f, false, prior)

	if session.sent != 1 || session.starts != 1 {
		t.Fatalf("reviewer session starts=%d sends=%d, want exactly one first turn", session.starts, session.sent)
	}
	diffSize := gitRangeCommittedDiffSize(t, f, ws, frozen, head)
	t.Logf("committed diff size: %d characters; first-turn prompt: %d characters (limit %d)",
		diffSize, len(session.prompt), codexTurnInputLimit)
	if diffSize <= codexTurnInputLimit {
		t.Fatalf("fixture committed diff is only %d characters, want > %d", diffSize, codexTurnInputLimit)
	}
	if len(session.prompt) >= codexTurnInputLimit {
		t.Fatalf("reviewer first-turn prompt is %d characters, limit %d; the eager diff attachment is back",
			len(session.prompt), codexTurnInputLimit)
	}
	if session.baseSHA != frozen || session.headSHA != head {
		t.Fatalf("prompt endpoints drifted from the review gate: base %q != %q or head %q != %q",
			session.baseSHA, frozen, session.headSHA, head)
	}
	for _, stale := range []string{
		"Exact committed diff:",           // the removed eager attachment heading
		gitRangeChangedMarker,             // unique content from inside the committed diff
		gitRangeBulkLinePrefix + "000000", // raw bulk patch text
	} {
		if strings.Contains(session.prompt, stale) {
			t.Fatalf("reviewer prompt still carries diff attachment %q", stale)
		}
	}
	for _, want := range []string{
		"git diff --name-status -M " + frozen + " " + head + " --",
		"No patch text is attached",
		// The ordinary green-CI premise and prior review context survive.
		"required checks for this exact candidate passed",
		priorFinding,
	} {
		if !strings.Contains(strings.Join(strings.Fields(session.prompt), " "), want) {
			t.Fatalf("reviewer prompt is missing %q", want)
		}
	}
	if !session.sawRange {
		t.Fatal("fake reviewer could not read the designated changed file via the frozen range in the scratch")
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil || current.State != store.ReadyToMerge || current.ReviewedSHA != head ||
		current.ReviewedBaseSHA != frozen || current.ReviewRounds != 2 {
		t.Fatalf("daemon did not process the bound verdict: state=%q reviewed=%q base=%q rounds=%d (%v)",
			current.State, current.ReviewedSHA, current.ReviewedBaseSHA, current.ReviewRounds, err)
	}
	run, err := f.engine.latestRun(f.ctx, task.ID, roleReview)
	if err != nil || run == nil || run.Status != "done" {
		t.Fatalf("reviewer run = %+v, err = %v", run, err)
	}
	if _, statErr := os.Stat(session.workDir); !os.IsNotExist(statErr) {
		t.Fatalf("scratch checkout %s was not cleaned after the durable outcome: %v", session.workDir, statErr)
	}
}

// TestDetachedReviewerQueuePinsPinnedMergeBaseRange covers the queue path:
// the prompt pins the review record to the merge-base frozen at Done even
// after origin/<base> moved, and the reviewer still reads the change through
// that pinned explicit range while hosted checks are pending.
func TestDetachedReviewerQueuePinsPinnedMergeBaseRange(t *testing.T) {
	f := newStrictFixture(t, "manual")
	session, task, frozen, head, _ := runGitRangeReview(t, f, true, "")

	if len(session.prompt) >= codexTurnInputLimit {
		t.Fatalf("queue reviewer first-turn prompt is %d characters, limit %d", len(session.prompt), codexTurnInputLimit)
	}
	if session.baseSHA != frozen || session.headSHA != head {
		t.Fatalf("queue prompt endpoints drifted from the pinned merge-base: base %q != %q or head %q != %q",
			session.baseSHA, frozen, session.headSHA, head)
	}
	moved := f.originBase()
	if moved == frozen {
		t.Fatal("fixture did not advance the origin base past the pinned merge-base")
	}
	for _, want := range []string{
		"pinned this review at merge-base " + shortSHA(frozen),
		"native Git merge queue",
		"Frozen base SHA: " + frozen,
		"Frozen head SHA: " + head,
	} {
		if !strings.Contains(session.prompt, want) {
			t.Fatalf("queue reviewer prompt is missing %q", want)
		}
	}
	if strings.Contains(session.prompt, moved) {
		t.Fatal("queue reviewer prompt leaked the moved platform base instead of the pinned merge-base")
	}
	if !session.sawRange {
		t.Fatal("queue fake reviewer could not read the designated changed file via the pinned range")
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil || current.State != store.ReadyToMerge || current.ReviewedSHA != head ||
		current.ReviewedBaseSHA != frozen {
		t.Fatalf("queue daemon did not process the bound verdict: state=%q reviewed=%q base=%q (%v)",
			current.State, current.ReviewedSHA, current.ReviewedBaseSHA, err)
	}
}
