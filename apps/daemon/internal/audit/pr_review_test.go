package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

func TestReviewAuditPublishesTwoCommitsWithGitHubAdapter(t *testing.T) {
	dir := t.TempDir()
	db := openPublisherStore(t, filepath.Join(dir, "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	const secondHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// The task points at a replacement PR by the time the first two verdicts
	// drain. Only the PR and commits carried by the review events may be used.
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.PRNumber, current.ReviewedSHA = 99, secondHead
		return tx.SaveTask(&current)
	}))
	before, err := db.Task(ctx, task.ID)
	requirePublisherOK(t, err)
	t.Setenv("REVIEW_AUDIT_FIXTURE", dir)
	t.Setenv("REVIEW_AUDIT_HEAD", secondHead)
	fakeGH(t, `
[ "$#" -ge 4 ] && [ "$1" = api ] && [ "$2" = --hostname ] && [ "$3" = github.com ] || exit 21
shift 3
printf '%s\n' "$1" >> "$REVIEW_AUDIT_FIXTURE/calls"
case "$1" in
  repos/org/repo/pulls/7)
    [ "$3" = GET ] || exit 22
    printf '{"head":{"sha":"%s"},"base":{"sha":"cccccccccccccccccccccccccccccccccccccccc"}}' "$REVIEW_AUDIT_HEAD"
    ;;
  'repos/org/repo/pulls/7/files?per_page=100')
    [ "$3" = GET ] || exit 23
    printf '%s' '[{"filename":"src/example.go","status":"modified","patch":"@@ -4 +4 @@\n-old\n+new","additions":1,"deletions":1}]'
    ;;
  repos/org/repo/pulls/7/reviews)
    [ "$2" = --method ] && [ "$3" = POST ] && [ "$7" = --input ] || exit 24
    if [ -e "$REVIEW_AUDIT_FIXTURE/review1" ]; then
      [ ! -e "$REVIEW_AUDIT_FIXTURE/review2" ] || exit 25
      cat "$8" > "$REVIEW_AUDIT_FIXTURE/review2"
      cat "$REVIEW_AUDIT_FIXTURE/response2"
    else
      cat "$8" > "$REVIEW_AUDIT_FIXTURE/review1"
      cat "$REVIEW_AUDIT_FIXTURE/response1"
    fi
    ;;
  repos/org/repo/issues/8/comments)
    [ "$2" = -X ] && [ "$3" = POST ] && [ "$4" = -f ] || exit 26
    if [ -e "$REVIEW_AUDIT_FIXTURE/issue1" ]; then
      [ ! -e "$REVIEW_AUDIT_FIXTURE/issue2" ] || exit 27
      printf '%s' "${5#body=}" > "$REVIEW_AUDIT_FIXTURE/issue2"
    else
      printf '%s' "${5#body=}" > "$REVIEW_AUDIT_FIXTURE/issue1"
    fi
    printf '{"id":123}'
    ;;
  *) exit 28 ;;
esac
`)
	p := NewPublisher(db, github.New(nil), nil, nil)
	first := review.Verdict{Decision: review.Approve, Summary: "First verdict",
		Findings: []string{"Historical finding"}, FindingLocations: []review.FindingLocation{{Path: "src/example.go", Line: 4}}}
	second := review.Verdict{Decision: review.ChangesRequired, Summary: "Second verdict",
		Findings:         []string{"Check escaped <input> and @someone", "Repeated " + publisherReply},
		FindingLocations: []review.FindingLocation{{Path: "src/example.go", Line: 4}, {Path: "src/example.go", Line: 4}},
		Verification:     []string{"go test ./... passed", "Observed " + publisherReply}}
	rounds := []struct {
		head, state, action, label string
		verdict                    review.Verdict
	}{
		{publisherHead, "COMMENTED", "COMMENT", "APPROVE", first},
		{secondHead, "CHANGES_REQUESTED", "REQUEST_CHANGES", "REQUEST_CHANGES", second},
	}
	for i, round := range rounds {
		number, runID := i+1, int64(41+i)
		key := fmt.Sprintf("review/run=%d", runID)
		marker := MarkerLine(task.ID, store.AuditReview, key)
		response := fmt.Sprintf("HTTP/2.0 200\r\n\r\n"+`{"id":%d,"commit_id":%q,"state":%q,"body":%q,"html_url":"https://wrong.example/review"}`,
			601+i, round.head, round.state, marker)
		requirePublisherOK(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("response%d", number)), []byte(response), 0600))
		requirePublisherOK(t, p.EnqueueReview(ctx, task, runID, number, 7, round.head, round.verdict))
	}
	for range rounds {
		if !p.dispatchNext(ctx) {
			t.Fatal("expected a claimed review")
		}
	}
	for i, round := range rounds {
		number, runID := i+1, int64(41+i)
		requirePublisherOK(t, p.EnqueueReview(ctx, task, runID, number, 7, round.head, round.verdict))
		var payload struct {
			Commit   string `json:"commit_id"`
			Event    string `json:"event"`
			Body     string `json:"body"`
			Comments []struct {
				Path, Side, Body string
				Line             int
			} `json:"comments"`
		}
		payloadFile, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("review%d", number)))
		requirePublisherOK(t, err)
		requirePublisherOK(t, json.Unmarshal(payloadFile, &payload))
		issueFile, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("issue%d", number)))
		requirePublisherOK(t, err)
		issue := string(issueFile)
		if payload.Commit != round.head || payload.Event != round.action || !strings.Contains(payload.Body, round.label) ||
			!strings.Contains(payload.Body, round.head) || !strings.Contains(payload.Body, fmt.Sprintf("round %d", number)) ||
			!strings.HasSuffix(payload.Body, MarkerLine(task.ID, store.AuditReview, fmt.Sprintf("review/run=%d", runID))) {
			t.Fatalf("review %d had unexpected payload %s", number, payloadFile)
		}
		wantReviewURL := fmt.Sprintf("https://github.com/org/repo/pull/7#pullrequestreview-%d", 601+i)
		if !strings.Contains(issue, wantReviewURL) || !strings.Contains(issue, round.label) ||
			!strings.Contains(issue, fmt.Sprintf("round %d", number)) {
			t.Fatalf("issue status %d = %q", number, issue)
		}
		for _, private := range []string{round.head, "verdict", "finding", "go test", "wrong.example"} {
			if strings.Contains(issue, private) {
				t.Errorf("Issue carried %q: %s", private, issue)
			}
		}
		if i == 0 {
			if len(payload.Comments) != 0 || strings.Count(payload.Body, "Historical finding") != 1 ||
				!strings.Contains(payload.Body, "head has changed") || strings.Contains(payload.Body, "Verification") {
				t.Fatalf("historical Review payload = %s", payloadFile)
			}
		} else if len(payload.Comments) != 2 || payload.Comments[0].Path != "src/example.go" ||
			payload.Comments[0].Line != 4 || payload.Comments[0].Side != "RIGHT" ||
			payload.Comments[1].Path != "src/example.go" || payload.Comments[1].Line != 4 ||
			!strings.Contains(payload.Comments[0].Body, "Check escaped &lt;input&gt; and &#64;someone") ||
			strings.Contains(payload.Body, "Check escaped") || !strings.Contains(payload.Body, "go test ./... passed") ||
			!strings.Contains(payload.Body, "Observed "+publisherReply) {
			t.Fatalf("anchored Review payload = %s", payloadFile)
		}
	}
	if p.dispatchNext(ctx) {
		t.Fatal("published an already-claimed reviewer run")
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	requirePublisherOK(t, err)
	if strings.Count(string(calls), "\n") != 8 {
		t.Fatalf("unexpected GitHub calls:\n%s", calls)
	}
	after, err := db.Task(ctx, task.ID)
	requirePublisherOK(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("audit changed task state: before %+v, after %+v", before, after)
	}
}

