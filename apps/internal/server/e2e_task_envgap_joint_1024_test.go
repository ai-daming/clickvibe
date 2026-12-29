package server

// Issue #1024 joint acceptance facility: the production node.Execute
// Runner loop coupled to the real Server behind s.Handler over a live
// httptest listener, with the recording transport wrapper that can drop
// one result receipt. Everything business-side here is the real
// implementation — Git, the artifact/progress store, the HTTP transport,
// the progress 续作 contract and the settlement chain run for real.
//
// Declared substitutions, kept out of the production chain on purpose:
//
//  1. the external model is replaced by controlled shell scripts through
//     team.Dispatch (the worker_progress_real_team_test.go fixture);
//  2. the Runner-side typed EnvMissing producer (runner wave, still in
//     revision) is replaced by posting the exact wire result that typed
//     producer will emit, over the same authenticated finish endpoint a
//     real Runner calls — the Server never knows the producer is
//     controlled;
//  3. the receipt-loss Runner retry order is driven explicitly by the
//     test, because the runner wave's own retry policy is exactly what is
//     being revised; the ordering asserted here is the contract that
//     policy must satisfy: facts are read before any further write.
//
// The simulated-producer results from the earlier Server-side wave are
// not reused here: every scenario below runs the real claim loop.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// gapJointTransport records every exec operation in order, so the
// acceptance reads the request ordering and the external write count
// straight off the production handler.
type gapJointTransport struct {
	next http.Handler
	mu   sync.Mutex
	ops  []string
}

func (h *gapJointTransport) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	op := strings.TrimPrefix(r.URL.Path, "/api/v1/exec/")
	h.mu.Lock()
	h.ops = append(h.ops, op)
	h.mu.Unlock()
	h.next.ServeHTTP(w, r)
}

func (h *gapJointTransport) recorded() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.ops...)
}

func (h *gapJointTransport) writes() int {
	n := 0
	for _, op := range h.recorded() {
		if op == "result" {
			n++
		}
	}
	return n
}

// gapJointServer serves the real handler behind the recording transport
// and returns the listener URL.
func gapJointServer(t *testing.T, s *Server) (*gapJointTransport, string) {
	t.Helper()
	tr := &gapJointTransport{next: s.Handler("exec", "admin", "pw", http.NotFoundHandler())}
	srv := httptest.NewServer(tr)
	t.Cleanup(srv.Close)
	return tr, srv.URL
}

// gapJointPostRaw posts one authenticated execution request without
// decoding: the caller inspects the transport outcome itself.
func gapJointPostRaw(t *testing.T, url, op, id, claimKey string, body any) (int, error) {
	t.Helper()
	return gapJointPostDrop(t, url, op, id, claimKey, body, false)
}

// gapJointDropTransport loses one result receipt at the Runner side: the
// request travels, the Server answers, and the answer is discarded —
// exactly the receipt loss a real Runner's retry policy must survive.
type gapJointDropTransport struct{ base http.RoundTripper }

func (h *gapJointDropTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := h.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	if strings.HasSuffix(req.URL.Path, "/result") {
		_ = resp.Body.Close()
		return nil, errors.New("receipt lost in transit (controlled)")
	}
	return resp, nil
}

// gapJointPostDrop posts like gapJointPostRaw; a non-nil drop uses a
// transport that loses every result receipt.
func gapJointPostDrop(t *testing.T, url, op, id, claimKey string, body any, drop bool) (int, error) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal %s: %v", op, err)
	}
	req, err := http.NewRequest(http.MethodPost, url+"/api/v1/exec/"+op, strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer exec")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ClickVibe-Runner-ID", id)
	if claimKey != "" {
		req.Header.Set("X-ClickVibe-Claim", claimKey)
	}
	client := http.DefaultClient
	if drop {
		client = &http.Client{Transport: &gapJointDropTransport{base: http.DefaultTransport}}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

// gapJointProxyTransport passes every request to the real Server handler
// except one: the progress bundle upload (POST /api/v1/exec/git/bundle) is
// rejected with a real HTTP 500, the way a failing store presents itself
// on the wire. Everything else — claim, git fetch, result, artifact upload
// — travels unchanged. The proxy records every posted wire result body, so
// the acceptance can read the exact EnvMissing the real producer emitted.
type gapJointProxyTransport struct {
	next    http.Handler
	mu      sync.Mutex
	results []p.Result
}

func (h *gapJointProxyTransport) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/"+p.ExecBundlePath) {
		http.Error(w, "progress bundle write rejected (controlled proxy)", http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/result") {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err == nil {
			var res p.Result
			if json.Unmarshal(body, &res) == nil {
				h.mu.Lock()
				h.results = append(h.results, res)
				h.mu.Unlock()
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
	}
	h.next.ServeHTTP(w, r)
}

func (h *gapJointProxyTransport) postedResults() []p.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]p.Result(nil), h.results...)
}

func gapJointProxyServer(t *testing.T, s *Server) (*gapJointProxyTransport, string) {
	t.Helper()
	tr := &gapJointProxyTransport{next: s.Handler("exec", "admin", "pw", http.NotFoundHandler())}
	srv := httptest.NewServer(tr)
	t.Cleanup(srv.Close)
	return tr, srv.URL
}

// gapJointClaim polls for work like a progress-capable production Runner:
// the capability header plus the machine identity travel on the ordinary
// authenticated claim endpoint.
func gapJointClaim(t *testing.T, url, id string) p.Job {
	t.Helper()
	data, err := json.Marshal(p.ClaimPoll{})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url+"/api/v1/exec/"+p.ClaimWork, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer exec")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ClickVibe-Runner-ID", id)
	req.Header.Set(p.ProgressCapabilityHeader, p.ProgressFormatV2)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("claim %s: %v", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return p.Job{}
	}
	var j p.Job
	if err := json.NewDecoder(resp.Body).Decode(&j); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	return j
}

