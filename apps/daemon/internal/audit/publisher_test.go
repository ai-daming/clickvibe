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
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type commentFunc func(context.Context, config.Repo, int, string) (github.Comment, error)

func (f commentFunc) PostComment(ctx context.Context, repo config.Repo, issue int, body string) (github.Comment, error) {
	return f(ctx, repo, issue, body)
}

type reviewEndpoint struct {
	commentFunc
	review func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error)
}

func (f reviewEndpoint) PublishPRReview(ctx context.Context, repo config.Repo, pr int, request github.PRReviewRequest) (github.PRReviewResult, error) {
	return f.review(ctx, repo, pr, request)
}

const (
	publisherHead  = "abcdef0123456789abcdef0123456789abcdef01"
	publisherReply = "private reply from the operator"
)

func openPublisherStore(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedPublisherTask(t *testing.T, db *store.Store) store.Task {
	t.Helper()
	err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO tasks
			(id,issue_key,repo,issue_number,title,state,created_at,updated_at,reply_text,review_report,pr_body)
			VALUES ('task-1','org/repo#8','org/repo',8,'unrelated title','reviewing',0,0,?,
			        'unrelated review report','unrelated PR body')`, publisherReply)
		return err
	})
	requirePublisherOK(t, err)
	task, err := db.Task(t.Context(), "task-1")
	requirePublisherOK(t, err)
	return task
}

func requirePublisherOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func waitPublisher[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for publisher")
		var zero T
		return zero
	}
}

func startPublisher(ctx context.Context, p *Publisher) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	return done
}

func TestPublisherMigratesV7AndAttemptsOnlyMetadataOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.db")
	db := openPublisherStore(t, path)
	task := seedPublisherTask(t, db)
	const legacyBody = "Legacy rendered notes: ghp_F16SyntheticPublisherFixture at /home/f16/.config/clickvibe"
	const attemptedBody = "Already attempted: ghp_F16SyntheticAttemptedFixture"
	// Reuse the shared task schema and journal. Restore the v7 outbox and
	// remove the later reply table so Store.Open can run the migrations.
	requirePublisherOK(t, db.Change(t.Context(), func(tx *store.Tx) error {
		if _, err := tx.Exec(`DROP TABLE audit_events;
			DROP TABLE lead_public_replies;
			CREATE TABLE audit_pending (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				task_id TEXT NOT NULL REFERENCES tasks(id),
				repo TEXT NOT NULL COLLATE NOCASE,
				issue_number INTEGER NOT NULL,
				kind TEXT NOT NULL,
				marker_key TEXT NOT NULL,
				body TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				UNIQUE (task_id, marker_key)
			);
			PRAGMA user_version = 7`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO audit_pending
			(task_id, repo, issue_number, kind, marker_key, body, created_at) VALUES
			(?, 'archive/route', 99, 'review', 'review/run=41', ?, 1),
			(?, 'archive/route', 99, 'review', 'review/run=42', ?, 2)`, task.ID, attemptedBody, task.ID, legacyBody); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO audit_comments (task_id, marker_key, claimed_at)
			VALUES (?, 'review/run=41', 23)`, task.ID)
		return err
	}))
	requirePublisherOK(t, db.Close())
	db = openPublisherStore(t, path)
	legacy := store.AuditEvent{TaskID: task.ID, Kind: store.AuditReview, Key: "review/run=42", Round: 42}
	pending, err := db.AuditEvents(t.Context(), 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 {
		t.Fatalf("migrated %d pending events, want one", len(pending))
	}
	legacy.ID = pending[0].ID
	if pending[0] != legacy {
		t.Fatalf("migrated event carries more than identity metadata: %+v", pending[0])
	}

	postErr := diagnosticFixture(t, "printf '%s\\n' '"+publisherReply+"' >&2\nexit 1\n", config.Proxy{})
	posts := make(chan string, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var warnings bytes.Buffer
	poster := commentFunc(func(_ context.Context, repo config.Repo, issue int, body string) (github.Comment, error) {
		posts <- body
		cancel()
		if issue != 8 || repo.Repo != "org/repo" || repo.GHConfigDir != "local-config" {
			t.Errorf("unexpected route: %q #%d", repo.Repo, issue)
		}
		return github.Comment{}, postErr
	})
	p := NewPublisher(db, poster, func(_ context.Context, slug string) (config.Repo, error) {
		return config.Repo{Repo: slug, GHConfigDir: "local-config"}, nil
	}, slog.New(slog.NewTextHandler(&warnings, nil)))
	waitPublisher(t, startPublisher(ctx, p))
	body := waitPublisher(t, posts)
	want := "🤖 ClickVibe — independent review\n\nReviewer run: 42\n\n" +
		"<!-- clickvibe:audit task=task-1 kind=review key=review/run=42 -->\n"
	if body != want {
		t.Fatalf("legacy body = %q, want %q", body, want)
	}
	logs := warnings.String()
	// Issue #406: the quoted stderr prose renders with the typed metadata
	// instead of a wholesale withhold; the phase and safe status stay.
	if !strings.Contains(logs, "exit=1") || !strings.Contains(logs, "post comment") ||
		!strings.Contains(logs, publisherReply) {
		t.Fatalf("unsafe or incomplete shutdown diagnostic: %q", logs)
	}

	requirePublisherOK(t, db.Close())
	db = openPublisherStore(t, path)
	requirePublisherOK(t, db.EnqueueAuditEvent(t.Context(), legacy))
	attempted := legacy
	attempted.Key, attempted.Round = "review/run=41", 41
	requirePublisherOK(t, db.EnqueueAuditEvent(t.Context(), attempted))
	pending, err = db.AuditEvents(t.Context(), 10)
	requirePublisherOK(t, err)
	if len(pending) != 0 {
		t.Fatalf("previously attempted event returned after reopen: %+v", pending)
	}
	requirePublisherOK(t, db.Change(t.Context(), func(tx *store.Tx) error {
		var oldClaimedAt, count int
		if err := tx.QueryRow(`SELECT claimed_at FROM audit_comments WHERE task_id=? AND marker_key=?`,
			task.ID, attempted.Key).Scan(&oldClaimedAt); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT COUNT(*) FROM audit_comments WHERE task_id=?`, task.ID).Scan(&count); err != nil {
			return err
		}
		if oldClaimedAt != 23 || count != 2 {
			t.Errorf("journal has %d attempts and original claimed_at %d, want 2 and 23", count, oldClaimedAt)
		}
		return nil
	}))
	ctx, cancelRestart := context.WithCancel(t.Context())
	defer cancelRestart()
	p = NewPublisher(db, commentFunc(func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
		posts <- body
		cancelRestart()
		return github.Comment{}, nil
	}), nil, nil)
	requirePublisherOK(t, p.EnqueueMerge(ctx, task, 7, publisherHead))
	waitPublisher(t, startPublisher(ctx, p))
	body = waitPublisher(t, posts)
	if !strings.Contains(body, "verify the delivered change") ||
		!strings.Contains(body, "If the issue is open, close it once you accept the delivery") ||
		!strings.Contains(body, "leave it open if the problem persists") ||
		!strings.Contains(body, "If the issue is already closed, reopen it if the problem persists") ||
		strings.Contains(body, "before closing it") || !strings.HasSuffix(body,
		"<!-- clickvibe:audit task=task-1 kind=merged key=merge/pr=7:head="+publisherHead+" -->\n") {
		t.Fatalf("expected the next milestone after reopen, got %q", body)
	}
}

