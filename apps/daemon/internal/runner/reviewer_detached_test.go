package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	reviewCandidateHEAD = "1111111111111111111111111111111111111111"
	reviewFrozenBase    = "2222222222222222222222222222222222222222"
	reviewMovedBase     = "5555555555555555555555555555555555555555"
)

// staleHistoricalReview stands in for the prior round's report so the
// auto-approval case proves the fresh verdict text persisted over it.
const staleHistoricalReview = "prior round approval at the same HEAD"

var reviewPRDigest = prDigest("fixture title", "fixture body")

type fakeReviewWorktrees struct {
	WorktreeManager
	root     string
	head     map[string]string
	fetchSHA string
	cleanups int
	pushes   int
}

// PushSHA trips the interrupted-CI resume flow: nothing there may ever push.
func (f *fakeReviewWorktrees) PushSHA(context.Context, config.Repo, Workspace, string) error {
	f.pushes++
	return errors.New("fixture: detached review flow must not push")
}

func (f *fakeReviewWorktrees) PrepareReview(_ context.Context, ws Workspace, _ string) (Workspace, error) {
	f.prepareScratch(ws)
	return Workspace{Dir: f.scratchDir(ws), BaseSHA: ws.BaseSHA}, nil
}

func (f *fakeReviewWorktrees) prepareScratch(ws Workspace) {
	dir := f.scratchDir(ws)
	_ = os.MkdirAll(dir, 0o700)
	if _, ok := f.head[dir]; !ok {
		f.head[dir] = reviewCandidateHEAD
	}
}

func (f *fakeReviewWorktrees) scratchDir(ws Workspace) string {
	return filepath.Join(filepath.Dir(ws.Dir), ".reviews", filepath.Base(ws.Dir)+"-review1")
}

func (f *fakeReviewWorktrees) Head(_ context.Context, ws Workspace) (string, error) {
	if head, ok := f.head[ws.Dir]; ok {
		return head, nil
	}
	return "", fmt.Errorf("fixture: %s is not a live worktree", ws.Dir)
}

func (f *fakeReviewWorktrees) FetchBase(_ context.Context, _ config.Repo, _ Workspace) (string, error) {
	if f.fetchSHA == "" {
		return reviewFrozenBase, nil
	}
	return f.fetchSHA, nil
}

func (f *fakeReviewWorktrees) CleanupReview(_ context.Context, task, reviewWs Workspace) error {
	if err := validateReviewLayout(task.Dir, reviewWs.Dir); err != nil {
		return err
	}
	f.cleanups++
	delete(f.head, reviewWs.Dir)
	return os.RemoveAll(reviewWs.Dir)
}

type fakeReviewGitHub struct {
	GitHub
	pr merge.PullRequest
}

func (f *fakeReviewGitHub) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return f.GetPR(ctx, repo, number)
}

func (f *fakeReviewGitHub) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	return f.pr, nil
}

type fakeDetachable struct {
	events    chan SessionEvent
	cfg       SessionConfig
	sent      []string
	anchors   []string
	sessionID string
	pid       int
	marker    string
	detaches  int
	closes    int
	onSend    func()
}

func (s *fakeDetachable) Start(_ context.Context, cfg SessionConfig) error {
	s.cfg = cfg
	return nil
}

func (s *fakeDetachable) Send(_ context.Context, content string, _ SendMode) error {
	s.sent = append(s.sent, content)
	if s.onSend != nil {
		s.onSend()
	}
	return nil
}

func (s *fakeDetachable) Abort(context.Context) error { return nil }
func (s *fakeDetachable) Close() error                { s.closes++; return nil }
func (s *fakeDetachable) Events() <-chan SessionEvent { return s.events }
func (s *fakeDetachable) SessionID() string           { return s.sessionID }
func (s *fakeDetachable) ProcessInfo() (int, string)  { return s.pid, s.marker }
func (s *fakeDetachable) SetTurnAnchor(id string)     { s.anchors = append(s.anchors, id) }
func (s *fakeDetachable) Detach() error               { s.detaches++; return nil }

type resumeProbe struct {
	calls int
	err   error
}

func (p *resumeProbe) ready(err error) {
	p.calls++
	p.err = err
}

func (s *fakeDetachable) submitReview(t *testing.T, decision string) {
	t.Helper()
	if !review.ValidDecisionName(s.cfg.reviewDecisionFile) {
		t.Fatalf("missing review decision file in detached session")
	}
	if err := os.WriteFile(filepath.Join(s.cfg.WorkDir, s.cfg.reviewDecisionFile), []byte(decision), 0600); err != nil {
		t.Fatal(err)
	}
}

func approveVerdictText() string {
	return fmt.Sprintf(`{"decision":"APPROVE","baseline":%q,"breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"ok"}`,
		reviewCandidateHEAD)
}

