package audit

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const testRepo = "example/project"

// fixture opens a store with one task and applies optional task mutations
// through the public state-machine API before returning the task snapshot.
func fixture(t *testing.T, mutate func(*store.Task) error) (context.Context, *store.Store, store.Task) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, testRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, testRepo, now, []store.Task{{
		IssueKey: testRepo + "#6", Repo: testRepo, IssueNumber: 6, Title: "audit fixture",
		State: store.Reviewing, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("fixture: %v, %v", tasks, err)
	}
	task := tasks[0]
	if mutate != nil {
		if task, err = db.UpdateTask(ctx, task.ID, store.Reviewing, mutate); err != nil {
			t.Fatalf("mutate task: %v", err)
		}
	}
	return ctx, db, task
}

func testRepoConfig(feedback bool) config.Repo {
	return config.Repo{Repo: testRepo, Enabled: true, BaseBranch: "main",
		MergePolicy: "auto-if-green", GitHubCommentFeedback: feedback, MaxReviewRounds: 3}
}

type recordingGitHub struct {
	mu       sync.Mutex
	bodies   []string
	issues   []int
	attempts int
	err      error
	block    time.Duration
}

func (g *recordingGitHub) PostComment(ctx context.Context, _ config.Repo, issue int, body string) (github.Comment, error) {
	if g.block > 0 {
		select {
		case <-ctx.Done():
			return github.Comment{}, ctx.Err()
		case <-time.After(g.block):
		}
	}
	g.mu.Lock()
	g.attempts++
	g.mu.Unlock()
	if g.err != nil {
		return github.Comment{}, g.err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bodies = append(g.bodies, body)
	g.issues = append(g.issues, issue)
	return github.Comment{ID: int64(100 + len(g.bodies)), Author: "daemon-bot", Body: body,
		CreatedAt: time.Unix(1, 0).UTC()}, nil
}

func (g *recordingGitHub) posts() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.bodies)
}

func (g *recordingGitHub) tries() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.attempts
}

func captureWarnings(t *testing.T) (warnings func() []string, set func(*Publisher)) {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	return func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), lines...)
		}, func(p *Publisher) {
			p.logf = func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				lines = append(lines, fmt.Sprintf(format, args...))
			}
		}
}

// structuredFinding builds one structured finding without repeating the
// anonymous Verdict struct type inline at every call site.
func structuredFinding(severity, summary string, blocking bool) struct {
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	Blocking bool   `json:"blocking"`
} {
	return struct {
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
		Blocking bool   `json:"blocking"`
	}{severity, summary, blocking}
}

func lastLine(body string) string {
	body = strings.TrimRight(body, "\n")
	return body[strings.LastIndex(body, "\n")+1:]
}

func TestReviewPublishesStructuredComment(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = "please do not leak this private note verbatim here"
		task.Steering = []string{"keep the internal budget cap of 42 units quiet"}
		return nil
	})
	gh := &recordingGitHub{}
	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: gh}
	hookLogger(p)

	verdict := &review.Verdict{
		Decision:      review.ChangesRequired,
		DecisionBrief: "Reviewer quoted: please do not leak  this private note verbatim here.",
		Summary:       "Steering says: keep the internal budget cap of 42 units quiet; otherwise solid work.",
		Findings:      []string{"apps/daemon/internal/store/schema.go misses the new column"},
	}
	verdict.StructuredFindings = append(verdict.StructuredFindings,
		structuredFinding("CRITICAL", "bad thing happened in the hot path", true))
	verdict.StructuredFindings = append(verdict.StructuredFindings,
		structuredFinding("MINOR", "naming nit in a helper", false))

	// A tampered snapshot URL must not win over the canonical link.
	pr := merge.PullRequest{Number: 7, URL: "https://evil.example/api/pulls/7",
		HeadSHA: "0123456789ABCDEF0123456789ABCDEF01234567"}
	p.Review(ctx, testRepoConfig(false), task, 2, 9, pr, verdict)

	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	if gh.issues[0] != task.IssueNumber {
		t.Fatalf("comment posted on issue %d, want %d", gh.issues[0], task.IssueNumber)
	}
	if warnings := warnings(); len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	body := gh.bodies[0]
	for _, want := range []string{
		"🤖 ClickVibe — independent review",
		"Decision: REQUEST_CHANGES (round 2)",
		"PR: https://github.com/example/project/pull/7",
		"Reviewed HEAD: 0123456789abcdef0123456789abcdef01234567",
		"Reviewer run: 9",
		"- [blocking] bad thing happened in the hot path",
		"apps/daemon/internal/store/schema.go misses the new column",
		"<details>",
		"Structured findings:",
		"MINOR naming nit in a helper",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
	for _, banned := range []string{
		"please do not leak", "private note", "budget cap of 42 units",
	} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(banned)) {
			t.Fatalf("private transcript leaked: %q\n%s", banned, body)
		}
	}
	if !strings.Contains(body, "[REDACTED]") {
		t.Fatalf("redaction placeholder missing:\n%s", body)
	}
	marker := lastLine(body)
	if !strings.HasPrefix(marker, MarkerPrefix) || !strings.HasSuffix(marker, " -->") {
		t.Fatalf("marker line malformed: %q", marker)
	}
	if !strings.Contains(marker, "kind=review key=review/run=9 -->") ||
		!strings.Contains(marker, "task="+task.ID) {
		t.Fatalf("marker fields wrong: %q", marker)
	}
}