func TestPublisherFoldsOnlySanitizedReviewEvidence(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	const historical = "historic operator instructions about the private deployment"
	requirePublisherOK(t, db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO attentions
			(task_id, kind, revision, status, prompt_text, response_text, created_at)
			VALUES (?, 'review', 1, 'resolved', '', ?, 1)`, task.ID, historical)
		return err
	}))
	const credential = "ghp_FoldedEvidenceFixture123"
	const fakeMarker = "<!-- clickvibe:audit task=task-1 kind=review key=review/run=999 -->"
	const longTail = "Detail only: verify the transaction can roll back before dispatch."
	verdict := review.Verdict{
		Decision: review.Wait, DecisionBrief: "Wait for the journal repair.",
		Summary:  strings.Repeat("Prior review context. ", 14) + historical,
		Baseline: "hidden baseline fixture", BreakerState: "hidden breaker fixture", ScopeAudit: "hidden scope fixture",
		Findings: []string{"Confirm the marker remains final."},
	}
	verdict.StructuredFindings = append(verdict.StructuredFindings, struct {
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
		Blocking bool   `json:"blocking"`
	}{Severity: "hidden severity fixture", Blocking: true,
		Summary: "The transaction needs repair. " + strings.Repeat("Recheck the local log. ", 8) +
			longTail + " Synthetic value " + credential + "\n</details>\n" + fakeMarker + "\n~~~",
	})
	ctx := t.Context()
	var request github.PRReviewRequest
	var issue string
	p := NewPublisher(db, reviewEndpoint{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			issue = body
			return github.Comment{}, nil
		},
		review: func(_ context.Context, _ config.Repo, _ int, req github.PRReviewRequest) (github.PRReviewResult, error) {
			request = req
			return github.PRReviewResult{ID: 25}, nil
		},
	}, nil, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 17, 2, 7, publisherHead, verdict))
	pending, err := db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 {
		t.Fatalf("queued %d events, want one", len(pending))
	}
	stored := pending[0].Evidence
	if !p.dispatchNext(ctx) {
		t.Fatal("expected one review attempt")
	}
	if request.Event != "COMMENT" || !strings.Contains(request.Body, verdict.DecisionBrief) {
		t.Fatalf("unexpected WAIT body: %+v", request)
	}
	if len(request.Findings) != 2 {
		t.Fatalf("unexpected findings: %+v", request.Findings)
	}
	prose := request.Body + request.Findings[0].Body + request.Findings[1].Body
	for _, want := range []string{verdict.Findings[0], longTail, "[REDACTED]", "&lt;/details&gt;", "&lt;!-- clickvibe:audit", "&#126;&#126;&#126;"} {
		if !strings.Contains(prose, want) {
			t.Errorf("review missing %q: %q", want, prose)
		}
	}
	// Issue #406: the resolved historical reply the summary quotes renders
	// like any other prose instead of a wholesale withhold.
	if !strings.Contains(prose, historical) {
		t.Errorf("review lost the quoted historical reply: %q", prose)
	}
	marker := "<!-- clickvibe:audit task=task-1 kind=review key=review/run=17 -->"
	if strings.Contains(prose, MarkerPrefix) || request.Marker != marker ||
		!strings.Contains(issue, "#pullrequestreview-25") || strings.Contains(issue, verdict.DecisionBrief) {
		t.Fatalf("unexpected Review marker or Issue status: %+v / %q", request, issue)
	}
	for _, forbidden := range []string{credential, "hidden baseline fixture", "hidden breaker fixture", "hidden scope fixture", "hidden severity fixture"} {
		if strings.Contains(stored, forbidden) || strings.Contains(prose, forbidden) || strings.Contains(issue, forbidden) {
			t.Errorf("SQLite or posted content contains %q", forbidden)
		}
	}
}

func TestPublisherEscapedReviewEvidenceFitsSQLite(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	p := NewPublisher(db, nil, nil, nil)
	ctx := t.Context()
	escapes := "<>&\u2028\u2029" + strings.Repeat(`\"`, maxDetail)
	verdict := review.Verdict{Decision: review.Approve, DecisionBrief: escapes, Summary: "Long summary " + escapes}
	for i := range maxFindings {
		verdict.Findings = append(verdict.Findings, fmt.Sprint(i)+escapes)
		verdict.FindingLocations = append(verdict.FindingLocations, review.FindingLocation{
			Path: "dir/" + strings.Repeat(`"`, maxAnchorPathBytes-4), Line: maxAnchorLine,
		})
	}
	for range maxVerification {
		verdict.Verification = append(verdict.Verification, escapes)
	}
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 17, 1, 7, publisherHead, verdict))
	pending, err := db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 {
		t.Fatalf("queued %d events, want one", len(pending))
	}
	var evidence reviewEvidence
	requirePublisherOK(t, json.Unmarshal([]byte(pending[0].Evidence), &evidence))
	if n := utf8.RuneCountInString(pending[0].Evidence); n > maxEvidence || n < 7800 ||
		len(evidence.Findings) != maxFindings || len(evidence.Anchors) != maxFindings ||
		len(evidence.Details) != 1 || len(evidence.Verification) != maxVerification {
		t.Fatalf("unexpected escaped evidence (%d runes): %+v", n, evidence)
	}
}

func TestPublisherReviewRedactionAndNonblockingEnqueue(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reviews := make(chan github.PRReviewRequest, 1)
	p := NewPublisher(db, reviewEndpoint{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			t.Errorf("unexpected Issue status during canceled delivery: %s", body)
			return github.Comment{}, nil
		},
		review: func(ctx context.Context, _ config.Repo, _ int, req github.PRReviewRequest) (github.PRReviewResult, error) {
			reviews <- req
			<-ctx.Done()
			return github.PRReviewResult{}, ctx.Err()
		},
	}, nil, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 42, 2, 7, publisherHead, review.Verdict{
		Decision: review.ChangesRequired,
		Summary:  "Verify token ghp_FixturePassword at <tag> and @maintainer",
		Findings: []string{"source repeated " + publisherReply, "Fix docs/issue-contract.md"},
	}))
	pending, err := db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 || pending[0].Version != store.AuditEventVersion ||
		pending[0].Round != 42 || !strings.Contains(pending[0].Evidence, publisherReply) ||
		strings.Contains(pending[0].Evidence, "ghp_FixturePassword") {
		t.Fatalf("expected one sanitized v1 review event: %+v", pending)
	}
	done := startPublisher(ctx, p)
	defer func() {
		cancel()
		waitPublisher(t, done)
	}()
	request := waitPublisher(t, reviews)
	body := request.Body + request.Marker
	for _, finding := range request.Findings {
		body += finding.Body
	}
	for _, want := range []string{
		"REQUEST_CHANGES (round 2)",
		"Reviewed HEAD: " + publisherHead, "Reviewer run: 42",
		"token [REDACTED]", "&lt;tag&gt;", "&#64;maintainer",
		"source repeated " + publisherReply, "Fix docs/issue-contract.md", "key=review/run=42 -->",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q: %s", want, body)
		}
	}
	for _, secret := range []string{"ghp_FixturePassword", "@maintainer", "unrelated"} {
		if strings.Contains(body, secret) {
			t.Errorf("outbound body leaked %q", secret)
		}
	}

	enqueueCtx, stopEnqueue := context.WithTimeout(ctx, time.Second)
	defer stopEnqueue()
	requirePublisherOK(t, p.EnqueueReview(enqueueCtx, task, 43, 2, 7, publisherHead, review.Verdict{Decision: review.Wait}))
	pending, err = db.AuditEvents(enqueueCtx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 || pending[0].Round != 43 || pending[0].Decision != store.AuditWait {
		t.Fatalf("expected WAIT enqueued while first POST is blocked: %+v", pending)
	}
}

