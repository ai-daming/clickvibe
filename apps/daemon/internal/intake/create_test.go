package intake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// unsentFailure mirrors the adapter's positively typed pre-send failure: it
// wraps github.ErrIntakeIssueUnsent, so errors.Is is the only matching path.
func unsentFailure() error {
	return fmt.Errorf("create intake issue: %w (connection failed before any request byte was written): "+
		"dial tcp 203.0.113.9:443: connect: connection refused", github.ErrIntakeIssueUnsent)
}

// ambiguousTLSFailure mirrors a generic CLI TLS text outcome, which never
// carries the unsent sentinel.
func ambiguousTLSFailure() error {
	return errors.New("create intake issue: outcome uncertain: TLS handshake timeout")
}

// createGitHub is the IssueClient fixture counting every dispatch and every
// reconciliation read, so tests verify actual attempt, POST and lookup
// counts.
type createGitHub struct {
	IssueClient
	matches    []github.IntakeIssue
	lookupErr  error
	beforeRead func()
	postErr    func(attempt int) error

	posts      int
	postTitles []string
	postBodies []string

	lookups        int
	lookupRepos    []string
	lookupMarkers  []string
	lookupStarts   []time.Time
	lookupDeadline bool
}

func (g *createGitHub) CreateIntakeIssue(_ context.Context, _ config.Repo, title, body string) (github.CreatedIssue, error) {
	g.posts++
	g.postTitles = append(g.postTitles, title)
	g.postBodies = append(g.postBodies, body)
	if g.postErr != nil {
		if err := g.postErr(g.posts); err != nil {
			return github.CreatedIssue{}, err
		}
	}
	return github.CreatedIssue{Number: 42, URL: "https://github.com/acme/app/issues/42"}, nil
}

func (g *createGitHub) FindIntakeIssuesForReconciliation(ctx context.Context, repo config.Repo, marker string, startedAt time.Time) ([]github.IntakeIssue, error) {
	g.lookups++
	g.lookupRepos = append(g.lookupRepos, repo.Repo)
	g.lookupMarkers = append(g.lookupMarkers, marker)
	g.lookupStarts = append(g.lookupStarts, startedAt)
	if _, ok := ctx.Deadline(); ok {
		g.lookupDeadline = true
	}
	if g.beforeRead != nil {
		g.beforeRead()
	}
	return g.matches, g.lookupErr
}

func (g *createGitHub) ListIntakeIssues(context.Context, config.Repo) ([]github.IntakeIssue, error) {
	return nil, nil
}

// createAgent fakes the summary turn behind the normal entry point.
type createAgent struct{ calls int }

func (a *createAgent) Intake(context.Context, intakeagent.Request) (intakeagent.Result, error) {
	a.calls++
	return intakeagent.Result{
		Intent: intakeagent.IntentComplete, DecisionMessageID: "original", DecisionSenderOpenID: "requester",
		Draft: &intakeagent.Draft{
			Title: "任务列表增加项目筛选", Goal: "任务列表支持按项目筛选",
			ProblemEvidence: "任务列表缺少项目筛选", NonGoals: "不改变权限模型",
			AcceptanceCriteria: "- 任务列表可以按项目筛选",
		},
	}, nil
}

func (*createAgent) Dedupe(context.Context, intakeagent.DedupeRequest) (intakeagent.DedupeResult, error) {
	return intakeagent.DedupeResult{}, nil
}