// newReviewerFixture seeds a reviewing task with the detached review layout.
func newReviewerFixture(t *testing.T) (*Engine, store.Task, config.Repo, *fakeReviewWorktrees, string) {
	t.Helper()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	now := time.Now().UTC()
	const repoKey = "testorg/project"
	if _, err := db.GetOrStartCursor(ctx, repoKey, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repoKey, now, []store.Task{{IssueKey: repoKey + "#7",
		Repo: repoKey, IssueNumber: 7, Title: "fixture", Branch: "ck/task-7",
		PRNumber: 21, State: store.Reviewing, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repoKey, State: store.Reviewing})
	if err != nil || len(seeded) != 1 {
		t.Fatalf("seeded reviewing task: %v (%d)", err, len(seeded))
	}
	task := seeded[0]
	// Discovery inserts only the issue identity; branch and PR metadata are
	// attached when the candidate PR is confirmed.
	if _, err := db.UpdateTask(ctx, task.ID, store.Reviewing, func(t *store.Task) error {
		t.Branch, t.PRNumber, t.PRURL = "ck/task-7", 21, "https://github.com/testorg/project/pull/21"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if task, err = db.Task(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(root, "workspaces", "task-7")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	worktrees := &fakeReviewWorktrees{root: root, head: map[string]string{wsDir: reviewCandidateHEAD}}
	repo := config.Repo{Repo: "testorg/project", BaseBranch: "main", MaxReviewRounds: 3,
		MergePolicy: "manual",
		Roles:       config.Roles{Reviewer: config.Role{Backend: "pi", Model: "test-model"}}}
	pr := merge.PullRequest{Number: 21, URL: "https://github.com/testorg/project/pull/21",
		Title: "fixture title", Body: "fixture body", State: "open", HeadSHA: reviewCandidateHEAD,
		HeadBranch: "ck/task-7", BaseBranch: "main", BaseSHA: reviewFrozenBase,
		ChecksGreen: true}
	engine := &Engine{Store: db, GitHub: &fakeReviewGitHub{pr: pr}, Worktrees: worktrees,
		LogRoot: filepath.Join(root, "logs"), ResolveRepo: func(context.Context, string) (config.Repo, error) {
			return repo, nil
		}}
	return engine, task, repo, worktrees, wsDir
}

func reviewerRecord(task *store.Task) store.Run {
	return store.Run{Role: roleReview, Label: "independent review", Attempt: task.ReviewRounds + 1}
}

// seedHotDetachedReview launches the detached reviewer and hot-detaches it
// right after the prompt is sent, leaving an active run and a frozen
// continuation without any terminal log event.
func seedHotDetachedReview(t *testing.T, engine *Engine, task *store.Task, repo config.Repo,
	wsDir string, session *fakeDetachable) store.Run {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	sent := make(chan struct{})
	session.onSend = func() { close(sent) }
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return session }}
	go func() {
		<-sent
		cancel(ErrHotDetach)
	}()
	err := engine.reviewDetached(ctx, task, repo, Workspace{Dir: wsDir}, reviewCandidateHEAD,
		reviewFrozenBase, reviewPRDigest, reviewerRecord(task), "prompt")
	if !errors.Is(err, ErrHotDetach) {
		t.Fatalf("seed hot detach: err = %v, want ErrHotDetach", err)
	}
	run, err := engine.latestRun(t.Context(), task.ID, roleReview)
	if err != nil || run == nil {
		t.Fatalf("latest reviewer run: %v (%v)", run, err)
	}
	return *run
}

func runHasTerminalResult(t *testing.T, logPath string) bool {
	t.Helper()
	file, err := os.Open(logPath)
	if err != nil {
		t.Fatalf("open run log: %v", err)
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	for scan.Scan() {
		var entry struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(scan.Bytes(), &entry) == nil && entry.Type == "result" {
			return true
		}
	}
	return false
}

func TestDetachedReviewerHotDetachPreservesScratchAndRun(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42", sessionID: "sess-1"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
	if _, err := piArgs(session.cfg); err != nil {
		t.Fatalf("create Pi Reviewer session from the production launch configuration: %v", err)
	}
	if session.detaches != 1 || session.closes != 0 {
		t.Fatalf("detaches=%d closes=%d, want detach only", session.detaches, session.closes)
	}
	if len(session.sent) != 1 {
		t.Fatalf("prompt sent %d times, want exactly once", len(session.sent))
	}
	if len(session.anchors) == 0 || session.anchors[len(session.anchors)-1] == "" {
		t.Fatal("missing turn anchor")
	}
	if worktrees.cleanups != 0 {
		t.Fatalf("scratch cleaned %d times during hot detach", worktrees.cleanups)
	}
	// The run stays active for the next owner with its process and session
	// identity persisted, and the binding is on disk.
	if run.Status != "starting" && run.Status != "running" {
		t.Fatalf("run status = %q, want active", run.Status)
	}
	if run.PID != 42 || run.ProcessStartTime != "start-42" {
		t.Fatalf("run process identity = %d/%q", run.PID, run.ProcessStartTime)
	}
	if run.SessionID != "sess-1" {
		t.Fatalf("run session id = %q, want sess-1 persisted before the gap", run.SessionID)
	}
	if _, err := loadReviewContinuation(run, &task); err != nil {
		t.Fatalf("frozen continuation missing after launch: %v", err)
	}
	if runHasTerminalResult(t, run.LogPath) {
		t.Fatal("hot-detached run log must not contain a terminal result")
	}
}

func TestDetachedReviewerResumeLiveWithoutRepeatedPrompt(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	repo.Roles.Reviewer.Model = "default"
	repo.Roles.Reviewer.Sandbox = config.SandboxReadOnly
	engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
	session1 := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session1)
	// Simulate an observation persisted by the previous daemon before detach.
	if _, err := engine.Store.ResolveRunModel(t.Context(), run, "pi-actual"); err != nil {
		t.Fatal(err)
	}
	// The replayed turn finishes through Attach events only.
	events := make(chan SessionEvent, 2)
	events <- SessionEvent{Kind: SessionActivity, Trace: runlogEntryForTest("stderr", 7, 1)}
	session1.submitReview(t, approveVerdictText())
	events <- SessionEvent{Kind: SessionTurnFinished, Text: "已完成审查",
		SessionID: "sess-2", Model: "pi-later", Usage: Usage{In: 10, Out: 5}, SourceSeq: 8, SourceIndex: 2}
	session2 := &fakeDetachable{events: events, sessionID: "sess-2"}
	engine.Detached.Attach = func(_ context.Context, cfg SessionConfig, _ shim.Meta, runID string) (DetachableSession, error) {
		if runID == "" {
			return nil, errors.New("missing run id")
		}
		if cfg.Role != repo.Roles.Reviewer || sessionModel(cfg) != "" {
			t.Fatalf("resumed role = %+v, want %+v", cfg.Role, repo.Roles.Reviewer)
		}
		return session2, nil
	}
	probe := resumeProbe{}
	meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID,
		Kind:  shim.KindDuplex,
		RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: t.TempDir()}
	if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err != nil {
		t.Fatalf("ResumeReviewer: %v", err)
	}
	if probe.calls != 1 || probe.err != nil {
		t.Fatalf("ready called %d times with %v, want once with nil", probe.calls, probe.err)
	}
	if len(session2.sent) != 0 {
		t.Fatalf("resume re-sent the prompt %d times", len(session2.sent))
	}
	if session2.anchors != nil {
		t.Fatal("resume must not re-anchor the turn")
	}
	if session2.detaches != 0 {
		t.Fatalf("successful resume detached %d times", session2.detaches)
	}
	if session2.closes == 0 {
		t.Fatal("resumed session was not closed after the durable outcome")
	}
	if worktrees.cleanups == 0 {
		t.Fatal("scratch was not cleaned after durable completion")
	}
	fresh, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Manual merge policy: the approved verdict becomes ReadyToMerge only
	// after the baseline and CI gates passed before the verdict write.
	if fresh.State != store.ReadyToMerge || fresh.ReviewedSHA != reviewCandidateHEAD || fresh.ReviewRounds != 1 {
		t.Fatalf("task after resume: state=%q reviewed=%q rounds=%d", fresh.State, fresh.ReviewedSHA, fresh.ReviewRounds)
	}
	completed, err := engine.Store.Run(t.Context(), task.ID, run.ID)
	if err != nil || completed.Status != "done" || completed.Model != "pi-actual" {
		t.Fatalf("resumed run = %+v (%v)", completed, err)
	}
	if completed.TokensIn != 10 || completed.TokensOut != 5 {
		t.Fatalf("resumed run usage = %d/%d", completed.TokensIn, completed.TokensOut)
	}
	runs, err := engine.Store.Runs(t.Context(), task.ID, false)
	if err != nil || len(runs) != 1 {
		t.Fatalf("resume created extra runs: %d (%v)", len(runs), err)
	}
	if _, err := loadReviewContinuation(completed, &task); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("continuation should be removed after durable completion: %v", err)
	}
}