// TestPublisherReconcileGatesRevisionAndWithholdsLegacyCause pins the only
// shared persisted-attention enqueue entry point: the milestone is rendered
// from the open attention's centralized evidence — for a legacy attention
// the established safe numeric HTTP/exit metadata is retained while prompt
// prose stays withheld; a revision that does not match the open attention is
// refused outright and never enqueued.
func TestPublisherReconcileGatesRevisionAndWithholdsLegacyCause(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	legacyCause := "paused stage: HTTP 503 " + publisherReply
	requirePublisherOK(t, db.SetAttention(t.Context(), task.ID, store.Reviewing, store.Reconcile, store.AttentionReconcile, legacyCause))
	task, err := db.Task(t.Context(), task.ID)
	requirePublisherOK(t, err)
	attention, err := db.OpenAttention(t.Context(), task.ID)
	requirePublisherOK(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	posts := make(chan string, 1)
	p := NewPublisher(db, commentFunc(func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
		posts <- body
		cancel()
		return github.Comment{}, nil
	}), nil, nil)
	// A stale revision never enters the outbox.
	if err := p.EnqueueReconcile(ctx, task, attention.Revision+1); err == nil {
		t.Fatal("stale reconcile revision accepted")
	}
	requirePublisherOK(t, p.EnqueueReconcile(ctx, task, attention.Revision))
	waitPublisher(t, startPublisher(ctx, p))
	body := waitPublisher(t, posts)
	for _, want := range []string{"Phase: Code review", "http=503", ReconcileMarkerLine(task.ID, attention.Revision)} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q: %s", want, body)
		}
	}
	for _, forbidden := range []string{publisherReply, "/resolve-unmerged"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("reconcile body contains %q: %s", forbidden, body)
		}
	}
}

// TestPublisherReconcileEvidenceRouteAndPriorVersionsDrainMetadataOnly
// covers the evidence route of the #224 reset: the pause milestone is
// enqueued from the attention's durable ref via the single reader
// (PauseEvidence) and renders with its bounded cause; a prior-schema row
// (version 1, stored by an older binary with evidence bytes) drains in FIFO
// order as metadata-only — decision/version/ordering preserved, stored
// document never rendered.
func TestPublisherReconcileEvidenceRouteAndPriorVersionsDrainMetadataOnly(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	ctx := t.Context()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO tasks
			(id,issue_key,repo,issue_number,title,state,created_at,updated_at,reply_text,review_report,pr_body)
			VALUES ('task-1','org/repo#8','org/repo',8,'unrelated title','reviewing',0,0,?,
			        'unrelated review report','unrelated PR body')`, publisherReply)
		if err != nil {
			return err
		}
		task, err := tx.Task("task-1")
		if err != nil {
			return err
		}
		task.State, task.ResumeState = store.Reconcile, store.Reviewing
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		// The fresh pause producer binds the sanitized cause to the reserved
		// versioned ref inside the same transaction; the stored prompt is
		// legacy prose that must never render.
		refs := map[string]string{store.AttentionCauseRef: BindPauseCause(task,
			errors.New("HTTP 503 "+publisherReply))}
		return tx.NewReconcileAttention(task, "legacy private pause prose", refs)
	}); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, "task-1")
	requirePublisherOK(t, err)
	attention, err := db.OpenAttention(ctx, task.ID)
	requirePublisherOK(t, err)
	phase, cause, ok := PauseEvidence(attention)
	if !ok || phase != store.Reviewing || !strings.Contains(cause.String(), "http=503") {
		t.Fatalf("PauseEvidence = %q %q ok=%v", phase, cause.String(), ok)
	}
	if strings.Contains(cause.String(), publisherReply) {
		t.Fatalf("reader leaked the legacy cause: %q", cause.String())
	}

	// A prior-schema review row with evidence bytes, stored directly as an
	// older binary would have left it.
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO audit_events
			(task_id,marker_key,kind,round,decision,evidence_json,version,created_at)
			VALUES ('task-1','review/run=5','review',5,'APPROVE',?,1,0)`,
			fmt.Sprintf(`{"round":2,"pr":7,"head":%q,"summary":"private legacy evidence"}`, publisherHead))
		return err
	}))
	// The current schema refuses new evidence under a prior version.
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		err := tx.EnqueueAuditEvent(store.AuditEvent{TaskID: task.ID, Key: "review/run=6", Kind: store.AuditReview,
			Round: 6, Evidence: `{"summary":"x"}`, Version: store.AuditEventVersion - 1})
		if err == nil || !strings.Contains(err.Error(), "current evidence version") {
			return fmt.Errorf("stale-version evidence accepted: %v", err)
		}
		return nil
	}))

	var bodies []string
	p := NewPublisher(db, reviewEndpoint{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			bodies = append(bodies, body)
			return github.Comment{}, nil
		},
		review: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			t.Fatal("persisted v1 evidence reached PR Review transport")
			return github.PRReviewResult{}, nil
		},
	}, nil, nil)
	// The evidence-route milestone renders the persisted attention evidence:
	// the bounded cause and phase, never the prompt prose.
	requirePublisherOK(t, p.EnqueueReconcile(ctx, task, attention.Revision))
	for p.dispatchNext(ctx) {
	}
	if len(bodies) != 2 {
		t.Fatalf("POSTs = %d, want 2 (FIFO prior review then reconcile): %v", len(bodies), bodies)
	}
	priorBody, reconcileBody := bodies[0], bodies[1]
	for _, want := range []string{"Phase: Code review", "http=503", ReconcileMarkerLine(task.ID, attention.Revision)} {
		if !strings.Contains(reconcileBody, want) {
			t.Errorf("reconcile body missing %q: %s", want, reconcileBody)
		}
	}
	for _, forbidden := range []string{publisherReply, "legacy private pause prose"} {
		if strings.Contains(reconcileBody, forbidden) {
			t.Errorf("reconcile body contains %q: %s", forbidden, reconcileBody)
		}
	}
	wantPrior := "🤖 ClickVibe — independent review\n\nDecision: APPROVE\nReviewer run: 5\n\n" +
		MarkerLine(task.ID, store.AuditReview, "review/run=5") + "\n"
	if priorBody != wantPrior {
		t.Errorf("prior-version row rendered untrusted evidence: %s", priorBody)
	}
}