func TestReviewAuditPersistsOnlySafeAnchorsAndPrefersNativeFinding(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	const credentialPath = "docs/ghp_ReviewAnchorFixture"
	normalizedPath := "docs/doubled  space"
	overlongPath := "docs/" + strings.Repeat("x", maxAnchorPathBytes)
	verdict := review.Verdict{
		Decision: review.ChangesRequired,
		Findings: []string{"Use atomic commits", "Quoted " + publisherReply, "Check the token", "Check spacing"},
		FindingLocations: []review.FindingLocation{
			{Path: "src/safe.go", Line: 4},
			{Path: "/abs/escape.go", Line: 6},
			{Path: credentialPath, Line: 7},
			{Path: normalizedPath, Line: 8},
		},
	}
	verdict.StructuredFindings = append(verdict.StructuredFindings, struct {
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
		Blocking bool   `json:"blocking"`
	}{Summary: "Use atomic\ncommits"})
	var request github.PRReviewRequest
	p := NewPublisher(db, reviewEndpoint{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			return github.Comment{}, nil
		},
		review: func(_ context.Context, _ config.Repo, _ int, req github.PRReviewRequest) (github.PRReviewResult, error) {
			request = req
			return github.PRReviewResult{ID: 1}, nil
		},
	}, nil, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 19, 1, 7, publisherHead, verdict))
	pending, err := db.AuditEvents(ctx, 1)
	requirePublisherOK(t, err)
	if len(pending) != 1 {
		t.Fatalf("pending reviews = %+v", pending)
	}
	stored := pending[0].Evidence
	for _, forbidden := range []string{"/abs/escape.go", credentialPath, normalizedPath} {
		if strings.Contains(stored, forbidden) {
			t.Errorf("stored review contains %q: %s", forbidden, stored)
		}
	}
	// Issue #406: the finding quoting the task's own reply text renders
	// instead of being withheld wholesale; only genuinely unsafe paths stay
	// unanchored.
	if !strings.Contains(stored, "Quoted "+publisherReply) {
		t.Errorf("stored review lost the quoted human context: %s", stored)
	}
	if safeReviewPath(overlongPath) {
		t.Fatal("accepted an overlong path")
	}
	if !p.dispatchNext(ctx) || len(request.Findings) != 4 ||
		request.Findings[0].Path != "src/safe.go" || request.Findings[0].Line != 4 ||
		!strings.Contains(request.Findings[0].Body, "Use atomic commits") ||
		!strings.Contains(request.Findings[1].Body, "Quoted "+publisherReply) {
		t.Fatalf("unexpected review findings: %+v", request.Findings)
	}
	for _, finding := range request.Findings[1:] {
		if finding.Path != "" || finding.Line != 0 {
			t.Errorf("unsafe anchor survived: %+v", finding)
		}
	}
}