func waitVerdictText() string {
	return fmt.Sprintf(`{"decision":"WAIT","baseline":%q,"summary":"## 独立复核报告\n\n## 结论\n\n- 未发现代码缺陷\n- 缺少外部配额审批\n\n## 证据\n\n- git diff --name-status %s %s --\n- go test ./internal/example — passed","decisionBrief":"未发现代码缺陷；缺少外部配额审批；同项检查在基线同样未运行；阻断为外部原因。"}`,
		reviewCandidateHEAD, reviewFrozenBase, reviewCandidateHEAD)
}

// TestDetachedReviewerClaudeStructuredWaitResume pins the #435 Claude
// structured-output resume contract for both the frozen structured sidecar
// and the legacy pre-upgrade sidecar: the persisted flag drives attach-time
// schema configuration, the prompt is never re-sent, and an already-
// normalized structured WAIT keeps its full Markdown report while routing
// through the Lead (Running + Reviewing).
func TestDetachedReviewerClaudeStructuredWaitResume(t *testing.T) {
	text := waitVerdictText()
	verdict, err := review.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Decision != review.Wait || !strings.Contains(verdict.Summary, "## 结论") {
		t.Fatalf("fixture WAIT verdict = %+v", verdict)
	}
	cases := []struct {
		name       string
		freezeFlag bool
		wantSchema string
	}{
		{name: "structured", freezeFlag: true, wantSchema: review.VerdictJSONSchema},
		{name: "legacy", freezeFlag: false, wantSchema: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
			repo.Roles.Reviewer = config.Role{Backend: config.BackendClaude, Model: "claude-sonnet-4-5"}
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			session1 := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42", sessionID: "sess-1"}
			run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session1)
			if tc.freezeFlag {
				if session1.cfg.claudeOutputSchema != review.VerdictJSONSchema {
					t.Fatal("initial Claude launch missed the verdict schema")
				}
				if binding, err := loadReviewContinuation(run, &task); err != nil || !binding.StructuredOutput {
					t.Fatalf("frozen continuation lost the structured-output flag: %+v (%v)", binding, err)
				}
			} else {
				// Legacy sidecar: clear the frozen optional bool and save;
				// JSON omitempty drops the flag like an older sidecar.
				binding, err := loadReviewContinuation(run, &task)
				if err != nil {
					t.Fatal(err)
				}
				binding.StructuredOutput = false
				// Older sessions can replay the verified WAIT that the previous daemon already saved.
				binding.Result = &reviewerTurnResult{Text: text, SessionID: "sess-1"}
				if err := saveReviewContinuation(run, binding); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(continuationPath(run))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(raw), "structured_output") {
					t.Fatal("cleared structured_output flag was not omitted from the sidecar")
				}
			}
			events := make(chan SessionEvent, 1)
			events <- SessionEvent{Kind: SessionTurnFinished, Text: text, SessionID: "sess-1", Model: "claude-actual"}
			session2 := &fakeDetachable{events: events, sessionID: "sess-1"}
			var attachedCfg SessionConfig
			engine.Detached.Attach = func(_ context.Context, cfg SessionConfig, _ shim.Meta, _ string) (DetachableSession, error) {
				attachedCfg = cfg
				return session2, nil
			}
			// The task is active after the WAIT, so the resumed run hands
			// control to the Lead synchronously; park there in stage mode.
			engine.DrainMode = func(context.Context) (string, error) {
				observed, err := engine.Store.Task(t.Context(), task.ID)
				if err != nil || observed.State != store.Running || observed.ResumeState != store.Reviewing {
					t.Fatalf("post-WAIT state at Lead boundary: %+v (%v)", observed, err)
				}
				return "stage", nil
			}
			probe := resumeProbe{}
			meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID,
				Kind:  shim.KindDuplex,
				RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: t.TempDir()}
			if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err != nil {
				t.Fatalf("ResumeReviewer %s WAIT: %v", tc.name, err)
			}
			if probe.calls != 1 || probe.err != nil {
				t.Fatalf("ready called %d times with %v", probe.calls, probe.err)
			}
			if attachedCfg.claudeOutputSchema != tc.wantSchema {
				t.Fatalf("attached cfg schema = %q, want %q", attachedCfg.claudeOutputSchema, tc.wantSchema)
			}
			if attachedCfg.Role.Backend != config.BackendClaude {
				t.Fatalf("attached role backend = %q, want claude", attachedCfg.Role.Backend)
			}
			if len(session2.sent) != 0 {
				t.Fatalf("resume re-sent the prompt %d times", len(session2.sent))
			}
			if session2.closes == 0 || worktrees.cleanups == 0 {
				t.Fatalf("durable WAIT did not tear down: closes=%d cleanups=%d", session2.closes, worktrees.cleanups)
			}
			fresh, err := engine.Store.Task(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The stage drain parked the handoff exactly once: the resume
			// state still names the Reviewing phase and the full Markdown
			// report persists verbatim.
			if fresh.State != store.Queued || fresh.ResumeState != store.Reviewing || fresh.ReviewRounds != 0 {
				t.Fatalf("task after WAIT handoff: state=%q resume=%q rounds=%d", fresh.State, fresh.ResumeState, fresh.ReviewRounds)
			}
			if fresh.ReviewReport != text {
				t.Fatalf("stored review report lost the full Markdown:\n got: %q\nwant: %q", fresh.ReviewReport, text)
			}
			completed, err := engine.Store.Run(t.Context(), task.ID, run.ID)
			if err != nil || completed.Status != "done" {
				t.Fatalf("resumed run = %+v (%v)", completed, err)
			}
			runs, err := engine.Store.Runs(t.Context(), task.ID, false)
			if err != nil || len(runs) != 1 {
				t.Fatalf("resume created extra runs: %d (%v)", len(runs), err)
			}
		})
	}
}

func TestResumeReviewerRoleIgnoresResolvedRunModelMatch(t *testing.T) {
	repo := config.Repo{Roles: config.Roles{Reviewer: config.Role{
		Backend: "pi", Model: "pi-actual", Sandbox: config.SandboxReadOnly,
	}}}
	binding := reviewContinuation{Backend: "pi", ConfiguredModel: "default", Model: "pi-actual"}
	want := config.Role{Backend: "pi", Model: "default"}
	if got := resumeReviewerRole(repo, binding); got != want {
		t.Fatalf("resumed role = %+v, want %+v", got, want)
	}
}