// startDirectCreate opens a session through the normal entry point with the
// direct-create authorization, ready for the worker to summarize.
func startDirectCreate(t *testing.T, s *Service, conversation string) Session {
	t.Helper()
	session, err := s.Start(t.Context(), "", "", Create{Repo: "acme/app", Origin: &Origin{
		Connector: "feishu:bot", Conversation: conversation, Requester: "requester",
	}, Input: Input{ID: "original", Kind: "message", Text: "请新建 Issue：新增项目下拉筛选"}})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

// runCreateWorker drives one worker pass over due work, the same entry point
// the daemon loop uses.
func runCreateWorker(t *testing.T, s *Service, g *createGitHub, a *createAgent) {
	t.Helper()
	s.runDue(t.Context(), WorkerOptions{GitHub: g, Agent: a})
}

// rewindDue makes due work runnable again without waiting out the backoff.
func rewindDue(t *testing.T, s *Service, id string) {
	t.Helper()
	row, _ := loadIntakeRecord(t, s.DB, id)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, _ *record) error {
		row.NextAt = nowMilli() - 1000
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func resumeRequester(t *testing.T, s *Service, id string) {
	t.Helper()
	_, r := loadIntakeRecord(t, s.DB, id)
	if _, err := s.Add(t.Context(), "", id, Input{
		ID: fmt.Sprintf("resume-%d", nowMilli()), Kind: "resume", Actor: "requester", Revision: r.Revision,
	}); err != nil {
		t.Fatalf("requester resume: %v", err)
	}
}

// assertCreateJournal verifies the journal any dispatch must have persisted
// before its POST.
func assertCreateJournal(t *testing.T, r record, marker string) {
	t.Helper()
	if !trustworthyIntakeMarker(r.CreateMarker) {
		t.Fatalf("journal marker not canonical: %q", r.CreateMarker)
	}
	if marker != "" && r.CreateMarker != marker {
		t.Fatalf("marker changed across attempts: %q != %q", r.CreateMarker, marker)
	}
	if r.CreateTitle == "" || r.CreateBody == "" || r.CreateRepo != "acme/app" || r.CreateBranch != "dev" || r.CreateDispatchedAt <= 0 {
		t.Fatalf("journal incomplete: %+v", r)
	}
}

func lastAssistantText(t *testing.T, s *Service, id string) string {
	t.Helper()
	_, r := loadIntakeRecord(t, s.DB, id)
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if m := r.Messages[i]; m.Role == intakeagent.RoleAssistant {
			return m.Text
		}
	}
	return ""
}

func TestIntakeMarkerShapeMatchesCanonicalLine(t *testing.T) {
	for range 20 {
		marker, err := newIntakeMarker()
		if err != nil {
			t.Fatal(err)
		}
		if !trustworthyIntakeMarker(marker) || len(marker) != createPayloadOverhead-2 {
			t.Fatalf("generated marker %q is not canonical", marker)
		}
	}
	if trustworthyIntakeMarker("<!-- clickvibe-intake-create:ABC -->") ||
		trustworthyIntakeMarker("text <!-- clickvibe-intake-create:0123456789abcdef0123456789abcdef -->") {
		t.Fatal("non-canonical marker accepted")
	}
	if body := joinCreatePayload("body", "<!-- x -->"); body != "body\n\n<!-- x -->" {
		t.Fatalf("payload join changed: %q", body)
	}
}

func TestIntakeCreateUnsentRetryReusesMarkerAndSucceeds(t *testing.T) {
	db, path := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(attempt int) error {
		if attempt == 1 {
			return unsentFailure()
		}
		return nil
	}}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	row, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusRetrying || r.Writing || !r.CreateUnsent || r.CreateAttempts != 1 || g.posts != 1 || g.lookups != 0 {
		t.Fatalf("after unsent dispatch: status=%s writing=%t attempts=%d posts=%d lookups=%d", r.Status, r.Writing, r.CreateAttempts, g.posts, g.lookups)
	}
	assertCreateJournal(t, r, "")
	marker := r.CreateMarker
	if !strings.HasSuffix(g.postBodies[0], "\n\n"+marker) {
		t.Fatal("first POST lacked the persisted marker line")
	}
	if row.NextAt <= nowMilli() {
		t.Fatalf("unsent failure did not schedule the single backoff: %d", row.NextAt)
	}
	if !strings.Contains(r.Error, "创建 Issue 未发出") || !strings.Contains(r.Error, "connection refused") {
		t.Fatalf("phase or cause missing from error: %q", r.Error)
	}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.Status != statusCompleted || r.IssueKey != "acme/app#42" || g.posts != 2 || g.lookups != 0 {
		t.Fatalf("after retry: status=%s issue=%s posts=%d lookups=%d", r.Status, r.IssueKey, g.posts, g.lookups)
	}
	if g.postBodies[0] != g.postBodies[1] || g.postTitles[0] != g.postTitles[1] {
		t.Fatal("retry did not POST the exact recorded payload")
	}
	if r.CreateMarker != "" || r.CreateBody != "" || r.CreateDispatchedAt != 0 || r.LookedUp {
		t.Fatalf("completed write kept the journal: %+v", r)
	}
	// The same durable file keeps the settled state across a restart.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, r := loadIntakeRecord(t, reopened, session.ID); r.Status != statusCompleted {
		t.Fatalf("restart lost the settled state: %s", r.Status)
	}
}

