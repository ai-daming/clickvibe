package intake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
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
	postLabels [][]string
	omitLabels bool

	lookups        int
	lookupRepos    []string
	lookupMarkers  []string
	lookupStarts   []time.Time
	lookupDeadline bool
}

func (g *createGitHub) CreateIntakeIssue(_ context.Context, _ config.Repo, title, body string, labels ...string) (github.CreatedIssue, error) {
	g.posts++
	g.postLabels = append(g.postLabels, labels)
	g.postTitles = append(g.postTitles, title)
	g.postBodies = append(g.postBodies, body)
	if g.postErr != nil {
		if err := g.postErr(g.posts); err != nil {
			return github.CreatedIssue{}, err
		}
	}
	if g.omitLabels {
		labels = nil
	}
	return github.CreatedIssue{Number: 42, Labels: labels, URL: "https://github.com/acme/app/issues/42"}, nil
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

func leadFixtureDraft(ctx context.Context, req intakeagent.Request, res intakeagent.Result) (intakeagent.Result, error) {
	if res.Draft == nil || res.Intent != intakeagent.IntentComplete {
		return res, nil
	}
	res.Action = "confirm"
	for _, action := range req.Actions {
		if action == "direct" {
			res.Action = "direct"
		}
	}
	for _, turn := range req.Turns {
		if !turn.Handled && turn.Role == intakeagent.RoleUser {
			res.DecisionMessageID = turn.MessageID
			res.DecisionSenderOpenID = turn.SenderOpenID
		}
	}
	if req.ConfirmedScope != "" {
		res.Draft.Goal = req.ConfirmedScope
	}
	var err error
	res.IssueCandidates, err = req.LoadOpenIssues(ctx)
	return res, err
}

// createAgent fakes the summary turn behind the normal entry point.
type createAgent struct{ calls int }

func (a *createAgent) Intake(ctx context.Context, req intakeagent.Request) (intakeagent.Result, error) {
	a.calls++
	return leadFixtureDraft(ctx, req, intakeagent.Result{
		Intent: intakeagent.IntentComplete, DecisionMessageID: "original", DecisionSenderOpenID: "requester",
		Draft: &intakeagent.Draft{
			Title: "任务列表增加项目筛选", Goal: "任务列表支持按项目筛选",
			ProblemEvidence: "任务列表缺少项目筛选", NonGoals: "不改变权限模型",
			AcceptanceCriteria: "- 任务列表可以按项目筛选",
		},
	})
}

func (*createAgent) Dedupe(context.Context, intakeagent.DedupeRequest) (intakeagent.DedupeResult, error) {
	return intakeagent.DedupeResult{}, nil
}

// driveDirectDiscussion tests resuming from a historically authorized state
// without a draft, executing only the specified row so unrelated due sessions
// are untouched.
func driveDirectDiscussion(t *testing.T, s *Service, sessionID string) {
	t.Helper()
	row, r := loadIntakeRecord(t, s.DB, sessionID)
	if r.Origin == nil {
		t.Fatal("direct discussion requires an origin")
	}
	latestMessageID := ""
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if r.Messages[i].Role == intakeagent.RoleUser {
			latestMessageID = r.Messages[i].ID
			break
		}
	}
	if latestMessageID == "" {
		t.Fatal("direct discussion requires a user message")
	}
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.Status, r.Pending = statusCollecting, ""
		return applyAgentAction(r, row, intakeagent.Result{Action: "direct", DecisionMessageID: latestMessageID, DecisionSenderOpenID: r.Origin.Requester})
	}); err != nil {
		t.Fatalf("drive direct discussion: %v", err)
	}
}

// startDirectCreate opens a session through the normal entry point and drives
// the direct-create action through the worker discussion path, ready for the
// worker to summarize.
func startDirectCreate(t *testing.T, s *Service, conversation string) Session {
	t.Helper()
	session, err := s.Start(t.Context(), "", "", Create{Repo: "acme/app", Origin: &Origin{
		Connector: "feishu:bot", Conversation: conversation, Requester: "requester",
	}, Input: Input{ID: "original", Kind: "message", Text: "请新建 Issue：新增项目下拉筛选"}})
	if err != nil {
		t.Fatal(err)
	}
	driveDirectDiscussion(t, s, session.ID)
	return session
}