func TestReviewAuditPublishesOlderV2EvidenceAsUnanchoredReview(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	// Earlier v2 producers persisted scrubbed presentation fields without anchors or verification.
	requirePublisherOK(t, db.EnqueueAuditEvent(ctx, store.AuditEvent{
		TaskID: task.ID, Kind: store.AuditReview, Key: "review/run=21", Round: 21,
		Decision: store.AuditWait, Version: 2,
		Evidence: fmt.Sprintf(`{"round":3,"pr":7,"head":%q,"summary":"old summary","findings":["old finding"],"details":["old detail"]}`, publisherHead),
	}))
	var request github.PRReviewRequest
	var issue string
	p := NewPublisher(db, reviewEndpoint{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			issue = body
			return github.Comment{}, nil
		},
		review: func(_ context.Context, _ config.Repo, pr int, req github.PRReviewRequest) (github.PRReviewResult, error) {
			if pr != 7 {
				t.Errorf("older v2 event targeted PR %d", pr)
			}
			request = req
			return github.PRReviewResult{ID: 8}, nil
		},
	}, nil, nil)
	if !p.dispatchNext(ctx) || p.dispatchNext(ctx) || request.Head != publisherHead || request.Event != "COMMENT" ||
		!strings.Contains(request.Body, "old summary") || !strings.Contains(request.Body, "old detail") ||
		strings.Contains(request.Body, "Verification") || len(request.Findings) != 1 ||
		request.Findings[0].Path != "" || request.Findings[0].Line != 0 || !strings.Contains(request.Findings[0].Body, "old finding") ||
		!strings.Contains(issue, "WAIT (round 3)") || !strings.Contains(issue, "/pull/7#pullrequestreview-8") ||
		strings.Contains(issue, "old summary") || strings.Contains(issue, "old finding") {
		t.Fatalf("older v2 review = %+v, Issue body = %q", request, issue)
	}
}

func TestReviewAuditFailureUsesIndependentIssueBudgetAndSafeStatus(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	postErr := diagnosticFixture(t, "printf '%s\\n' 'gh: unavailable (HTTP 503): Authorization: SyntheticReviewSecret' >&2\nexit 1\n", config.Proxy{})
	var logs bytes.Buffer
	var issue string
	var attempts int
	p := NewPublisher(db, reviewEndpoint{
		commentFunc: func(ctx context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > postTimeout || ctx.Err() != nil {
				t.Errorf("Issue POST context deadline = %s, err = %v", deadline, ctx.Err())
			}
			issue = body
			return github.Comment{}, nil
		},
		review: func(ctx context.Context, _ config.Repo, _ int, _ github.PRReviewRequest) (github.PRReviewResult, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) < time.Minute {
				t.Errorf("Review deadline leaves insufficient time for reconciliation: %s", deadline)
			}
			attempts++
			return github.PRReviewResult{ID: 123}, postErr
		},
	}, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	verdict := review.Verdict{Decision: review.Approve, Summary: "Review-specific context"}
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead, verdict))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected a claimed event")
	}
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead, verdict))
	if p.dispatchNext(ctx) || attempts != 1 {
		t.Fatalf("review attempts = %d, want one", attempts)
	}
	for _, expected := range []string{"APPROVE (round 2)", "https://github.com/org/repo/pull/7", "publication could not be confirmed"} {
		if !strings.Contains(issue, expected) {
			t.Errorf("Issue status missing %q: %s", expected, issue)
		}
	}
	for _, forbidden := range []string{"#pullrequestreview-", "Review-specific context", "SyntheticReviewSecret", "HTTP 503"} {
		if strings.Contains(issue, forbidden) {
			t.Errorf("Issue status contains %q: %s", forbidden, issue)
		}
	}
	diagnostic := logs.String()
	if !strings.Contains(diagnostic, `phase="publish PR review"`) || !strings.Contains(diagnostic, "HTTP 503") ||
		!strings.Contains(diagnostic, "[REDACTED]") || strings.Contains(diagnostic, "SyntheticReviewSecret") {
		t.Fatalf("missing or unsafe diagnostic: %s", diagnostic)
	}
}

