package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// PR #761's two historical pairs (cb0efc71 -> 9fdac66f and 086137fe ->
// 61d216ae) share one protected raw diff entry: M AGENTS.md, 100644 ->
// 100644, e27c70d7 -> feb9a9f7. Recreate the relationship with fresh Git
// objects so the regression also runs on shallow CI checkouts.
func TestProtectedApprovalRework761(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"same protected change", "different protected change"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			changed := name == "different protected change"
			const issue, request = "667", "web-approve-761"
			pr := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main",
				ProtectedPaths: []string{"AGENTS.md", "docs/issue-contract.md", ".github/**"},
				Checks:         [][]string{{"git", "diff", "--check", "HEAD^", "HEAD"}}}
			f := &fixture{issues: []p.Issue{{ID: issue, Title: "Preserve approval", Body: "Reuse the protected-path approval."}}, base: seed.base}
			advance(t, f, pr, "AGENTS.md", "original policy\n")
			host := &reworkHost761{fixture: f, project: pr}
			root, connectorDir := t.TempDir(), t.TempDir()
			// Restore an existing original Feishu topic without opening a
			// separate Intake conversation. Cards still go through the real connector.
			writeWorkFile(t, connectorDir, "connector-state.json",
				"{\"convs\":{\"c1\":{\"id\":\"c1\",\"kind\":\"feishu\",\"user\":\"feishu:group:oc_group:om_topic:ou_alice\",\"project\":\"demo\",\"chat\":\"oc_group\",\"root\":\"om_topic\",\"bot\":\"app\",\"issue_id\":\"667\"}}}")
			feishu := newFeishu761(t)
			open := func() (*Server, http.Handler) {
				t.Helper()
				s, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: host}, true)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { drainReworkNotices761(t, s) })
				ui, err := connector.New(s, connector.Config{DataDir: connectorDir, Feishu: connector.FeishuConfig{
					BaseURL: feishu.url, AppID: "app", AppSecret: "secret", VerificationToken: "verify",
					Project: pr.Name, AllowedUsers: []string{"ou_alice"}, Approvers: []string{"ou_alice"},
				}})
				if err != nil {
					t.Fatal(err)
				}
				return s, s.Handler("exec-secret", "admin", "pass", ui)
			}
			s, web := open()

			j := claimRework761(t, web)
			first, bundle := bundleRework761(t, pr, j, "approved", map[string]string{"AGENTS.md": "approved policy\n"})
			submitRework761(t, web, j, first, bundle, http.StatusOK)
			if item := itemRework761(t, web); item.Status != "approval" || item.PR.Head != first.Head || f.merges != 0 {
				t.Fatalf("Web must show the original candidate for approval: %+v", item)
			}
			feishu.wait(t, first.Head)
			protectedDiff := func(r p.Result) string {
				return gitTest(t, pr.Path, "diff", "--raw", "--no-abbrev", r.Review.Base, r.Head,
					"--", "AGENTS.md", "docs/issue-contract.md", ".github")
			}
			originalDiff := protectedDiff(first)
			if !strings.Contains(originalDiff, " M\tAGENTS.md") {
				t.Fatalf("the original fixture must modify AGENTS.md: %s", originalDiff)
			}

			newBase := advance(t, f, pr, "upstream.txt", "new baseline\n")
			webRework761(t, web, http.MethodPost, "/api/actions", p.Action{
				Action: "approve", Project: pr.Name, Issue: issue, Head: first.Head, RequestID: request,
			})
			if item := itemRework761(t, web); item.Status != "queue" || f.merges != 0 {
				t.Fatalf("approval after target advance must queue the candidate: %+v", item)
			}
			webRework761(t, web, http.MethodPost, "/api/actions", p.Action{
				Action: "reply", Project: pr.Name, Issue: issue, Text: "Fix the queue test expectations.", RequestID: "request-test-rework",
			})
			j = claimRework761(t, web)
			if j.Base != newBase || j.Head != first.Head || j.Queue != nil {
				t.Fatalf("ordinary rework must receive the approved work and new baseline: %+v", j)
			}
			tests, bundle := bundleRework761(t, pr, j, "fix queue test", map[string]string{"queue_test.go": "// corrected expectation\n"})
			host.verdict = "failed"
			submitRework761(t, web, j, tests, bundle, http.StatusOK)
			if got := protectedDiff(tests); got != originalDiff {
				t.Fatalf("test rework changed the protected diff: %q, original %q", got, originalDiff)
			}
			if item := itemRework761(t, web); item.Status == "approval" || f.merges != 0 {
				t.Fatalf("failed CI must return to the Runner without approval: %+v", item)
			}

			// Simulate restarting Server and Connector, then claim against the
			// edited requirement and new human comment.
			drainReworkNotices761(t, s)
			f.issues[0].Body += "\nRecheck the Runner upload on the new baseline."
			addFeedback(f, issue, "Verify that early revocation wins over uploading the bundle.")
			s, web = open()
			j = claimRework761(t, web)
			if j.Head != tests.Head || j.Base != newBase || j.Digest == first.Review.Digest ||
				j.Issue.Body != f.issues[0].Body || j.Handoff == nil || j.Handoff.CI == nil ||
				j.Handoff.CI.Head != tests.Head || len(j.Handoff.CI.Failed) != 1 || j.Handoff.CI.Failed[0].Job != "apps" {
				t.Fatalf("restarted Runner must receive latest requirement and exact failed CI: %+v", j)
			}
			feedback := runnerRework761(web, "feedback", j.Claim)
			if feedback.Code != http.StatusOK || !strings.Contains(feedback.Body.String(), "early revocation") {
				t.Fatalf("latest human feedback must be available to the Runner: %d %s", feedback.Code, feedback.Body)
			}
			files := map[string]string{"runner_upload.go": "// hold the body for 100-continue\n"}
			if changed {
				files["AGENTS.md"] = "different protected policy\n"
			}
			fixed, bundle := bundleRework761(t, pr, j, "fix Runner upload", files)
			host.verdict = "pending"
			stale := fixed
			stale.Review = first.Review
			submitRework761(t, web, j, stale, bundle, http.StatusUnprocessableEntity)
			unchecked := fixed
			unchecked.Evidence = ""
			submitRework761(t, web, j, unchecked, bundle, http.StatusUnprocessableEntity)
			if f.records != 2 || f.pr.Head != tests.Head || f.merges != 0 {
				t.Fatalf("old review or absent local checks must not publish: PR=%+v, reviews=%d, merges=%d", f.pr, f.records, f.merges)
			}
			submitRework761(t, web, j, fixed, bundle, http.StatusOK)
			if got := protectedDiff(fixed); got == "" || (got != originalDiff) != changed {
				t.Fatalf("Runner fix does not have the intended protected diff (changed=%t): %q, original %q", changed, got, originalDiff)
			}
			if item := itemRework761(t, web); item.Status != "blocked" || item.WaitKind != "checks" || f.merges != 0 {
				t.Fatalf("Runner fix must wait for its own hosted CI: %+v", item)
			}
			if got := host.reviews; !reflect.DeepEqual(got, []p.Review{first.Review, tests.Review, fixed.Review}) {
				t.Fatalf("every published candidate must record a review for its own inputs: %+v", got)
			}
			drainReworkNotices761(t, s)
			if n := feishu.approvals.Load(); n != 1 {
				t.Errorf("before the Runner fix passes CI: Feishu approval cards=%d, want 1", n)
			}
			host.verdict = ""
			advanceClock(t, s, time.Minute)
			if resp := runnerRework761(web, p.ClaimAny, ""); resp.Code != http.StatusNoContent {
				t.Fatalf("CI poll must settle without starting a team: %d %s", resp.Code, resp.Body)
			}
			item := itemRework761(t, web)
			drainReworkNotices761(t, s)
			if changed {
				if item.Status != "approval" || item.PR.Head != fixed.Head || f.merges != 0 {
					t.Errorf("Web must request fresh approval for changed protected content after CI passes: %+v", item)
				}
				if !strings.Contains(item.Detail, "受保护路径") || !strings.Contains(item.Detail, "不一致") {
					t.Errorf("Web must show why the original approval cannot be used: %q", item.Detail)
				}
				feishu.wait(t, fixed.Head)
				if n := feishu.approvals.Load(); n != 2 {
					t.Errorf("changed protected content: Feishu approval cards=%d, want 2", n)
				}
				if n := feishu.scopeReasons.Load(); n != 1 {
					t.Errorf("Feishu must explain why the Runner fix needs fresh approval once, got %d notices", n)
				}
				if got := gitTest(t, pr.Path, "rev-parse", "refs/heads/main"); got != newBase {
					t.Errorf("an unapproved change must leave the target at %s, got %s", newBase, got)
				}
			} else {
				if item.Status != "closed" || !item.PR.Merged || item.PR.Head != fixed.Head || f.merges != 1 || f.closes != 1 {
					t.Errorf("Web must show the fixed candidate merged without another approval: %+v (merges=%d, closes=%d)", item, f.merges, f.closes)
				} else {
					feishu.wait(t, "本次改动已合入")
				}
				if n := feishu.approvals.Load(); n != 1 {
					t.Errorf("same protected content: Feishu approval cards=%d, want 1", n)
				}
				if got := gitTest(t, pr.Path, "rev-parse", "refs/heads/main"); got != fixed.Head {
					t.Errorf("target branch is at %s, want %s", got, fixed.Head)
				}
			}

			if n := feishu.demandCards.Load(); n != 0 {
				t.Errorf("the demand topic must never receive approval cards (#1142), got %d", n)
			}
			if got, _ := feishu.autoRoot.Load().(string); got == "" {
				t.Error("the connector never anchored a dedicated auto topic in the demand topic's group")
			}

			approvals := manualAuditLogs(t, s, pr.Name, issue, "approve")
			if len(approvals) != 1 || approvals[0].Candidate != first.Head || approvals[0].Audit == nil ||
				approvals[0].Audit.Outcome != "accepted" || approvals[0].Audit.Source != "web" ||
				approvals[0].Audit.Actor != "web:basic:admin" || approvals[0].Audit.RequestID != request {
				t.Fatalf("audit must record one authenticated Web approval tied to the original candidate: %+v", approvals)
			}
			assertReworkAudit761(t, deliveryAuditEvents(t, s, pr, issue), first, tests, fixed, request, changed)
		})
	}
}