// runCreateWorker drives one worker pass over due work, the same entry point
// the daemon loop uses.
func runCreateWorker(t *testing.T, s *Service, g *createGitHub, a intakeagent.Agent) {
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

// TestIntakeCreateValidationReasonSurvivesWriteUnknown proves the Daemon's
// write_unknown persistence keeps the useful validation reason of a
// recognized GitHub error envelope readable on the session error — the fact
// the Feishu notice later forwards. The postErr fixture composes the exact
// adapter message for a complete, bounded, recognized 422 envelope: the
// github package proves the adapter renders that envelope into this shape
// (TestCreateIntakeIssuePreservesErrorEnvelopeReasons), so this is a
// composed boundary fixture, not a single end-to-end run against GitHub.
func TestIntakeCreateValidationReasonSurvivesWriteUnknown(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error {
		return errors.New("create intake issue: GitHub returned HTTP 422 (Validation Failed; Issue title missing_field)")
	}}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusWriteUnknown || r.Writing || g.posts != 1 {
		t.Fatalf("validation refusal: status=%s writing=%t posts=%d", r.Status, r.Writing, g.posts)
	}
	if !strings.Contains(r.Error, "Validation Failed") || !strings.Contains(r.Error, "Issue title missing_field") {
		t.Fatalf("persisted failure lost the envelope reason: %q", r.Error)
	}
	if !strings.Contains(r.Error, "请联系管理员") {
		t.Fatalf("persisted failure lost the admin guidance: %q", r.Error)
	}
	// The whole persisted cause must stay within the Bridge's notice budget,
	// so the Feishu topic keeps the reason whole instead of clipping it.
	if utf8.RuneCountInString(r.Error) > 240 {
		t.Fatalf("persisted failure exceeds the Bridge cause budget: %d runes: %q", utf8.RuneCountInString(r.Error), r.Error)
	}
	// A received HTTP error is an unknown outcome: exactly one bounded
	// reconciliation read may follow, and the original envelope reason must
	// stay preserved next to the lookup note.
	marker, dispatchedAt := r.CreateMarker, r.CreateDispatchedAt
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.Status != statusWriteUnknown || !r.LookedUp || g.posts != 1 || g.lookups != 1 {
		t.Fatalf("reconciliation: status=%s lookedUp=%t posts=%d lookups=%d", r.Status, r.LookedUp, g.posts, g.lookups)
	}
	if !strings.Contains(r.Error, "Validation Failed") || !strings.Contains(r.Error, "未发现匹配的 Issue") {
		t.Fatalf("reconciliation lost the original cause or note: %q", r.Error)
	}
	if !g.lookupStarts[0].Equal(time.UnixMilli(dispatchedAt)) || g.lookupMarkers[0] != marker {
		t.Fatalf("reconciliation did not use the recorded journal: %+v", g.lookupStarts)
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
	for i := 0; i < 2; i++ {
		if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "late", Kind: "message", Text: "改需求", Actor: "requester"}); err != nil {
			t.Fatalf("write_unknown rejected input: %v", err)
		}
	}
	_, r := loadIntakeRecord(t, s.DB, session.ID)
	if len(r.Buffered) != 1 {
		t.Fatalf("buffered inputs = %d, want 1", len(r.Buffered))
	}
	if r.Status != statusWriteUnknown {
		t.Fatalf("status = %q, want %q", r.Status, statusWriteUnknown)
	}
	if g.posts != 1 {
		t.Fatalf("posts = %d, want 1", g.posts)
	}
	if pending, err := s.Pending(t.Context(), "acme/app", "acme/app#5"); err != nil || !pending {
		t.Fatalf("unknown create write stopped gating scheduling: %t %v", pending, err)
	}
}