func TestDetachedReviewerOfflineGapExitResume(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	repo.Roles.Reviewer.Model = ""
	session1 := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session1)
	// The old daemon's partial log must not contain a terminal result: the
	// offline resume works from the Attach replay only.
	if runHasTerminalResult(t, run.LogPath) {
		t.Fatal("gap log unexpectedly contains a terminal result")
	}
	// Shim is gone: exit.json exists and Attach replays the finished turn.
	metaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(metaDir, "exit.json"),
		[]byte(`{"exit_code":0,"finished_at":"2026-01-01T00:00:00Z","last_seq":9}`), 0600); err != nil {
		t.Fatal(err)
	}
	attachCalls := 0
	events := make(chan SessionEvent, 1)
	session1.submitReview(t, approveVerdictText())
	events <- SessionEvent{Kind: SessionTurnFinished, Text: "",
		SessionID: "sess-2", Model: "offline-model", Usage: Usage{In: 3, Out: 2}}
	session2 := &fakeDetachable{events: events, sessionID: "sess-2"}
	engine.Detached.Attach = func(_ context.Context, _ SessionConfig, _ shim.Meta, _ string) (DetachableSession, error) {
		attachCalls++
		return session2, nil
	}
	probe := resumeProbe{}
	meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID,
		Kind:  shim.KindDuplex,
		RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: metaDir}
	if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err != nil {
		t.Fatalf("ResumeReviewer offline: %v", err)
	}
	if probe.calls != 1 || probe.err != nil {
		t.Fatalf("ready called %d times with %v, want once with nil", probe.calls, probe.err)
	}
	if attachCalls != 1 {
		t.Fatalf("attach attempted %d times", attachCalls)
	}
	fresh, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.State != store.ReadyToMerge || fresh.ReviewedSHA != reviewCandidateHEAD || fresh.ReviewRounds != 1 {
		t.Fatalf("task after offline resume: state=%q reviewed=%q rounds=%d", fresh.State, fresh.ReviewedSHA, fresh.ReviewRounds)
	}
	if worktrees.cleanups != 1 {
		t.Fatalf("scratch cleaned %d times, want once", worktrees.cleanups)
	}
	completed, err := engine.Store.Run(t.Context(), task.ID, run.ID)
	if err != nil || completed.Status != "done" || completed.Model != "offline-model" || completed.SessionID != "sess-2" {
		t.Fatalf("offline reviewer run = %+v, err = %v", completed, err)
	}
}

func TestResumeReviewerReusesAppliedOutcome(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	session1 := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session1)
	// Persist the typed result as if the old daemon finished the turn and
	// applied the verdict before dying: reuse, no new review, no round bump.
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	binding.Result = &reviewerTurnResult{Text: approveVerdictText(), SessionID: "sess-1",
		TokensIn: 4, TokensOut: 3}
	if err := saveReviewContinuation(run, binding); err != nil {
		t.Fatal(err)
	}
	if updated, uerr := engine.Store.UpdateTask(t.Context(), task.ID, store.Reviewing, func(t *store.Task) error {
		t.ReviewReport = approveVerdictText()
		t.ReviewedBaseSHA = reviewFrozenBase
		t.ReviewedSHA = reviewCandidateHEAD
		t.ReviewRounds++
		return nil
	}); uerr != nil {
		t.Fatal(uerr)
	} else {
		task = updated
	}
	events := make(chan SessionEvent)
	attached := &fakeDetachable{events: events, sessionID: "sess-1"}
	engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
		return attached, nil
	}
	probe := resumeProbe{}
	meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID,
		Kind:  shim.KindDuplex,
		RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: t.TempDir()}
	if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err != nil {
		t.Fatalf("ResumeReviewer applied: %v", err)
	}
	if probe.calls != 1 || probe.err != nil {
		t.Fatalf("ready called %d times with %v, want once with nil", probe.calls, probe.err)
	}
	fresh, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ReviewRounds != 1 {
		t.Fatalf("applied outcome re-incremented review rounds: %d", fresh.ReviewRounds)
	}
	if fresh.State != store.ReadyToMerge {
		t.Fatalf("applied outcome state = %q, want ready_to_merge", fresh.State)
	}
	if worktrees.cleanups == 0 {
		t.Fatal("applied outcome did not clean the scratch")
	}
}

