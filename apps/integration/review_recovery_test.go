package integration

// Cross-Runner recovery regressions for formal review records (#707):
//
//  - A conclusion whose RecordReview reached the Server but whose response
//    was lost (persisted-but-response-lost) is recovered by the next claim on
//    a different Runner runtime directory from the Server's durable history:
//    the exact round, reviewer, candidate and order survive, nothing is
//    duplicated, and the old approval never becomes this claim's delivery
//    basis for a changed candidate.
//  - A conclusion interrupted before the Server recorded it
//    (accepted-but-absent) leaves no formal record behind; the next claim on
//    a different Runner state directory sees only the actually persisted
//    history and the Reviewer must produce a fresh conclusion.
//
// Both runs use the real Runner claim + Team initialization path
// (node.Serve once with team.Run), the real Server decision history and real
// Git. The old Runner runtime is deleted before the next claim so recovery
// can never depend on the original machine's local files.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

type reviewJobCapture struct {
	mu   sync.Mutex
	jobs []p.Job
}

func (c *reviewJobCapture) run(ctx context.Context, j p.Job, m p.Models, dir string, sink p.Sink, opts ...team.RunOption) (p.Result, error) {
	c.mu.Lock()
	c.jobs = append(c.jobs, j)
	c.mu.Unlock()
	return team.Run(ctx, j, m, dir, sink, opts...)
}

func (c *reviewJobCapture) last(t *testing.T) p.Job {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.jobs) == 0 {
		t.Fatal("runner never claimed a job")
	}
	return c.jobs[len(c.jobs)-1]
}

func (c *reviewJobCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.jobs)
}