type scriptStep struct {
	intent      string
	title       string
	restatement string
	reply       string
}

// scriptedAgent plays a fixed sequence of intake turns for entry-point tests.
type scriptedAgent struct {
	script []scriptStep
	calls  int
}

func (a *scriptedAgent) Intake(ctx context.Context, req intakeagent.Request) (intakeagent.Result, error) {
	step := a.script[min(a.calls, len(a.script)-1)]
	a.calls++
	res := intakeagent.Result{Intent: step.intent, Reply: step.reply, ScopeRestatement: step.restatement,
		DecisionMessageID: "original", DecisionSenderOpenID: "requester"}
	if step.intent == intakeagent.IntentComplete {
		title := step.title
		if title == "" {
			title = "任务列表增加项目筛选"
		}
		res.Draft = &intakeagent.Draft{
			Title: title, Goal: "任务列表支持按项目筛选",
			ProblemEvidence: "任务列表缺少项目筛选", NonGoals: "不改变权限模型",
			AcceptanceCriteria: "- 任务列表可以按项目筛选",
		}
	}
	return leadFixtureDraft(ctx, req, res)
}

func (*scriptedAgent) Dedupe(context.Context, intakeagent.DedupeRequest) (intakeagent.DedupeResult, error) {
	return intakeagent.DedupeResult{}, nil
}

// TestIntakeCreateScopeChangeDuringBackoffDiscardsOldDraft reproduces the
// integration finding through normal entry points: a scope change during the
// unsent backoff, a fresh approval on the SAME target, and proof that the
// old persisted draft is never POSTed — the fresh draft ships with a fresh
// marker instead.
// REPRODUCTION of the integration finding: scope change + reapproval on the
// same target while the old journal persists must never POST the old draft.
func TestReproOldDraftDispatchedAfterScopeChangeReapproval(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(attempt int) error {
		if attempt == 1 {
			return unsentFailure()
		}
		return nil
	}}
	a := &scriptedAgent{script: []scriptStep{
		{intent: "complete"}, // initial summary
		{intent: "supplement", restatement: "按新范围：新增标签筛选功能", reply: "已按新范围更新。"},
		{intent: "complete", title: "新增标签筛选功能"}, // fresh summary
	}}
	runCreateWorker(t, s, g, a)
	_, before := loadIntakeRecord(t, db, session.ID)
	oldMarker := before.CreateMarker
	if oldMarker == "" || before.Status != statusRetrying || len(g.postBodies) != 1 {
		t.Fatalf("precondition: marker=%q status=%s posts=%d", oldMarker, before.Status, len(g.postBodies))
	}
	postsBeforeChange := len(g.postBodies)
	// Requester changes scope while the unsent retry is pending.
	if _, err := s.Add(t.Context(), "", session.ID, Input{
		ID: "scope-2", Kind: "message", Actor: "requester", Text: "改成新增标签筛选功能", SentAt: nowMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	_, mid := loadIntakeRecord(t, db, session.ID)
	if mid.CreateMarker != "" {
		t.Errorf("journal survived the scope change at source: %q", mid.CreateMarker)
	}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a) // discussion turn -> new offer
	row, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusAwaitingConfirmation {
		t.Fatalf("discussion state: %s (%v)", r.Status, row.NextAt)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "d1", Kind: "delivered", Actor: "requester", DeliveryID: r.DeliveryID, SentAt: r.OfferAt}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "c2", Kind: "confirm", Actor: "requester", Revision: r.Revision, SentAt: r.OfferAt + 1}); err != nil {
		t.Fatal(err)
	}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	for i, body := range g.postBodies[postsBeforeChange:] {
		if strings.Contains(body, oldMarker) {
			t.Fatalf("post-change POST %d carried the OLD marker/journal: %.80s", postsBeforeChange+i, body)
		}
	}
	if len(g.postBodies) != postsBeforeChange+1 || !strings.Contains(g.postTitles[postsBeforeChange], "标签筛选") {
		t.Fatalf("want exactly one fresh-draft POST, got %d; last title %.60s", len(g.postBodies), g.postTitles[len(g.postTitles)-1])
	}
}