func TestResumeReviewerFinalizesInterruptedCIRoute(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		limit        int
		worker       bool
		stalePlan    bool
		stripRef     bool
		wrongReply   bool
		steer        bool
		autoApproval bool
		repliedFirst bool
		finishedRun  bool
	}{
		{name: "attention"},
		{name: "automatic", limit: 2},
		{name: "queued_reply", action: "reply", limit: 2},
		// The auto-approval case proves the second legitimate reply window:
		// completeReview applies the verdict (rounds 1→2, CI green at the
		// approval check) before the fresh CI failure pauses the route. The
		// zero repair limit keeps that pause on a human attention.
		{name: "queued_reply_after_auto_approval", action: "reply", autoApproval: true},
		{name: "running_reply", action: "reply", limit: 2, worker: true},
		{name: "running_reply_after_plan", action: "reply", limit: 2, worker: true, stalePlan: true},
		// A legal steer after the reply must preserve the accepted reply and
		// still settle the same failed reviewer run.
		{name: "running_reply_then_steer", action: "reply", limit: 2, worker: true, steer: true},
		// The journaled route says the handoff was correlated, but the
		// attention's reviewer_run ref was lost: the reply cannot be proven,
		// so the resume fails closed instead of trusting presentation copy.
		{name: "reply_with_missing_correlation_ref", action: "reply", limit: 2, stripRef: true},
		// The attention was resolved to a different text than the successor
		// carries: an unrelated resolution never proves this successor.
		{name: "reply_with_mismatched_resolution_text", action: "reply", limit: 2, wrongReply: true},
		{name: "cancel_active_run_from_stale_plan", action: "cancel", limit: 2, stalePlan: true},
		// The reply is a preserved successor: the later cancel keeps it.
		{name: "reply_then_cancel", action: "cancel", limit: 2, repliedFirst: true, stalePlan: true},
		// The old daemon finalized the run (failed-check summary intact) but
		// crashed before teardown: settle without refinish, close, clean.
		{name: "cancel_already_finished_run", action: "cancel", limit: 2, finishedRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
			ctx := t.Context()
			repo.MaxCIRepairRounds = tc.limit
			if tc.autoApproval {
				// The fresh CI failure must hit the afterReview auto gate after
				// the verdict persists, not the manual readyForApproval shortcut.
				repo.MergePolicy = "auto-if-green"
			}
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
				// The new turn can produce byte-identical output at the same HEAD.
				current.ReviewReport = approveVerdictText()
				if tc.autoApproval {
					// A distinct historical report proves the fresh verdict
					// persisted over it below.
					current.ReviewReport = staleHistoricalReview
				}
				current.ReviewRounds, current.ReviewedBaseSHA = 1, reviewFrozenBase
				if tc.action != "" {
					current.CIRepairRounds = tc.limit
					current.BaseDriftRounds = 2
					current.ConsecutiveDesignTrips = 3
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.action != "" {
				if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
					lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead"}
					if err := tx.CreateActor(&lead); err != nil || !tc.worker {
						return err
					}
					worker := store.Actor{ID: task.ID + ":worker", TaskID: task.ID, Role: "worker"}
					if err := tx.CreateActor(&worker); err != nil {
						return err
					}
					return tx.StartActorTurn(&store.ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "test"}, nil)
				}); err != nil {
					t.Fatal(err)
				}
			}
			initial := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
			run := seedHotDetachedReview(t, engine, &task, repo, wsDir, initial)
			// Older cases die before the verdict persists (Attempt-1); the
			// auto-approval case dies after completeReview persisted it.
			wantReviewRounds := run.Attempt - 1
			if tc.autoApproval {
				wantReviewRounds = run.Attempt
			}
			binding, err := loadReviewContinuation(run, &task)
			if err != nil {
				t.Fatal(err)
			}
			result := &reviewerTurnResult{Text: approveVerdictText(), SessionID: "sess-1"}
			verdict, err := review.Parse(result.Text)
			if err != nil {
				t.Fatal(err)
			}
			host := engine.GitHub.(*fakeReviewGitHub)
			if tc.autoApproval {
				// CI is green at the approval check inside completeReview and
				// fails only at the subsequent auto gate after the verdict.
				failed := host.pr
				failed.ChecksGreen = false
				failed.Checks = []merge.CheckEvidence{{Name: "compile", Conclusion: "FAILURE"}}
				engine.GitHub = &ciSequenceGitHub{GitHub: host, prs: []merge.PullRequest{host.pr, failed}}
			} else {
				host.pr.ChecksGreen = false
				host.pr.Checks = []merge.CheckEvidence{{Name: "compile", Conclusion: "FAILURE"}}
			}
			writer, err := runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			ws := Workspace{Dir: wsDir, BaseSHA: reviewFrozenBase, Branch: task.Branch}
			scratch := Workspace{Dir: binding.ScratchWorkspace, BaseSHA: reviewFrozenBase}
			err = engine.applyDetachedOutcome(ctx, &task, repo, &run, &binding, ws, scratch,
				&reviewerSession{DetachableSession: initial}, writer, verdict, result, func() {})
			if err == nil || !strings.Contains(err.Error(), "writer closed") || worktrees.cleanups != 0 {
				t.Fatalf("expected interruption after CI routing and before cleanup, got %v (%d cleanups)", err, worktrees.cleanups)
			}
			if tc.autoApproval && (binding.CIRoute == nil || binding.CIRoute.ReviewRounds != wantReviewRounds) {
				t.Fatalf("journaled CI route lost the post-approval round marker: %+v", binding.CIRoute)
			}
			routed, err := engine.Store.Task(ctx, task.ID)
			wantState, wantRounds := store.NeedsInput, 0
			if tc.action != "" {
				wantRounds = tc.limit
			} else if tc.limit > 0 {
				wantState, wantRounds = store.Running, 1
			}
			if err != nil || routed.State != wantState || routed.CIRepairRounds != wantRounds ||
				routed.ReviewRounds != wantReviewRounds || routed.ReviewReport != approveVerdictText() ||
				routed.ReviewedSHA != "" || routed.ApprovedSHA != "" || routed.ReviewedBaseSHA != "" {
				t.Fatalf("CI transition was not durable: %+v (%v)", routed, err)
			}
			if !tc.finishedRun {
				if active, err := engine.Store.Run(ctx, task.ID, run.ID); err != nil || active.Status != "running" {
					t.Fatalf("reviewer run should still be active: %+v (%v)", active, err)
				}
			}
			planned := routed
			if tc.action != "" {
				if tc.repliedFirst {
					routed = applyReviewerCIHumanAction(t, engine.Store, routed, "reply", false, false)
					planned = routed
				}
				routed = applyReviewerCIHumanAction(t, engine.Store, routed, tc.action, tc.stripRef, tc.wrongReply)
				wantState = store.Queued
				wantResume, wantReply := store.Running, "retry after billing was restored"
				wantDrift, wantTrips := planned.BaseDriftRounds, planned.ConsecutiveDesignTrips
				if tc.worker {
					wantState, wantResume = store.Running, ""
				}
				if tc.action == "cancel" {
					wantState, wantRounds = store.Cancelled, 0
					if tc.repliedFirst {
						// Keep the earlier reply and its original counters.
					} else {
						wantReply, wantDrift, wantTrips = "", 2, 3
					}
				}
				if routed.State != wantState || routed.ResumeState != wantResume || routed.ReplyText != wantReply ||
					routed.BaseDriftRounds != wantDrift || routed.ConsecutiveDesignTrips != wantTrips ||
					routed.CIRepairRounds != wantRounds || routed.ReviewRounds != wantReviewRounds {
					t.Fatalf("unexpected HITL successor: %+v, reply=%q", routed, routed.ReplyText)
				}
			}
			if tc.steer {
				if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, task.ID, "steer", hitl.ChannelControlAPI,
						[]byte(`{"text":"Also reproduce the build locally"}`))
					return err
				}); err != nil {
					t.Fatalf("legal steer was not accepted: %v", err)
				}
				if routed, err = engine.Store.Task(ctx, task.ID); err != nil || len(routed.Steering) != 1 ||
					routed.ReplyText != "retry after billing was restored" || routed.State != store.Running {
					t.Fatalf("steer did not preserve the accepted reply: %+v (%v)", routed, err)
				}
			}
			var finishedAtBefore time.Time
			if tc.finishedRun {
				// The old daemon finalized the run (preserving the failed-check
				// summary) but crashed before teardown: binding and scratch stay.
				writer, err := runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
				if err != nil {
					t.Fatal(err)
				}
				run.Status = "failed"
				run.Summary = (&ciFailure{prNumber: task.PRNumber, head: reviewCandidateHEAD,
					summary: "compile (FAILURE)"}).Error()
				if err := writer.Finish(ctx, run); err != nil {
					t.Fatal(err)
				}
				stored, err := engine.Store.Run(ctx, task.ID, run.ID)
				if err != nil || stored.Status != "failed" || stored.FinishedAt == nil {
					t.Fatalf("seed finished run: %+v (%v)", stored, err)
				}
				finishedAtBefore = *stored.FinishedAt
			}
			leadID := store.LeadActorID(task.ID)
			beforeMailbox, err := engine.Store.PendingActorMessages(ctx, task.ID, leadID)
			if err != nil {
				t.Fatal(err)
			}
			// The resumed reviewer must finalize the same failed run without
			// re-reading CI, applying the verdict, or routing CI a second time.
			engine.GitHub = &noReviewerRecoveryPRRead{t: t}
			leadBoundaries := 0
			engine.DrainMode = func(context.Context) (string, error) {
				if tc.worker {
					leadBoundaries++
					if worktrees.cleanups != 1 {
						t.Fatal("Lead started before Reviewer cleanup")
					}
					// Stop before Lead consumes the durable reply. A Running
					// successor still owns the slot in the startup scheduler.
					return "", ErrHotDetach
				}
				if tc.action != "" {
					t.Fatal("non-running HITL successor entered a new phase")
				}
				return "stage", nil
			}
			attached := &fakeDetachable{events: make(chan SessionEvent), sessionID: "sess-1"}
			attaches := 0
			engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
				attaches++
				return attached, nil
			}
			meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex,
				RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: t.TempDir()}
			probe := resumeProbe{}
			if !tc.stalePlan {
				planned = routed
			}
			err = engine.ResumeReviewer(ctx, planned, meta, probe.ready)
			switch {
			case tc.stripRef || tc.wrongReply:
				// Fail closed: nothing attaches, nothing settles, the run and
				// the task successor stay exactly as the human left them.
				active, runErr := engine.Store.Run(ctx, task.ID, run.ID)
				if err == nil || probe.calls != 1 || probe.err != err || attaches != 0 ||
					worktrees.cleanups != 0 || runErr != nil || active.Status != "running" ||
					runHasTerminalResult(t, run.LogPath) {
					t.Fatalf("unprovable CI evidence must fail closed: err=%v, ready=%+v, attaches=%d, cleanups=%d, run=%+v (%v)",
						err, probe, attaches, worktrees.cleanups, active, runErr)
				}
				final, err := engine.Store.Task(ctx, task.ID)
				if err != nil || !reflect.DeepEqual(final, routed) {
					t.Fatalf("failed proof changed the successor: %+v (%v), reply=%q", final, err, final.ReplyText)
				}
				return
			case tc.action == "cancel":
				// Verified cancel evidence settles the same old run exactly
				// once, preserving the failed-check summary; the cancelled task
				// is never reopened and never handed to Lead.
				finished, finErr := engine.Store.Run(ctx, task.ID, run.ID)
				if err != nil || probe.calls != 1 || probe.err != nil || attaches != 1 ||
					attached.closes != 1 || worktrees.cleanups != 1 || worktrees.pushes != 0 ||
					finErr != nil || finished.Status != "failed" ||
					!strings.Contains(finished.Summary, "compile (FAILURE)") {
					t.Fatalf("verified cancel evidence did not settle the old run: err=%v, ready=%+v, attaches=%d, closes=%d, cleanups=%d, run=%+v (%v)",
						err, probe, attaches, attached.closes, worktrees.cleanups, finished, finErr)
				}
				final, err := engine.Store.Task(ctx, task.ID)
				if err != nil || !reflect.DeepEqual(final, routed) {
					t.Fatalf("settlement changed the cancelled task: %+v (%v), reply=%q", final, err, final.ReplyText)
				}
				if _, err := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("settlement should leave the attention resolved: %v", err)
				}
				if tc.finishedRun && !finished.FinishedAt.Equal(finishedAtBefore) {
					t.Fatalf("already finished run was refinished: %v vs %v", finished.FinishedAt, finishedAtBefore)
				}
				// Exactly once: after settlement the binding is gone, so a
				// second resume fails closed without touching anything.
				again := resumeProbe{}
				if err := engine.ResumeReviewer(ctx, planned, meta, again.ready); err == nil ||
					again.calls != 1 || again.err != err || attaches != 1 || attached.closes != 1 ||
					worktrees.cleanups != 1 {
					t.Fatalf("settled run was finalized twice: err=%v, ready=%+v, attaches=%d, closes=%d, cleanups=%d",
						err, again, attaches, attached.closes, worktrees.cleanups)
				}
				settled, err := engine.Store.Run(ctx, task.ID, run.ID)
				if err != nil || settled.Status != "failed" || !strings.Contains(settled.Summary, "compile (FAILURE)") {
					t.Fatalf("second resume changed the settled run: %+v (%v)", settled, err)
				}
				return
			case tc.worker:
				if !errors.Is(err, ErrHotDetach) || leadBoundaries != 1 {
					t.Fatalf("retained slot did not reach Lead after cleanup: err=%v, phase boundaries=%d", err, leadBoundaries)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.action != "" {
				final, err := engine.Store.Task(ctx, task.ID)
				if err != nil || !reflect.DeepEqual(final, routed) {
					t.Fatalf("reviewer changed the HITL successor: %+v (%v), reply=%q", final, err, final.ReplyText)
				}
				if attention, err := engine.Store.OpenAttention(ctx, task.ID); err != nil || attention.Kind != store.NeedsInput {
					t.Fatalf("reviewer should preserve the original blocker: %+v (%v)", attention, err)
				}
				afterMailbox, err := engine.Store.PendingActorMessages(ctx, task.ID, leadID)
				wantMailbox := 1
				replyIndex := 0
				if tc.autoApproval {
					wantMailbox++
					replyIndex++
				}
				if tc.steer {
					// The accepted reply is preserved; the later legal steer is
					// delivered next to it without disturbing either.
					wantMailbox++
				}
				if err != nil || !reflect.DeepEqual(beforeMailbox, afterMailbox) ||
					tc.action == "reply" && (len(afterMailbox) != wantMailbox ||
						afterMailbox[replyIndex].Kind != store.MailboxHumanReply ||
						tc.autoApproval && afterMailbox[0].Kind != store.MailboxReviewOutcome) {
					t.Fatalf("unexpected mailbox: before=%+v after=%+v (%v)", beforeMailbox, afterMailbox, err)
				}
			}
			finished, err := engine.Store.Run(ctx, task.ID, run.ID)
			if err != nil || finished.Status != "failed" || !strings.Contains(finished.Summary, "compile (FAILURE)") ||
				probe.calls != 1 || probe.err != nil || attaches != 1 || attached.closes != 1 ||
				worktrees.cleanups != 1 || worktrees.pushes != 0 {
				t.Fatalf("interrupted reviewer did not finalize: %+v (%v), ready=%+v, closes=%d, cleanups=%d, pushes=%d",
					finished, err, probe, attached.closes, worktrees.cleanups, worktrees.pushes)
			}
			if tc.action == "reply" {
				again := resumeProbe{}
				if err := engine.ResumeReviewer(ctx, routed, meta, again.ready); err == nil ||
					again.calls != 1 || again.err != err || attaches != 1 ||
					attached.closes != 1 || worktrees.cleanups != 1 || !runHasTerminalResult(t, run.LogPath) {
					t.Fatalf("old reviewer was not finalized exactly once: err=%v, ready=%+v, attaches=%d, closes=%d, cleanups=%d",
						err, again, attaches, attached.closes, worktrees.cleanups)
				}
				return
			}
			final, err := engine.Store.Task(ctx, task.ID)
			if tc.limit > 0 {
				wantState = store.Queued
			}
			if err != nil || final.State != wantState || final.ResumeState != store.Running ||
				final.ReviewRounds != wantReviewRounds || final.CIRepairRounds != wantRounds || final.ReviewReport != routed.ReviewReport ||
				final.ReviewedSHA != "" || final.ApprovedSHA != "" || final.ReviewedBaseSHA != "" {
				t.Fatalf("resuming re-applied the review outcome or CI route: %+v (%v)", final, err)
			}
			if messages, err := engine.Store.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID)); err != nil ||
				len(messages) != wantRounds {
				t.Fatalf("unexpected CI messages after resume: %+v (%v)", messages, err)
			}
		})
	}
}