func TestPublisherPreservesUnpreparedEventAfterStaleHead(t *testing.T) {
	for _, name := range []string{"temporary route error", "shutdown before claim"} {
		t.Run(name, func(t *testing.T) {
			db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
			task := seedPublisherTask(t, db)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var resolveCalls int
			var warnings bytes.Buffer
			p := NewPublisher(db, commentFunc(func(_ context.Context, _ config.Repo, _ int, _ string) (github.Comment, error) {
				t.Error("POST was called before the local route was ready")
				return github.Comment{}, nil
			}), func(_ context.Context, slug string) (config.Repo, error) {
				resolveCalls++
				if resolveCalls == 2 {
					if name == "temporary route error" {
						return config.Repo{}, errors.New("local configuration unavailable: " + publisherReply)
					}
					cancel()
				}
				return config.Repo{Repo: slug}, nil
			}, slog.New(slog.NewTextHandler(&warnings, nil)))
			const staleRevision = 7 // No matching open attention.
			// A reconcile head whose open attention no longer matches (lost
			// race between the enqueue read and the attention resolution) is
			// inserted directly, as the claim-time skip + rollback mechanics
			// require; the shared EnqueueReconcile entry point refuses such a
			// revision up front.
			requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
				return tx.EnqueueAuditEvent(store.AuditEvent{TaskID: task.ID,
					Key: ReconcileMarkerKey(staleRevision), Kind: store.AuditReconcile, Round: staleRevision})
			}))
			requirePublisherOK(t, p.EnqueueMerge(ctx, task, 7, publisherHead))
			if p.dispatchNext(ctx) || resolveCalls != 2 {
				t.Fatalf("expected preparation to stop at the event after the stale head, got %d resolutions", resolveCalls)
			}
			if name == "temporary route error" && (!strings.Contains(warnings.String(), "resolve repository") || strings.Contains(warnings.String(), publisherReply)) {
				t.Fatalf("unsafe or incomplete local resolution warning: %q", warnings.String())
			}
			pending, err := db.AuditEvents(t.Context(), 10)
			requirePublisherOK(t, err)
			if len(pending) != 2 || pending[0].Kind != store.AuditReconcile || pending[1].Kind != store.AuditMerge {
				t.Fatalf("failed preparation changed the FIFO: %+v", pending)
			}
			mergeEvent := pending[1]
			requirePublisherOK(t, db.Change(t.Context(), func(tx *store.Tx) error {
				attempted, err := tx.AuditAttempted(task.ID, mergeEvent.Key)
				if attempted {
					t.Error("the unprepared event was journaled")
				}
				return err
			}))

			restartCtx, stop := context.WithCancel(t.Context())
			defer stop()
			posts := make(chan string, 1)
			p = NewPublisher(db, commentFunc(func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
				posts <- body
				stop()
				return github.Comment{}, nil
			}), nil, nil)
			waitPublisher(t, startPublisher(restartCtx, p))
			if body := waitPublisher(t, posts); !strings.HasSuffix(body, MarkerLine(task.ID, mergeEvent.Kind, mergeEvent.Key)+"\n") {
				t.Fatalf("expected the prepared merge after skipping stale reconcile, got %q", body)
			}
			pending, err = db.AuditEvents(t.Context(), 10)
			requirePublisherOK(t, err)
			if len(pending) != 0 {
				t.Fatalf("successful dispatch did not drain the stale and prepared rows: %+v", pending)
			}
		})
	}
}