// reviewHistory reads the Server's authoritative review history over the
// same admin read path the console uses.
func reviewHistory(t *testing.T, url, project, issue string) []p.Review {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		url+"/api/logs/review?project="+project+"&issue="+issue, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("review history read: %s", resp.Status)
	}
	var out []p.Review
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// expireLeaseFile advances a persisted lease past its deadline. The caller
// reloads the Server so the next claim or tick sees the retained expired lease.
func expireLeaseFile(t *testing.T, archive, claim string) {
	t.Helper()
	path := filepath.Join(archive, "leases", claim+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read lease: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	until, _ := json.Marshal(time.Now().Add(-time.Hour).UTC())
	raw["Until"] = until
	b, err = json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func reviewRunnerModels(t *testing.T, bin, leadPre, workerScript, reviewerSummary string) p.Models {
	t.Helper()
	// Linux gives each model launch its own PID namespace, so separate
	// Lead launches in the same round can see the same shell PID.
	lead := fake(t, bin, "lead", fmt.Sprintf(`in=$(mktemp "$TMPDIR/lead-in-XXXXXXXX")
cat > "$in"
%s
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 23; }
if [ -f "$TMPDIR/assigned" ]; then
  call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"review the feature"}}}'
  call '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_needs_input","arguments":{"summary":"unexpected fallback"}}}'
else
  touch "$TMPDIR/assigned"
  call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"make the feature"}],"spec":"one feature"}}}'
fi
`, leadPre))
	worker := fake(t, bin, "worker", fmt.Sprintf(`cat >/dev/null
%s
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"implemented"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`, workerScript))
	reviewer := fake(t, bin, "reviewer", fmt.Sprintf(`cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":%q}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`, reviewerSummary))
	return p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
}

func TestReviewRecoveryCrossRunnerPersistedGrantDoesNotCarry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	pr := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, pr, archive)
	issue, err := desk.Create(ctx, pr.Name, "cross-runner review", "implement feature.txt", "review-recover-persisted")
	if err != nil {
		t.Fatal(err)
	}
	baseHandler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())
	committed := make(chan struct{})
	killOld := make(chan struct{})
	var first sync.Once
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/review" {
			respond := false
			first.Do(func() {
				// The underlying Server records the exact round; the response
				// is lost and the old process is canceled before it can
				// reconcile or deliver.
				rec := httptest.NewRecorder()
				baseHandler.ServeHTTP(rec, r)
				if rec.Code != 200 {
					t.Errorf("review write was refused: %d %s", rec.Code, rec.Body.String())
				}
				close(committed)
				<-killOld
				w.WriteHeader(http.StatusBadGateway)
				respond = true
			})
			if respond {
				return
			}
		}
		baseHandler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(proxy)

	binOld := t.TempDir()
	modelsOld := reviewRunnerModels(t, binOld, "", "printf old > feature.txt\n", "old approval")
	runtimeOld := t.TempDir()
	oldCap := &reviewJobCapture{}
	oldCtx, cancelOld := context.WithCancel(ctx)
	oldErr := make(chan error, 1)
	go func() {
		cfg := node.Config{Server: httpd.URL, Runtime: runtimeOld, Capacity: 1, PollSeconds: 1, Models: modelsOld}
		oldErr <- node.Serve(oldCtx, cfg, "secret", "", true, oldCap.run)
	}()
	select {
	case <-committed:
	case err := <-oldErr:
		t.Fatalf("old runner ended before review commit: %v", err)
	case <-time.After(45 * time.Second):
		t.Fatal("review record never reached the Server")
	}
	cancelOld()
	close(killOld)
	select {
	case err := <-oldErr:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("old runner cancellation: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("old runner did not stop")
	}
	httpd.Close()
	if oldCap.count() != 1 {
		t.Fatalf("old runner claims: %d", oldCap.count())
	}
	oldJob := oldCap.last(t)
	if oldJob.Claim == "" {
		t.Fatal("old claim missing")
	}

	// The Server's durable state holds the committed approval even though its
	// response never reached the old Team.
	deskAfterOld, _ := open(t, pr, archive)
	checkHTTP := httptest.NewServer(deskAfterOld.Handler("secret", "admin", "test", http.NotFoundHandler()))
	rounds := reviewHistory(t, checkHTTP.URL, pr.Name, issue.ID)
	if len(rounds) != 1 || rounds[0].Round != 1 || rounds[0].Decision != "approve" ||
		rounds[0].Member != "review" || rounds[0].Message != "old approval" ||
		rounds[0].Head == "" || rounds[0].Base != oldJob.Base || rounds[0].Digest != oldJob.Digest {
		t.Fatalf("persisted-but-response-lost approval missing or altered: %+v", rounds)
	}
	oldApproval := rounds[0]
	// The old claim never delivered: its publication point was after the
	// lost response, so the target branch has no feature.txt.
	if _, err := gitE(t, pr.Path, "show", "main:feature.txt"); err == nil {
		t.Fatal("old approval must not have published before interruption")
	}

	// Another Runner with a fresh runtime directory reclaims the issue after
	// the old lease expires. Delete the old Runner's state first: recovery
	// must come solely from the Server's durable history.
	checkHTTP.Close()
	expireLeaseFile(t, archive, oldJob.Claim)
	if err := os.RemoveAll(runtimeOld); err != nil {
		t.Fatal(err)
	}
	// Reopen the Server on the same archive with the expired lease on disk.
	desk, _ = open(t, pr, archive)
	httpd2 := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd2.Close()
	if got := reviewHistory(t, httpd2.URL, pr.Name, issue.ID); len(got) != 1 || !sameReviewTest(got[0], oldApproval) {
		t.Fatalf("expired lease reopen lost the durable review: %+v", got)
	}

	binNew := t.TempDir()
	modelsNew := reviewRunnerModels(t, binNew, "", "printf new > feature.txt\nprintf changed > extra.txt\n", "new approval")
	runtimeNew := t.TempDir()
	newCap := &reviewJobCapture{}
	cfgNew := node.Config{Server: httpd2.URL, Runtime: runtimeNew, Capacity: 1, PollSeconds: 1, Models: modelsNew}
	runNew, captured := captureTeamFiles(t, newCap.run, leadPromptFiles)
	if err := node.Serve(ctx, cfgNew, "secret", "", true, runNew); err != nil {
		t.Fatalf("new runner run: %v", err)
	}
	if newCap.count() != 1 {
		t.Fatalf("new runner claims: %d", newCap.count())
	}
	newJob := newCap.last(t)
	if newJob.Claim == "" || newJob.Claim == oldJob.Claim {
		t.Fatalf("next claim must be a new lease: old=%q new=%q", oldJob.Claim, newJob.Claim)
	}
	if len(newJob.Rounds) != 1 || !sameReviewTest(newJob.Rounds[0], oldApproval) {
		t.Fatalf("new claim snapshot did not recover the exact persisted round: %+v", newJob.Rounds)
	}
	// The new Team's prompt inherits the persisted history, including the
	// old approval as history context rather than a delivery basis.
	inputs := captured[leadPromptFiles]
	if len(inputs) == 0 {
		t.Fatal("no new Runner Lead prompt captured")
	}
	seenOld := false
	for _, text := range inputs {
		if strings.Contains(text, "Review history") && strings.Contains(text, "old approval") && strings.Contains(text, oldApproval.Head[:10]) {
			seenOld = true
		}
	}
	if !seenOld {
		t.Fatalf("new Team did not restore the persisted review history into its Lead prompt")
	}

	got := reviewHistory(t, httpd2.URL, pr.Name, issue.ID)
	if len(got) != 2 {
		t.Fatalf("new claim must continue the recorded order with one fresh round: %+v", got)
	}
	if !sameReviewTest(got[0], oldApproval) {
		t.Fatalf("old approval changed across reclaim: got %+v want %+v", got[0], oldApproval)
	}
	fresh := got[1]
	if fresh.Round != 2 || fresh.Decision != "approve" || fresh.Member != "review" ||
		fresh.Message != "new approval" || fresh.Head == oldApproval.Head {
		t.Fatalf("fresh conclusion must bind the changed candidate at round 2: %+v", fresh)
	}
	if got := git(t, pr.Path, "show", "main:extra.txt"); got != "changed" {
		t.Fatalf("the new candidate published: %q", got)
	}
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != "new" {
		t.Fatalf("the changed candidate content published: %q", got)
	}
}