type noReviewerRecoveryPRRead struct {
	GitHub
	t *testing.T
}

func (h *noReviewerRecoveryPRRead) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	h.t.Fatal("resumed Reviewer queried GitHub CI")
	return merge.PullRequest{}, nil
}

func applyReviewerCIHumanAction(t *testing.T, db *store.Store, task store.Task, action string,
	stripRef bool, mismatch ...bool,
) store.Task {
	t.Helper()
	wrongResponse := len(mismatch) != 0 && mismatch[0]
	ctx := t.Context()
	reply := ""
	if action == "reply" {
		reply = "retry after billing was restored"
	}
	payload := map[string]any{"text": reply}
	// Use the exact live Attention from the control-channel request.
	if attention, err := db.OpenAttention(ctx, task.ID); err == nil {
		payload["attention_id"], payload["revision"] = attention.ID, attention.Revision
	} else if !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, task.ID, action, hitl.ChannelControlAPI, data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Corrupt the durable correlation or the linked dialogue evidence.
	if stripRef || wrongResponse {
		if err := db.Change(ctx, func(tx *store.Tx) error {
			if wrongResponse {
				_, err := tx.Exec(`UPDATE actor_mailbox SET payload_json=json_set(payload_json,'$.message',?)
					WHERE task_id=? AND to_actor_id=? AND kind=?`, "an unrelated human answer", task.ID, store.LeadActorID(task.ID), store.MailboxHumanReply)
				return err
			}
			_, err := tx.Exec("UPDATE attentions SET external_refs_json='{}' WHERE task_id=? AND kind='needs_input'", task.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Compare persisted representations, including fields initialized by SQLite.
	successor, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return successor
}

func TestCompleteReviewManualGateRejectsMovedBase(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	// The true latest Git base advanced past the frozen baseline: the manual
	// approval gate must reject before any verdict or ReadyToMerge write.
	worktrees.fetchSHA = reviewMovedBase
	verdict, err := review.Parse(approveVerdictText())
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.completeReview(t.Context(), &task, repo, Workspace{Dir: wsDir},
		reviewCandidateHEAD, reviewFrozenBase, reviewPRDigest, verdict, "report"); err != nil {
		t.Fatalf("completeReview moved base: %v", err)
	}
	fresh, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.State != store.Running || fresh.ReviewedSHA != "" || fresh.ReviewRounds != 0 {
		t.Fatalf("task after moved base: state=%q reviewed=%q rounds=%d", fresh.State, fresh.ReviewedSHA, fresh.ReviewRounds)
	}
	if fresh.BaseDriftRounds != 1 {
		t.Fatalf("base drift rounds = %d, want 1", fresh.BaseDriftRounds)
	}
}

func TestStoredFencedReviewerVerdictRejectsWrongCandidate(t *testing.T) {
	binding := reviewContinuation{
		CandidateHEAD: reviewCandidateHEAD,
		Result: &reviewerTurnResult{Text: "已完成独立复核。\n\n```json\n" +
			`{"decision":"APPROVE","baseline":"` + reviewMovedBase + `","summary":"Verified","breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED"}` + "\n```"},
	}
	if verdict, err := parseStoredReviewerResult(binding); verdict != nil || err == nil || !strings.Contains(err.Error(), "does not match the frozen candidate HEAD") {
		t.Fatalf("wrong candidate: verdict = %+v, error = %v", verdict, err)
	}
}

func TestResumeReviewerFailsClosed(t *testing.T) {
	t.Run("missing-binding", func(t *testing.T) {
		engine, task, repo, _, wsDir := newReviewerFixture(t)
		attachSession := &fakeDetachable{events: make(chan SessionEvent)}
		attachCalled := false
		engine.Detached = &DetachedSessions{Attach: func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
			attachCalled = true
			return attachSession, nil
		}}
		run := seedHotDetachedReview(t, engine, &task, repo, wsDir, &fakeDetachable{events: make(chan SessionEvent)})
		// Remove the frozen binding.
		if err := os.Remove(continuationPath(run)); err != nil {
			t.Fatal(err)
		}
		probe := resumeProbe{}
		meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID,
			Kind: shim.KindDuplex, RunID: fmt.Sprint(run.ID)}
		if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err == nil {
			t.Fatal("ResumeReviewer without a binding must fail closed")
		} else if probe.calls != 1 || probe.err == nil {
			t.Fatalf("ready called %d times with %v", probe.calls, probe.err)
		}
		if attachCalled {
			t.Fatal("attach must not run with an invalid binding")
		}
		if attachSession.closes != 0 || attachSession.detaches != 0 {
			t.Fatal("a rejected binding must not close or detach any handle")
		}
	})
	t.Run("tampered-scratch-layout", func(t *testing.T) {
		engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
		run := seedHotDetachedReview(t, engine, &task, repo, wsDir,
			&fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "m"})
		// Tamper with the binding: point the scratch outside .reviews.
		binding, err := loadReviewContinuation(run, &task)
		if err != nil {
			t.Fatal(err)
		}
		binding.ScratchWorkspace = filepath.Join(worktrees.root, "elsewhere")
		if err := saveReviewContinuation(run, binding); err != nil {
			t.Fatal(err)
		}
		attachSession := &fakeDetachable{events: make(chan SessionEvent)}
		engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
			return attachSession, nil
		}
		probe := resumeProbe{}
		meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID,
			Kind:  shim.KindDuplex,
			RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "m"}
		if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err == nil {
			t.Fatal("ResumeReviewer with a tampered binding must fail closed")
		} else if !strings.Contains(err.Error(), "not a detached review checkout") {
			t.Fatalf("tampered binding error = %v", err)
		}
		if attachSession.closes != 0 {
			t.Fatal("a rejected binding must not close any handle")
		}
	})
	t.Run("candidate-head-mismatch", func(t *testing.T) {
		engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
		run := seedHotDetachedReview(t, engine, &task, repo, wsDir,
			&fakeDetachable{events: make(chan SessionEvent)})
		// The candidate advanced after the old review: the scratch HEAD no
		// longer matches the frozen candidate.
		scratch := worktrees.scratchDir(Workspace{Dir: wsDir})
		worktrees.head[scratch] = "9999999999999999999999999999999999999999"
		attachSession := &fakeDetachable{events: make(chan SessionEvent)}
		engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
			return attachSession, nil
		}
		probe := resumeProbe{}
		meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID,
			Kind: shim.KindDuplex, RunID: fmt.Sprint(run.ID)}
		if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err == nil {
			t.Fatal("ResumeReviewer with a candidate mismatch must fail closed")
		} else if !strings.Contains(err.Error(), "frozen candidate") {
			t.Fatalf("candidate mismatch error = %v", err)
		}
		if attachSession.closes != 0 {
			t.Fatal("a rejected binding must not close any handle")
		}
	})
	t.Run("wrong-child-identity", func(t *testing.T) {
		engine, task, repo, _, wsDir := newReviewerFixture(t)
		run := seedHotDetachedReview(t, engine, &task, repo, wsDir,
			&fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"})
		attachSession := &fakeDetachable{events: make(chan SessionEvent)}
		engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
			return attachSession, nil
		}
		probe := resumeProbe{}
		meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID,
			Kind:  shim.KindDuplex,
			RunID: fmt.Sprint(run.ID), ChildPID: 43, ChildStartTime: "other"}
		if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err == nil {
			t.Fatal("ResumeReviewer with a wrong child identity must fail closed")
		} else if probe.calls != 1 || probe.err == nil {
			t.Fatalf("ready called %d times with %v", probe.calls, probe.err)
		}
		if attachSession.closes != 0 || attachSession.detaches != 0 {
			t.Fatal("a rejected shim must not be closed or detached")
		}
	})
}