func TestReviewAuditLogsUnconfirmedWriteAndReconciliationWithoutReplay(t *testing.T) {
	dir := t.TempDir()
	db := openPublisherStore(t, filepath.Join(dir, "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	const secret = "fixtureReviewCredential"
	t.Setenv("REVIEW_AUDIT_CALLS", filepath.Join(dir, "calls"))
	t.Setenv("REVIEW_AUDIT_STDERR", "gh: Service Unavailable (HTTP 503)\nAuthorization: Bearer "+secret+"\n"+strings.Repeat("extra detail ", 40))
	fakeGH(t, `
printf '%s %s\n' "$6" "$4" >> "$REVIEW_AUDIT_CALLS"
case "$4:$6" in
  'repos/org/repo/pulls/7:GET')
    printf '%s' '{"head":{"sha":"abcdef0123456789abcdef0123456789abcdef01"}}' ;;
  'repos/org/repo/pulls/7/reviews:POST')
    printf 'HTTP/2.0 503\nContent-Type: application/json\r\n\r\n%s' '{"message":"Service Unavailable"}'
    printf '%s\n' "$REVIEW_AUDIT_STDERR" >&2
    exit 1 ;;
  'repos/org/repo/pulls/7/reviews?per_page=100&page=1:GET')
    printf '%s' '[]' ;;
  'repos/org/repo/issues/8/comments:POST')
    printf '%s' '{"id":123}' ;;
  *) exit 21 ;;
esac
`)
	var logs bytes.Buffer
	p := NewPublisher(db, github.New(nil), nil, slog.New(slog.NewJSONHandler(&logs, nil)))
	verdict := review.Verdict{Decision: review.Approve}
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead, verdict))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected a claimed review")
	}
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead, verdict))
	if p.dispatchNext(ctx) {
		t.Fatal("dispatched an already-claimed review")
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	requirePublisherOK(t, err)
	want := "GET repos/org/repo/pulls/7\nPOST repos/org/repo/pulls/7/reviews\n" +
		"GET repos/org/repo/pulls/7/reviews?per_page=100&page=1\nPOST repos/org/repo/issues/8/comments\n"
	if string(calls) != want {
		t.Fatalf("GitHub calls = %q, want %q", calls, want)
	}

	var warning struct {
		Level          string `json:"level"`
		Phase          string `json:"phase"`
		Cause          string `json:"cause"`
		Reconciliation string `json:"reconciliation"`
	}
	requirePublisherOK(t, json.Unmarshal(logs.Bytes(), &warning))
	if warning.Level != "WARN" || warning.Phase != "publish PR review" ||
		!strings.Contains(warning.Cause, "Service Unavailable (HTTP 503)") ||
		!strings.Contains(warning.Cause, "[REDACTED]") ||
		!strings.Contains(warning.Reconciliation, "no submitted review matched") {
		t.Fatalf("missing write cause or reconciliation outcome: %s", &logs)
	}
	if strings.Contains(logs.String(), secret) {
		t.Fatal("audit warning exposed the write credential")
	}
	for _, field := range []string{warning.Cause, warning.Reconciliation} {
		if utf8.RuneCountInString(field) > maxCauseRunes+len("...") || strings.ContainsAny(field, "\r\n\u2028\u2029") {
			t.Fatalf("unbounded or multiline diagnostic: %q", field)
		}
	}
}

// stubRejection is the local double for the adapter's typed submission
// refusal, matching the agreed structural interface: Rejection() returns the
// proven HTTP status and the complete structured API diagnostic detail
// fields only, never raw response or CLI stderr.
type stubRejection struct {
	status int
	detail string
}

func (e *stubRejection) Error() string {
	return fmt.Sprintf("submit PR review (HTTP %d): refused by GitHub", e.status)
}

func (e *stubRejection) Rejection() (int, string) { return e.status, e.detail }

// refusalCounters pins the exact write and read counts a refusal scenario
// makes, so idempotence and no-blind-replay hold by assertion.
type refusalCounters struct {
	publishes, reviewLookups, commentReads, commentPosts int
	bodies                                               []string
}

