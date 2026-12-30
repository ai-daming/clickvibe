package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func TestRemoteRunnerExpiredLease(t *testing.T) {
	for _, mode := range []string{"fresh-then-empty", "dependency-blocked", "uncontested-wake", "pause", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var wakeErr, wakeTick, staleBundle execProbe
			var oldClaim atomic.Value
			f := newRemoteFixture(t, repo(t), func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-ClickVibe-Claim") != oldClaim.Load() {
						next.ServeHTTP(w, r)
						return
					}
					var probe *execProbe
					switch r.URL.Path {
					case execAPI + "comments":
						// Keep the initial 409 even when the client's retry succeeds.
						if _, _, seen := wakeErr.Last(); !seen {
							probe = &wakeErr
						}
					case execAPI + "tick":
						// The test's own raw tick carries no Runner ID; pass it
						// through unrecorded so only real client ticks land in wakeTick.
						if r.Header.Get("X-ClickVibe-Runner-ID") == "" {
							next.ServeHTTP(w, r)
							return
						}
						_, _, attemptedRead := wakeErr.Last()
						_, _, attemptedDelivery := staleBundle.Last()
						// Suppress background heartbeats until the first wake request.
						if !attemptedRead && !attemptedDelivery {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						probe = &wakeTick
					case execAPI + p.ExecBundlePath:
						probe = &staleBundle
					}
					if probe == nil {
						next.ServeHTTP(w, r)
						return
					}
					rec := &probeRecorder{ResponseWriter: w, code: http.StatusOK}
					next.ServeHTTP(rec, r)
					probe.Observe(rec.code, w.Header().Get("X-ClickVibe-Lease-Expired"))
				})
			})
			original := f.issue("interrupted work", "produce the shared feature")
			a, b := f.runner("mac"), f.runner("ubuntu")
			wake := make(chan struct{})
			old, oldDone := startRemoteCandidate(f, a, "feature.txt", "from mac", func(ctx context.Context, s p.Sink) error {
				if err := waitRemoteResume(ctx, wake); err != nil {
					return err
				}
				if mode == "uncontested-wake" {
					// This live Client still owns the existing workspace. Its first
					// project read after wake triggers the expiry -> tick -> retry path.
					_, err := s.Comments(ctx)
					return err
				}
				return nil // Try to deliver the original, now superseded candidate.
			})
			oldClaim.Store(old.job.Claim)
			if old.job.Issue.ID != original.ID || len(f.status().Teams) != 1 {
				t.Fatal("original Runner must have the active lease before going offline")
			}
			// Advance the persisted Server lease deadline as a test fixture, then
			// reload it through Server startup while the Runner remains paused.
			f.expire(old.job)
			if got := f.status().Teams; len(got) != 0 {
				t.Fatalf("expired Team still appears active: %+v", got)
			}
			if code, h := f.request(http.MethodPost, execAPI+"base", old.job.Claim, nil); code != http.StatusConflict || h.Get("X-ClickVibe-Lease-Expired") != "1" {
				t.Fatalf("retained expired lease returned HTTP %d, headers %v", code, h)
			}

			if mode == "uncontested-wake" {
				close(wake)
				if err := f.finished(oldDone); err != nil {
					t.Fatal(err)
				}
				if code, hdr, seen := wakeErr.Last(); !seen || code != 409 || hdr != "1" {
					t.Fatalf("wake read did not encounter an expired lease: %d %q %v", code, hdr, seen)
				}
				if code, _, seen := wakeTick.Last(); !seen || code != 200 {
					t.Fatalf("wake tick did not renew the original claim: %d %v", code, seen)
				}
				f.merged(old, original)
				if got := git(t, f.project.Path, "rev-parse", "main"); got != old.result.Head {
					t.Fatalf("original local commit did not merge: %s", got)
				}
				return
			}

			var dependent p.Issue
			manualStop := mode == "pause" || mode == "cancel"
			wantStatus := "paused"
			if mode == "cancel" {
				wantStatus = "cancelled"
			}
			assertStopped := func() {
				t.Helper()
				it, err := f.desk.Item(f.ctx, f.project.Name, original.ID)
				if err != nil {
					t.Fatal(err)
				}
				if it.Status != wantStatus {
					t.Fatalf("manual stop status = %q, want %q", it.Status, wantStatus)
				}
				if it.Issue.Closed {
					t.Fatal("manually stopped issue must not be closed")
				}
				if teams := f.status().Teams; len(teams) != 0 {
					t.Fatalf("stopped Team still appears active: %+v", teams)
				}
				pr, err := f.host.Lookup(f.ctx, original.ID, old.job.Branch)
				if err != nil {
					t.Fatal(err)
				}
				if pr.ID != "" {
					t.Fatalf("stopped issue published a PR: %q", pr.ID)
				}
				comments, err := f.host.Comments(f.ctx, original.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(comments) != 0 {
					t.Fatalf("stopped issue received %d extra comments", len(comments))
				}
			}
			if manualStop {
				if err := f.desk.Act(f.ctx, p.Action{Project: f.project.Name, Issue: original.ID, Action: mode, Text: "manual stop"}); err != nil {
					t.Fatal(err)
				}
				assertStopped()
			} else {
				if mode == "fresh-then-empty" {
					fresh := f.issue("fresh Tier-1 work", "independent change")
					c, done := startRemoteCandidate(f, b, "fresh.txt", "fresh", nil)
					if err := f.finished(done); err != nil {
						t.Fatal(err)
					}
					f.merged(c, fresh)
				} else {
					dependent = f.issue("blocked Tier-1 work", "Depends-on: #"+original.ID)
				}

				replacement, done := startRemoteCandidate(f, b, "feature.txt", "from ubuntu", nil)
				if err := f.finished(done); err != nil {
					t.Fatal(err)
				}
				f.merged(replacement, original)
				if replacement.job.Claim == old.job.Claim {
					t.Fatal("replacement reused the expired claim")
				}
			}
			refs := git(t, f.project.Path, "show-ref")
			if code, h := f.request(http.MethodPost, execAPI+"tick", old.job.Claim, nil); code != 409 || h.Get("X-ClickVibe-Lease-Expired") != "" {
				t.Fatalf("revoked tick returned HTTP %d, headers %v", code, h)
			}
			close(wake)
			if err := f.finished(oldDone); !errors.Is(err, node.ErrRevoked) {
				t.Fatalf("old delivery must fail with ErrRevoked: %v", err)
			}
			code, hdr, seen := staleBundle.Last()
			if !seen || code != 409 {
				t.Fatalf("stale bundle not answered with 409: HTTP %d, headers %q, seen %v", code, hdr, seen)
			}
			// A real client bundle that reports the expired lease must be followed
			// by a confirming revocation tick recorded without the expiry header.
			if hdr == "1" {
				if code, hdr, seen := wakeTick.Last(); !seen || code != 409 || hdr != "" {
					t.Fatalf("real client revocation tick not recorded: HTTP %d, headers %q, seen %v", code, hdr, seen)
				}
			}
			var logs struct{ Events []p.Event }
			q := url.Values{"project": {f.project.Name}, "issue": {original.ID}, "kind": {p.TeamDiagnosticKind}}.Encode()
			f.request(http.MethodGet, "/api/logs?"+q, "", &logs)
			revoked := false
			for _, event := range logs.Events {
				if event.Session == p.RunSession(old.job.Claim) && strings.Contains(event.Text, "team finished failed") &&
					strings.Contains(event.Text, "claim revoked") && !strings.Contains(event.Text, old.job.Claim) {
					revoked = true
				}
			}
			if !revoked {
				t.Fatal("Server logs lack the old Team's redacted revocation diagnostic")
			}
			if got := git(t, f.project.Path, "show-ref"); got != refs {
				t.Fatal("revoked Runner changed Server refs")
			}
			if manualStop {
				assertStopped()
				return
			}
			if got := git(t, f.project.Path, "show", "main:feature.txt"); got != "from ubuntu" {
				t.Fatalf("revoked delivery changed merged content: %q", got)
			}
			if dependent.ID != "" {
				c, done := startRemoteCandidate(f, b, "dependent.txt", "unblocked", nil)
				if err := f.finished(done); err != nil {
					t.Fatal(err)
				}
				f.merged(c, dependent)
			}
		})
	}
}