func TestIntakeCreateUnsentTwiceNeverAutoRetriesThird(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return unsentFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	_, first := loadIntakeRecord(t, db, session.ID)
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	row, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusPaused || g.posts != 2 || row.NextAt != 0 {
		t.Fatalf("exhaustion: status=%s posts=%d next=%d", r.Status, g.posts, row.NextAt)
	}
	if !strings.HasSuffix(g.postBodies[1], "\n\n"+first.CreateMarker) || r.CreateAttempts != 1 {
		t.Fatalf("budget or marker reuse broken: attempts=%d", r.CreateAttempts)
	}
	sess, err := s.Get(t.Context(), "", session.ID)
	if err != nil || len(sess.Actions) != 2 || sess.Actions[0] != "resume" || sess.Actions[1] != "cancel" {
		t.Fatalf("exhausted actions: %+v, %v", sess.Actions, err)
	}
	for range 3 {
		// The exhausted row is unscheduled: the real loop never picks it.
		runCreateWorker(t, s, g, a)
	}
	if g.posts != 2 {
		t.Fatalf("autonomous third dispatch happened: posts=%d", g.posts)
	}
	// An explicit requester resume is the only way a third POST happens.
	resumeRequester(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, r = loadIntakeRecord(t, db, session.ID)
	if g.posts != 3 || r.Status != statusPaused {
		t.Fatalf("explicit resume dispatch: posts=%d status=%s", g.posts, r.Status)
	}
}

func TestIntakeCreateAmbiguousTLSTextNeverReplays(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return ambiguousTLSFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusWriteUnknown || r.Writing || g.posts != 1 {
		t.Fatalf("ambiguous outcome: status=%s writing=%t posts=%d", r.Status, r.Writing, g.posts)
	}
	if !strings.Contains(r.Error, "创建 Issue") || !strings.Contains(r.Error, "TLS handshake timeout") || !strings.Contains(r.Error, "请联系管理员") {
		t.Fatalf("error lost phase, cause or admin guidance: %q", r.Error)
	}
	marker, dispatchedAt := r.CreateMarker, r.CreateDispatchedAt
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, r = loadIntakeRecord(t, db, session.ID)
	if g.lookups != 1 || !r.LookedUp || rowNextAt(t, s, session.ID) != 0 || r.Status != statusWriteUnknown || g.posts != 1 {
		t.Fatalf("lookup: calls=%d lookedUp=%t status=%s posts=%d", g.lookups, r.LookedUp, r.Status, g.posts)
	}
	if len(g.lookupRepos) != 1 || g.lookupRepos[0] != "acme/app" || g.lookupMarkers[0] != marker ||
		!g.lookupStarts[0].Equal(time.UnixMilli(dispatchedAt)) || !g.lookupDeadline {
		t.Fatalf("lookup did not use the exact recorded repo/marker/time or a bounded context: %+v %v", g.lookupRepos, g.lookupStarts)
	}
	if !strings.Contains(r.Error, "未发现匹配的 Issue") {
		t.Fatalf("zero-match guidance missing: %q", r.Error)
	}
	for range 2 {
		rewindDue(t, s, session.ID)
		runCreateWorker(t, s, g, a)
	}
	if g.lookups != 1 || g.posts != 1 {
		t.Fatalf("unknown outcome looped reads or POSTs: lookups=%d posts=%d", g.lookups, g.posts)
	}
}

func rowNextAt(t *testing.T, s *Service, id string) int64 {
	t.Helper()
	row, _ := loadIntakeRecord(t, s.DB, id)
	return row.NextAt
}

func TestIntakeCreateUniqueMatchBindsAfterLostReceipt(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{
		postErr: func(int) error {
			return errors.New("create intake issue: outcome uncertain: GitHub receipt read failed")
		},
		matches: []github.IntakeIssue{{Number: 7, Title: "任务列表增加项目筛选", URL: "https://github.com/acme/app/issues/7", State: "open"}},
	}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	if g.posts != 1 {
		t.Fatalf("lost receipt produced extra POSTs: %d", g.posts)
	}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusCompleted || r.IssueKey != "acme/app#7" || g.posts != 1 || g.lookups != 1 {
		t.Fatalf("unique bind: status=%s issue=%s posts=%d lookups=%d", r.Status, r.IssueKey, g.posts, g.lookups)
	}
	if r.CreateMarker != "" {
		t.Fatal("bound write kept the journal")
	}
}

func TestIntakeCreateLookupAmbiguitiesStayUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		matches []github.IntakeIssue
		err     error
		note    string
	}{
		{"multiple matches", []github.IntakeIssue{
			{Number: 7, URL: "https://github.com/acme/app/issues/7"}, {Number: 8, URL: "https://github.com/acme/app/issues/8"},
		}, nil, "多条匹配"},
		{"incomplete identity", []github.IntakeIssue{{Number: 7}}, nil, "未确认 Issue 身份"},
		{"lookup failure", nil, errors.New("gh: HTTP 502"), "自动核对失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			session := startDirectCreate(t, s, "chat/root")
			g := &createGitHub{postErr: func(int) error { return ambiguousTLSFailure() }, matches: tc.matches, lookupErr: tc.err}
			a := &createAgent{}
			runCreateWorker(t, s, g, a)
			rewindDue(t, s, session.ID)
			runCreateWorker(t, s, g, a)
			_, r := loadIntakeRecord(t, db, session.ID)
			if r.Status != statusWriteUnknown || !r.LookedUp || g.posts != 1 || rowNextAt(t, s, session.ID) != 0 {
				t.Fatalf("state: status=%s lookedUp=%t posts=%d", r.Status, r.LookedUp, g.posts)
			}
			if !strings.Contains(r.Error, "TLS handshake timeout") || !strings.Contains(r.Error, tc.note) {
				t.Fatalf("write cause not preserved or note missing: %q", r.Error)
			}
		})
	}
}