func TestReviewAuditProvenRefusalReportsRefusalWithoutReadBack(t *testing.T) {
	dir := t.TempDir()
	db := openPublisherStore(t, filepath.Join(dir, "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	var fixture refusalCounters
	detail := "Validation Failed. required status check is failing"
	transport := fullReviewTransport{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			fixture.commentPosts++
			fixture.bodies = append(fixture.bodies, body)
			return github.Comment{ID: 410}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			fixture.publishes++
			// The adapter's refusal rides the deterministic CLI evidence, so
			// the durable classifier refuses the stage.
			return github.PRReviewResult{}, gitexec.WithFailureClass(
				&stubRejection{status: 422, detail: detail}, gitexec.FailureDeterministic)
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			fixture.commentReads++
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			fixture.reviewLookups++
			t.Error("a proven refusal ran a review read-back")
			return github.AuditReviewLookup{}, nil
		},
	}
	var logs bytes.Buffer
	p := newRetryPublisher(db, transport, clock, &logs)
	verdict := review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"}
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead, verdict))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the review to be claimed")
	}
	if fixture.publishes != 1 || fixture.commentPosts != 1 || fixture.commentReads != 0 || fixture.reviewLookups != 0 {
		t.Fatalf("counts = publish %d, comment post %d, comment read %d, review read %d",
			fixture.publishes, fixture.commentPosts, fixture.commentReads, fixture.reviewLookups)
	}
	key := "review/run=24"
	marker := MarkerLine(task.ID, store.AuditReview, key)
	if len(fixture.bodies) != 1 {
		t.Fatalf("companion bodies = %q", fixture.bodies)
	}
	body := fixture.bodies[0]
	for _, expected := range []string{"APPROVE (round 2)", "https://github.com/org/repo/pull/7",
		"GitHub refused the review submission (HTTP 422): " + detail, marker} {
		if !strings.Contains(body, expected) {
			t.Errorf("companion body missing %q: %s", expected, body)
		}
	}
	for _, forbidden := range []string{"#pullrequestreview-", "publication could not be confirmed",
		verdict.Summary, "HTTP/1.1", "gh:"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("companion body carried %q: %s", forbidden, body)
		}
	}
	requireAttemptStages(t, db, task.ID, key, map[string]string{
		store.AuditStageReview: store.AuditAttemptRefused,
	})
	row := requireAttempts(t, db, task.ID, key, store.AuditStageReview, store.AuditAttemptRefused, 1)
	if row.Cause != "GitHub refused the review submission (HTTP 422): "+detail ||
		row.Phase != reviewRefusalPhase {
		t.Fatalf("persisted refusal = phase %q cause %q", row.Phase, row.Cause)
	}
	requireJournalHolds(t, db, task.ID, key)
	if !strings.Contains(logs.String(), "GitHub refused the review submission (HTTP 422)") {
		t.Errorf("diagnostic log missing the refusal cause: %s", logs.String())
	}
	// Nothing replays across clocks or reconciliation passes: both stages
	// reached terminal state on the fresh dispatch.
	clock.Advance(24 * time.Hour)
	if p.ReconcileDue(ctx) {
		t.Fatal("a refused milestone came due")
	}
	if fixture.publishes != 1 || fixture.commentPosts != 1 || fixture.reviewLookups != 0 {
		t.Fatalf("reconciliation replayed: publish %d, comment post %d, review read %d",
			fixture.publishes, fixture.commentPosts, fixture.reviewLookups)
	}
}

func TestReviewAuditRefusalDetailStaysSafeAndSaysUnavailable(t *testing.T) {
	const secret = "ghp_RejectionFixtureSecret"
	cases := []struct {
		name, detail, want, forbidden string
	}{
		{"redacted structured detail",
			"request body exceeds limit: Authorization: Bearer " + secret + "\nsecond structured field",
			"GitHub refused the review submission (HTTP 403):", secret},
		{"detail unavailable", "", "GitHub refused the review submission (HTTP 403): reason unavailable", "[REDACTED]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
			task := seedPublisherTask(t, db)
			ctx := t.Context()
			var body string
			p := newRetryPublisher(db, fullReviewTransport{
				commentFunc: func(_ context.Context, _ config.Repo, _ int, comment string) (github.Comment, error) {
					body = comment
					return github.Comment{ID: 7}, nil
				},
				publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
					return github.PRReviewResult{}, gitexec.WithFailureClass(
						&stubRejection{status: 403, detail: tc.detail}, gitexec.FailureDeterministic)
				},
				comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
					return github.AuditCommentLookup{}, nil
				},
				reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
					return github.AuditReviewLookup{}, nil
				},
			}, newFakeClock(), nil)
			requirePublisherOK(t, p.EnqueueReview(ctx, task, 25, 1, 7, publisherHead,
				review.Verdict{Decision: review.Approve}))
			if !p.dispatchNext(ctx) {
				t.Fatal("expected the review to be claimed")
			}
			if !strings.Contains(body, tc.want) || strings.Contains(body, tc.forbidden) || strings.Contains(body, secret) {
				t.Fatalf("companion body = %q, want %q without %q", body, tc.want, tc.forbidden)
			}
			if status := strings.Index(body, "GitHub refused"); status >= 0 {
				line := body[status : status+strings.IndexByte(body[status:], '\n')]
				if strings.ContainsAny(line, "\r\u2028\u2029") || utf8.RuneCountInString(line) > maxCauseRunes+len("...") {
					t.Fatalf("refusal status unbounded or multiline: %q", line)
				}
			}
		})
	}
}