func TestRemoteRunnerQueueVerify(t *testing.T) {
	pr := queueRepo(t, [][]string{{"sh", "-c", "test -f first.txt && test -f second.txt"}}, false)
	pr.ProtectedPaths = []string{"second.txt"}
	f := newRemoteFixture(t, pr, nil)
	a, b := f.runner("mac"), f.runner("ubuntu")
	first := f.issue("queue head", "add the first file")
	headWake, tailWake := make(chan struct{}), make(chan struct{})
	head, headDone := startRemoteCandidate(f, a, "first.txt", "first", func(ctx context.Context, _ p.Sink) error {
		return waitRemoteResume(ctx, headWake)
	})
	second := f.issue("queue follower", "add the second file")
	tail, tailDone := startRemoteCandidate(f, b, "second.txt", "second", func(ctx context.Context, _ p.Sink) error {
		return waitRemoteResume(ctx, tailWake)
	})
	// Release the upstream candidate first, while B still holds its original
	// baseline. B will need approval for its protected change.
	close(headWake)
	if err := f.finished(headDone); err != nil {
		t.Fatal(err)
	}
	close(tailWake)
	if err := f.finished(tailDone); err != nil {
		t.Fatal(err)
	}
	f.merged(head, first)
	it, err := f.desk.Item(f.ctx, f.project.Name, second.ID)
	if err != nil || it.Status != "queue" {
		t.Fatalf("reviewed follower did not park for re-verification: %+v %v", it, err)
	}

	// Third Runner has an empty cache and no model CLI. Observe exactly what
	// crosses its HTTP connection, including the bundle's prerequisite lines.
	var fetched atomic.Bool
	bundles := make(chan string, 1)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == execAPI+p.ExecGitPath+"git-upload-pack" {
			fetched.Store(true)
		}
		if r.URL.Path == execAPI+p.ExecBundlePath {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(data))
			select {
			case bundles <- string(data):
			default:
				t.Error("unexpected duplicate queue bundle upload")
			}
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer gateway.Close()
	c := f.runner("third")
	c.Server = gateway.URL
	dispatch := func(ctx context.Context, j p.Job, models p.Models, dir string, sink p.Sink, opts ...team.RunOption) (p.Result, error) {
		if j.Queue == nil || j.Issue.ID != second.ID || j.Project.Path != "" || j.LocalRepo != filepath.Join(dir, "repo.git") {
			return p.Result{}, errors.New("third Runner did not receive an isolated queueverify job")
		}
		return team.Dispatch(ctx, j, models, dir, sink, opts...)
	}
	if err := node.Serve(f.ctx, c, "secret", "", true, dispatch); err != nil {
		t.Fatal(err)
	}
	if !fetched.Load() {
		t.Fatal("idle Runner did not fetch Git objects over Smart HTTP")
	}
	select {
	case bundle := <-bundles:
		for _, parent := range []string{head.result.Head, tail.result.Head} {
			if !strings.Contains(bundle, "\n-"+parent+" ") {
				t.Fatalf("incremental bundle missing prerequisite %s", parent)
			}
		}
	default:
		t.Fatal("idle Runner did not upload an incremental bundle")
	}
	// The protected follower parked before any human approval. Its fresh
	// synthesis still needs a decision bound to the exact staged head.
	if got := git(t, f.project.Path, "rev-parse", "main"); got != head.result.Head {
		t.Fatalf("the unapproved synthesis must not merge: main=%s", got)
	}
	it, err = f.desk.Item(f.ctx, f.project.Name, second.ID)
	if err != nil || it.Status != "approval" || it.PR.Merged || it.PR.Head == tail.result.Head {
		t.Fatalf("the unapproved synthesis must wait for a fresh approval: %+v %v", it, err)
	}
	if !strings.Contains(it.Detail, "缺少可核验的原人工批准凭据") {
		t.Fatalf("the approval hold must explain why a human decision is required: %+v", it)
	}
	synth := it.PR.Head
	decision, ok := queueDecision(t, f.project, tail.result.Head)
	if !ok || decision.Delivery == nil || decision.Delivery.Authorized || decision.Delivery.Approval != nil ||
		decision.Delivery.PR.Head != synth || decision.Delivery.Queue == nil ||
		decision.Delivery.Queue.Origin != tail.result.Head || decision.Delivery.Queue.Synth != synth {
		t.Fatalf("the fail-closed hold must record the unapproved derivation: %+v", decision)
	}
	refused := false
	es, e := f.desk.LogsQuery(f.ctx, p.LogQuery{Project: f.project.Name, Issue: second.ID, Kind: "delivery"})
	if e != nil {
		t.Fatal(e)
	}
	for _, ev := range es {
		if strings.Contains(ev.Text, "不沿用原批准") && strings.Contains(ev.Text, "缺少可核验的原人工批准凭据") {
			refused = true
		}
	}
	if !refused {
		t.Fatal("the fail-closed refusal must be recorded in the audit")
	}
	// The real human approval of the exact synthesized head completes the
	// delivery; no approval was invented for the candidate on its own.
	if err := f.desk.Act(f.ctx, p.Action{Action: "approve", Project: f.project.Name, Issue: second.ID, Head: synth,
		Source: "web", Actor: "web:basic:alice", RequestID: "human-synth"}); err != nil {
		t.Fatal(err)
	}
	if got := git(t, f.project.Path, "log", "-1", "--format=%P", "main"); got != head.result.Head+" "+tail.result.Head {
		t.Fatalf("synthesis parents: %s", got)
	}
	if !hHas(t, f.host, second.ID) || git(t, f.project.Path, "show", "main:second.txt") != "second" {
		t.Fatal("verified queue candidate did not merge and close")
	}
	decision, ok = queueDecision(t, f.project, tail.result.Head)
	if !ok || decision.Delivery.Review.Head != tail.result.Head || decision.Delivery.Review.Base != tail.job.Base {
		t.Fatal("mechanical verification did not preserve the reviewed candidate and baseline")
	}
	if !decision.Delivery.Authorized || decision.Delivery.Approval == nil ||
		decision.Delivery.Approval.Head != synth || decision.Delivery.Approval.RequestID != "human-synth" {
		t.Fatalf("the merged synthesis must carry the exact fresh approval: %+v", decision.Delivery)
	}
}