func TestReviewPrivacyAndMarkupEscaping(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = "first line of secret reply\nsecond line with  odd   spacing"
		task.Steering = []string{"internal deadline 2024-12-31 must stay hidden"}
		return nil
	})
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}

	verdict := &review.Verdict{
		Decision:     review.ChangesRequired,
		ScopeAudit:   "<script>COMPLETE</script>",
		BreakerState: "DESIGN_TRIPPED @ghost",
		Summary: strings.Join([]string{
			"second line with odd spacing leaked?",
			"internal deadline 2024-12-31 must stay hidden",
			"token ghp_ABCDEF123456789abcdef and Authorization: Bearer sk123value",
			"api_key=supersecretvalue42 login at https://user:pass@github.example/x",
			"build log at /home/alice/secrets/clickvibe/state.db done",
			"ping @ghost and <script>alert(1)</script> plus ``` fenced ```",
		}, " | "),
		Findings: []string{"relative refs like apps/daemon/internal/audit stay intact"},
	}
	p.Review(ctx, testRepoConfig(false), task, 1, 5, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, verdict)
	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	body := gh.bodies[0]
	for _, banned := range []string{
		"second line with odd spacing", "first line of secret reply", "must stay hidden",
		"ghp_ABCDEF123456789abcdef", "Bearer sk123value", "supersecretvalue42",
		"user:pass@", "/home/alice", "@ghost", "<script>", "```",
	} {
		if strings.Contains(body, banned) {
			t.Fatalf("body leaked %q:\n%s", banned, body)
		}
	}
	for _, want := range []string{
		"[REDACTED]", "&#64;ghost", "&lt;script&gt;", "'' fenced ''",
		"apps/daemon/internal/audit stay intact",
		"scope audit &lt;script&gt;COMPLETE&lt;/script&gt;",
		"circuit breaker DESIGN_TRIPPED &#64;ghost",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

func TestReviewKeyFindingsFallbackAndApproveSilence(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}

	refusal := &review.Verdict{Decision: review.ChangesRequired,
		Findings: []string{"plain text finding one"}, StructuredFindings: nil}
	p.Review(ctx, testRepoConfig(false), task, 1, 11, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, refusal)
	approval := &review.Verdict{Decision: review.Approve,
		ScopeAudit: "NOT_REQUIRED", BreakerState: "NORMAL",
		Findings: []string{"minor text note"}}
	p.Review(ctx, testRepoConfig(false), task, 2, 12, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, approval)

	if gh.posts() != 2 {
		t.Fatalf("posts = %d, want 2", gh.posts())
	}
	if !strings.Contains(gh.bodies[0], "- plain text finding one") {
		t.Fatalf("refusal headline must carry text findings:\n%s", gh.bodies[0])
	}
	if strings.Contains(gh.bodies[1], "Key findings") {
		t.Fatalf("approval must not headline non-blocking notes:\n%s", gh.bodies[1])
	}
	if !strings.Contains(gh.bodies[1], "Decision: APPROVE (round 2)") {
		t.Fatalf("approval decision line wrong:\n%s", gh.bodies[1])
	}
}