// injectCrashAfterWrite turns the journal a crash between dispatch and
// settlement leaves behind: the dispatch boundary is durably held with no
// positive unsent evidence, whether or not bytes reached GitHub.
func injectCrashAfterWrite(t *testing.T, s *Service, id string) {
	t.Helper()
	row, _ := loadIntakeRecord(t, s.DB, id)
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, r *record) error {
		r.Writing = true
		r.CreateUnsent = false
		r.CreateAttempts = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIntakeCreateRestartDuringInFlightPostNeverReplays(t *testing.T) {
	db, path := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return ambiguousTLSFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	injectCrashAfterWrite(t, s, session.ID)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s = New(reopened, testResolve)
	g2 := &createGitHub{}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g2, a)
	_, r := loadIntakeRecord(t, reopened, session.ID)
	if g2.posts != 0 || r.Status != statusWriteUnknown || !trustworthyIntakeMarker(r.CreateMarker) {
		t.Fatalf("restart replayed the POST: posts=%d status=%s", g2.posts, r.Status)
	}
	if rowNextAt(t, s, session.ID) <= 0 {
		t.Fatal("restart did not schedule the automated reconciliation read")
	}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g2, a)
	_, r = loadIntakeRecord(t, reopened, session.ID)
	if g2.posts != 0 || g2.lookups != 1 || !r.LookedUp {
		t.Fatalf("automated read: posts=%d lookups=%d lookedUp=%t", g2.posts, g2.lookups, r.LookedUp)
	}
}