func TestReviewRecoveryCrossRunnerAcceptedAbsentLeavesNoPhantom(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	pr := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, pr, archive)
	issue, err := desk.Create(ctx, pr.Name, "cross-runner absent", "implement feature.txt", "review-recover-absent")
	if err != nil {
		t.Fatal(err)
	}
	baseHandler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())
	attempted := make(chan struct{})
	killOld := make(chan struct{})
	var first sync.Once
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/review" {
			handled := false
			first.Do(func() {
				// The conclusion never reaches the Server: the process is
				// interrupted before persistence is confirmed. It must not
				// become an accepted record or a phantom round later.
				close(attempted)
				<-killOld
				w.WriteHeader(http.StatusBadGateway)
				handled = true
			})
			if handled {
				return
			}
		}
		baseHandler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(proxy)

	binOld := t.TempDir()
	modelsOld := reviewRunnerModels(t, binOld, "", "printf old > feature.txt\n", "must not survive")
	runtimeOld := t.TempDir()
	oldCap := &reviewJobCapture{}
	oldCtx, cancelOld := context.WithCancel(ctx)
	oldErr := make(chan error, 1)
	go func() {
		cfg := node.Config{Server: httpd.URL, Runtime: runtimeOld, Capacity: 1, PollSeconds: 1, Models: modelsOld}
		oldErr <- node.Serve(oldCtx, cfg, "secret", "", true, oldCap.run)
	}()
	select {
	case <-attempted:
	case err := <-oldErr:
		t.Fatalf("old runner ended before review attempt: %v", err)
	case <-time.After(45 * time.Second):
		t.Fatal("review attempt never reached the Runner's Server client")
	}
	cancelOld()
	close(killOld)
	select {
	case err := <-oldErr:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("old runner cancellation: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("old runner did not stop")
	}
	httpd.Close()
	oldJob := oldCap.last(t)
	if oldJob.Claim == "" {
		t.Fatal("old claim missing")
	}

	checkHTTP := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	if got := reviewHistory(t, checkHTTP.URL, pr.Name, issue.ID); len(got) != 0 {
		t.Fatalf("an interrupted pre-persistence conclusion must leave no record: %+v", got)
	}
	checkHTTP.Close()
	expireLeaseFile(t, archive, oldJob.Claim)
	if err := os.RemoveAll(runtimeOld); err != nil {
		t.Fatal(err)
	}
	desk, _ = open(t, pr, archive)
	httpd2 := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd2.Close()

	binNew := t.TempDir()
	modelsNew := reviewRunnerModels(t, binNew, "", "printf fresh > feature.txt\n", "fresh approval")
	runtimeNew := t.TempDir()
	newCap := &reviewJobCapture{}
	cfgNew := node.Config{Server: httpd2.URL, Runtime: runtimeNew, Capacity: 1, PollSeconds: 1, Models: modelsNew}
	if err := node.Serve(ctx, cfgNew, "secret", "", true, newCap.run); err != nil {
		t.Fatalf("new runner run: %v", err)
	}
	newJob := newCap.last(t)
	if newJob.Claim == "" || newJob.Claim == oldJob.Claim {
		t.Fatalf("next claim must be a new lease: old=%q new=%q", oldJob.Claim, newJob.Claim)
	}
	if len(newJob.Rounds) != 0 {
		t.Fatalf("absent conclusion must not be recovered from local memory or files: %+v", newJob.Rounds)
	}
	got := reviewHistory(t, httpd2.URL, pr.Name, issue.ID)
	if len(got) != 1 || got[0].Round != 1 || got[0].Decision != "approve" ||
		got[0].Member != "review" || got[0].Message != "fresh approval" ||
		got[0].Head == "" || got[0].Base != newJob.Base || got[0].Digest != newJob.Digest {
		t.Fatalf("only the fresh confirmed conclusion may be recorded at round 1: %+v", got)
	}
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != "fresh" {
		t.Fatalf("the fresh candidate published: %q", got)
	}
}

func sameReviewTest(a, b p.Review) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