func TestReviewWaitRepeatsAtSameRoundUseRunIDs(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}
	verdict := &review.Verdict{Decision: review.Wait, Summary: "waiting on an external human call"}

	p.Review(ctx, testRepoConfig(false), task, 1, 21, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, verdict)
	p.Review(ctx, testRepoConfig(false), task, 1, 22, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, verdict)
	if gh.posts() != 2 {
		t.Fatalf("posts = %d, want 2 (distinct reviewer runs)", gh.posts())
	}
	if !strings.Contains(lastLine(gh.bodies[0]), "key=review/run=21") ||
		!strings.Contains(lastLine(gh.bodies[1]), "key=review/run=22") {
		t.Fatalf("WAIT markers must key on run IDs: %q | %q", lastLine(gh.bodies[0]), lastLine(gh.bodies[1]))
	}
	// The identical reviewer run is never posted twice.
	p.Review(ctx, testRepoConfig(false), task, 1, 21, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, verdict)
	if gh.posts() != 2 {
		t.Fatalf("posts = %d, want 2 (same run deduped)", gh.posts())
	}
}

func TestMergedPublishesVerificationPromptAndDedupes(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}
	pr := merge.PullRequest{Number: 7, URL: "https://github.com/Example/Project/pull/7",
		HeadSHA: "FEDCBA9876543210fedcba9876543210fedcba98", State: "merged"}

	p.Merged(ctx, testRepoConfig(false), task, pr)
	p.Merged(ctx, testRepoConfig(false), task, pr) // same milestone: deduped
	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	body := gh.bodies[0]
	for _, want := range []string{
		"🤖 ClickVibe — merged, awaiting acceptance",
		"PR: https://github.com/example/project/pull/7",
		"Merged HEAD: fedcba9876543210fedcba9876543210fedcba98",
		"verify the change actually resolves this issue before closing",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("merged body missing %q:\n%s", want, body)
		}
	}
	if !strings.Contains(lastLine(body), "kind=merged key=merge/pr=7:head=fedcba9876543210fedcba9876543210fedcba98") {
		t.Fatalf("merged marker wrong: %q", lastLine(body))
	}

	// A genuinely new merge (new HEAD) is a new milestone.
	newHead := pr
	newHead.HeadSHA = "0123456789abcdef0123456789abcdef01234567"
	p.Merged(ctx, testRepoConfig(false), task, newHead)
	if gh.posts() != 2 {
		t.Fatalf("posts = %d, want 2 after re-merge", gh.posts())
	}
}

func TestReconcileSuppressesFeedbackAndSanitizesCause(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gh := &recordingGitHub{}
	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: gh}
	hookLogger(p)

	// The HITL bridge owns blocking comments when feedback is on: no audit
	// duplicate, and no journal claim either.
	p.Reconcile(ctx, testRepoConfig(true), task, 99, "review",
		errors.New("merge: ci checks not green"))
	if gh.posts() != 0 || len(warnings()) != 0 {
		t.Fatalf("feedback repo must be skipped: posts=%d warnings=%v", gh.posts(), warnings())
	}
	if claimed, err := db.ClaimAuditMarker(ctx, task.ID, "reconcile/rev=99"); err != nil || !claimed {
		t.Fatalf("suppressed reconcile must not claim: claimed=%v err=%v", claimed, err)
	}

	cause := fmt.Errorf("GitHub CLI exited with status 1: gh: ghp_ABCDEF123456789abcdef rejected\n  second line")
	p.Reconcile(ctx, testRepoConfig(false), task, 4, "review", cause)
	p.Reconcile(ctx, testRepoConfig(false), task, 4, "review", cause) // same revision: deduped
	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	body := gh.bodies[0]
	for _, want := range []string{
		"🤖 ClickVibe — paused for reconciliation",
		"Phase: independent review",
		"Cause: GitHub CLI exited with status 1: gh: [REDACTED] rejected second line",
		"no reply is needed in this thread",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("reconcile body missing %q:\n%s", want, body)
		}
	}
	for _, banned := range []string{"ghp_ABCDEF123456789abcdef", "\n  second line", "/resume", "/resolve-unmerged"} {
		if strings.Contains(body, banned) {
			t.Fatalf("reconcile body leaked or prompted %q:\n%s", banned, body)
		}
	}

	// A new attention revision is a new milestone.
	p.Reconcile(ctx, testRepoConfig(false), task, 5, "merging", nil)
	if gh.posts() != 2 {
		t.Fatalf("posts = %d, want 2 after new revision", gh.posts())
	}
	if !strings.Contains(gh.bodies[1], "Phase: merge delivery") ||
		!strings.Contains(lastLine(gh.bodies[1]), "key=reconcile/rev=5") {
		t.Fatalf("second reconcile wrong:\n%s", gh.bodies[1])
	}
}

func TestPostFailureKeepsClaimAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "audit-reopen.sqlite")
	db, err := store.Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, testRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, testRepo, now, []store.Task{{
		IssueKey: testRepo + "#6", Repo: testRepo, IssueNumber: 6, Title: "reopen fixture",
		State: store.Reviewing, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("fixture: %v, %v", tasks, err)
	}
	task := tasks[0]
	failing := &recordingGitHub{err: context.DeadlineExceeded}
	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: failing}
	hookLogger(p)

	verdict := &review.Verdict{Decision: review.Wait, Summary: "waiting"}
	p.Review(ctx, testRepoConfig(false), task, 1, 31, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, verdict)
	p.Review(ctx, testRepoConfig(false), task, 1, 31, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, verdict)
	if failing.tries() != 1 {
		t.Fatalf("attempts = %d, want exactly one uncertain attempt", failing.tries())
	}
	lines := warnings()
	if len(lines) != 1 {
		t.Fatalf("warnings = %v, want one line", lines)
	}
	if !strings.Contains(lines[0], "post failed") || !strings.Contains(lines[0], "claim kept") ||
		!strings.Contains(lines[0], "context deadline exceeded") || strings.ContainsAny(lines[0], "\n") {
		t.Fatalf("failure warning malformed: %q", lines[0])
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// A restarted daemon with healthy GitHub must not repost the milestone:
	// the uncertain first attempt stays claimed durably.
	reopened, err := store.Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	healthy := &recordingGitHub{}
	p2 := &Publisher{Store: reopened, GitHub: healthy}
	p2.Review(ctx, testRepoConfig(false), task, 1, 31, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, verdict)
	if healthy.posts() != 0 {
		t.Fatalf("claimed milestone reposted after reopen: %d", healthy.posts())
	}
	// A different reviewer run still publishes.
	p2.Review(ctx, testRepoConfig(false), task, 1, 32, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, verdict)
	if healthy.posts() != 1 {
		t.Fatalf("new milestone not published: %d", healthy.posts())
	}
}

func TestClaimFailureSkipsPostAndMutatesNothing(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gh := &recordingGitHub{}
	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: gh}
	hookLogger(p)

	ghost := task // valid shape, unknown identity: the claim hits the foreign key
	ghost.ID = "t-unknown"
	ghost.IssueNumber = 6
	p.Reconcile(ctx, testRepoConfig(false), ghost, 1, "review", errors.New("boom"))
	p.Reconcile(ctx, testRepoConfig(false), ghost, 1, "review", errors.New("boom"))
	if gh.posts() != 0 {
		t.Fatalf("posts = %d, want 0 on claim failure", gh.posts())
	}
	lines := warnings()
	if len(lines) != 2 {
		t.Fatalf("warnings = %v, want one per attempt", lines)
	}
	if !strings.Contains(lines[0], "claim failed") || !strings.Contains(lines[0], "comment skipped") {
		t.Fatalf("claim warning malformed: %q", lines[0])
	}
	if strings.Contains(lines[0], "\n") {
		t.Fatalf("claim warning must stay one line: %q", lines[0])
	}
}