func TestIntakeCreateInterruptedLookupIsDurableHandoff(t *testing.T) {
	db, path := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return ambiguousTLSFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	// Durably mark the first observation as attempted, then "crash" before
	// the read settles: exactly the state an interrupted lookup leaves.
	row, _ := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, r *record) error {
		r.LookedUp = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s = New(reopened, testResolve)
	g2 := &createGitHub{}
	for range 2 {
		rewindDue(t, s, session.ID)
		runCreateWorker(t, s, g2, a)
	}
	if g2.lookups != 0 || g2.posts != 0 {
		t.Fatalf("interrupted observation looped: lookups=%d posts=%d", g2.lookups, g2.posts)
	}
	_, r := loadIntakeRecord(t, reopened, session.ID)
	if r.Status != statusWriteUnknown || !strings.Contains(r.Error, "TLS handshake timeout") {
		t.Fatalf("write cause not preserved for the operator: %s / %q", r.Status, r.Error)
	}
}

func TestIntakeCreateRestartDuringBackoffRetriesAcrossRestart(t *testing.T) {
	db, path := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(attempt int) error {
		if attempt == 1 {
			return unsentFailure()
		}
		return nil
	}}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusRetrying || r.CreateMarker == "" {
		t.Fatalf("backoff state: %s marker=%q", r.Status, r.CreateMarker)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s = New(reopened, testResolve)
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, &createGitHub{}, a)
	_, r = loadIntakeRecord(t, reopened, session.ID)
	if r.Status != statusCompleted || r.IssueKey != "acme/app#42" {
		t.Fatalf("retry across restart: status=%s issue=%s", r.Status, r.IssueKey)
	}
}

func TestIntakeCreateRetryReclarifiesWhenTargetChanged(t *testing.T) {
	db, _ := openIntakeStore(t)
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev", Enabled: true}
	s := New(db, func(context.Context, string) (config.Repo, error) { return repo, nil })
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return unsentFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	// The effective target changed while the retry was pending.
	repo.BaseBranch = "main"
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, r := loadIntakeRecord(t, db, session.ID)
	if g.posts != 1 {
		t.Fatalf("changed target dispatched under the old authorization: posts=%d", g.posts)
	}
	if r.Status != statusProcessing || r.Pending != pendingDiscussion || r.ApprovedID != "" || r.CreateMarker != "" {
		t.Fatalf("changed target did not re-clarify: %+v", r)
	}
	if !strings.Contains(lastAssistantText(t, s, session.ID), "仓库默认分支发生变化") {
		t.Fatal("re-clarify notice missing")
	}
}