func TestPublisherSkipsRemovedRepositoryAndDrainsNext(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	valid := seedPublisherTask(t, db)
	ctx := t.Context()
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO tasks
			(id,issue_key,repo,issue_number,title,state,created_at,updated_at,reply_text)
			VALUES ('removed-task','org/removed#9','org/removed',9,'removed repo','reviewing',0,0,?)`, publisherReply)
		return err
	}))
	removed, err := db.Task(ctx, "removed-task")
	requirePublisherOK(t, err)

	cfg := config.Config{Repos: []config.Repo{{Repo: valid.Repo}}}
	var warnings bytes.Buffer
	posts := 0
	p := NewPublisher(db, commentFunc(func(_ context.Context, repo config.Repo, issue int, body string) (github.Comment, error) {
		posts++
		if repo.Repo != valid.Repo || issue != valid.IssueNumber ||
			!strings.Contains(body, "task="+valid.ID+" kind=merged") {
			t.Errorf("unexpected POST to %s#%d: %q", repo.Repo, issue, body)
		}
		return github.Comment{}, nil
	}), func(_ context.Context, slug string) (config.Repo, error) {
		repo, ok := cfg.FindRepo(slug)
		if !ok {
			return config.Repo{}, fmt.Errorf("%s: %w", publisherReply, store.ErrNotFound)
		}
		return repo, nil
	}, slog.New(slog.NewTextHandler(&warnings, nil)))
	requirePublisherOK(t, p.EnqueueMerge(ctx, removed, 7, publisherHead))
	requirePublisherOK(t, p.EnqueueMerge(ctx, valid, 8, publisherHead))

	if !p.dispatchNext(ctx) || posts != 0 {
		t.Fatalf("expected the removed repo to be retired without a POST, got %d POSTs", posts)
	}
	if !p.dispatchNext(ctx) || p.dispatchNext(ctx) || posts != 1 {
		t.Fatalf("expected the next repo to drain with exactly one POST, got %d", posts)
	}
	pending, err := db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 0 {
		t.Fatalf("expected an empty queue, got %+v", pending)
	}
	if logs := warnings.String(); !strings.Contains(logs, "repository is not configured") ||
		strings.Contains(logs, publisherReply) {
		t.Fatalf("unsafe or incomplete removal warning: %q", logs)
	}
}

// TestPublisherKeepsEventQueuedWhenTaskReadFails pins the failure path of
// preparation: a failed local task read (not a missing task) keeps the event
// queued with one bounded single-line warning, and the same event delivers
// once the local read recovers.
func TestPublisherKeepsEventQueuedWhenTaskReadFails(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	var warnings bytes.Buffer
	posts := 0
	p := NewPublisher(db, commentFunc(func(_ context.Context, _ config.Repo, _ int, _ string) (github.Comment, error) {
		posts++
		return github.Comment{}, nil
	}), nil, slog.New(slog.NewTextHandler(&warnings, nil)))
	requirePublisherOK(t, p.EnqueueMerge(ctx, task, 7, publisherHead))
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`ALTER TABLE tasks RENAME TO unavailable_tasks`)
		return err
	}))
	if p.dispatchNext(ctx) || posts != 0 || !strings.Contains(warnings.String(), "read task") {
		t.Fatalf("expected failed local task read and zero POSTs, got %d POSTs and %q", posts, warnings.String())
	}
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`ALTER TABLE unavailable_tasks RENAME TO tasks`)
		return err
	}))
	if !p.dispatchNext(ctx) || p.dispatchNext(ctx) || posts != 1 {
		t.Fatalf("expected one POST after the local task read recovered, got %d", posts)
	}
}

func TestPublisherUntrustedEvidenceFallsBackToMetadata(t *testing.T) {
	task := store.Task{ID: "task-1"}
	var body string
	p := NewPublisher(nil, reviewEndpoint{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, comment string) (github.Comment, error) {
			body = comment
			return github.Comment{}, nil
		},
		review: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			t.Fatal("invalid evidence reached PR Review transport")
			return github.PRReviewResult{}, nil
		},
	}, nil, nil)
	for _, event := range []store.AuditEvent{
		{Version: 0, Evidence: `{"round":1,"pr":7,"head":"` + publisherHead + `","summary":"old body"}`},
		{Version: 1, Evidence: `{"round":1,"pr":7,"head":"` + publisherHead + `","summary":"old body"}`},
		{Version: 28, Evidence: `{"round":1,"pr":7,"head":"` + publisherHead + `","summary":"old body"}`},
		{Version: 2, Evidence: `{"round":1,"pr":7,"head":"` + publisherHead + `","summary":"old body","body":"unrecognized field"}`},
		{Version: 2, Evidence: `{"round":1,"pr":7,"head":"` + publisherHead + `","summary":"old body"`},
		{Version: 2, Evidence: `{"round":1,"pr":7,"summary":"old body"}`},
		{Version: 2, Evidence: `{"round":1,"head":"` + publisherHead + `","summary":"old body"}`},
	} {
		event.TaskID, event.Kind, event.Key, event.Round = task.ID, store.AuditReview, "review/run=9", 9
		event.Decision = store.AuditApprove
		body = ""
		stages := p.prepareReview(t.Context(), event, config.Repo{Repo: "org/repo"}, 8, false)
		if len(stages) != 1 || stages[0].stage != store.AuditStageComment {
			t.Fatalf("version %d planned %d stages, want the single comment stage", event.Version, len(stages))
		}
		_ = stages[0].write(t.Context())
		if !strings.Contains(body, "Reviewer run: 9") || strings.Contains(body, "old body") || strings.Contains(body, "/pull/") {
			t.Errorf("version %d rendered non-static body: %q", event.Version, body)
		}
	}
}

func TestPauseEvidenceRoundTripsBoundedCause(t *testing.T) {
	want := bound(strings.Repeat("actionable failure detail ", 20), maxCauseRunes)
	attention := store.Attention{
		TaskID: "task-1", Kind: store.AttentionReconcile, Revision: 9,
		ExternalRefs: map[string]string{store.AttentionCauseRef: encodePauseCause(pauseCausePayload{
			Version: pauseCauseVersion, TaskID: "task-1", Revision: 9, Phase: store.Reviewing, Cause: want,
		})},
	}
	phase, cause, ok := PauseEvidence(attention)
	if !ok || phase != store.Reviewing || cause.String() != want {
		t.Fatalf("bounded evidence failed to round trip: phase=%q ok=%v", phase, ok)
	}
	attention.Revision++
	if _, _, ok := PauseEvidence(attention); ok {
		t.Fatal("evidence crossed its attention revision")
	}
}

// TestBindPauseCauseJudgesFreshStartupFacts pins the fresh-provenance verb
// used by the startup recovery producer: a FreshCause is judged through the
// same stateless outbound policy as any free-form field — credential and
// path shapes redact in one sweep — and the folded, bounded fact stays
// renderable in the versioned payload. Quoted human text renders too. A nil
// cause renders an empty (phase-only) payload.
func TestBindPauseCauseJudgesFreshStartupFacts(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	ctx := t.Context()
	task := seedPublisherTask(t, db)
	const humanReply = "confidential release instructions"
	// A resolved reply stays durable history; the stateless policy no longer
	// reads it, so a cause quoting it still renders.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(task, store.NeedsInput, "fixture question"); err != nil {
			return err
		}
		attention, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, "control_api", humanReply)
	}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name        string
		detail      string
		want        []string
		unwanted    []string
		expectEmpty bool
	}{
		{
			name:   "plain daemon fact renders",
			detail: "The daemon stopped during the merge delivery stage. Process 4242 from merger is still running.",
			want:   []string{"The daemon stopped during the merge delivery stage.", "Process 4242 from merger is still running."},
		},
		{
			name:     "quoted human text renders",
			detail:   "Restart note: " + humanReply,
			want:     []string{"Restart note", humanReply},
			unwanted: []string{"[withheld:"},
		},
		{
			name:     "paths and credentials redact in one sweep",
			detail:   "Prior run kept /home/operator/.clickvibe/state.sqlite open. Authorization: Bearer SyntheticOpaqueSecret",
			want:     []string{"[REDACTED]", "open."},
			unwanted: []string{"/home/operator", "SyntheticOpaqueSecret"},
		},
		{
			name:     "long facts fold and bound",
			detail:   strings.Repeat("startup fact ", 100),
			want:     []string{"startup fact"},
			unwanted: []string{"\n"},
		},
		{
			name:        "empty fact renders phase-only",
			detail:      "",
			expectEmpty: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ref string
			err := db.Change(ctx, func(tx *store.Tx) error {
				// Each case re-pauses the same task: retire the previous open
				// attention first (one open attention per task).
				if previous, err := tx.OpenAttention(task.ID); err == nil {
					if err := tx.ResolveAttention(previous, "control_api", ""); err != nil {
						return err
					}
				} else if !errors.Is(err, store.ErrNotFound) {
					return err
				}
				current, readErr := tx.Task(task.ID)
				if readErr != nil {
					return readErr
				}
				current.State, current.ResumeState = store.Reconcile, store.Merging
				if err := tx.SaveTask(&current); err != nil {
					return err
				}
				ref = BindPauseCause(current, FreshCause{Detail: tc.detail})
				return tx.NewReconcileAttention(current, "local prompt stays diagnostic-only",
					map[string]string{store.AttentionCauseRef: ref})
			})
			requirePublisherOK(t, err)
			attention, err := db.OpenAttention(ctx, task.ID)
			requirePublisherOK(t, err)
			phase, cause, ok := PauseEvidence(attention)
			if !ok || phase != store.Merging {
				t.Fatalf("fresh fact payload rejected: ok=%v phase=%q", ok, phase)
			}
			if tc.expectEmpty {
				if cause.String() != "" {
					t.Fatalf("empty fact rendered %q", cause.String())
				}
				return
			}
			if strings.ContainsAny(cause.String(), "\n\r") {
				t.Fatalf("fresh cause stayed multi-line: %q", cause.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(cause.String(), want) {
					t.Fatalf("fresh cause lost %q: %q", want, cause.String())
				}
			}
			for _, unwanted := range tc.unwanted {
				if strings.Contains(cause.String(), unwanted) {
					t.Fatalf("fresh cause leaked %q: %q", unwanted, cause.String())
				}
			}
			if utf8.RuneCountInString(cause.String()) > maxCauseRunes+3 {
				t.Fatalf("fresh cause exceeded its bound: %d runes", utf8.RuneCountInString(cause.String()))
			}
		})
	}
}

// TestPublisherPostWarningRetainsTypedProxyCause pins the F21 proxy echo
// through the actual audit POST warning: the real gh Client.PostComment
// fails with an authenticated proxy's DNS failure, the Publisher's warn
// path renders the typed complete capture through the outbound envelope,
// the configured credentials never render, and the durable claim keeps the
// event single-POST across a redispatch.
func TestPublisherPostWarningRetainsTypedProxyCause(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	dir := t.TempDir()
	posts := filepath.Join(dir, "posts")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CV_PUB_POSTS", posts)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
case "$4:$5:$6" in
	repos/org/repo/pulls/7:--method:GET)
		printf '%s' '{"head":{"sha":"abcdef0123456789abcdef0123456789abcdef01"}}' ;;
	repos/org/repo/pulls/7/reviews:--method:POST)
		printf 'HTTP/2.0 200\r\n\r\n%s' '{"id":12,"commit_id":"abcdef0123456789abcdef0123456789abcdef01","state":"APPROVED","body":"<!-- clickvibe:audit task=task-1 kind=review key=review/run=44 -->"}' ;;
	*/comments:-X:POST)
		printf '%s\n' "$8" >> "$CV_PUB_POSTS"
		printf 'gh: could not resolve proxy using %s\n' "$HTTPS_PROXY" >&2
		exit 1 ;;
	*) exit 2 ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	c := github.New(nil)
	c.Proxy = config.Proxy{URL: "http://fixture-user:fixture-pass@proxy.invalid:8080"}
	var logs bytes.Buffer
	p := NewPublisher(db, c, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	requirePublisherOK(t, p.EnqueueReview(t.Context(), task, 44, 2, 7, publisherHead, review.Verdict{Decision: review.Approve}))
	if !p.dispatchNext(t.Context()) {
		t.Fatal("the claimed event must dispatch exactly one POST attempt")
	}
	if p.dispatchNext(t.Context()) {
		t.Fatal("redispatch replayed a claimed event")
	}
	raw, err := os.ReadFile(posts)
	requirePublisherOK(t, err)
	if got := strings.Count(string(raw), "body="); got != 1 {
		t.Fatalf("POST attempts = %d, want exactly one (uncertain writes never replay)", got)
	}
	out := logs.String()
	for _, want := range []string{
		"audit delivery failed", `phase="post review status to issue"`,
		`cause="gh mode=single-shot attempt=1 exit=1 stderr=complete class=permanent:`,
		"could not resolve proxy",
		"http://[REDACTED]@proxy.invalid:8080",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("POST warning lost %q: %s", want, out)
		}
	}
	for _, leaked := range []string{"fixture-pass", "fixture-user"} {
		if strings.Contains(out, leaked) {
			t.Errorf("POST warning leaked %q: %s", leaked, out)
		}
	}
}