// TestResumeReviewerOfflineTurnFailureFinishesRunBeforeFail proves that a
// determinate offline turn failure durably finishes the run row (failed
// status with the redacted cause) BEFORE the driver is closed, and that
// ready is signalled once with the error instead of silently replaying.
func TestResumeReviewerOfflineTurnFailureFinishesRunBeforeFail(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir,
		&fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"})
	metaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(metaDir, "exit.json"),
		[]byte(`{"exit_code":1,"finished_at":"2026-01-01T00:00:00Z","last_seq":9}`), 0600); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("reviewer backend crashed: git exited 128 (details redacted)")
	events := make(chan SessionEvent, 1)
	events <- SessionEvent{Kind: SessionExited, Err: cause}
	session2 := &fakeDetachable{events: events, sessionID: "sess-2"}
	engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
		return session2, nil
	}
	probe := resumeProbe{}
	meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex,
		RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: metaDir}
	// e.fail settles the attention state; a successfully settled failure is
	// ready(nil), and the durable run row must carry the failed status.
	if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err != nil {
		t.Fatalf("ResumeReviewer offline turn failure: %v", err)
	}
	if probe.calls != 1 || probe.err != nil {
		t.Fatalf("ready called %d times with %v, want once with nil after settled failure", probe.calls, probe.err)
	}
	if session2.closes == 0 || session2.detaches != 0 {
		t.Fatalf("driver closes=%d detaches=%d, want close only after the durable failure", session2.closes, session2.detaches)
	}
	completed, err := engine.Store.Run(t.Context(), task.ID, run.ID)
	if err != nil || completed.Status != "failed" {
		t.Fatalf("failed run status = %v (%v)", completed.Status, err)
	}
	if !strings.Contains(completed.Summary, "git exited 128") {
		t.Fatalf("failed run summary lost the redacted cause: %q", completed.Summary)
	}
}