// The positive path of the same remote queue turn: a candidate whose
// original human approval was given on the unchanged baseline parks in the
// merge queue carrying its approval trace, and the synthesized head that
// the third Runner stages over real HTTP inherits that approval and merges
// with no second human approval. The audit names the origin candidate, the
// synthesized commit and the inherited credentials.
func TestRemoteRunnerQueueVerifyInheritsApproval(t *testing.T) {
	pr := queueRepo(t, [][]string{{"sh", "-c", "test -f first.txt && test -f second.txt"}}, false)
	pr.ProtectedPaths = []string{"first.txt", "second.txt"}
	f := newRemoteFixture(t, pr, nil)
	a, b := f.runner("mac"), f.runner("ubuntu")
	first := f.issue("inherit head", "add the first file")
	headWake, tailWake := make(chan struct{}), make(chan struct{})
	head, headDone := startRemoteCandidate(f, a, "first.txt", "first", func(ctx context.Context, _ p.Sink) error {
		return waitRemoteResume(ctx, headWake)
	})
	second := f.issue("inherit follower", "add the second file")
	tail, tailDone := startRemoteCandidate(f, b, "second.txt", "second", func(ctx context.Context, _ p.Sink) error {
		return waitRemoteResume(ctx, tailWake)
	})
	// Both candidates reach the protected-path approval hold on the unchanged
	// baseline before any merge moves the target.
	close(headWake)
	if err := f.finished(headDone); err != nil {
		t.Fatal(err)
	}
	close(tailWake)
	if err := f.finished(tailDone); err != nil {
		t.Fatal(err)
	}
	// The head is approved first and merges in lane order.
	if err := f.desk.Act(f.ctx, p.Action{Action: "approve", Project: f.project.Name, Issue: first.ID, Head: head.result.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "human-head"}); err != nil {
		t.Fatal(err)
	}
	f.merged(head, first)
	// The follower's original authenticated approval, given on its own
	// baseline, parks it in the merge queue with the carried trace.
	if err := f.desk.Act(f.ctx, p.Action{Action: "approve", Project: f.project.Name, Issue: second.ID, Head: tail.result.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "human-tail"}); err != nil {
		t.Fatal(err)
	}
	it, err := f.desk.Item(f.ctx, f.project.Name, second.ID)
	if err != nil || it.Status != "queue" || it.PR.Head != tail.result.Head || it.PR.Merged {
		t.Fatalf("the approved follower must park for re-verification: %+v %v", it, err)
	}

	// Third Runner: empty cache, no model CLI, observed HTTP transport and
	// an isolated staged queueverify job, exactly as in the fail-closed test.
	var fetched atomic.Bool
	bundles := make(chan string, 1)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == execAPI+p.ExecGitPath+"git-upload-pack" {
			fetched.Store(true)
		}
		if r.URL.Path == execAPI+p.ExecBundlePath {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(data))
			select {
			case bundles <- string(data):
			default:
				t.Error("unexpected duplicate queue bundle upload")
			}
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer gateway.Close()
	c := f.runner("third")
	c.Server = gateway.URL
	dispatch := func(ctx context.Context, j p.Job, models p.Models, dir string, sink p.Sink, opts ...team.RunOption) (p.Result, error) {
		if j.Queue == nil || j.Issue.ID != second.ID || j.Project.Path != "" || j.LocalRepo != filepath.Join(dir, "repo.git") {
			return p.Result{}, errors.New("third Runner did not receive an isolated queueverify job")
		}
		return team.Dispatch(ctx, j, models, dir, sink, opts...)
	}
	if err := node.Serve(f.ctx, c, "secret", "", true, dispatch); err != nil {
		t.Fatal(err)
	}
	if !fetched.Load() {
		t.Fatal("idle Runner did not fetch Git objects over Smart HTTP")
	}
	select {
	case bundle := <-bundles:
		for _, parent := range []string{head.result.Head, tail.result.Head} {
			if !strings.Contains(bundle, "\n-"+parent+" ") {
				t.Fatalf("incremental bundle missing prerequisite %s", parent)
			}
		}
	default:
		t.Fatal("idle Runner did not upload an incremental bundle")
	}

	// The synthesized head inherited the original approval: it merged with
	// no second human approval, on the exact staged parents.
	decision, ok := queueDecision(t, f.project, tail.result.Head)
	if !ok || decision.Delivery == nil || !decision.Delivery.Authorized {
		t.Fatalf("the synthesized candidate must inherit the original approval: %+v", decision)
	}
	synth := decision.Delivery.PR.Head
	if synth == tail.result.Head || decision.Delivery.Queue == nil ||
		decision.Delivery.Queue.Origin != tail.result.Head || decision.Delivery.Queue.Synth != synth ||
		decision.Delivery.Queue.ApprovalHead != tail.result.Head {
		t.Fatalf("the derivation must name the origin and the synthesis: %+v", decision.Delivery)
	}
	if decision.Delivery.Approval == nil || decision.Delivery.Approval.Head != tail.result.Head ||
		decision.Delivery.Approval.RequestID != "human-tail" {
		t.Fatalf("the trace must still name the true human origin: %+v", decision.Delivery)
	}
	assertBranchRemoved(t, f.project.Path, tail.job.Branch)
	if got := git(t, f.project.Path, "rev-parse", "main"); got != synth {
		t.Fatalf("the merged target must sit on the exact synthesized head: %s want %s", got, synth)
	}
	if got := git(t, f.project.Path, "log", "-1", "--format=%P", "main"); got != head.result.Head+" "+tail.result.Head {
		t.Fatalf("synthesis parents: %s", got)
	}
	if !hHas(t, f.host, second.ID) || git(t, f.project.Path, "show", "main:second.txt") != "second" {
		t.Fatal("the inherited synthesis did not merge and close")
	}
	if decision.Delivery.Review.Head != tail.result.Head || decision.Delivery.Review.Base != tail.job.Base {
		t.Fatal("the inherited delivery must keep the original reviewed binding")
	}
	// The audit records the inheritance derivation and exactly one human
	// approval — the original one; the synthesis never minted its own.
	es, e := f.desk.LogsQuery(f.ctx, p.LogQuery{Project: f.project.Name, Issue: second.ID, Kind: "delivery"})
	if e != nil {
		t.Fatal(e)
	}
	inherited := false
	for _, ev := range es {
		if strings.Contains(ev.Text, "沿用原人工批准") && strings.Contains(ev.Text, synth) {
			inherited = true
		}
		if strings.Contains(ev.Text, "不沿用原批准") {
			t.Fatalf("a proven inheritance must not record a refusal: %+v", ev)
		}
	}
	if !inherited {
		t.Fatal("the inheritance derivation must be recorded in the audit")
	}
	approves, e := f.desk.LogsQuery(f.ctx, p.LogQuery{Project: f.project.Name, Issue: second.ID, Kind: "approve"})
	if e != nil {
		t.Fatal(e)
	}
	if len(approves) != 1 || approves[0].Candidate != tail.result.Head {
		t.Fatalf("exactly the original approval must exist: %+v", approves)
	}
}