// TestPublisherEnqueueMergeTxJoinsCallerTransaction pins the
// transaction-aware merged milestone entry the terminal merge transition
// uses (issue #224): a package function with no receiver state — persistence
// depends only on SQLite — the same validation and marker as EnqueueMerge, a
// metadata-only evidence document, and commit-or-rollback composition with
// the caller's writes. It performs no dispatcher wake and no network I/O.
func TestPublisherEnqueueMergeTxJoinsCallerTransaction(t *testing.T) {
	ctx := t.Context()
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)

	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		if _, err := tx.Exec(`UPDATE tasks SET state='merged' WHERE id=?`, task.ID); err != nil {
			return err
		}
		return EnqueueMergeTx(tx, task, 7, publisherHead)
	}))
	pending, err := db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	want := store.AuditEvent{TaskID: task.ID, Kind: store.AuditMerge,
		Key: "merge/pr=7:head=" + publisherHead, PRNumber: 7, HeadSHA: publisherHead,
		Evidence: "{}", Version: store.AuditEventVersion}
	if len(pending) != 1 || pending[0].ID == 0 {
		t.Fatalf("pending rows after the committed merge transaction = %+v", pending)
	}
	pending[0].ID = 0
	if pending[0] != want {
		t.Fatalf("merged milestone = %+v, want %+v", pending[0], want)
	}

	// A caller rollback discards the milestone together with the rest of the
	// transaction; metadata validation failures persist nothing.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := EnqueueMergeTx(tx, task, 8, publisherHead); err != nil {
			return err
		}
		if err := EnqueueMergeTx(tx, task, 7, "short-head"); err == nil {
			t.Error("invalid merge head was accepted")
		}
		if err := EnqueueMergeTx(tx, store.Task{}, 7, publisherHead); err == nil {
			t.Error("invalid audit task identity was accepted")
		}
		return errors.New("caller rollback")
	}); err == nil {
		t.Fatal("expected the caller error to fail the transaction")
	}
	pending, err = db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 || pending[0].Key != want.Key {
		t.Fatalf("pending rows after the rollback = %+v", pending)
	}

	// Re-entering the same committed identity stays idempotent, even with a
	// differently cased head.
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		return EnqueueMergeTx(tx, task, 7, strings.ToUpper(publisherHead))
	}))
	pending, err = db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 {
		t.Fatalf("duplicate merge identity enqueued again: %+v", pending)
	}

	// Wake stays nil-safe and non-blocking; it never POSTs on its own.
	var dormant *Publisher
	dormant.Wake()
	(&Publisher{}).Wake()
}

// TestPublisherEnqueueReviewTxJoinsCallerTransaction pins the durable
// accepted-verdict entry (issue #224): the sanitized review milestone joins
// the caller's transaction and is byte-identical to the legacy replay
// builder's output; caller rollbacks and metadata validation failures
// persist nothing; and an identity that is already queued or already
// claimed stays silently skipped so a replayed verdict can never re-queue
// an attempted milestone.
func TestPublisherEnqueueReviewTxJoinsCallerTransaction(t *testing.T) {
	ctx := t.Context()
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	verdict := review.Verdict{
		Decision: review.ChangesRequired,
		Summary:  "token ghp_FixturePassword quoted " + publisherReply,
		Findings: []string{"Fix docs/issue-contract.md"},
	}

	// A resolved private reply joins the envelope the transaction judges, so
	// both enqueue paths redact it from the serialized evidence.
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(task, store.NeedsInput, "fixture question"); err != nil {
			return err
		}
		attention, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, "control_api", publisherReply)
	}))

	// The milestone joins the caller's transaction: a companion task write
	// and the sanitized review evidence commit together, judged over the
	// transactional task row.
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		if _, err := tx.Exec(`UPDATE tasks SET state='running' WHERE id=?`, task.ID); err != nil {
			return err
		}
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		return EnqueueReviewTx(tx, current, 17, 2, 7, publisherHead, verdict)
	}))
	pending, err := db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 || pending[0].ID == 0 {
		t.Fatalf("pending rows after the committed review transaction = %+v", pending)
	}
	pending[0].ID = 0
	want, err := buildReviewMilestone(task, 17, 2, 7, publisherHead, verdict)
	requirePublisherOK(t, err)
	if pending[0] != want {
		t.Fatalf("durable review milestone = %+v, want the shared builder output %+v", pending[0], want)
	}
	// Issue #406: the quoted human reply renders with the credential
	// redacted; only the fake token stays withheld.
	if !strings.Contains(pending[0].Evidence, publisherReply) || strings.Contains(pending[0].Evidence, "ghp_FixturePassword") {
		t.Fatalf("durable review evidence lost the quoted human context or leaked the token: %s", pending[0].Evidence)
	}
	if !strings.Contains(pending[0].Evidence, "Fix docs/issue-contract.md") {
		t.Fatalf("durable review evidence lost the public finding: %s", pending[0].Evidence)
	}

	// A caller rollback discards the milestone together with the rest of the
	// transaction; metadata validation failures persist nothing.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := EnqueueReviewTx(tx, task, 18, 2, 7, publisherHead, verdict); err != nil {
			return err
		}
		if err := EnqueueReviewTx(tx, task, 0, 2, 7, publisherHead, verdict); err == nil {
			t.Error("invalid reviewer run metadata was accepted")
		}
		if err := EnqueueReviewTx(tx, task, 19, 0, 7, publisherHead, verdict); err == nil {
			t.Error("invalid review round metadata was accepted")
		}
		if err := EnqueueReviewTx(tx, task, 20, 2, 0, publisherHead, verdict); err == nil {
			t.Error("invalid review PR metadata was accepted")
		}
		if err := EnqueueReviewTx(tx, task, 21, 2, 7, "short-head", verdict); err == nil {
			t.Error("invalid review head metadata was accepted")
		}
		if err := EnqueueReviewTx(tx, store.Task{}, 22, 2, 7, publisherHead, verdict); err == nil {
			t.Error("invalid audit task identity was accepted")
		}
		if err := EnqueueReviewTx(tx, task, 23, 2, 7, publisherHead, review.Verdict{Decision: "UNKNOWN"}); err == nil {
			t.Error("unknown decision vocabulary was accepted")
		}
		return errors.New("caller rollback")
	}); err == nil || !strings.Contains(err.Error(), "caller rollback") {
		t.Fatalf("expected the caller error to fail the transaction: %v", err)
	}
	pending, err = db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 || pending[0].Key != want.Key {
		t.Fatalf("pending rows after the rollback = %+v", pending)
	}

	// Re-entering the same committed identity stays idempotent while queued.
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		return EnqueueReviewTx(tx, task, 17, 2, 7, publisherHead, verdict)
	}))
	pending, err = db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 {
		t.Fatalf("duplicate review identity enqueued again: %+v", pending)
	}

	// An identity the claim journal holds is silently skipped, so a replayed
	// verdict can never re-queue an attempted milestone.
	claimed, ok, err := db.ClaimAuditEvent(ctx)
	requirePublisherOK(t, err)
	if !ok || claimed.Key != want.Key {
		t.Fatalf("claim = %+v ok=%v, want %s", claimed, ok, want.Key)
	}
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		return EnqueueReviewTx(tx, task, 17, 2, 7, publisherHead, verdict)
	}))
	if pending, err = db.AuditEvents(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("attempted review identity was re-queued: %+v, %v", pending, err)
	}
}