func TestReviewAuditRefusalSurvivesRestartWithoutReplayOrLookup(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	fixture := &refusalCounters{}
	detail := "Validation Failed. required status check is failing"
	var commentErrs []error = []error{errors.New("comment venue unavailable"), nil}
	transport := fullReviewTransport{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			fixture.commentPosts++
			fixture.bodies = append(fixture.bodies, body)
			err := commentErrs[min(fixture.commentPosts, len(commentErrs))-1]
			if err != nil {
				return github.Comment{}, err
			}
			return github.Comment{ID: 411}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			fixture.publishes++
			return github.PRReviewResult{}, gitexec.WithFailureClass(
				&stubRejection{status: 422, detail: detail}, gitexec.FailureDeterministic)
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			fixture.commentReads++
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			fixture.reviewLookups++
			return github.AuditReviewLookup{}, nil
		},
	}
	p := newRetryPublisher(db, transport, clock, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead,
		review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"}))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the review to be claimed")
	}
	key := "review/run=24"
	requireAttemptStages(t, db, task.ID, key, map[string]string{
		store.AuditStageReview:  store.AuditAttemptRefused,
		store.AuditStageComment: store.AuditAttemptDeferred,
	})
	refused := requireAttempts(t, db, task.ID, key, store.AuditStageReview, store.AuditAttemptRefused, 1)
	if refused.Phase != reviewRefusalPhase || !exactReviewRefusalEnvelope(refused.Cause) {
		t.Fatalf("persisted refusal provenance = %+v", refused)
	}
	if fixture.publishes != 1 || fixture.commentPosts != 1 {
		t.Fatalf("fresh dispatch counts = publish %d, comment post %d", fixture.publishes, fixture.commentPosts)
	}
	// Restart between the refused review and the companion: the persisted
	// refusal evidence drives the companion, with no review lookup and no
	// replay of the refused write.
	clock.Advance(retryBackoff(1) + time.Second)
	if !p.ReconcileDue(ctx) {
		t.Fatal("expected the deferred companion to come due")
	}
	if fixture.publishes != 1 || fixture.reviewLookups != 0 {
		t.Fatalf("reconciliation replayed or looked up: publish %d, review read %d", fixture.publishes, fixture.reviewLookups)
	}
	if fixture.commentPosts != 2 || len(fixture.bodies) != 2 {
		t.Fatalf("comment posts = %d (%q)", fixture.commentPosts, fixture.bodies)
	}
	requireAttemptStages(t, db, task.ID, key, map[string]string{
		store.AuditStageReview: store.AuditAttemptRefused,
	})
	for _, expected := range []string{"APPROVE (round 2)",
		"GitHub refused the review submission (HTTP 422): " + detail} {
		if !strings.Contains(fixture.bodies[1], expected) {
			t.Errorf("restarted companion missing %q: %s", expected, fixture.bodies[1])
		}
	}
	if strings.Contains(fixture.bodies[1], "publication could not be confirmed") ||
		strings.Contains(fixture.bodies[1], "#pullrequestreview-") {
		t.Errorf("restarted companion kept an unknown status: %s", fixture.bodies[1])
	}
	// Stage idempotence: a settled companion never posts again.
	clock.Advance(24 * time.Hour)
	if p.ReconcileDue(ctx) {
		t.Fatal("a settled milestone came due")
	}
	if fixture.commentPosts != 2 || fixture.publishes != 1 {
		t.Fatalf("second pass replayed: publish %d, comment post %d", fixture.publishes, fixture.commentPosts)
	}
}