func TestIntakeCreateScopeChangeDuringPausedAfterReopenDiscardsOldDraft(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(attempt int) error {
		if attempt == 1 {
			return ambiguousTLSFailure()
		}
		return nil
	}}
	a := &scriptedAgent{script: []scriptStep{
		{intent: intakeagent.IntentComplete}, // initial summary
		{intent: intakeagent.IntentSupplement, restatement: "按新范围：新增标签筛选功能", reply: "已按新范围更新。"},
		{intent: intakeagent.IntentComplete, title: "新增标签筛选功能"}, // fresh summary
	}}
	runCreateWorker(t, s, g, a)
	_, unknown := loadIntakeRecord(t, db, session.ID)
	if _, err := s.Reconcile(t.Context(), session.ID, Reconciliation{Revision: unknown.Revision, Reopen: true}); err != nil {
		t.Fatal(err)
	}
	_, paused := loadIntakeRecord(t, db, session.ID)
	reopenMarker := paused.CreateMarker
	if reopenMarker == "" || paused.Status != statusPaused || !createJournalMatchesApproval(paused) {
		t.Fatalf("reopened journal: marker=%q status=%s", reopenMarker, paused.Status)
	}
	// The requester changes scope instead of resuming the old payload.
	if _, err := s.Add(t.Context(), "", session.ID, Input{
		ID: "scope-2", Kind: "message", Actor: "requester", Text: "改成新增标签筛选功能", SentAt: nowMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	_, mid := loadIntakeRecord(t, db, session.ID)
	if mid.CreateMarker != "" {
		t.Fatalf("reopened journal survived the scope change: %q", mid.CreateMarker)
	}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a) // discussion turn -> new offer
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusAwaitingConfirmation {
		t.Fatalf("discussion state: %s", r.Status)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "d1", Kind: "delivered", Actor: "requester", DeliveryID: r.DeliveryID, SentAt: r.OfferAt}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "c2", Kind: "confirm", Actor: "requester", Revision: r.Revision, SentAt: r.OfferAt + 1}); err != nil {
		t.Fatal(err)
	}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, after := loadIntakeRecord(t, db, session.ID)
	if len(g.postBodies) != 2 {
		t.Fatalf("posts=%d", len(g.postBodies))
	}
	for i, body := range g.postBodies[1:] {
		if strings.Contains(body, reopenMarker) {
			t.Fatalf("post-reopen POST %d carried the rotated old journal", 1+i)
		}
	}
	if after.Status != statusCompleted || !strings.Contains(g.postTitles[1], "标签筛选") {
		t.Fatalf("fresh draft not dispatched: status=%s title=%q", after.Status, g.postTitles[1])
	}
}

// TestIntakeCreateStaleJournalBindingFailsClosed proves the defensive layer
// for legacy or incoherent records: a dispatchable journal whose originating
// approval differs from the current approval is discarded and re-summarized,
// never POSTed.
func TestIntakeCreateStaleJournalBindingFailsClosed(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{}
	a := &scriptedAgent{script: []scriptStep{
		{intent: intakeagent.IntentComplete, title: "新增标签筛选功能"},
	}}
	// Craft the incoherent state the source fix prevents: the old journal
	// body still sits in the record while a NEW approval on the same target
	// is already valid.
	row, r := loadIntakeRecord(t, db, session.ID)
	staleMarker := "<!-- clickvibe-intake-create:11111111111111111111111111111111 -->"
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, r *record) error {
		r.Pending = pendingSummary
		r.Status = statusProcessing
		r.CreateMarker, r.CreateTitle, r.CreateBody = staleMarker, "旧标题", "旧的正文"
		r.CreateRepo, r.CreateBranch, r.CreateDispatchedAt = "acme/app", "dev", nowMilli()
		r.CreateApprovedID, r.CreateApprovedRevision = "gone-approval", 1
		r.CreateAttempts, r.CreateUnsent = 0, false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = r
	// The fresh summary of the current approval produces a brand-new draft.
	runCreateWorker(t, s, g, a)
	_, r = loadIntakeRecord(t, db, session.ID)
	if g.posts != 1 || r.Status != statusCompleted {
		t.Fatalf("fresh flow: posts=%d status=%s", g.posts, r.Status)
	}
	if strings.Contains(g.postBodies[0], staleMarker) || g.postBodies[0] == "旧的正文" {
		t.Fatal("the stale journal body or marker was POSTed")
	}
}