// TestOutboundMilestonesKeepQuotedHumanContext is the issue #406 regression
// through the existing publication entry points: a review milestone whose
// verdict quotes human text — the current reply, a steering entry, a
// resolved historical reply, and a short acknowledgement embedded in
// surrounding prose — must no longer be withheld wholesale, and a fresh HITL
// pause cause quoting human text must render it too. The shared sweep still
// surgically redacts fake credentials and private paths, escapes hostile
// Markdown, and keeps the bounded single-line shape.
func TestOutboundMilestonesKeepQuotedHumanContext(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	ctx := t.Context()
	task := seedPublisherTask(t, db)
	const (
		current    = "ship it after the fixtures pass"
		steering   = "hold the rollout until the checkpoint passes"
		historical = "prior round asked to widen the regression net"
		shortAck   = "好的"
		secret     = "ghp_RegressionContextToken123"
		privateDir = "/home/regression-operator/plan-notes"
		blockPw    = "SYNTH_MILESTONE_BLOCK_PW"
	)
	if _, err := db.UpdateTask(ctx, task.ID, task.State, func(row *store.Task) error {
		row.ReplyText = current
		row.Steering = []string{steering}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(task, store.NeedsInput, "fixture question"); err != nil {
			return err
		}
		attention, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, "control_api", historical)
	}))
	// The short acknowledgement is actually stored as its own resolved
	// historical reply — separate from the current reply and steering — so
	// the excerpt quoted below is evidence-backed, not prose-only.
	const ackReply = shortAck + " acknowledgement inside prose"
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.NewAttention(task, store.NeedsInput, "fixture acknowledgement"); err != nil {
			return err
		}
		attention, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, "control_api", ackReply)
	}))
	var storedAck store.Attention
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		attention, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		storedAck = attention
		return nil
	}))
	if storedAck.Status != "resolved" || storedAck.ResolvedByChannel != "control_api" || storedAck.Response != ackReply {
		t.Errorf("short acknowledgement not stored as a resolved historical reply: %+v", storedAck)
	}
	quoted := fmt.Sprintf("Human said %s; steering %s; history %s; a short %s acknowledgement inside prose; token %s; notes in %s; markup <b>plain</b>; config excerpt:\npassword: |\n  %s\nstill readable after the excerpt",
		current, steering, historical, shortAck, secret, privateDir, blockPw)
	verdict := review.Verdict{Decision: review.Wait, DecisionBrief: "Wait for the checklist.", Summary: quoted}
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
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 51, 1, 7, publisherHead, verdict))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected one review attempt")
	}
	body := request.Body
	for _, finding := range request.Findings {
		body += "\n" + finding.Body
	}
	// The quoted human context renders instead of a wholesale withhold; the
	// YAML block-scalar credential excerpt loses its whole body while the
	// surrounding lines survive.
	for _, want := range []string{current, steering, historical,
		shortAck + " acknowledgement inside prose", "markup &lt;b&gt;plain&lt;/b&gt;",
		"config excerpt:", "password: [REDACTED]", "still readable after the excerpt"} {
		if !strings.Contains(body, want) {
			t.Errorf("review milestone lost quoted human context %q: %s", want, body)
		}
	}
	if strings.Contains(body, "[withheld:") {
		t.Errorf("review milestone still withholds wholesale: %s", body)
	}
	// …while fake credentials, private paths and the block-scalar body stay
	// surgically redacted.
	for _, leaked := range []string{secret, privateDir, blockPw} {
		if strings.Contains(body, leaked) {
			t.Errorf("review milestone leaked %q: %s", leaked, body)
		}
	}
	if !strings.Contains(body, "[REDACTED]") {
		t.Errorf("review milestone lost the redaction marker: %s", body)
	}

	// The HITL pause path keeps the same release: a fresh pause cause quoting
	// human text renders it with the same surgical redaction, bound to the
	// reserved versioned ref in the pause transaction.
	var ref string
	requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
		if previous, err := tx.OpenAttention(task.ID); err == nil {
			if err := tx.ResolveAttention(previous, "control_api", ""); err != nil {
				return err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		row, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		row.State, row.ResumeState = store.Reconcile, store.Reviewing
		if err := tx.SaveTask(&row); err != nil {
			return err
		}
		ref = BindPauseCause(row, FreshCause{Detail: "paused after the operator said " + current + "; token " + secret + "; excerpt\npassword: |\n  " + blockPw + "\nwork resumes"})
		return tx.NewReconcileAttention(row, "local prompt stays diagnostic-only",
			map[string]string{store.AttentionCauseRef: ref})
	}))
	attention, err := db.OpenAttention(ctx, task.ID)
	requirePublisherOK(t, err)
	_, cause, ok := PauseEvidence(attention)
	if !ok || cause.String() == "" {
		t.Fatalf("pause evidence missing: ok=%v", ok)
	}
	for _, want := range []string{
		"paused after the operator said " + current,
		"excerpt password: [REDACTED] work resumes",
	} {
		if !strings.Contains(cause.String(), want) {
			t.Errorf("pause cause lost the quoted human text %q: %q", want, cause.String())
		}
	}
	for _, leaked := range []string{"[withheld: quotes a private transcript]", secret, blockPw} {
		if strings.Contains(cause.String(), leaked) {
			t.Errorf("pause cause carried %q: %q", leaked, cause.String())
		}
	}
	if !strings.Contains(cause.String(), "[REDACTED]") || strings.ContainsAny(cause.String(), "\n\r") {
		t.Errorf("pause cause lost redaction or its single-line shape: %q", cause.String())
	}
}