func TestReviewAuditLegacyRefusalStaysUnknownWithoutElevation(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	var reviewLookups, commentPosts int
	var bodies []string
	var commentErrs = []error{errors.New("comment venue unavailable"), nil}
	p := newRetryPublisher(db, fullReviewTransport{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			commentPosts++
			bodies = append(bodies, body)
			if err := commentErrs[min(commentPosts, len(commentErrs))-1]; err != nil {
				return github.Comment{}, err
			}
			return github.Comment{ID: 412}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			// The legacy adapter shape: a deterministic refusal without the
			// typed structured rejection evidence.
			return github.PRReviewResult{}, gitexec.WithFailureClass(
				errors.New("submit PR review (HTTP 422): Validation Failed. required status check is failing"),
				gitexec.FailureDeterministic)
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(_ context.Context, _ config.Repo, _ int, _ string, _ string) (github.AuditReviewLookup, error) {
			reviewLookups++
			return github.AuditReviewLookup{}, nil
		},
	}, clock, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 26, 1, 7, publisherHead,
		review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"}))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the review to be claimed")
	}
	key := "review/run=26"
	requireAttemptStages(t, db, task.ID, key, map[string]string{
		store.AuditStageReview:  store.AuditAttemptRefused,
		store.AuditStageComment: store.AuditAttemptDeferred,
	})
	clock.Advance(retryBackoff(1) + time.Second)
	if !p.ReconcileDue(ctx) {
		t.Fatal("expected the deferred companion to come due")
	}
	// A legacy refusal is never elevated to a proven POST denial by its
	// phase or an HTTP token: the companion resolves the outcome through the
	// review read-back instead.
	if reviewLookups != 1 || commentPosts != 2 {
		t.Fatalf("counts = review lookup %d, comment post %d", reviewLookups, commentPosts)
	}
	if !strings.Contains(bodies[1], "publication could not be confirmed") ||
		strings.Contains(bodies[1], "GitHub refused the review submission") {
		t.Fatalf("legacy refusal was elevated: %s", bodies[1])
	}
}

func TestReviewAuditProvenPermissionRefusalIsTerminalNotParked(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	fixture := &refusalCounters{}
	const detail = "Resource not accessible by integration"
	p := newRetryPublisher(db, fullReviewTransport{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			fixture.commentPosts++
			fixture.bodies = append(fixture.bodies, body)
			return github.Comment{ID: 413}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			fixture.publishes++
			// An explicit permission refusal carries the adapter's
			// needs_human CLI class; it is still a proven POST refusal and
			// must terminate instead of parking for an automatic repost.
			return github.PRReviewResult{}, gitexec.WithFailureClass(
				&stubRejection{status: 403, detail: detail}, gitexec.FailureNeedsHuman)
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			fixture.commentReads++
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			fixture.reviewLookups++
			return github.AuditReviewLookup{}, nil
		},
	}, clock, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 27, 1, 7, publisherHead,
		review.Verdict{Decision: review.Approve}))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the review to be claimed")
	}
	key := "review/run=27"
	row := requireAttempts(t, db, task.ID, key, store.AuditStageReview, store.AuditAttemptRefused, 1)
	if row.Phase != reviewRefusalPhase ||
		row.Cause != "GitHub refused the review submission (HTTP 403): "+detail {
		t.Fatalf("permission refusal = %+v", row)
	}
	if fixture.publishes != 1 || fixture.commentPosts != 1 ||
		fixture.reviewLookups != 0 || fixture.commentReads != 0 {
		t.Fatalf("counts = publish %d, comment post %d, review read %d, comment read %d",
			fixture.publishes, fixture.commentPosts, fixture.reviewLookups, fixture.commentReads)
	}
	if !strings.Contains(fixture.bodies[0], "GitHub refused the review submission (HTTP 403): "+detail) {
		t.Fatalf("companion body = %q", fixture.bodies[0])
	}
	// Never parked for an automatic repost: no attempt comes due later.
	clock.Advance(24 * time.Hour)
	if p.ReconcileDue(ctx) {
		t.Fatal("a terminal permission refusal came due for repost")
	}
	if fixture.publishes != 1 || fixture.commentPosts != 1 {
		t.Fatalf("permission refusal replayed: publish %d, comment post %d",
			fixture.publishes, fixture.commentPosts)
	}
}