func TestIntakeAdminReopenPreservesApprovalAndPayload(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return ambiguousTLSFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	_, before := loadIntakeRecord(t, db, session.ID)
	oldMarker, oldTitle, oldBody := before.CreateMarker, before.CreateTitle, before.CreateBody
	reopened, err := s.Reconcile(t.Context(), session.ID, Reconciliation{Revision: before.Revision, Reopen: true})
	if err != nil {
		t.Fatal(err)
	}
	_, after := loadIntakeRecord(t, db, session.ID)
	if reopened.Status != statusPaused || len(reopened.Actions) != 2 || reopened.Actions[0] != "resume" {
		t.Fatalf("reopened session: status=%s actions=%v", reopened.Status, reopened.Actions)
	}
	if after.Pending != pendingSummary || after.Status != statusPaused {
		t.Fatalf("reopened record: status=%s pending=%s", after.Status, after.Pending)
	}
	if after.ApprovedID != before.ApprovedID || after.ApprovedRevision != after.Revision || after.Revision != before.Revision+1 ||
		!after.validApproval() {
		t.Fatalf("approval not carried forward atomically: %+v", after)
	}
	if after.CreateTitle != oldTitle || after.CreateBody != oldBody || after.CreateRepo != before.CreateRepo ||
		after.CreateBranch != before.CreateBranch {
		t.Fatalf("approved payload or target changed on reopen")
	}
	if after.CreateMarker == oldMarker || !trustworthyIntakeMarker(after.CreateMarker) {
		t.Fatalf("operation marker not rotated: %q -> %q", oldMarker, after.CreateMarker)
	}
	if after.CreateAttempts != 0 || after.CreateUnsent || after.LookedUp || after.CreateDispatchedAt != 0 {
		t.Fatalf("operation fields not reset: %+v", after)
	}
	if !strings.Contains(lastAssistantText(t, s, session.ID), "继续处理") {
		t.Fatal("resume prompt missing")
	}
	// A stale admin request cannot settle anything after the revision bump.
	if _, err := s.Reconcile(t.Context(), session.ID, Reconciliation{Revision: before.Revision, Reopen: true}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale admin request accepted: %v", err)
	}
	// The requester resume dispatches the exact recorded payload with the
	// fresh marker; the draft is never regenerated.
	freshMarker := after.CreateMarker
	g2 := &createGitHub{}
	resumeRequester(t, s, session.ID)
	runCreateWorker(t, s, g2, a)
	_, after = loadIntakeRecord(t, db, session.ID)
	if g2.posts != 1 || after.Status != statusCompleted || a.calls != 1 {
		t.Fatalf("resume dispatch: posts=%d status=%s agentCalls=%d", g2.posts, after.Status, a.calls)
	}
	if g2.postTitles[0] != oldTitle || g2.postBodies[0] != oldBody+"\n\n"+freshMarker {
		t.Fatalf("resume regenerated the draft: %q / %q", g2.postTitles[0], g2.postBodies[0])
	}
	if after.CreateMarker != "" {
		t.Fatal("completed resume kept the journal")
	}
}

func TestIntakeAdminReopenChangedTargetReclarifies(t *testing.T) {
	db, _ := openIntakeStore(t)
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev", Enabled: true}
	s := New(db, func(context.Context, string) (config.Repo, error) { return repo, nil })
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return ambiguousTLSFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	_, before := loadIntakeRecord(t, db, session.ID)
	repo.BaseBranch = "main"
	if _, err := s.Reconcile(t.Context(), session.ID, Reconciliation{Revision: before.Revision, Reopen: true}); err != nil {
		t.Fatal(err)
	}
	_, after := loadIntakeRecord(t, db, session.ID)
	if g.posts != 1 {
		t.Fatalf("changed target still dispatched: posts=%d", g.posts)
	}
	if after.Status != statusCollecting || after.ApprovedID != "" || after.CreateMarker != "" || after.Pending != "" {
		t.Fatalf("changed target did not re-clarify: %+v", after)
	}
	if !strings.Contains(lastAssistantText(t, s, session.ID), "请补充或复述建单范围") {
		t.Fatal("re-clarify prompt missing")
	}
}