func TestExternalMergeMilestoneKeepsMarkerAndIdentifiesSource(t *testing.T) {
	task := store.Task{ID: "t-external", Repo: "fixture/project", IssueNumber: 1, PRNumber: 2,
		IssueKey: "fixture/project#1", State: store.Merged}
	event, err := mergeMilestone(task, task.PRNumber, publisherHead)
	if err != nil {
		t.Fatal(err)
	}
	legacy := renderEvent(event, task, task.Repo)
	mergeCommit := strings.Repeat("b", 40)
	task.ExternalMerge = &store.ExternalMerge{Source: store.ExternalMergeSource, CandidateSHA: publisherHead, MergeCommitSHA: mergeCommit}
	external := renderEvent(event, task, task.Repo)
	marker := MarkerLine(event.TaskID, event.Kind, event.Key)
	if !strings.Contains(legacy, "ClickVibe — merged, awaiting acceptance") ||
		!strings.Contains(external, "external merge observed, awaiting acceptance") ||
		!strings.Contains(external, "Merged HEAD: "+publisherHead) || !strings.Contains(external, "Merge commit: "+mergeCommit) ||
		!strings.Contains(legacy, marker) || !strings.Contains(external, marker) {
		t.Fatalf("legacy milestone=%q\nexternal milestone=%q", legacy, external)
	}
}

// TestReview406YAMLSequencePrivacy is the PR #409 round 3 F2 reviewer
// probe, moved verbatim from the round's standalone fixture into the
// assigned publisher suite: a quoted human reply carrying a YAML block
// sequence under a credential key (an indented literal entry and an
// indentless folded entry) must lose every multiline body before
// EnqueueReview persists the evidence and the rendered PublishPRReview
// payload leaves the daemon, while the following mapping key survives.
func TestReview406YAMLSequencePrivacy(t *testing.T) {
	for _, tc := range []struct{ name, key, item, body string }{
		{"indented literal list", "credentials:", "  - |", "    "},
		{"indentless folded list", "credentials:", "- >-", "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const fixture = "SYNTHETIC_SEQUENCE_BODY"
			quoted := tc.key + "\n" + tc.item + "\n" + tc.body + fixture + "\nnext: safe"
			db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
			task := seedPublisherTask(t, db)
			ctx := t.Context()
			requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
				if err := tx.NewAttention(task, store.NeedsInput, "fixture"); err != nil {
					return err
				}
				attention, err := tx.OpenAttention(task.ID)
				if err != nil {
					return err
				}
				return tx.ResolveAttention(attention, "control_api", quoted)
			}))
			var request github.PRReviewRequest
			publisher := NewPublisher(db, reviewEndpoint{
				commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
					return github.Comment{ID: 1}, nil
				},
				review: func(_ context.Context, _ config.Repo, _ int, req github.PRReviewRequest) (github.PRReviewResult, error) {
					request = req
					return github.PRReviewResult{ID: 1}, nil
				},
			}, nil, nil)
			verdict := review.Verdict{Decision: review.Wait, DecisionBrief: "Read the supplied example", Summary: "Operator quoted:\n" + quoted}
			requirePublisherOK(t, publisher.EnqueueReview(ctx, task, 51, 1, 7, publisherHead, verdict))
			pending, err := db.AuditEvents(ctx, 10)
			requirePublisherOK(t, err)
			if len(pending) != 1 || !publisher.dispatchNext(ctx) || request.Body == "" {
				t.Fatal("no rendered review evidence")
			}
			if strings.Contains(pending[0].Evidence, fixture) {
				t.Error("synthetic credential retained in SQLite review evidence")
			}
			if strings.Contains(request.Body, fixture) {
				t.Error("synthetic credential retained in outgoing GitHub review payload")
			}
		})
	}
}

// TestReview406YAMLSequenceMultiEntry is the round 4 F2 follow-up probe:
// one credential key owning SEVERAL block bodies must redact every entry —
// the previous scan proved only the first marker per key, so an indentless
// sibling after a proven body leaked its body, and a first body bounded by
// the key swallowed closed sibling entries instead of leaving provably
// safe sibling text intact. Both the indented and indentless forms, and a
// closed sibling between two entries, stay clean in the persisted evidence
// and the outgoing payload.
func TestReview406YAMLSequenceMultiEntry(t *testing.T) {
	for _, tc := range []struct{ name, quoted, kept string }{
		{"indented multi-entry", "credentials:\n  - |\n    SYNTH_MULTI_ONE\n  - |\n    SYNTH_MULTI_TWO\nnext: safe", "next: safe"},
		{"indentless multi-entry", "credentials:\n- |\n  SYNTH_MULTI_ONE\n- >-\n  SYNTH_MULTI_TWO\nnext: safe", "next: safe"},
		{"sibling kept between entries", "credentials:\n  - |\n    SYNTH_MULTI_ONE\n  - keep this sibling\n  - |\n    SYNTH_MULTI_TWO\nbenign after", "keep this sibling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
			task := seedPublisherTask(t, db)
			ctx := t.Context()
			requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
				if err := tx.NewAttention(task, store.NeedsInput, "fixture"); err != nil {
					return err
				}
				attention, err := tx.OpenAttention(task.ID)
				if err != nil {
					return err
				}
				return tx.ResolveAttention(attention, "control_api", tc.quoted)
			}))
			var request github.PRReviewRequest
			publisher := NewPublisher(db, reviewEndpoint{
				commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
					return github.Comment{ID: 1}, nil
				},
				review: func(_ context.Context, _ config.Repo, _ int, req github.PRReviewRequest) (github.PRReviewResult, error) {
					request = req
					return github.PRReviewResult{ID: 1}, nil
				},
			}, nil, nil)
			verdict := review.Verdict{Decision: review.Wait, DecisionBrief: "Read the supplied example", Summary: "Operator quoted:\n" + tc.quoted}
			requirePublisherOK(t, publisher.EnqueueReview(ctx, task, 51, 1, 7, publisherHead, verdict))
			pending, err := db.AuditEvents(ctx, 10)
			requirePublisherOK(t, err)
			if len(pending) != 1 || !publisher.dispatchNext(ctx) || request.Body == "" {
				t.Fatal("no rendered review evidence")
			}
			for _, fixture := range []string{"SYNTH_MULTI_ONE", "SYNTH_MULTI_TWO"} {
				if strings.Contains(pending[0].Evidence, fixture) {
					t.Errorf("synthetic credential %s retained in SQLite review evidence", fixture)
				}
				if strings.Contains(request.Body, fixture) {
					t.Errorf("synthetic credential %s retained in outgoing GitHub review payload", fixture)
				}
			}
			if !strings.Contains(request.Body, tc.kept) {
				t.Errorf("safe neighboring text %q lost from outgoing payload: %q", tc.kept, request.Body)
			}
			if !strings.Contains(pending[0].Evidence, tc.kept) {
				t.Errorf("safe neighboring text %q lost from SQLite review evidence", tc.kept)
			}
		})
	}
}