func TestReviewAuditPersistedRefusalRequiresDedicatedPhaseAndExactEnvelope(t *testing.T) {
	validCause := reviewRefusalPrefix + "422): Validation Failed. required status check is failing"
	cases := []struct {
		name, phase, cause string
	}{
		{"legacy publish phase", "publish PR review", validCause},
		{"read-back phase", "audit review read-back", validCause},
		{"dedicated phase missing separator", reviewRefusalPhase, reviewRefusalPrefix + "422) Validation Failed"},
		{"dedicated phase non-4xx status", reviewRefusalPhase, "GitHub refused the review submission (HTTP 503): Service Unavailable"},
		{"dedicated phase empty reason", reviewRefusalPhase, "GitHub refused the review submission (HTTP 422): "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
			task := seedPublisherTask(t, db)
			ctx := t.Context()
			clock := newFakeClock()
			event, err := buildReviewMilestone(task, 24, 2, 7, publisherHead,
				review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"})
			requirePublisherOK(t, err)
			crashAfterClaim(t, db, clock, event, []string{store.AuditStageReview, store.AuditStageComment})
			key := event.Key
			reviewRow, ok := func() (store.AuditAttempt, bool) {
				rows, readErr := db.AuditAttemptsFor(ctx, task.ID, key)
				requirePublisherOK(t, readErr)
				for _, row := range rows {
					if row.Stage == store.AuditStageReview {
						return row, true
					}
				}
				return store.AuditAttempt{}, false
			}()
			if !ok {
				t.Fatal("missing review attempt row")
			}
			requirePublisherOK(t, db.RefuseAuditAttempt(ctx, reviewRow, tc.cause, tc.phase, clock.Now()))
			var bodies []string
			var posts, lookups int
			p := newRetryPublisher(db, fullReviewTransport{
				commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
					posts++
					bodies = append(bodies, body)
					return github.Comment{ID: 414}, nil
				},
				publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
					t.Error("persisted provenance failure replayed the review write")
					return github.PRReviewResult{}, nil
				},
				comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
					return github.AuditCommentLookup{}, nil
				},
				reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
					lookups++
					return github.AuditReviewLookup{}, nil
				},
			}, clock, nil)
			if !p.ReconcileDue(ctx) {
				t.Fatal("expected the pending companion to be reconciled")
			}
			if lookups != 1 || posts != 1 {
				t.Fatalf("counts = review lookups %d, comment posts %d", lookups, posts)
			}
			if strings.Contains(bodies[0], "GitHub refused the review submission") ||
				!strings.Contains(bodies[0], "publication could not be confirmed") ||
				strings.Contains(bodies[0], "#pullrequestreview-") {
				t.Fatalf("persisted refusal was elevated or claimed: %s", bodies[0])
			}
			requireAttempts(t, db, task.ID, key, store.AuditStageReview, store.AuditAttemptRefused, 1)
		})
	}
}

func TestReviewAuditCompanionLookupFailureStaysPendingWithoutPost(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	event, err := buildReviewMilestone(task, 24, 2, 7, publisherHead,
		review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"})
	requirePublisherOK(t, err)
	claimed := crashAfterClaim(t, db, clock, event, []string{store.AuditStageReview, store.AuditStageComment})
	key := event.Key
	rows, err := db.AuditAttemptsFor(ctx, task.ID, key)
	requirePublisherOK(t, err)
	reviewRow, ok := findAttempt(rows, store.AuditStageReview)
	if !ok {
		t.Fatal("missing review attempt row")
	}
	requirePublisherOK(t, db.RefuseAuditAttempt(ctx, reviewRow,
		reviewRefusalPrefix+"422): Validation Failed", reviewRefusalPhase, clock.Now()))
	posts := 0
	p := newRetryPublisher(db, fullReviewTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			posts++
			return github.Comment{ID: 415}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			return github.PRReviewResult{}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			return github.AuditReviewLookup{}, nil
		},
	}, clock, nil)
	stages, _, ready := p.prepare(ctx, claimed, true)
	if !ready {
		t.Fatal("prepared review plan was not ready")
	}
	commentStage, ok := findStage(stages, store.AuditStageComment)
	if !ok {
		t.Fatal("missing companion stage")
	}
	// Cancel the local read context so the persisted attempt lookup fails
	// during companion preparation; no fallback status may be posted.
	lookupCtx, cancel := context.WithCancel(ctx)
	cancel()
	writeErr := commentStage.write(lookupCtx)
	if writeErr == nil {
		t.Fatal("local attempt lookup failure unexpectedly allowed a post")
	}
	if classifyOutcome(writeErr) != outcomeDeferred {
		t.Fatalf("local attempt lookup failure classified as %v", classifyOutcome(writeErr))
	}
	if posts != 0 {
		t.Fatalf("local attempt lookup failure posted a companion: %d", posts)
	}
	requireAttempts(t, db, task.ID, key, store.AuditStageComment, store.AuditAttemptPending, 0)
}

func TestReviewAuditWithIssueOnlyTransportPostsStatus(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	var issue string
	var logs bytes.Buffer
	p := NewPublisher(db, commentFunc(func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
		issue = body
		return github.Comment{}, nil
	}), nil, slog.New(slog.NewTextHandler(&logs, nil)))
	verdict := review.Verdict{Decision: review.Wait, Summary: "A reviewer explanation", Findings: []string{"A finding"}}
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 31, 1, 7, publisherHead, verdict))
	if !p.dispatchNext(ctx) || p.dispatchNext(ctx) ||
		!strings.Contains(issue, "WAIT (round 1)") || !strings.Contains(issue, "/pull/7") ||
		!strings.Contains(issue, "publication could not be confirmed") ||
		strings.Contains(issue, verdict.Summary) || strings.Contains(issue, verdict.Findings[0]) ||
		strings.Contains(issue, "#pullrequestreview-") ||
		!strings.Contains(logs.String(), "PR review transport is unavailable") {
		t.Fatalf("unexpected Issue status or warning: %q / %q", issue, logs.String())
	}
}