func TestRemoteRunnerArtifactRecovery(t *testing.T) {
	var rejectClaim, dropUpload, dropEvent atomic.Bool
	const objectPath, objectData = "acceptance/report.txt", "reviewed evidence"
	const originalData = "original model output fixture"
	f := newRemoteFixture(t, repo(t), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == execAPI+p.ClaimAny && rejectClaim.CompareAndSwap(true, false):
				http.Error(w, "upstream unavailable: secret\nuntrusted response", http.StatusBadGateway)
				return
			case r.Method == http.MethodPut && r.URL.Path == execAPI+"artifact" && r.URL.Query().Get("path") == objectPath && dropUpload.CompareAndSwap(true, false):
				assertLostResponse(t, next, w, r)
				return
			case r.URL.Path == execAPI+"event" && dropEvent.Load():
				var e p.Event
				data, err := io.ReadAll(r.Body)
				if err != nil || json.Unmarshal(data, &e) != nil {
					t.Error("could not inspect event fixture")
					w.WriteHeader(400)
					return
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(data))
				if e.ID == "remote-object" && dropEvent.CompareAndSwap(true, false) {
					assertLostResponse(t, next, w, r)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	issue := f.issue("remote evidence", "capture report and original")
	cfg := f.runner("mac")
	rejectClaim.Store(true)
	if err := node.Serve(f.ctx, cfg, "secret", "", true, nil); err == nil || !strings.Contains(err.Error(), "HTTP 502") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unavailable claim did not return a redacted diagnostic: %v", err)
	}
	refs := git(t, f.project.Path, "show-ref", "--heads")
	dropUpload.Store(true)
	dropEvent.Store(true)
	run := func(ctx context.Context, j p.Job, _ p.Models, _ string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		c := s.(*node.Client)
		digest, err := c.ArchiveArtifact(ctx, p.Event{ID: "remote-object", Kind: "artifact", Role: "worker", Agent: "worker", Text: objectPath}, strings.NewReader(objectData), "")
		if err != nil {
			return p.Result{}, err
		}
		if _, err := c.ArchiveArtifact(ctx, p.Event{ID: "remote-original", Kind: p.OriginalKind, Role: "worker", Agent: "worker"}, strings.NewReader(originalData), ""); err != nil {
			return p.Result{}, err
		}
		if err := c.RecordReview(ctx, p.Review{Round: 1, Decision: "approve", Message: "report verified", Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001", Object: objectPath, ObjectDigest: digest}); err != nil {
			return p.Result{}, err
		}
		var contents bytes.Buffer
		if err := c.FetchArtifact(ctx, "artifact", digest, &contents); err != nil || contents.String() != objectData {
			return p.Result{}, fmt.Errorf("review object read-back failed: %v", err)
		}
		return p.Result{Status: "no_changes", Summary: "evidence verified"}, nil
	}
	if err := node.Serve(f.ctx, cfg, "secret", "", true, run); err != nil {
		t.Fatal(err)
	}
	if dropUpload.Load() || dropEvent.Load() {
		t.Fatal("did not exercise both lost responses")
	}
	// A review may write decision refs. The target and all task branches
	// must remain exactly as they were before the disconnected uploads.
	if got := git(t, f.project.Path, "show-ref", "--heads"); got != refs {
		t.Fatalf("artifact recovery changed Git branches: %s", got)
	}

	query := url.Values{"project": {f.project.Name}, "issue": {issue.ID}}.Encode()
	var logs struct{ Events []p.Event }
	f.request(http.MethodGet, "/api/logs?"+query+"&limit=100", "", &logs)
	counts := map[string]int{}
	var objectDigest string
	for _, e := range logs.Events {
		counts[e.Kind]++
		switch e.Kind {
		case "artifact", p.OriginalKind:
			var contents string
			f.request(http.MethodGet, "/api/logs/artifact?"+query+"&digest="+e.To, "", &contents)
			want := originalData
			if e.Kind == "artifact" {
				objectDigest, want = e.To, objectData
			}
			if contents != want || e.ArtifactStatus != "online" {
				t.Fatalf("central archive %s: %q (%s)", e.Kind, contents, e.ArtifactStatus)
			}
		case p.TeamDiagnosticKind:
			if !strings.Contains(e.Text, "log archive pending") || !strings.Contains(e.Text, "team finished no_changes") ||
				strings.Contains(e.Text, cfg.Runtime) || strings.Contains(e.Text, "secret") || strings.Contains(e.Text, f.url) {
				t.Fatalf("Team diagnostic lost the failure context or exposed private data: %q", e.Text)
			}
		}
	}
	for _, kind := range []string{"artifact", p.OriginalKind, p.TeamDiagnosticKind} {
		if counts[kind] != 1 {
			t.Fatalf("expected one %s after retry, got %d", kind, counts[kind])
		}
	}
	rounds := reviewHistory(t, f.url, f.project.Name, issue.ID)
	if len(rounds) != 1 || rounds[0].ObjectDigest != objectDigest || rounds[0].Object != objectPath {
		t.Fatal("review history lost its archived object binding")
	}
	var diagnostics []p.ExecutionDiagnostic
	f.request(http.MethodGet, "/api/diagnostics?runner_id="+node.RunnerID(cfg.Runtime), "", &diagnostics)
	var claimFault bool
	for _, d := range diagnostics {
		if d.Phase == "claim" && strings.Contains(d.Detail, "HTTP 502") {
			claimFault = true
		}
		if strings.Contains(d.Detail, "secret") || strings.Contains(d.Detail, "untrusted response") ||
			strings.ContainsAny(d.Detail, "\r\n") || strings.Contains(d.Detail, filepath.Dir(cfg.Runtime)) {
			t.Fatalf("Runner diagnostic exposed private or multiline data: %q", d.Detail)
		}
	}
	if !claimFault {
		t.Fatalf("the Runner's claim failure is missing from Server diagnostics: %+v", diagnostics)
	}
}

func assertLostResponse(t *testing.T, next http.Handler, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	rec := httptest.NewRecorder()
	next.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Errorf("Server did not accept the request before the disconnect: HTTP %d", rec.Code)
	}
	panic(http.ErrAbortHandler) // Simulate a dropped connection after the write.
}