func TestIntakeLegacyUnknownRecordKeepsManualPath(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{}
	a := &createAgent{}
	// A pre-journal record: uncertain write with no trustworthy marker.
	row, r := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		clearCreateJournal(r)
		r.Writing, r.WritePhase, r.Pending = false, writeIssue, ""
		r.Status = statusWriteUnknown
		r.Error = "创建 Issue 结果待核对，请联系管理员（TLS handshake timeout）"
		row.NextAt = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rewindDue(t, s, session.ID)
		runCreateWorker(t, s, g, a)
	}
	if g.lookups != 0 || g.posts != 0 {
		t.Fatalf("legacy record entered automated recovery: lookups=%d posts=%d", g.lookups, g.posts)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if _, err := s.Reconcile(t.Context(), session.ID, Reconciliation{Revision: r.Revision, Reopen: true}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.Status != statusCollecting || r.ApprovedID != "" || r.Pending != "" || r.WritePhase != "" {
		t.Fatalf("legacy reopen: %+v", r)
	}
	// Manual known-issue binding still settles a legacy uncertain write.
	session2 := startDirectCreate(t, s, "chat/other")
	row, r = loadIntakeRecord(t, db, session2.ID)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		clearCreateJournal(r)
		r.Writing, r.WritePhase, r.Pending = false, writeIssue, ""
		r.Status = statusWriteUnknown
		row.NextAt = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.LookupIssue = func(_ context.Context, repo config.Repo, number int) (github.IntakeIssue, error) {
		if repo.Repo != "acme/app" || number != 42 {
			t.Fatalf("lookup %s#%d", repo.Repo, number)
		}
		return github.IntakeIssue{Number: 42, URL: "https://github.com/acme/app/issues/42"}, nil
	}
	sess, err := s.Reconcile(t.Context(), session2.ID, Reconciliation{Revision: r.Revision, IssueNumber: 42})
	if err != nil || sess.Status != statusCompleted || sess.IssueKey != "acme/app#42" || g.posts != 0 {
		t.Fatalf("manual bind: %+v %v posts=%d", sess, err, g.posts)
	}
}

func TestIntakeCreateAdminRacesAutomatedBind(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return ambiguousTLSFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	_, before := loadIntakeRecord(t, db, session.ID)
	g.matches = []github.IntakeIssue{{Number: 7, Title: "x", URL: "https://github.com/acme/app/issues/7"}}
	g.beforeRead = func() {
		// The administrator settles the outcome while the read is in flight.
		if _, err := s.Reconcile(t.Context(), session.ID, Reconciliation{Revision: before.Revision, Reopen: true}); err != nil {
			t.Errorf("admin reopen during read: %v", err)
		}
	}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, after := loadIntakeRecord(t, db, session.ID)
	if g.lookups != 1 || g.posts != 1 {
		t.Fatalf("race: lookups=%d posts=%d", g.lookups, g.posts)
	}
	if after.Status != statusPaused || after.IssueKey != "" {
		t.Fatalf("automated bind outranked the concurrent admin decision: status=%s issue=%q", after.Status, after.IssueKey)
	}
}

func TestIntakeCreateSizeCheckIncludesMarkerOverhead(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	g := &createGitHub{}
	a := &createAgent{}
	session := startDirectCreate(t, s, "chat/root")
	row, r := loadIntakeRecord(t, db, session.ID)
	tooBig := strings.Repeat("a", issueBodyLimit-createPayloadOverhead+1)
	if err := s.createIssue(t.Context(), WorkerOptions{GitHub: g, Agent: a}, row, r, config.Repo{Repo: "acme/app", BaseBranch: "dev"}, "标题", tooBig, nil); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if g.posts != 0 || r.CreateMarker != "" || r.Status != statusPaused {
		t.Fatalf("oversized payload dispatched or journaled: posts=%d status=%s", g.posts, r.Status)
	}
	row, r = loadIntakeRecord(t, db, session.ID)
	exact := strings.Repeat("a", issueBodyLimit-createPayloadOverhead)
	if err := s.createIssue(t.Context(), WorkerOptions{GitHub: g, Agent: a}, row, r, config.Repo{Repo: "acme/app", BaseBranch: "dev"}, "标题", exact, nil); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if g.posts != 1 || r.Status != statusCompleted {
		t.Fatalf("exact-size payload: posts=%d status=%s", g.posts, r.Status)
	}
}

func TestIntakeCreateWriteUnknownStillGatesInputsAndPending(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return ambiguousTLSFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "late", Kind: "message", Text: "改需求", Actor: "requester"}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("write_unknown accepted an input: %v", err)
	}
	if pending, err := s.Pending(t.Context(), "acme/app", "acme/app#5"); err != nil || !pending {
		t.Fatalf("unknown create write stopped gating scheduling: %t %v", pending, err)
	}
}