type reworkHost761 struct {
	*fixture
	project p.Project
	verdict string
	reviews []p.Review
}

func (h *reworkHost761) CIVerdict(_ context.Context, pr p.PR) error {
	if pr.Head != h.pr.Head || pr.Base != h.pr.Base {
		return fmt.Errorf("CI requested for an unpublished candidate: %+v", pr)
	}
	switch h.verdict {
	case "pending":
		return checkError("pending")
	case "failed":
		return ciFail{job: "apps"}
	}
	return nil
}

func (h *reworkHost761) RecordReview(ctx context.Context, pr p.PR, review p.Review) error {
	h.reviews = append(h.reviews, review)
	return h.fixture.RecordReview(ctx, pr, review)
}

func (h *reworkHost761) Merge(ctx context.Context, pr p.PR) error {
	if err := h.CIVerdict(ctx, pr); err != nil {
		return err
	}
	if _, err := git(ctx, h.project.Path, nil, "update-ref", "refs/heads/"+h.project.Base, pr.Head, pr.Base); err != nil {
		return err
	}
	h.base = pr.Head
	return h.fixture.Merge(ctx, pr)
}

func (*reworkHost761) CIDiag(_ context.Context, pr p.PR) (p.CIDiagnosis, error) {
	return p.CIDiagnosis{Head: pr.Head, Failed: []p.CIFailure{
		{Job: "apps", Cause: "Runner upload CI failed", Log: "expected early HTTP 409, got a closed upload stream"},
	}}, nil
}