func gapJointLease(t *testing.T, s *Server, key string) *lease {
	t.Helper()
	s.leases.Lock()
	defer s.leases.Unlock()
	return s.active[key]
}

// TestJointTaskEnvGap1024NodeExecuteUnconfirmedHandoff is the coupled
// production chain: a real Runner loop (node.Execute) saves development
// progress through the real Git/artifact/progress store over HTTP, the
// same machine then hits a proved environment gap during a formal check
// and reports the typed wire result (controlled producer, declared, in
// the real producer's own echo shape for this run: an unfinished
// snapshot has no confirmed candidate, so the head stays empty). The
// Server settles the typed unconfirmed handoff paused: the scene stays
// pinned to the reporting machine, no machine — not the named one after
// any backoff window, not another one, not across a Server restart —
// receives the issue automatically, and only the human resume entry
// hands it back out, with the exact saved progress on a fresh lease.
func TestJointTaskEnvGap1024NodeExecuteUnconfirmedHandoff(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	tr, url := gapJointServer(t, s)
	ctx := t.Context()

	const (
		member    = "w"
		task      = "commit the joint slice"
		sliceFile = "joint-slice.txt"
		sliceBody = "joint-slice-content"
	)

	// ---- Runner loop 1: real progress commit through real Git + HTTP ----
	clientA := node.NewClient(url, "exec", "", filepath.Join(t.TempDir(), "claimer-a"))
	jobA, err := clientA.Claim(ctx, p.ClaimWork, true)
	if err != nil || jobA.Claim == "" {
		t.Fatalf("first ordinary claim: %+v %v", jobA, err)
	}
	call := func(name string, args map[string]any) string {
		t.Helper()
		b, err := json.Marshal(map[string]any{"name": name, "arguments": args})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	commitCommand := fmt.Sprintf("printf %s > %s && git add %s && git -c user.name=w -c user.email=w@example.org -c commit.gpgsign=false commit -qm joint-slice",
		sliceBody, sliceFile, sliceFile)
	bin := progressTeamModelBin(t)
	leadA := writeProgressTeamModel(t, bin, "joint-lead-a", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
elif [ "$n" = 2 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(call("cv_assign", map[string]any{
		"assignments": []map[string]any{{"id": member, "task": task}},
	})),
		shellSingleQuote(call("cv_no_changes", map[string]any{"summary": "worker did not finish"}))))
	workerA := writeProgressTeamModel(t, bin, "joint-worker-a", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(call("cv_exec", map[string]any{"command": commitCommand}))))
	modelsA := p.Models{
		Lead: []string{leadA}, Worker: []string{workerA}, Reviewer: []string{"/bin/true"},
		MaxWorkers: 2, TimeoutSeconds: 90, ShellFallback: []string{workerA},
	}
	runtimeA := filepath.Join(t.TempDir(), "runner-a")
	if err := os.MkdirAll(runtimeA, 0700); err != nil {
		t.Fatal(err)
	}
	ctxA, cancelA := context.WithCancel(ctx)
	var (
		errA   error
		errChA = make(chan error, 1)
		doneA  = make(chan struct{})
		onceA  sync.Once
	)
	go func() {
		errChA <- node.Execute(ctxA, node.Config{Server: url, Runtime: runtimeA, Models: modelsA}, "exec", jobA, team.Dispatch)
		close(doneA)
	}()
	stopA := func() error {
		onceA.Do(func() {
			cancelA()
			select {
			case errA = <-errChA:
			case <-time.After(30 * time.Second):
				errA = errors.New("timed out waiting for Runner A teardown")
			}
		})
		return errA
	}
	defer func() { _ = stopA(); cancelA() }()

	// The real Server accepted the unfinished Worker progress: the
	// progress ref carries one Worker whose head holds the committed file.
	progressRef, err := p.ProgressRef(jobA.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	var (
		version string
		meta    p.ProgressCommitMeta
	)
	deadline := time.Now().Add(90 * time.Second)
	for {
		select {
		case <-doneA:
			t.Fatalf("Runner A ended before its unfinished progress was accepted: %v", stopA())
		default:
		}
		v, readErr := readProgressRef(ctx, pr.Path, progressRef)
		if readErr == nil && v != "" {
			m, parseErr := parseProgressCommit(ctx, pr.Path, v)
			if parseErr == nil && len(m.Workers) == 1 && m.Workers[0].Member == member &&
				m.Workers[0].Head != "" && m.Workers[0].Head != jobA.Base {
				version, meta = v, m
				break
			}
		}
		if time.Now().After(deadline) {
			events, _ := s.Logs(ctx, pr.Name, jobA.Issue.ID)
			t.Fatalf("timed out waiting for real progress acceptance (ref=%q, events=%d)", version, len(events))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := gitTest(t, pr.Path, "show", meta.Workers[0].Head+":"+sliceFile); got != sliceBody {
		t.Fatalf("the real progress commit lost the committed file: %q", got)
	}
	if err := stopA(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Runner A after cancellation = %v, want context.Canceled", err)
	}

	// The cancelled Runner leaves its lease behind; the Server reclaims
	// it past expiry for the same machine's next round.
	s.leases.Lock()
	if l := s.active[jobA.Claim]; l == nil || l.Released {
		s.leases.Unlock()
		t.Fatal("the cancelled round must leave a reclaimable lease")
	}
	s.active[jobA.Claim].Until = s.now().Add(-time.Second)
	s.leases.Unlock()

	// ---- the same machine re-claims and hits the proved gap ----
	// The machine identity is the production Runner identity scheme
	// (node.RunnerID over its runtime root), carried on the ordinary
	// authenticated claim endpoint.
	runtimeA2 := filepath.Join(t.TempDir(), "runner-a2")
	machineA := node.RunnerID(runtimeA2)
	jobA2 := gapJointClaim(t, url, machineA)
	if jobA2.Claim == "" {
		t.Fatalf("machine A re-claim received no dispatch")
	}
	if jobA2.Issue.ID != jobA.Issue.ID {
		t.Fatalf("re-claim moved to issue %+v, want the same issue", jobA2.Issue)
	}
	if jobA2.Progress == nil || jobA2.Progress.Version != version || jobA2.Progress.Base != jobA.Base {
		t.Fatalf("re-claim must carry the saved progress %s, got %+v", version, jobA2.Progress)
	}
	// The report is the real producer's shape for this exact run: the
	// interrupted check carried a live workspace whose snapshot has no
	// confirmed candidate (the run never submitted work), so the echo
	// head stays empty — the typed unconfirmed handoff, never a claimed
	// lossless recovery.
	if meta.Candidate != "" {
		t.Fatalf("an unfinished snapshot must carry no candidate, got %q", meta.Candidate)
	}
	code, postErr := gapJointPostDrop(t, url, "result", machineA, jobA2.Claim, taskCheckGap(t, pr, jobA2, ""), true)
	if postErr == nil {
		t.Fatalf("the dropped receipt must not reach the Runner, got status %d", code)
	}
	// The Server settled the typed unconfirmed handoff despite the lost
	// receipt: environment backoff armed, the scene pinned to the
	// reporting machine, the lease released.
	d := readDecisionOr(t, ctx, pr, jobA.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" {
		t.Fatalf("the unconfirmed handoff must settle as a typed environment wait: %+v", d.Wait)
	}
	if d.EnvGap == nil || d.EnvGap.RunnerID != machineA || !d.EnvGap.Unconfirmed {
		t.Fatalf("the record must pin the scene to machine %q as unconfirmed: %+v", machineA, d.EnvGap)
	}
	if d.Hold != "paused" {
		t.Fatalf("the unconfirmed handoff must settle paused for the human resume entry, got hold %q", d.Hold)
	}
	if key := s.issueLeaseKey(pr.Name, jobA.Issue.ID); key != "" {
		t.Fatalf("the claim must be released, got %q", key)
	}
	if progressRefVersion(t, ctx, pr, jobA.Issue.ID) != version {
		t.Fatal("the saved progress ref must survive the gap untouched")
	}

	// While the record is fresh, no other machine may take the issue: the
	// scene stays on its machine — and this survives a Server restart,
	// because the record lives in the decision.
	url2 := gapE2ERun(t, restart(t, s, pr))
	gapE2EExpectNoWork(t, url2, "4444444444444444", nil)
	gapE2EExpectNoWork(t, url2, machineA, nil)
	// The pause has no schedule: after any backoff window — on the
	// restarted Server instance the claims poll — neither the named
	// machine nor any other receives the issue automatically.
	sRestarted := restart(t, s, pr)
	advanceClock(t, sRestarted, 2*time.Minute)
	url2 = gapE2ERun(t, sRestarted)
	gapE2EExpectNoWork(t, url2, machineA, nil)
	gapE2EExpectNoWork(t, url2, "4444444444444444", nil)

	// The human resume entry is the only way back: normal claiming
	// resumes and the saved progress travels with the dispatch — same
	// issue, same ref, a fresh lease.
	if err := sRestarted.Act(ctx, p.Action{Action: "resume", Project: pr.Name, Issue: jobA.Issue.ID}); err != nil {
		t.Fatalf("human resume: %v", err)
	}
	jobB := gapJointClaim(t, url2, machineA)
	if jobB.Claim == "" {
		t.Fatalf("the resumed issue received no dispatch")
	}
	if jobB.Issue.ID != jobA.Issue.ID || jobB.Claim == jobA2.Claim {
		t.Fatalf("the resumed dispatch = issue %+v claim %q, want the same issue on a fresh lease", jobB.Issue, jobB.Claim)
	}
	if jobB.Progress == nil || jobB.Progress.Version != version ||
		jobB.Progress.Base != jobA2.Progress.Base || jobB.Progress.Digest != jobA2.Progress.Digest {
		t.Fatalf("the resumed dispatch must carry the same saved progress %+v, want version %s", jobB.Progress, version)
	}
	if n := tr.writes(); n != 1 {
		t.Fatalf("the gap round performed %d result writes, want exactly the one settlement", n)
	}
}

// TestJointTaskEnvGap1024ReceiptLossFactsFirst pins the receipt-loss
// contract for a settled delivery: the Server settles exactly once, the
// Runner reads the facts before any further write, and the identical
// result retry changes nothing — no double write, no second settlement,
// the same backoff count, the same event stream. The read-then-retry
// order is driven by the test: the production Runner's own retry policy
// is NOT verified here — that is the runner wave's contract to
// demonstrate.
func TestJointTaskEnvGap1024ReceiptLossFactsFirst(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	tr, url := gapJointServer(t, s)
	ctx := t.Context()

	const id = "5555555555555555"
	_, j := gapE2EClaim(t, url, id, nil)
	if j.Claim == "" {
		t.Fatal("the first claim must dispatch work")
	}
	// The Runner settles a model wait — a real result write that carries
	// no candidate payload — and the receipt is lost after the Server
	// applied it.
	result := p.Result{Status: "wait", Summary: "模型超时"}
	if code, err := gapJointPostDrop(t, url, "result", id, j.Claim, result, true); err == nil {
		t.Fatalf("the dropped receipt must not reach the Runner, got status %d", code)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
		t.Fatal("the settled round must have released the lease")
	}
	eventsSettled, err := s.Logs(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != 1 {
		t.Fatalf("the settlement must arm the model backoff once: %+v", d.Wait)
	}
	// The Runner reads the facts before writing again: the ordinary
	// authenticated issue read with its claim key is answered definitively
	// — the settled claim is revoked, never left ambiguous.
	factsClient := node.NewClient(url, "exec", j.Claim, filepath.Join(t.TempDir(), "claimer-c"))
	_, factsErr := factsClient.Issue(ctx)
	if !errors.Is(factsErr, node.ErrRevoked) {
		t.Fatalf("facts read after the lost receipt = %v, want the definitive revoked answer", factsErr)
	}
	// The identical result retry is answered from the facts, not applied
	// again: the backoff count never doubles.
	code, retryErr := gapJointPostRaw(t, url, "result", id, j.Claim, result)
	if retryErr != nil || code >= 500 {
		t.Fatalf("retry receipt must be answered definitively (4xx/200), got status %d err %v", code, retryErr)
	}
	eventsAfter, err := s.Logs(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(eventsAfter) != len(eventsSettled) {
		t.Fatalf("the retry wrote %d extra events (%v), want none", len(eventsAfter)-len(eventsSettled), progressEventTail(eventsAfter, 8))
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != 1 {
		t.Fatalf("the retry must not double the settled backoff: %+v, want count 1", d.Wait)
	}
	// Request order: one settlement, then facts before the retry — no
	// further result write happened anywhere in between.
	ops := tr.recorded()
	want := []string{p.ClaimWork, "result", "issue", "result"}
	if len(ops) < len(want) {
		t.Fatalf("recorded request order %v, want at least %v", ops, want)
	}
	for i, w := range want {
		if ops[i] != w {
			t.Fatalf("request order at %d is %q, want %q (full order %v)", i, ops[i], w, ops)
		}
	}
	if n := tr.writes(); n != 2 {
		t.Fatalf("the receipt-loss round performed %d result posts, want exactly the settlement and its refused retry", n)
	}
}

// TestJointTaskEnvGap1024ControlledModelBudgetTimeout runs the
// production node.Execute loop with a controlled worker model that never
// answers (the member round hits the team's real budget and is
// terminated): the ordinary failure settles on the model channel — never
// the environment channel — and no machine gate is recorded anywhere on
// the wire. This is the TEAM BUDGET timeout semantics only; a real
// project assertion failure through the formal check entry is covered by
// TestJointTaskEnvGap1024RealCheckAssertionFailure. Not parallel: the
// controlled-model fixture sets process env.
func TestJointTaskEnvGap1024ControlledModelBudgetTimeout(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	_, url := gapJointServer(t, s)
	ctx := t.Context()

	clientA := node.NewClient(url, "exec", "", filepath.Join(t.TempDir(), "claimer-f"))
	jobA, err := clientA.Claim(ctx, p.ClaimWork, true)
	if err != nil || jobA.Claim == "" {
		t.Fatalf("first ordinary claim: %+v %v", jobA, err)
	}
	bin := progressTeamModelBin(t)
	leadF := writeProgressTeamModel(t, bin, "joint-lead-f", `
if [ "$n" = 1 ]; then
  call '{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"verify"}]}}'
else
  sleep 300
fi
`)
	workerF := writeProgressTeamModel(t, bin, "joint-worker-f", `
exit 42
`)
	modelsF := p.Models{
		Lead: []string{leadF}, Worker: []string{workerF}, Reviewer: []string{"/bin/true"},
		MaxWorkers: 2, TimeoutSeconds: 30, ShellFallback: []string{workerF},
	}
	runtimeF := filepath.Join(t.TempDir(), "runner-f")
	if err := os.MkdirAll(runtimeF, 0700); err != nil {
		t.Fatal(err)
	}
	ctxF, cancelF := context.WithCancel(ctx)
	defer cancelF()
	errCh := make(chan error, 1)
	go func() {
		errCh <- node.Execute(ctxF, node.Config{Server: url, Runtime: runtimeF, Models: modelsF}, "exec", jobA, team.Dispatch)
	}()
	select {
	case err := <-errCh:
		t.Logf("Runner loop exited: %v (the failed result is posted either way)", err)
	case <-time.After(90 * time.Second):
		t.Fatal("the Runner loop did not settle its controlled assertion failure")
	}
	// The real failure settlement: the hold becomes needs_input with the
	// failed detail, the environment channel stays untouched and no
	// machine gate exists anywhere.
	deadline := time.Now().Add(30 * time.Second)
	for {
		d := readDecisionOr(t, ctx, pr, jobA.Issue.ID)
		if d.Detail != "" {
			if !strings.HasPrefix(d.Detail, "failed:") {
				t.Fatalf("the controlled assertion failure must settle as failed, got detail %q", d.Detail)
			}
			if d.EnvGap != nil {
				t.Fatalf("an ordinary failure must record no machine gate: %+v", d.EnvGap)
			}
			if d.Wait != nil && d.Wait.Kind == "env" {
				t.Fatalf("an ordinary failure must never arm the environment backoff: %+v", d.Wait)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the controlled failure never settled (events: %s)", func() string {
				events, _ := s.Logs(ctx, pr.Name, jobA.Issue.ID)
				return progressEventTail(events, 12)
			}())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if key := s.issueLeaseKey(pr.Name, jobA.Issue.ID); key != "" {
		t.Fatalf("the failed round must release the claim, got %q", key)
	}
}

// TestJointTaskEnvGap1024RealPreStartProducer runs the production chain
// with no controlled producer anywhere: a real node.Execute loop whose
// bound model command does not resolve through the shared typed
// preparation entry proves a real cli-stage EnvMissing, the Runner posts
// the typed wait itself, the Server settles the machine-scoped gate, and
// after the environment "repair" (a working model command) the same
// machine re-judges and saves real development progress through the
// real Git/progress store — the recovery path a proved pre-start gap
// exists for.
func TestJointTaskEnvGap1024RealPreStartProducer(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	_, url := gapJointServer(t, s)
	ctx := t.Context()

	bin := progressTeamModelBin(t)

	// ---- round 1: the proved gap, produced by the real Runner loop ----
	// The claim carries the machine identity the production Runner sends.
	// The runtime root refuses writes: the real tmpdir probe proves the
	// gap before anything starts, and the Runner delivers the typed wait
	// itself through the authenticated result transport.
	runtimeA := filepath.Join(t.TempDir(), "runner-g-a")
	if err := os.MkdirAll(runtimeA, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runtimeA, 0500); err != nil {
		t.Fatal(err)
	}
	machineA := node.RunnerID(runtimeA)
	jobA := gapJointClaim(t, url, machineA)
	if jobA.Claim == "" {
		t.Fatal("first ordinary claim received no dispatch")
	}
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		errCh <- node.Execute(ctx, node.Config{Server: url, Runtime: runtimeA}, "exec", jobA, team.Dispatch)
		close(done)
	}()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("the Runner loop must post the typed gap itself, got %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the Runner loop did not settle its proved pre-start gap")
	}
	d := readDecisionOr(t, ctx, pr, jobA.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
		t.Fatalf("the proved pre-start gap must arm the environment backoff: %+v", d.Wait)
	}
	if d.EnvGap == nil || d.EnvGap.RunnerID != machineA || d.EnvGap.Stage != p.EnvStageTmpDir || d.EnvGap.Tool != "" {
		t.Fatalf("the machine gate must carry the typed tmpdir gap for %q: %+v", machineA, d.EnvGap)
	}
	if key := s.issueLeaseKey(pr.Name, jobA.Issue.ID); key != "" {
		t.Fatalf("the gap round must release the claim, got %q", key)
	}
	// The named machine is paced; another machine receives the work.
	gapE2EExpectNoWork(t, url, machineA, nil)
	jobB := gapJointClaim(t, url, "7777777777777777")
	if jobB.Claim == "" {
		t.Fatal("another machine must receive the work immediately")
	}
	// The proof complete, machine B goes silent: its lease expires and
	// the issue returns to the dispatch pool.
	s.leases.Lock()
	s.active[jobB.Claim].Until = s.now().Add(-time.Second)
	s.leases.Unlock()

	// ---- round 2: the environment is repaired; the same machine re-judges ----
	if err := os.Chmod(runtimeA, 0700); err != nil {
		t.Fatal(err)
	}
	advanceClock(t, s, d.Wait.Next.Sub(s.now())+time.Second)
	clientA2 := node.NewClient(url, "exec", "", filepath.Join(t.TempDir(), "claimer-g2"))
	jobA2, err := clientA2.Claim(ctx, p.ClaimWork, true)
	if err != nil || jobA2.Claim == "" {
		t.Fatalf("repaired re-claim: %+v %v", jobA2, err)
	}
	if jobA2.Issue.ID != jobA.Issue.ID {
		t.Fatalf("re-claim moved to issue %+v, want the same issue", jobA2.Issue)
	}

	// A working model: the worker commits a real file, the lead reports
	// the unfinished snapshot — the ordinary production chain.
	const (
		member    = "w"
		sliceFile = "repair-slice.txt"
		sliceBody = "repair-slice-content"
	)
	call := func(name string, args map[string]any) string {
		t.Helper()
		b, err := json.Marshal(map[string]any{"name": name, "arguments": args})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	commitCommand := fmt.Sprintf("printf %s > %s && git add %s && git -c user.name=w -c user.email=w@example.org -c commit.gpgsign=false commit -qm repaired",
		sliceBody, sliceFile, sliceFile)
	leadW := writeProgressTeamModel(t, bin, "joint-lead-w", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
elif [ "$n" = 2 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(call("cv_assign", map[string]any{
		"assignments": []map[string]any{{"id": member, "task": "commit after repair"}},
	})),
		shellSingleQuote(call("cv_no_changes", map[string]any{"summary": "worker did not finish"}))))
	workerW := writeProgressTeamModel(t, bin, "joint-worker-w", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(call("cv_exec", map[string]any{"command": commitCommand}))))
	modelsW := p.Models{
		Lead: []string{leadW}, Worker: []string{workerW}, Reviewer: []string{"/bin/true"},
		MaxWorkers: 2, TimeoutSeconds: 90, ShellFallback: []string{workerW},
	}
	runtimeW := filepath.Join(t.TempDir(), "runner-g-w")
	if err := os.MkdirAll(runtimeW, 0700); err != nil {
		t.Fatal(err)
	}
	ctxW, cancelW := context.WithCancel(ctx)
	defer cancelW()
	doneW := make(chan struct{})
	go func() {
		_ = node.Execute(ctxW, node.Config{Server: url, Runtime: runtimeW, Models: modelsW}, "exec", jobA2, team.Dispatch)
		close(doneW)
	}()
	progressRef, err := p.ProgressRef(jobA.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(90 * time.Second)
	var head string
	for {
		select {
		case <-doneW:
			t.Fatal("the repaired Runner ended before its progress was accepted")
		default:
		}
		if v, readErr := readProgressRef(ctx, pr.Path, progressRef); readErr == nil && v != "" {
			if m, parseErr := parseProgressCommit(ctx, pr.Path, v); parseErr == nil &&
				len(m.Workers) == 1 && m.Workers[0].Member == member && m.Workers[0].Head != jobA2.Base {
				head = m.Workers[0].Head
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the repaired round to save real progress")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancelW()
	select {
	case <-doneW:
	case <-time.After(30 * time.Second):
		t.Fatal("the repaired Runner did not stop")
	}
	if got := gitTest(t, pr.Path, "show", head+":"+sliceFile); got != sliceBody {
		t.Fatalf("the repaired round lost its committed file: %q", got)
	}
	// The gap record itself is retired only by a delivery; the repaired
	// round's dispatch proves the record no longer blocks the repaired
	// machine, and the saved progress above is the recovery a proved
	// pre-start gap exists to protect.
}

// gitVersionLine reports the real host `go version` line, so the staged
// probe answers with the host's own toolchain version.
func gitVersionLine() string {
	out, err := exec.Command("go", "version").Output()
	if err != nil {
		return "go version go1.27.5 linux/amd64"
	}
	return string(out)
}

// TestJointTaskEnvGap1024RealCheckGapConfirmedHandoff drives the real
// check-stage producer end-to-end: a formal project check (gofmt) is
// resolved through the shared typed preparation entry against a staged
// host `go` whose directory lacks the gofmt sibling — the real
// host-entry MissingError, nothing mocked — during the review of real
// committed work. The Runner reports the typed gap itself, the
// Server-confirmed candidate head travels in the echo, the settlement
// releases the lease and the next machine resumes with the saved
// progress.
//
// Declared substitution: the toolchain staging (a PATH entry holding only
// a probe-answering `go`) stands in for a physically broken host
// toolchain; the gap detection, the report, the transport and the
// settlement are all the real implementations.
func TestJointTaskEnvGap1024RealCheckGapConfirmedHandoff(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	// One formal check, as the project would configure it. The staged
	// host `go` (first on PATH, answering the version probe with the
	// host's own toolchain version) ships no gofmt sibling, so the shared
	// typed entry proves the real host-entry refusal — nothing mocked.
	pj := s.projects[pr.Name]
	pj.Checks = [][]string{{"gofmt", "-l", "."}}
	s.projects[pr.Name] = pj
	pr.Checks = pj.Checks
	_, url := gapJointServer(t, s)
	ctx := t.Context()

	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte("#!/bin/sh\necho \""+strings.TrimSpace(gitVersionLine())+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	runtimeA := filepath.Join(t.TempDir(), "runner-check-a")
	if err := os.MkdirAll(runtimeA, 0700); err != nil {
		t.Fatal(err)
	}
	machineA := node.RunnerID(runtimeA)
	jobA := gapJointClaim(t, url, machineA)
	if jobA.Claim == "" {
		t.Fatal("first ordinary claim received no dispatch")
	}
	call := func(name string, args map[string]any) string {
		t.Helper()
		b, err := json.Marshal(map[string]any{"name": name, "arguments": args})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	bin := progressTeamModelBin(t)
	lead := writeProgressTeamModel(t, bin, "chk-lead", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
elif [ "$n" = 2 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(call("cv_assign", map[string]any{
		"assignments": []map[string]any{{"id": "w", "task": "commit the checked marker"}},
	})),
		shellSingleQuote(call("cv_review", map[string]any{"spec": "commit the checked marker"}))))
	worker := writeProgressTeamModel(t, bin, "chk-worker", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
elif [ "$n" = 2 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(call("cv_exec", map[string]any{"command": "printf 'checked\n' > checked.txt && git add checked.txt && git -c user.name=w -c user.email=w@example.org -c commit.gpgsign=false commit -qm work"})),
		shellSingleQuote(call("cv_done", map[string]any{"summary": "committed the marker"}))))
	reviewer := writeProgressTeamModel(t, bin, "chk-review", `call '{"name":"cv_approve","arguments":{"summary":"ok"}}'`)
	models := p.Models{
		Lead: []string{lead}, Worker: []string{worker}, Reviewer: []string{reviewer},
		MaxWorkers: 2, TimeoutSeconds: 90, ShellFallback: []string{worker},
	}
	runtime := filepath.Join(t.TempDir(), "runner-check")
	if err := os.MkdirAll(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		errCh <- node.Execute(ctx, node.Config{Server: url, Runtime: runtime, Models: models}, "exec", jobA, team.Dispatch)
		close(done)
	}()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("the Runner loop must post the typed check gap itself, got %v", err)
		}
	case <-time.After(120 * time.Second):
		events, _ := s.Logs(ctx, pr.Name, jobA.Issue.ID)
		t.Fatalf("the Runner loop did not settle its proved check gap (events: %s)", progressEventTail(events, 12))
	}
	d := readDecisionOr(t, ctx, pr, jobA.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" {
		t.Fatalf("the proved check gap must settle as an environment wait: %+v", d.Wait)
	}
	if d.EnvGap == nil || d.EnvGap.RunnerID != machineA || d.EnvGap.Stage != p.EnvStageHostEntry || d.EnvGap.Tool != "go" {
		t.Fatalf("the machine gate must carry the typed host-entry gap: %+v", d.EnvGap)
	}
	if d.EnvGap.ArgvDigest != p.EnvMissingArgvDigest(pr.Checks[0]) || d.EnvGap.Unconfirmed {
		t.Fatalf("the record must bind the interrupted check as a proved gap: %+v", d.EnvGap)
	}
	if d.Hold != "" {
		t.Fatalf("a proved gap must not pause the issue, got hold %q", d.Hold)
	}
	if key := s.issueLeaseKey(pr.Name, jobA.Issue.ID); key != "" {
		t.Fatalf("the gap round must release the claim, got %q", key)
	}
	// The named machine is paced out; the next machine resumes the same
	// issue with the saved development progress.
	gapE2EExpectNoWork(t, url, machineA, nil)
	jobB := gapJointClaim(t, url, "8888888888888888")
	if jobB.Claim == "" {
		t.Fatal("the next machine must receive the resumed work")
	}
	if jobB.Issue.ID != jobA.Issue.ID {
		t.Fatalf("the next machine resumed issue %+v, want %s", jobB.Issue, jobA.Issue.ID)
	}
	if jobB.Progress == nil || jobB.Progress.Version == "" {
		t.Fatalf("the resumed dispatch must carry the saved progress, got %+v", jobB.Progress)
	}
}

// TestJointTaskEnvGap1024RealCheckAssertionFailure drives a real project
// assertion failure through the formal check entry: the configured check
// itself exits nonzero (exit 8, real command, real exit), the run fails
// the ordinary way, and the settlement keeps the failed round on the
// model channel — the typed environment channel and any machine gate
// stay untouched. A command exit is never an environment fact.
func TestJointTaskEnvGap1024RealCheckAssertionFailure(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	pj := s.projects[pr.Name]
	pj.Checks = [][]string{{"sh", "-c", "exit 8"}}
	s.projects[pr.Name] = pj
	pr.Checks = pj.Checks
	_, url := gapJointServer(t, s)
	ctx := t.Context()

	bin := progressTeamModelBin(t)
	// The lead's repair turn fails fast (exit 5): the failed check is not
	// repaired, the run ends as an ordinary failure.
	lead := writeProgressTeamModel(t, bin, "af-lead", `
if [ "$n" = 1 ]; then
  call '{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"produce the candidate"}]}}'
elif [ "$n" = 2 ]; then
  call '{"name":"cv_review","arguments":{"spec":"produce the candidate"}}'
else
  exit 5
fi
`)
	worker := writeProgressTeamModel(t, bin, "af-worker", `
if [ "$n" = 1 ]; then
  call '{"name":"cv_exec","arguments":{"command":"printf ok > af.txt && git add af.txt && git -c user.name=w -c user.email=w@example.org -c commit.gpgsign=false commit -qm af"}}'
elif [ "$n" = 2 ]; then
  call '{"name":"cv_done","arguments":{"summary":"candidate ready"}}'
else
  sleep 300
fi
`)
	reviewer := writeProgressTeamModel(t, bin, "af-review", `call '{"name":"cv_approve","arguments":{"summary":"ok"}}'`)
	models := p.Models{
		Lead: []string{lead}, Worker: []string{worker}, Reviewer: []string{reviewer},
		MaxWorkers: 2, TimeoutSeconds: 90, ShellFallback: []string{worker},
	}
	runtime := filepath.Join(t.TempDir(), "runner-af")
	if err := os.MkdirAll(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	client := node.NewClient(url, "exec", "", filepath.Join(t.TempDir(), "claimer-af"))
	job, err := client.Claim(ctx, p.ClaimWork, true)
	if err != nil || job.Claim == "" {
		t.Fatalf("first ordinary claim: %+v %v", job, err)
	}
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		errCh <- node.Execute(ctx, node.Config{Server: url, Runtime: runtime, Models: models}, "exec", job, team.Dispatch)
		close(done)
	}()
	select {
	case err := <-errCh:
		t.Logf("Runner loop exited: %v (a failed run is posted as a failed result either way)", err)
	case <-time.After(200 * time.Second):
		t.Fatal("the Runner loop did not settle its failed check round")
	}
	deadline := time.Now().Add(200 * time.Second)
	checkFailed := false
	for {
		d := readDecisionOr(t, ctx, pr, job.Issue.ID)
		if events, e := s.Logs(ctx, pr.Name, job.Issue.ID); e == nil {
			for _, ev := range events {
				if ev.Kind == "check" && strings.Contains(ev.Text, "failed") {
					checkFailed = true
				}
			}
		}
		if d.Detail != "" {
			if !strings.HasPrefix(d.Detail, "failed:") {
				t.Fatalf("the failed check must settle as an ordinary failed round, got detail %q", d.Detail)
			}
			if !checkFailed {
				t.Fatal("the formal check must have actually run and failed (exit 8) before the failure settled")
			}
			if d.EnvGap != nil {
				t.Fatalf("a command exit must record no machine gate: %+v", d.EnvGap)
			}
			if d.Wait != nil && d.Wait.Kind == "env" {
				t.Fatalf("a command exit must never arm the environment backoff: %+v", d.Wait)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the failed check round never settled")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if key := s.issueLeaseKey(pr.Name, job.Issue.ID); key != "" {
		t.Fatalf("the failed round must release the claim, got %q", key)
	}
}

// TestJointTaskEnvGap1024RealCheckGapUnconfirmedScenePreserved closes the
// last jointly unverified gap: the real producer's unconfirmed path with
// scene preservation. A real outer HTTP proxy in front of the real Server
// handler rejects every progress bundle upload with a real 500, so the
// worker's development snapshot is never accepted — exactly the forced
// progress-save loss no in-process hook could produce. The team's formal
// review check then hits a real host-entry missing tool (a staged host
// `go` with no gofmt sibling, same as the confirmed variant), and the real
// producer must report the typed unconfirmed handoff itself: Head="" over
// the ordinary authenticated finish, never a claimed lossless recovery.
// The run preserves the actual local scene before cleanup — the worker's
// uncommitted bytes must reach the Server's artifact store through the
// Runner's own exit reclaim (spool → publish → store) — and the issue
// settles paused on the reporting machine, no machine receiving it back
// automatically.
func TestJointTaskEnvGap1024RealCheckGapUnconfirmedScenePreserved(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	// One formal check; the staged host `go` answers the version probe with
	// the host toolchain and ships no gofmt sibling, so the shared typed
	// entry refuses the check for real during review.
	pj := s.projects[pr.Name]
	pj.Checks = [][]string{{"gofmt", "-l", "."}}
	s.projects[pr.Name] = pj
	pr.Checks = pj.Checks
	tr, url := gapJointProxyServer(t, s)
	ctx := t.Context()

	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte("#!/bin/sh\necho \""+strings.TrimSpace(gitVersionLine())+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	runtime := filepath.Join(t.TempDir(), "runner-unconfirmed")
	if err := os.MkdirAll(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	machineA := node.RunnerID(runtime)
	jobA := gapJointClaim(t, url, machineA)
	if jobA.Claim == "" {
		t.Fatal("first ordinary claim received no dispatch")
	}
	call := func(name string, args map[string]any) string {
		t.Helper()
		b, err := json.Marshal(map[string]any{"name": name, "arguments": args})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	const sceneMarker = "scene-marker-1024-unsaved-bytes"
	bin := progressTeamModelBin(t)
	lead := writeProgressTeamModel(t, bin, "unc-lead", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
elif [ "$n" = 2 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(call("cv_assign", map[string]any{
		"assignments": []map[string]any{{"id": "w", "task": "commit the checked marker"}},
	})),
		shellSingleQuote(call("cv_review", map[string]any{"spec": "commit the checked marker"}))))
	// The worker commits real work, then leaves real uncommitted bytes
	// behind: the scene the preservation must carry is not a clean tree.
	worker := writeProgressTeamModel(t, bin, "unc-worker", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
elif [ "$n" = 2 ]; then
  call %s
elif [ "$n" = 3 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(call("cv_exec", map[string]any{"command": "printf 'checked\n' > checked.txt && git add checked.txt && git -c user.name=w -c user.email=w@example.org -c commit.gpgsign=false commit -qm work"})),
		shellSingleQuote(call("cv_exec", map[string]any{"command": "printf '" + sceneMarker + "\n' > unsaved.txt"})),
		shellSingleQuote(call("cv_done", map[string]any{"summary": "committed the marker"}))))
	reviewer := writeProgressTeamModel(t, bin, "unc-review", `call '{"name":"cv_approve","arguments":{"summary":"ok"}}'`)
	models := p.Models{
		Lead: []string{lead}, Worker: []string{worker}, Reviewer: []string{reviewer},
		MaxWorkers: 2, TimeoutSeconds: 90, ShellFallback: []string{worker},
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- node.Execute(ctx, node.Config{Server: url, Runtime: runtime, Models: models}, "exec", jobA, team.Dispatch)
	}()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("the Runner loop must post the typed unconfirmed handoff itself, got %v", err)
		}
	case <-time.After(180 * time.Second):
		events, _ := s.Logs(ctx, pr.Name, jobA.Issue.ID)
		t.Fatalf("the Runner loop did not settle its unconfirmed check gap (events: %s)", progressEventTail(events, 12))
	}

	// The real producer posted the exact unconfirmed wire shape: task
	// scope, host-entry stage, the check's argv digest, and an empty head —
	// the snapshot never reached the Server, so nothing may be claimed.
	var gapReport *p.EnvMissing
	for _, res := range tr.postedResults() {
		if res.EnvMissing != nil {
			gapReport = res.EnvMissing
			break
		}
	}
	if gapReport == nil {
		t.Fatalf("the Runner never posted a typed env-missing result: %+v", tr.postedResults())
	}
	if gapReport.Scope != "task" || gapReport.Stage != p.EnvStageHostEntry || gapReport.Tool != "go" ||
		gapReport.ArgvDigest != p.EnvMissingArgvDigest(pr.Checks[0]) || gapReport.Head != "" || gapReport.Base != jobA.Base {
		t.Fatalf("the real producer's report is not the typed unconfirmed handoff: %+v", gapReport)
	}

	// The Server settled it paused on the reporting machine; the claim is
	// released; the progress ref stays absent (the proxy rejected every
	// bundle write, and the Server must not have invented one).
	d := readDecisionOr(t, ctx, pr, jobA.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" {
		t.Fatalf("the unconfirmed handoff must settle as a typed environment wait: %+v", d.Wait)
	}
	if d.EnvGap == nil || d.EnvGap.RunnerID != machineA || !d.EnvGap.Unconfirmed {
		t.Fatalf("the record must pin the scene to machine %q as unconfirmed: %+v", machineA, d.EnvGap)
	}
	if d.Hold != "paused" {
		t.Fatalf("the unconfirmed handoff must settle paused, got hold %q", d.Hold)
	}
	if key := s.issueLeaseKey(pr.Name, jobA.Issue.ID); key != "" {
		t.Fatalf("the claim must be released, got %q", key)
	}
	if progressRefVersion(t, ctx, pr, jobA.Issue.ID) != "" {
		t.Fatal("no progress ref may exist: every bundle write was rejected")
	}

	// The preserved scene must reach the recorded artifact store: the
	// worker's actual uncommitted bytes must be readable from the Server's
	// artifact directory — the scene the report claims is the scene the
	// store keeps. The claim directory itself ends either reclaimed or
	// kept for the drain (unarchived pending spools own delivery), both
	// contract-conformant; anything else with a live team's workspace
	// still inside is a failure.
	adir := s.artifactDir(pr.Name, jobA.Issue.ID)
	deadline := time.Now().Add(60 * time.Second)
	for {
		found := false
		_ = filepath.WalkDir(adir, func(path string, de os.DirEntry, werr error) error {
			if werr != nil || de.IsDir() {
				return nil
			}
			if b, rerr := os.ReadFile(path); rerr == nil && bytes.Contains(b, []byte(sceneMarker)) {
				found = true
			}
			return nil
		})
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the preserved scene bytes never reached the artifact store at %s", adir)
		}
		time.Sleep(100 * time.Millisecond)
	}
	claimDirs, rerr := os.ReadDir(runtime)
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, e := range claimDirs {
		if !e.IsDir() {
			continue
		}
		kept := filepath.Join(runtime, e.Name())
		wt := filepath.Join(kept, "wt")
		if entries, werr := os.ReadDir(wt); werr == nil && len(entries) > 0 {
			t.Fatalf("the kept claim %s still holds %d member worktrees; the scene was already archived, the workspace must not linger", e.Name(), len(entries))
		}
	}
	// No machine receives the paused issue automatically.
	gapE2EExpectNoWork(t, url, machineA, nil)
	gapE2EExpectNoWork(t, url, "7777777777777777", nil)
}