func TestIntakeCreateLookupRefusesRepoSlugDrift(t *testing.T) {
	db, _ := openIntakeStore(t)
	resolved := config.Repo{Repo: "acme/app", BaseBranch: "dev", Enabled: true}
	s := New(db, func(context.Context, string) (config.Repo, error) { return resolved, nil })
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return ambiguousTLSFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	// The recorded repository now resolves to a different slug: the marker
	// lookup must not query GitHub at all.
	resolved.Repo = "other/app"
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, r := loadIntakeRecord(t, db, session.ID)
	if g.lookups != 0 || g.posts != 1 {
		t.Fatalf("slug drift still called GitHub: lookups=%d posts=%d", g.lookups, g.posts)
	}
	if r.Status != statusWriteUnknown || !r.LookedUp || rowNextAt(t, s, session.ID) != 0 {
		t.Fatalf("slug drift state: status=%s lookedUp=%t", r.Status, r.LookedUp)
	}
	if !strings.Contains(r.Error, "目标仓库与当前配置不一致") || !strings.Contains(r.Error, "TLS handshake timeout") {
		t.Fatalf("drift note or write cause missing: %q", r.Error)
	}
}

func TestIntakeCreateExplicitBranchResetStaysCoherent(t *testing.T) {
	db, _ := openIntakeStore(t)
	// resetTarget keeps the pair coherent for the non-explicit flow.
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{postErr: func(int) error { return unsentFailure() }}
	a := &createAgent{}
	runCreateWorker(t, s, g, a)
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a) // retry pending: journal with approval binding
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.CreateApprovedID != "original" || r.CreateApprovedRevision != r.ApprovedRevision {
		t.Fatalf("journal not bound to its originating approval: %+v", r)
	}
	// restartCreateScope (the defensive re-clarify) resets branch and
	// explicit flag together.
	row, r := loadIntakeRecord(t, db, session.ID)
	r.Branch, r.ExplicitBranch = "release", true
	row, err := func() (store.IntakeRow, error) {
		updated, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, rec *record) error {
			rec.Branch, rec.ExplicitBranch = "release", true
			return nil
		})
		return updated, err
	}()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.restartCreateScope(t.Context(), row, config.Repo{Repo: "acme/app", BaseBranch: "dev"}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.Branch != "dev" || r.ExplicitBranch || r.CreateMarker != "" || r.ApprovedID != "" {
		t.Fatalf("reset lost coherence: branch=%s explicit=%t journal=%q approval=%q", r.Branch, r.ExplicitBranch, r.CreateMarker, r.ApprovedID)
	}
	if !strings.Contains(lastAssistantText(t, s, session.ID), "建单目标已变化") {
		t.Fatal("re-clarify notice missing")
	}
}