func runlogEntryForTest(kind string, seq uint64, index uint32) runlog.Entry {
	return runlog.Entry{Type: kind, SourceSeq: seq, SourceIndex: index}
}

// TestDetachedReviewerChangesRequiredMilestoneSurvivesReopen pins the
// ordinary changes-required interruption window (issue #224): the Running
// verdict and its review milestone commit together and the milestone
// persists across a hard store reopen independently of any shim resume;
// the legacy admission still refuses a shim whose task already left the
// reviewing phase, and the refusal leaves the accepted milestone untouched.
func TestDetachedReviewerChangesRequiredMilestoneSurvivesReopen(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	raw := changesVerdictText("missing test")
	binding.Result = &reviewerTurnResult{Text: raw, SessionID: "sess-1"}
	if err := saveReviewContinuation(run, binding); err != nil {
		t.Fatal(err)
	}
	verdict, err := review.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	engine.Publisher = audit.NewPublisher(engine.Store, nil, engine.ResolveRepo, nil)
	if err := engine.completeReview(t.Context(), &task, repo, Workspace{Dir: wsDir},
		binding.CandidateHEAD, binding.FrozenBase, binding.PRDigest, verdict, raw, run.ID); err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("review/run=%d", run.ID)
	if err := engine.Store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(filepath.Join(wsDir, "..", "..", "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	engine.Store = reopened
	task, err = reopened.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != store.Running || task.ReviewRounds != 1 {
		t.Fatalf("reopened task = %s rounds=%d", task.State, task.ReviewRounds)
	}
	events, err := engine.Store.AuditEvents(t.Context(), 10)
	if err != nil || len(events) != 1 || events[0].Key != key {
		t.Fatalf("reopened review outbox = %+v, %v (want exactly %s)", events, err, key)
	}
	engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
		return &fakeDetachable{events: make(chan SessionEvent), sessionID: "sess-1"}, nil
	}
	meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex,
		RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: t.TempDir()}
	probe := resumeProbe{}
	if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err == nil ||
		!strings.Contains(err.Error(), "does not belong to the reviewing task") {
		t.Fatalf("Running shim resume err = %v, want the legacy admission refusal", err)
	}
	if probe.calls != 1 || probe.err == nil {
		t.Fatalf("ready calls=%d err=%v, want once with the refusal", probe.calls, probe.err)
	}
	if events, err = engine.Store.AuditEvents(t.Context(), 10); err != nil || len(events) != 1 || events[0].Key != key {
		t.Fatalf("refusal disturbed the accepted milestone: %+v, %v", events, err)
	}
}