func claimRework761(t *testing.T, handler http.Handler) p.Job {
	t.Helper()
	resp := runnerRework761(handler, p.ClaimAny, "")
	var job p.Job
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &job) != nil || job.Claim == "" {
		t.Fatalf("Runner claim: HTTP %d %s", resp.Code, resp.Body)
	}
	return job
}

func runnerRework761(handler http.Handler, op, claim string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, execPath+op, nil)
	req.Header.Set("Authorization", "Bearer exec-secret")
	req.Header.Set("X-ClickVibe-Claim", claim)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	return resp
}

func bundleRework761(t *testing.T, pr p.Project, job p.Job, summary string, files map[string]string) (p.Result, []byte) {
	t.Helper()
	dir := t.TempDir()
	gitTest(t, dir, "clone", "--", pr.Path, ".")
	if job.Head != "" {
		gitTest(t, dir, "checkout", "--detach", job.Head)
		gitTest(t, dir, "merge", "--no-edit", job.Base)
	}
	for path, contents := range files {
		writeWorkFile(t, dir, path, contents)
		gitTest(t, dir, "add", path)
	}
	gitTest(t, dir, "commit", "-m", summary)
	gitTest(t, dir, "diff", "--check", "HEAD^", "HEAD")
	head := gitTest(t, dir, "rev-parse", "HEAD")
	bundle := filepath.Join(t.TempDir(), "candidate.bundle")
	gitTest(t, dir, "bundle", "create", bundle, "HEAD", "^"+job.Base)
	raw, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	return p.Result{
		Head: head, Status: "ready", Summary: summary, Evidence: "git diff --check HEAD^ HEAD passed",
		Review: p.Review{Decision: "approve", Message: "independent review of " + summary, Head: head, Base: job.Base, Digest: job.Digest},
	}, raw
}