// TestIntakeCreateDrainReleaseKeepsUnsentProofResumeOnce covers the
// consumed CreateUnsent guard on the drain path: an admission stop before
// the POST keeps the journal dispatchable exactly once afterwards.
func TestIntakeCreateDrainReleaseKeepsUnsentProofResumeOnce(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{}
	a := &createAgent{}
	// Drain the moment the dispatch is journalled: the boundary persists,
	// then admission stops the POST before any byte is sent.
	steps := 0
	row, r := loadIntakeRecord(t, db, session.ID)
	o := WorkerOptions{GitHub: g, Agent: a, DrainMode: func(context.Context) (string, error) {
		steps++
		if steps >= 3 {
			return "draining", nil
		}
		return "", nil
	}}
	if err := s.createIssue(t.Context(), o, row, r, config.Repo{Repo: "acme/app", BaseBranch: "dev"}, "标题", "正文", nil); err != nil {
		t.Fatal(err)
	}
	row, r = loadIntakeRecord(t, db, session.ID)
	if g.posts != 0 || r.Writing || !r.CreateUnsent || !trustworthyIntakeMarker(r.CreateMarker) {
		t.Fatalf("drain release: posts=%d writing=%t unsent=%t", g.posts, r.Writing, r.CreateUnsent)
	}
	runCreateWorker(t, s, g, a)
	_, r = loadIntakeRecord(t, db, session.ID)
	if g.posts != 1 || r.Status != statusCompleted {
		t.Fatalf("resume after drain: posts=%d status=%s", g.posts, r.Status)
	}
}

// TestIntakeCreateMissingUnsentProofFailsClosedToUnknown consumes the
// CreateUnsent guard defensively: a journal with a recorded dispatch but no
// nothing-sent proof can never re-POST; it reconciles as unknown.
func TestIntakeCreateMissingUnsentProofFailsClosedToUnknown(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	g := &createGitHub{}
	a := &createAgent{}
	row, _ := loadIntakeRecord(t, db, session.ID)
	marker := "<!-- clickvibe-intake-create:22222222222222222222222222222222 -->"
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, r *record) error {
		r.Pending = pendingSummary
		r.Status = statusProcessing
		r.CreateMarker, r.CreateTitle, r.CreateBody = marker, "标题", "正文"
		r.CreateRepo, r.CreateBranch, r.CreateDispatchedAt = "acme/app", "dev", nowMilli()
		r.CreateApprovedID, r.CreateApprovedRevision = "original", 1
		r.CreateAttempts, r.CreateUnsent = 0, false
		r.Writing, r.WritePhase = false, writeIssue
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runCreateWorker(t, s, g, a)
	_, r := loadIntakeRecord(t, db, session.ID)
	if g.posts != 0 || r.Status != statusWriteUnknown {
		t.Fatalf("guard did not fail closed: posts=%d status=%s", g.posts, r.Status)
	}
	if !strings.Contains(r.Error, "缺少未发送证明") || rowNextAt(t, s, session.ID) <= 0 {
		t.Fatalf("guard cause or lookup schedule missing: %q next=%d", r.Error, rowNextAt(t, s, session.ID))
	}
}

// createdSource exposes exactly the issue the simulated create POST wrote.
// Its first scan includes the new issue. Later scans can only find it by key.
type createdSource struct{ issue discovery.Issue }

func (src *createdSource) ListIssues(_ context.Context, _ config.Repo, since time.Time) ([]discovery.Issue, error) {
	if src.issue.CreatedAt.Before(since) {
		return nil, nil
	}
	return []discovery.Issue{src.issue}, nil
}
func (src *createdSource) GetIssue(_ context.Context, _ config.Repo, key string) (discovery.Issue, error) {
	if key != "acme/app#42" {
		return discovery.Issue{}, fmt.Errorf("unexpected issue %s", key)
	}
	return src.issue, nil
}
func (src *createdSource) GetIssueWithDependencies(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	return src.GetIssue(ctx, repo, key)
}