func TestSideChannelIsTimeBounded(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gh := &recordingGitHub{block: 10 * time.Second}
	p := &Publisher{Store: db, GitHub: gh, timeout: 50 * time.Millisecond}
	p.logf = func(string, ...any) {} // keep the expected timeout warning out of test output

	start := time.Now()
	p.Merged(ctx, testRepoConfig(false), task,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("publish blocked for %v, want bounded by the side-channel timeout", elapsed)
	}
	if gh.posts() != 0 {
		t.Fatalf("posts = %d, want 0 (call never completed)", gh.posts())
	}
	// The claim was won before the stalled POST, so a retry is refused.
	quick := &recordingGitHub{}
	p2 := &Publisher{Store: db, GitHub: quick}
	p2.Merged(ctx, testRepoConfig(false), task, merge.PullRequest{Number: 7, HeadSHA: "abc1234"})
	if quick.posts() != 0 {
		t.Fatalf("uncertain milestone reposted: %d", quick.posts())
	}
}

func TestBodyIsBounded(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}

	verdict := &review.Verdict{Decision: review.ChangesRequired,
		Summary: strings.Repeat("a", 20000)}
	p.Review(ctx, testRepoConfig(false), task, 1, 41, merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, verdict)
	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	if len(gh.bodies[0]) > maxBodyRunes+len(MarkerPrefix)+200 {
		t.Fatalf("body length = %d, want bounded", len(gh.bodies[0]))
	}
	if !strings.Contains(gh.bodies[0], "...") {
		t.Fatalf("truncated body must carry an ellipsis:\n%s", gh.bodies[0])
	}
	marker := lastLine(gh.bodies[0])
	if !strings.HasPrefix(marker, MarkerPrefix) {
		t.Fatalf("marker must survive bounding: %q", marker)
	}
}

func TestNilAndUnwiredPublishersAreSafe(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	var p *Publisher
	p.Review(ctx, testRepoConfig(false), task, 1, 1,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, &review.Verdict{Decision: review.Wait})
	p.Merged(ctx, testRepoConfig(false), task, merge.PullRequest{Number: 7, HeadSHA: "abc1234"})
	p.Reconcile(ctx, testRepoConfig(false), task, 1, "review", errors.New("boom"))

	unwired := &Publisher{Store: db}
	unwired.Review(ctx, testRepoConfig(false), task, 1, 1,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, &review.Verdict{Decision: review.Wait})

	missing := &Publisher{GitHub: &recordingGitHub{}}
	missing.Merged(ctx, testRepoConfig(false), task, merge.PullRequest{Number: 7, HeadSHA: "abc1234"})
}

func TestNilVerdictSkipsPublication(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	gh := &recordingGitHub{}
	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: gh}
	hookLogger(p)

	p.Review(ctx, testRepoConfig(false), task, 1, 51,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"}, nil)
	if gh.posts() != 0 {
		t.Fatalf("posts = %d, want 0", gh.posts())
	}
	if len(warnings()) != 1 || !strings.Contains(warnings()[0], "nil verdict") {
		t.Fatalf("warnings = %v, want one nil-verdict line", warnings())
	}
}

func TestExternalDecisionMapping(t *testing.T) {
	cases := map[string]string{
		review.Approve:         "APPROVE",
		review.ChangesRequired: "REQUEST_CHANGES",
		review.Wait:            "WAIT",
		"nonsense":             "UNKNOWN",
	}
	for decision, want := range cases {
		if got := externalDecision(decision); got != want {
			t.Fatalf("externalDecision(%q) = %q, want %q", decision, got, want)
		}
	}
}

func TestCanonicalMarkerFieldsAndSHAs(t *testing.T) {
	if got := canonicalMarkerField(`task" --> forge kind=x`, 120); strings.ContainsAny(got, `"> `) {
		t.Fatalf("marker field charset unsafe: %q", got)
	}
	if got := canonicalMarkerField("  ", 120); got != "unknown" {
		t.Fatalf("empty marker field = %q", got)
	}
	if got := canonicalMarkerField(strings.Repeat("x", 500), 16); len([]rune(got)) > 19 {
		t.Fatalf("marker field unbounded: %q", got)
	}
	if got := canonicalSHA("ABCDEF0123456789"); got != "abcdef0123456789" {
		t.Fatalf("canonicalSHA case: %q", got)
	}
	for _, bad := range []string{"", "zzzz", "abc1234; rm -rf", strings.Repeat("a", 65)} {
		if got := canonicalSHA(bad); got != "unknown" {
			t.Fatalf("canonicalSHA(%q) = %q, want unknown", bad, got)
		}
	}
}