func submitRework761(t *testing.T, h http.Handler, j p.Job, result p.Result, bundle []byte, code int) {
	t.Helper()
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, gitBundleRequest(t, j.Claim, result, bundle))
	if resp.Code != code {
		t.Fatalf("deliver %q: HTTP %d, want %d: %s", result.Summary, resp.Code, code, resp.Body)
	}
}

func webRework761(t *testing.T, h http.Handler, method, path string, data any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "pass")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("Web %s %s: HTTP %d %s", method, path, resp.Code, resp.Body)
	}
	return resp
}

func itemRework761(t *testing.T, h http.Handler) p.Item {
	t.Helper()
	resp := webRework761(t, h, http.MethodGet, "/api/items?project=demo", nil)
	var out struct {
		Items []p.Item
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil || len(out.Items) != 1 {
		t.Fatalf("Web item readback: %s (%v)", resp.Body, err)
	}
	return out.Items[0]
}

type feishu761 struct {
	url          string
	approvals    atomic.Int64
	scopeReasons atomic.Int64
	// demandCards counts approval cards replied onto the original demand
	// topic: execution-time cards must never land there (#1142).
	demandCards atomic.Int64
	// autoRoot records the dedicated topic root message id the connector
	// anchored into the demand topic's group, "" before the anchor.
	autoRoot atomic.Value // string
	messages chan string
}

func newFeishu761(t *testing.T) *feishu761 {
	t.Helper()
	f := &feishu761{messages: make(chan string, 32)}
	f.autoRoot.Store("")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprint(w, "{\"code\":0,\"tenant_access_token\":\"test-token\",\"expire\":7200}")
		case r.URL.Path == "/open-apis/im/v1/messages" && r.Method == http.MethodPost:
			// Top-level POST into the bound group: this is the dedicated
			// auto-topic anchor (receive_id_type=chat_id). Assign a fresh
			// root message id, like the real platform would.
			if r.URL.Query().Get("receive_id_type") != "chat_id" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			seq := f.approvals.Load() + f.scopeReasons.Load() + f.demandCards.Load() + 1
			root := fmt.Sprintf("om_auto_%d", seq)
			f.autoRoot.Store(root)
			fmt.Fprintf(w, "{\"code\":0,\"data\":{\"message_id\":%q}}", root)
		case strings.HasSuffix(r.URL.Path, "/reply") && r.Method == http.MethodPost:
			var msg struct {
				Type    string `json:"msg_type"`
				Content string
			}
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			replyRoot := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/"), "/reply")
			if msg.Type == "interactive" && strings.Contains(msg.Content, "\"action\":\"approve\"") {
				n := f.approvals.Add(1)
				if replyRoot == "om_topic" {
					f.demandCards.Add(1)
				} else if got, _ := f.autoRoot.Load().(string); got == "" || replyRoot != got {
					t.Errorf("approval card must reply under the dedicated auto root %q, got %q", got, replyRoot)
				}
				fmt.Fprintf(w, "{\"code\":0,\"data\":{\"message_id\":\"om_approval_%d\"}}", n)
				f.messages <- msg.Content
				return
			}
			if msg.Type == "text" && strings.Contains(msg.Content, "受保护路径") && strings.Contains(msg.Content, "不一致") {
				f.scopeReasons.Add(1)
			}
			if strings.Contains(msg.Content, "本次改动已合入") {
				f.messages <- msg.Content
			}
			fmt.Fprint(w, "{\"code\":0,\"data\":{\"message_id\":\"om_notice\"}}")
		default:
			// Edits of a previously posted card and reactions are not new cards.
			fmt.Fprint(w, "{\"code\":0}")
		}
	}))
	t.Cleanup(api.Close)
	f.url = api.URL
	return f
}