func TestReconcileAfterLostReceiptAndIgnoreLabelRemoval(t *testing.T) {
	ctx := t.Context()
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session, err := s.Start(ctx, "", "", Create{Repo: "acme/app", Origin: &Origin{
		Connector: "feishu:bot", Conversation: "chat/root", Requester: "requester",
	}, Input: Input{ID: "original", Kind: "message", Text: "建单，先不要执行"}})
	if err != nil {
		t.Fatal(err)
	}
	draft := summaryDraft()
	draft.Labels = []string{"clickvibe:ignore"}
	a := &recoveryAgent{results: []intakeagent.Result{{Intent: intakeagent.IntentComplete, Draft: draft}}}
	g := &createGitHub{postErr: func(int) error { return errors.New("lost POST receipt") }}
	runCreateWorker(t, s, g, a)
	runCreateWorker(t, s, g, a)
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusWriteUnknown || g.posts != 1 || strings.Join(g.postLabels[0], ",") != "clickvibe:ignore" {
		t.Fatalf("create: status=%s posts=%d labels=%v", r.Status, g.posts, g.postLabels)
	}

	// GitHub created the issue, but someone removed the label before the marker lookup.
	issue := github.IntakeIssue{Number: 42, URL: "https://github.com/acme/app/issues/42", Title: g.postTitles[0], Body: g.postBodies[0], State: "open"}
	g.matches = []github.IntakeIssue{issue}
	rewindDue(t, s, session.ID)
	runCreateWorker(t, s, g, a)
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.Status != statusWriteUnknown || r.IssueKey != "" || g.lookups != 1 || !strings.Contains(r.Error, "clickvibe:ignore") {
		t.Fatalf("automatic lookup: status=%s issue=%q lookups=%d error=%q", r.Status, r.IssueKey, g.lookups, r.Error)
	}
	repo, _ := testResolve(ctx, "acme/app")
	now := time.Now().UTC()
	src := &createdSource{issue: discovery.Issue{Repo: repo.Repo, Number: issue.Number, Title: issue.Title, Body: issue.Body, State: issue.State, CreatedAt: now}}
	scanner := discovery.Scanner{Store: db, Source: src, Now: func() time.Time { return now }}
	if err := scanner.Scan(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.Claim(ctx, 2, []string{repo.Repo}); err != nil || ok {
		t.Fatalf("claimed before operator verification: ok=%v err=%v", ok, err)
	}

	s.LookupIssue = func(_ context.Context, target config.Repo, number int) (github.IntakeIssue, error) {
		if target.Repo != repo.Repo || number != issue.Number {
			t.Fatalf("unexpected lookup: %s#%d", target.Repo, number)
		}
		return issue, nil
	}
	bound, err := s.Reconcile(ctx, session.ID, Reconciliation{Revision: r.Revision, IssueNumber: issue.Number})
	if err != nil || bound.Status != statusCompleted || bound.IssueKey != "acme/app#42" {
		t.Fatalf("operator reconciliation: status=%s issue=%q err=%v", bound.Status, bound.IssueKey, err)
	}
	runCreateWorker(t, s, g, a)
	claimed, ok, err := db.Claim(ctx, 2, []string{repo.Repo})
	if err != nil || !ok || claimed.IssueKey != bound.IssueKey || g.posts != 1 || g.lookups != 1 {
		t.Fatalf("after binding: issue=%q ok=%v err=%v posts=%d lookups=%d", claimed.IssueKey, ok, err, g.posts, g.lookups)
	}
}

func TestIntakeCreateUsesGitHubLabelOnly(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		labels     []string
		missing    bool
	}{
		{"normal", "建", nil, false},
		{"web", "建", nil, false},
		{"followup", "建", nil, false},
		{"explicit", "建单，先不要执行", []string{"clickvibe:ignore"}, false},
		{"unconfirmed label", "只建单", []string{"clickvibe:ignore"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			req := Create{Repo: "acme/app", Input: Input{ID: "original", Kind: "message", Text: tc.text}}
			owner, key, wantScans := "", "", 0
			if tc.name == "web" {
				owner, key, wantScans = "requester", "web-original", 1
			} else {
				req.Origin = &Origin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "requester"}
			}
			session, err := s.Start(t.Context(), owner, key, req)
			if err != nil {
				t.Fatal(err)
			}
			g := &createGitHub{omitLabels: tc.missing}
			draft := summaryDraft()
			draft.Labels = tc.labels
			a := &recoveryAgent{results: []intakeagent.Result{{Intent: intakeagent.IntentComplete, Draft: draft}}}
			scans := 0
			work := WorkerOptions{GitHub: g, Agent: a, Scan: func(repo string) {
				if repo != "acme/app" {
					t.Fatalf("wrong scan target %q", repo)
				}
				scans++
			}}
			s.runDue(t.Context(), work)
			s.runDue(t.Context(), work)
			_, r := loadIntakeRecord(t, db, session.ID)
			if g.posts != 1 || strings.Join(g.postLabels[0], ",") != strings.Join(tc.labels, ",") || strings.Contains(g.postBodies[0], "<!-- clickvibe:ignore -->") {
				t.Fatalf("post labels %v, state %s, error %v", g.postLabels, r.Status, r.Error)
			}
			if tc.missing {
				if r.Status != statusWriteUnknown || r.IssueKey != "" {
					t.Fatalf("missing label reported as success: %s %s", r.Status, r.IssueKey)
				}
				g.matches = []github.IntakeIssue{{Number: 42, URL: "https://github.com/acme/app/issues/42"}}
				rewindDue(t, s, session.ID)
				runCreateWorker(t, s, g, a)
				_, r = loadIntakeRecord(t, db, session.ID)
				if r.Status != statusWriteUnknown || r.IssueKey != "" || g.posts != 1 || g.lookups != 1 || !strings.Contains(r.Error, "clickvibe:ignore") {
					t.Fatalf("reconciliation %s %v %d %d", r.Status, r.Error, g.posts, g.lookups)
				}
				return
			}
			if r.Status != statusCompleted || r.IssueKey != "acme/app#42" || a.intakes != 1 {
				t.Fatalf("did not complete on one decision: %s %q calls=%d", r.Status, r.Error, a.intakes)
			}
			if len(tc.labels) > 0 && !strings.Contains(r.Messages[len(r.Messages)-1].Text, "clickvibe:ignore") {
				t.Fatal("missing explanation of how to enable issue")
			}
			if scans != wantScans {
				t.Errorf("daemon scans before channel binding = %d, want %d", scans, wantScans)
			}
			now := time.Now().UTC()
			repo, _ := testResolve(t.Context(), "acme/app")
			src := &createdSource{issue: discovery.Issue{Repo: repo.Repo, Number: 42, Title: g.postTitles[0], Body: g.postBodies[0], Labels: g.postLabels[0], State: "open", CreatedAt: now}}
			scanner := discovery.Scanner{Store: db, Source: src, Now: func() time.Time { return now }}
			scan := func() {
				if err := scanner.Scan(t.Context(), repo); err != nil {
					t.Fatal(err)
				}
			}
			scan()
			if tc.name == "followup" {
				if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "message2", Kind: "message", Text: "启动", Actor: "requester", ParentMessageID: "original"}); err != nil {
					t.Fatal(err)
				}
			}
			if len(tc.labels) > 0 {
				if _, ok, err := db.Claim(t.Context(), 2, []string{repo.Repo}); err != nil || ok {
					t.Fatalf("claimed ignored task: %v %v", ok, err)
				}
				now = now.Add(time.Hour)
				scan()
				if held, err := db.GetDeferred(t.Context(), repo.Repo); err != nil || len(held) != 1 || held[0] != r.IssueKey {
					t.Fatalf("lost ignored issue %v %v", held, err)
				}
				src.issue.Labels = nil
				scan()
			}
			claimed, ok, err := db.Claim(t.Context(), 2, []string{repo.Repo})
			if err != nil || !ok || claimed.IssueKey != r.IssueKey {
				t.Fatalf("claim of original issue: %v %v %v", claimed.IssueKey, ok, err)
			}
			view, err := s.Get(t.Context(), owner, session.ID)
			if err != nil || view.SpecStatus != store.SpecAdmitted || view.SpecSummary != "已进入实施任务。" {
				t.Fatalf("after claim: %q %q %v", view.SpecStatus, view.SpecSummary, err)
			}
			scan()
			if _, dup, err := db.Claim(t.Context(), 2, []string{repo.Repo}); err != nil || dup || g.posts != 1 {
				t.Fatalf("duplicate work: %v %v posts=%d", dup, err, g.posts)
			}
		})
	}
}