func TestCanonicalPRLinks(t *testing.T) {
	cases := []struct {
		name  string
		repo  string
		prURL string
		want  string
	}{
		{"snapshot canonical", "example/project", "https://github.com/example/project/pull/7",
			"https://github.com/example/project/pull/7"},
		{"case-insensitive snapshot", "example/project", "https://github.com/Example/Project/pull/7",
			"https://github.com/example/project/pull/7"},
		{"api url rejected", "example/project", "https://api.github.com/repos/example/project/pulls/7",
			"https://github.com/example/project/pull/7"},
		{"wrong number rejected", "example/project", "https://github.com/example/project/pull/8",
			"https://github.com/example/project/pull/7"},
		{"empty url constructed", "example/project", "",
			"https://github.com/example/project/pull/7"},
		{"bad repo identity", "example", "https://github.com/example/pull/7", ""},
		{"subpath repo rejected", "example/project/extra", "", ""},
	}
	for _, tc := range cases {
		if got := prLink(tc.repo, 7, tc.prURL); got != tc.want {
			t.Fatalf("%s: prLink = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSecretRedactionForms(t *testing.T) {
	cases := []struct{ in, banned, want string }{
		{"token ghp_ABCDEF0123456789abcdef", "ghp_ABCDEF0123456789abcdef", "[REDACTED]"},
		{"Authorization: Bearer abc123def456", "abc123def456", "Bearer [REDACTED]"},
		{"Authorization: Basic dXNlcjpwYXNzd29yZA==", "dXNlcjpwYXNzd29yZA==", "Basic [REDACTED]"},
		{"api_key=supersecretvalue42", "supersecretvalue42", "api_key=[REDACTED]"},
		{`password: "hunter 2"`, `hunter 2`, `[REDACTED]`},
		{"clone at https://user:pass@github.example/x.git", "user:pass@", "https://[REDACTED]@"},
		{"log at /home/alice/.local/clickvibe/state.db.", "/home/alice", "[REDACTED]"},
		{"windows profile C:\\Users\\alice\\secrets.txt", "C:\\Users\\alice", "[REDACTED]"},
		{"tilde path ~/work/secrets.txt", "~/work", "[REDACTED]"},
	}
	for _, tc := range cases {
		got := redactSecrets(tc.in)
		if strings.Contains(got, tc.banned) {
			t.Fatalf("redactSecrets(%q) = %q, leaked %q", tc.in, got, tc.banned)
		}
		if !strings.Contains(got, tc.want) {
			t.Fatalf("redactSecrets(%q) = %q, want placeholder %q", tc.in, got, tc.want)
		}
	}
	if got := redactSecrets("apps/daemon/internal/store/schema.go stays"); got != "apps/daemon/internal/store/schema.go stays" {
		t.Fatalf("repo-relative path rewritten: %q", got)
	}
}

func TestVerbatimRedactionWhitespaceVariants(t *testing.T) {
	r := newRedactor("multi  space reply line\n\ttabbed second line", []string{"steering entry\twith tabs inside"})
	cases := []struct{ in, banned string }{
		{"quoted: multi space reply line here", "multi space reply line"},
		{"quoted: multi  space reply line here", "multi  space reply line"},
		{"quoted: tabbed second line ok", "tabbed second line"},
		{"steering entry with tabs inside noted", "steering entry with tabs inside"},
	}
	for _, tc := range cases {
		got := r.redact(tc.in)
		if strings.Contains(got, tc.banned) {
			t.Fatalf("redact(%q) = %q, leaked %q", tc.in, got, tc.banned)
		}
	}
	// Short generic lines must not become redaction patterns.
	short := newRedactor("ok go", nil)
	if got := short.redact("ok go and ship it"); got != "ok go and ship it" {
		t.Fatalf("short line redacted: %q", got)
	}
}

func TestBoundTruncatesOnRuneBoundary(t *testing.T) {
	if got := bound("hello", 10); got != "hello" {
		t.Fatalf("bound short = %q", got)
	}
	if got := bound("hello world", 5); got != "hello..." {
		t.Fatalf("bound long = %q", got)
	}
	multibyte := strings.Repeat("é", 10)
	if got := bound(multibyte, 4); got != strings.Repeat("é", 4)+"..." {
		t.Fatalf("bound runes = %q", got)
	}
}