func (f *feishu761) wait(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-f.messages:
		if !strings.Contains(got, want) {
			t.Errorf("Feishu wanted %q, got %s", want, got)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("Feishu did not deliver %q", want)
	}
}

// Put a no-op marker behind already queued notices in every connector's
// dispatch chain. This keeps card counts and restarts independent of timing.
func drainReworkNotices761(t *testing.T, s *Server) {
	t.Helper()
	done, _ := s.emitAck(p.Item{}, p.Comment{})
	deadline := time.After(5 * time.Second)
	for _, delivered := range done {
		select {
		case <-delivered:
		case <-deadline:
			t.Fatal("connector did not finish delivering notices")
		}
	}
	// Completion notices and approval notices settle asynchronously after
	// their channel callbacks return, persisting the receipt audit and the
	// decision before their pending marker releases. Wait for every owed
	// notice and every queued progress write before cleanup removes storage.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		s.notifyMu.Lock()
		progressPending := len(s.pendingProgress) != 0
		s.notifyMu.Unlock()
		s.finishMu.Lock()
		noticePending := len(s.finishPending) != 0
		s.finishMu.Unlock()
		if !progressPending && !noticePending {
			return
		}
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatal("Server did not settle notification or progress work")
		}
	}
}

func assertReworkAudit761(t *testing.T, events []p.Event, first, tests, fixed p.Result, request string, changed bool) {
	t.Helper()
	var failed, passed, judgment, delivered bool
	for _, e := range events {
		if e.Candidate == tests.Head && e.To == "checks/failed" && e.Audit != nil && e.Audit.CI != nil && e.Audit.CI.Head == tests.Head {
			failed = true
		}
		if e.Candidate != fixed.Head {
			continue
		}
		passed = passed || e.To == "checks/passed"
		delivered = delivered || e.To == "deliver/confirmed"
		if changed {
			judgment = judgment || (strings.Contains(e.Text, "受保护路径") && strings.Contains(e.Text, "不一致"))
			continue
		}
		if strings.Contains(e.Text, "沿用原人工批准") && strings.Contains(e.Text, "一致") &&
			strings.Contains(e.Text, first.Head) && strings.Contains(e.Text, first.Review.Base) &&
			strings.Contains(e.Text, fixed.Review.Base) && strings.Contains(e.Text, "web:basic:admin") &&
			strings.Contains(e.Text, request) {
			judgment = true
		}
	}
	if !failed || !passed || !judgment || delivered == changed {
		t.Errorf("delivery audit: failed CI=%v, passed CI=%v, approval judgment=%v, delivered=%v (changed=%v)", failed, passed, judgment, delivered, changed)
	}
}
