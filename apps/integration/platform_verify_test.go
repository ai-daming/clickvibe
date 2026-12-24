package integration

// End-to-end cross-platform verification (#828) over a real isolated Server
// and two independent Runner processes: the original Team's Runner holds the
// claim and the uploaded progress candidate; an idle, authorized second
// Runner polls for the missing-platform request, claims it, fetches the
// pinned candidate at the exact Head through the read-only Git channel,
// executes the requested commands in an isolated attempt workspace and posts
// one receipt; the original Team then queries the evidence under its own
// claim.
//
// SIMULATION BOUNDARY (must not be read as heterogeneous-platform proof):
// both Runners execute as separate Serve processes on this one machine, so
// the "missing platform" target is this process's own runtime.GOOS/GOARCH.
// The test proves the routing, binding, isolation, receipt and staleness
// machinery end to end; it does NOT prove execution on a different real
// operating system (e.g. macOS acceptance requested from Linux). The plan9
// request is the negative half of the same boundary: no Runner ever matches
// a genuinely absent platform. The Windows command stubs are not exercised
// here; the suite runs on Unix.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

const (
	pvOriginRunnerName = "pv-origin"
	pvHelperRunnerName = "pv-helper"
	// pvWindow bounds one test's whole choreography; the Server-side request
	// deadlines inside stay far shorter (WaitSeconds per request).
	pvWindow = 160 * time.Second

	pvPostTimeout = 10 * time.Second
	pvPollEvery   = 300 * time.Millisecond
)

// pvOriginFacts is what the original Team's run hands the test: the live
// claim key, the uploaded candidate's exact head, its baseline, the
// requirement digest and the binding the Team's own client derived from the
// confirmed uploaded progress.
type pvOriginFacts struct {
	Claim   string
	Head    string
	Base    string
	Digest  string
	Binding p.PlatformVerifyBinding
}

// pvOriginScript drives the original Team's run callback: upload a progress
// candidate, bind it with the real node.Client seam, then hold the claim
// while the test drives requests and queries. Second uploads a second
// candidate head after release1 so the test can watch an older result become
// explicitly non-applicable.
type pvOriginScript struct {
	facts    chan pvOriginFacts
	release1 chan struct{}
	head2    chan string
	release2 chan struct{}
	Second   bool
}

func (s *pvOriginScript) run() node.RunTeam {
	return func(ctx context.Context, j p.Job, _ p.Models, dir string, sink p.Sink, _ ...team.RunOption) (p.Result, error) {
		head, err := makePvCandidate(ctx, j, dir, "feature.txt", "platform verify candidate v1")
		if err != nil {
			return p.Result{}, err
		}
		saver, ok := sink.(p.ProgressSaver)
		if !ok {
			return p.Result{}, errors.New("sink does not expose ProgressSaver")
		}
		meta := p.ProgressCommitMeta{Candidate: head, Base: j.Base, Digest: j.Digest, Sources: []string{head}}
		if err := saver.SaveProgress(ctx, j.LocalRepo, meta, ""); err != nil {
			return p.Result{}, err
		}
		pv, ok := sink.(team.PlatformVerifyOrigin)
		if !ok {
			return p.Result{}, errors.New("sink does not expose PlatformVerifyOrigin")
		}
		binding, err := pv.PlatformVerifyBinding(ctx, j, head, j.Base)
		if err != nil {
			return p.Result{}, err
		}
		select {
		case s.facts <- pvOriginFacts{Claim: j.Claim, Head: head, Base: j.Base, Digest: j.Digest, Binding: binding}:
		case <-ctx.Done():
			return p.Result{}, ctx.Err()
		}
		if s.Second {
			select {
			case <-s.release1:
			case <-ctx.Done():
				return p.Result{}, ctx.Err()
			}
			head2, err := makePvCandidate(ctx, j, dir, "feature.txt", "platform verify candidate v2")
			if err != nil {
				return p.Result{}, err
			}
			meta2 := p.ProgressCommitMeta{Candidate: head2, Base: j.Base, Digest: j.Digest, Sources: []string{head2}}
			if err := saver.SaveProgress(ctx, j.LocalRepo, meta2, ""); err != nil {
				return p.Result{}, err
			}
			select {
			case s.head2 <- head2:
			case <-ctx.Done():
				return p.Result{}, ctx.Err()
			}
		}
		select {
		case <-s.release2:
		case <-ctx.Done():
			return p.Result{}, ctx.Err()
		}
		return p.Result{Status: "no_changes", Summary: "platform verify scenario finished"}, nil
	}
}

// pvFixture mirrors the remoteFixture shape with a window long enough for the
// two-Runner choreography (the helper's first claim poll lands ~15s in).
type pvFixture struct {
	t       *testing.T
	ctx     context.Context
	project p.Project
	issue   p.Issue
	archive string
	desk    *server.Server
	host    p.Host
	url     string
	mu      sync.RWMutex
	handler http.Handler
}

func newPvFixture(t *testing.T) *pvFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), pvWindow)
	f := &pvFixture{t: t, ctx: ctx, project: repo(t), archive: t.TempDir()}
	f.reopen()
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.RLock()
		defer f.mu.RUnlock()
		f.handler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(handler)
	f.url = httpd.URL
	t.Cleanup(httpd.Close)
	t.Cleanup(cancel)
	i, err := f.desk.Create(ctx, f.project.Name, "missing platform acceptance", "the Mac side is unproven", "intake-828")
	if err != nil {
		t.Fatal(err)
	}
	f.issue = i
	return f
}

func (f *pvFixture) reopen() {
	f.t.Helper()
	f.desk, f.host = open(f.t, f.project, f.archive)
	console, err := connector.New(f.desk, connector.Config{DataDir: f.archive})
	if err != nil {
		f.t.Fatal(err)
	}
	f.handler = f.desk.Handler("secret", "admin", "test", console)
}

func (f *pvFixture) runner(name string) node.Config {
	f.t.Helper()
	return node.Config{Server: f.url, Name: name, Runtime: f.t.TempDir(), Capacity: 1, PollSeconds: 1,
		GoBuildCache: filepath.Join(f.t.TempDir(), "go-cache"),
		Models:       p.Models{Lead: []string{"/nonexistent/lead"}, Worker: []string{"/nonexistent/worker"}, Reviewer: []string{"/nonexistent/reviewer"}}}
}

// startRunner launches one independent Runner process (a real Serve loop in
// this test process, its own runtime root and runner identity, like every
// remote-runner fixture). The returned channel carries Serve's exit error.
func (f *pvFixture) startRunner(name string, once bool, run node.RunTeam) (<-chan error, context.CancelFunc) {
	f.t.Helper()
	cfg := f.runner(name)
	ctx, stop := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	go func() { done <- node.Serve(ctx, cfg, "secret", "", once, run) }()
	return done, stop
}

// awaitStop stops a Runner and requires it to have exited in bounded time.
func (f *pvFixture) awaitStop(stop context.CancelFunc, done <-chan error, what string) {
	f.t.Helper()
	stop()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			f.t.Errorf("%s exited with %v", what, err)
		}
	case <-time.After(10 * time.Second):
		f.t.Fatalf("%s did not stop after cancellation", what)
	}
}

// client builds a claim-authenticated node.Client for the original Team's
// claim key. RequestPlatformVerify and QueryPlatformVerify authenticate with
// this claim alone; PlatformVerifyBinding stays on the Team's own client
// inside the run callback because only Execute installs the claim's
// progress state.
func (f *pvFixture) client(claim string) *node.Client {
	return node.NewClient(f.url, "secret", claim, filepath.Join(f.t.TempDir(), "pv-client"))
}

// postExec posts one platform-verify operation on the execution channel.
func (f *pvFixture) postExec(op string, body any, header, value string) (int, []byte) {
	f.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, pvPostTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.url+"/api/v1/exec/"+op, bytes.NewReader(data))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret")
	if header != "" {
		req.Header.Set(header, value)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return res.StatusCode, b
}

// request posts a verification request under the original claim.
func (f *pvFixture) request(client *node.Client, id string, binding p.PlatformVerifyBinding, target p.PlatformTarget, wait int, commands ...p.PlatformVerifyCommand) p.PlatformVerifyRequest {
	f.t.Helper()
	req := p.PlatformVerifyRequest{RequestID: id, Binding: binding, Target: target, Scope: "missing " + target.HostOS + " acceptance on the exact uploaded candidate", Commands: commands, WaitSeconds: wait}
	st, err := client.RequestPlatformVerify(f.ctx, req)
	if err != nil {
		f.t.Fatalf("request %s: %v", id, err)
	}
	if st.State != p.PlatformVerifyPending {
		f.t.Fatalf("request %s answered %s, want pending", id, st.State)
	}
	return req
}

// await polls the original Team's query until until reports the wanted
// state, always within the fixture window.
func (f *pvFixture) await(client *node.Client, id string, until func(p.PlatformVerifyStatus) bool, what string) p.PlatformVerifyStatus {
	f.t.Helper()
	for {
		st, err := client.QueryPlatformVerify(f.ctx, p.PlatformVerifyQuery{RequestID: id})
		if err != nil {
			f.t.Fatalf("query %s: %v", id, err)
		}
		if until(st) {
			return st
		}
		select {
		case <-f.ctx.Done():
			f.t.Fatalf("timed out waiting for %s on %s; last status %+v", what, id, st)
		case <-time.After(pvPollEvery):
		}
	}
}

// awaitHelperClaimed waits until a helper has taken a pending request.
func (f *pvFixture) awaitHelperClaimed(client *node.Client, id string) p.PlatformVerifyStatus {
	return f.await(client, id, func(st p.PlatformVerifyStatus) bool {
		return st.State == p.PlatformVerifyClaimed && st.Attempt == 1 && st.LeaseUntil != nil
	}, "helper claim")
}

// pvReceipt builds a structurally valid receipt for req, as if attempt
// produced outcome for every command.
func pvReceipt(req p.PlatformVerifyRequest, attempt int, outcome string) p.PlatformVerifyReceipt {
	now := time.Now()
	rec := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   outcome,
		StartedAt: now.Add(-time.Minute),
		EndedAt:   now,
	}
	for _, c := range req.Commands {
		switch outcome {
		case p.PlatformVerifyPassed:
			zero := 0
			rec.Commands = append(rec.Commands, p.PlatformVerifyCommandResult{Name: c.Name, Argv: c.Argv, Outcome: p.PlatformVerifyPassed, StartedAt: rec.StartedAt, EndedAt: rec.EndedAt, ExitCode: &zero})
		case p.PlatformVerifyFailed:
			rec.Commands = append(rec.Commands, p.PlatformVerifyCommandResult{Name: c.Name, Argv: c.Argv, Outcome: p.PlatformVerifyFailed, StartedAt: rec.StartedAt, EndedAt: rec.EndedAt, Cause: "fixture exit 1"})
		default:
			rec.Commands = append(rec.Commands, p.PlatformVerifyCommandResult{Name: c.Name, Argv: c.Argv, Outcome: p.PlatformVerifyUntested, Cause: "fixture never ran the command"})
		}
	}
	if outcome != p.PlatformVerifyPassed {
		rec.Cause = "fixture: not every command passed"
	}
	return rec
}

// statusRaw reads the /api/status view shared with the remote fixtures.
func (f *pvFixture) statusRaw() remoteStatus {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, pvPostTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url+"/api/status", nil)
	if err != nil {
		f.t.Fatal(err)
	}
	req.SetBasicAuth("admin", "test")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var v remoteStatus
	if res.StatusCode != http.StatusOK {
		f.t.Fatalf("/api/status answered %d", res.StatusCode)
	}
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		f.t.Fatal(err)
	}
	return v
}

// assertOwnership verifies the original Team still holds the issue: exactly
// one Team in the pool, hosted by the origin Runner, and the issue is open.
func (f *pvFixture) assertOwnership() {
	f.t.Helper()
	i, err := f.host.Get(f.ctx, f.issue.ID)
	if err != nil || i.Closed {
		f.t.Fatalf("issue must stay open under the original claim: closed=%v err=%v", i.Closed, err)
	}
	v := f.statusRaw()
	if len(v.Teams) != 1 {
		f.t.Fatalf("exactly one Team must hold work, got %d: %+v", len(v.Teams), v.Teams)
	}
	tm := v.Teams[0]
	if tm.Issue != f.issue.ID || tm.Project != f.project.Name || tm.RunnerName != pvOriginRunnerName {
		f.t.Fatalf("wrong Team ownership: %+v", tm)
	}
}

// makePvCandidate builds one candidate commit on the claim's Runner-local
// repository at the job's baseline and returns its head.
func makePvCandidate(ctx context.Context, j p.Job, dir, filename, content string) (string, error) {
	wt := filepath.Join(dir, "pv-work")
	if err := os.RemoveAll(wt); err != nil {
		return "", err
	}
	if _, err := remoteGit(ctx, j.LocalRepo, "worktree", "prune"); err != nil {
		return "", err
	}
	if _, err := remoteGit(ctx, j.LocalRepo, "worktree", "add", "--detach", wt, j.Base); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(wt, filename), []byte(content), 0600); err != nil {
		return "", err
	}
	if _, err := remoteGit(ctx, wt, "add", "--", filename); err != nil {
		return "", err
	}
	if _, err := remoteGit(ctx, wt, "-c", "user.name=Platform Verify Fixture", "-c", "user.email=fixture@example.org", "-c", "commit.gpgSign=false", "commit", "-m", content); err != nil {
		return "", err
	}
	return remoteGit(ctx, wt, "rev-parse", "HEAD")
}

// The full link on the matching (simulated) platform: idle authorized Runner
// claims, fetches the exact head, executes, receipts; the original Team
// reads verifiable evidence; a later duplicate cannot replace the accepted
// receipt; an execution failure surfaces as failed with its cause; a second
// candidate head makes the older result explicitly non-applicable.
func TestPlatformVerifyCrossRunnerDelivery(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX acceptance commands; the Windows stub path is covered by the runner's own unit tests")
	}
	f := newPvFixture(t)
	script := &pvOriginScript{
		facts:    make(chan pvOriginFacts, 1),
		release1: make(chan struct{}),
		head2:    make(chan string, 1),
		release2: make(chan struct{}),
		Second:   true,
	}
	originDone, _ := f.startRunner(pvOriginRunnerName, true, script.run())

	var facts pvOriginFacts
	select {
	case facts = <-script.facts:
	case err := <-originDone:
		t.Fatalf("origin Runner ended before uploading a candidate: %v", err)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	client := f.client(facts.Claim)

	// The helper joins after the origin holds the claim, so the issue can
	// never be claimed by the wrong Runner.
	helperDone, stopHelper := f.startRunner(pvHelperRunnerName, false, nil)
	t.Cleanup(func() { f.awaitStop(stopHelper, helperDone, pvHelperRunnerName) })

	happy := f.request(client, "pv-happy-1", facts.Binding,
		p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}, 60,
		p.PlatformVerifyCommand{Name: "smoke", Argv: []string{"true"}})

	st := f.await(client, happy.RequestID, func(st p.PlatformVerifyStatus) bool {
		return st.State == p.PlatformVerifyPassed
	}, "helper receipt")
	// The receipt carries every fact the Lead and Reviewer must be able to
	// check: the exact candidate head, baseline, requirement digest, the
	// real executing platform, the entry word, the scope and the argv.
	r := st.Receipt
	if r == nil || r.Binding.Head != facts.Head || r.Binding.Base != facts.Base || r.Binding.Digest != facts.Digest {
		t.Fatalf("receipt binding does not match the uploaded candidate: %+v", r)
	}
	if r.Actual.HostOS != runtime.GOOS || r.Actual.HostArch != runtime.GOARCH {
		t.Fatalf("receipt platform %v is not the executing Runner's real platform", r.Actual)
	}
	if r.Entry != p.PlatformVerifyEntry || r.Scope != happy.Scope || r.Attempt != 1 {
		t.Fatalf("receipt entry/scope/attempt wrong: %+v", r)
	}
	if len(r.Commands) != 1 || r.Commands[0].Name != "smoke" || r.Commands[0].Outcome != p.PlatformVerifyPassed {
		t.Fatalf("receipt commands wrong: %+v", r.Commands)
	}
	if !st.Applicable || len(st.Untested) != 0 || st.StaleReason != "" {
		t.Fatalf("passed status must be applicable and complete: %+v", st)
	}

	// An exact replay of the accepted receipt is a duplicate and changes
	// nothing; a differing receipt conflicts and the accepted evidence
	// survives both.
	accepted := f.await(client, happy.RequestID, func(st p.PlatformVerifyStatus) bool {
		return st.Receipt != nil
	}, "accepted receipt")
	code, body := f.postExec(p.PlatformVerifyReceiptPath, accepted.Receipt, p.PlatformVerifyLeaseHeader, "pv-replayed-lease")
	if code != http.StatusOK {
		t.Fatalf("duplicate receipt answered %d: %s", code, body)
	}
	var ack p.PlatformVerifyReceiptAck
	if err := json.Unmarshal(body, &ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptDuplicate {
		t.Fatalf("duplicate ack: %+v %v %s", ack, err, body)
	}
	code, body = f.postExec(p.PlatformVerifyReceiptPath, pvReceipt(happy, 1, p.PlatformVerifyFailed), p.PlatformVerifyLeaseHeader, "pv-replayed-lease")
	if code != http.StatusOK {
		t.Fatalf("conflicting receipt answered %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &ack); err != nil || ack.Outcome != p.PlatformVerifyReceiptConflict {
		t.Fatalf("conflict ack: %+v %v %s", ack, err, body)
	}

	// A failing acceptance command surfaces as failed with a cause — never
	// as a pass and never as a silent gap.
	fail := f.request(client, "pv-fail-1", facts.Binding,
		p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}, 60,
		p.PlatformVerifyCommand{Name: "failing", Argv: []string{"false"}})
	fst := f.await(client, fail.RequestID, func(st p.PlatformVerifyStatus) bool {
		return st.State == p.PlatformVerifyFailed
	}, "failed receipt")
	if fst.Receipt == nil || fst.Receipt.Commands[0].Cause == "" || len(fst.Untested) != 0 || !fst.Applicable {
		t.Fatalf("failed status must carry the cause and stay applicable: %+v", fst)
	}

	// A second candidate head makes the older passed result explicitly
	// non-applicable: readable, but marked with the stale reason.
	close(script.release1)
	select {
	case head2 := <-script.head2:
		if head2 == "" || head2 == facts.Head {
			t.Fatalf("second candidate head invalid: %s", head2)
		}
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	stale := f.await(client, happy.RequestID, func(st p.PlatformVerifyStatus) bool {
		return !st.Applicable
	}, "stale mark")
	if stale.StaleReason != p.PlatformVerifyStaleCandidate || stale.State != p.PlatformVerifyPassed || stale.Receipt == nil {
		t.Fatalf("stale status must keep the historical result and name candidate-changed: %+v", stale)
	}

	close(script.release2)
	select {
	case err := <-originDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("origin Runner: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("origin Runner did not finish after release")
	}
}

// Without any Runner matching the requested platform, the bounded wait ends
// in an explicit untested conclusion naming every requested command; nothing
// passes and nothing waits forever.
func TestPlatformVerifyNoMatchingRunner(t *testing.T) {
	t.Parallel()
	f := newPvFixture(t)
	script := &pvOriginScript{
		facts:    make(chan pvOriginFacts, 1),
		release1: make(chan struct{}),
		head2:    make(chan string, 1),
		release2: make(chan struct{}),
	}
	originDone, _ := f.startRunner(pvOriginRunnerName, true, script.run())
	var facts pvOriginFacts
	select {
	case facts = <-script.facts:
	case err := <-originDone:
		t.Fatalf("origin Runner ended early: %v", err)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	client := f.client(facts.Claim)

	req := f.request(client, "pv-absent-platform", facts.Binding, p.PlatformTarget{HostOS: "plan9"}, 2,
		p.PlatformVerifyCommand{Name: "smoke", Argv: []string{"true"}})
	st := f.await(client, req.RequestID, func(st p.PlatformVerifyStatus) bool {
		return st.State == p.PlatformVerifyUntested
	}, "untested conclusion")
	if st.Reason != p.PlatformVerifyReasonNoMatchingRunner || st.Receipt != nil ||
		len(st.Untested) != 1 || st.Untested[0] != "smoke" || !st.Applicable {
		t.Fatalf("untested status must name the gap without a receipt: %+v", st)
	}
	close(script.release2)
	select {
	case err := <-originDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("origin Runner: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("origin Runner did not finish after release")
	}
}

// A matching Runner that goes offline mid-execution leaves the request
// without a result: the lease expires, the deadline turns the request into
// an explicit untested conclusion, a late receipt cannot overwrite it, the
// original claim keeps the issue, and a recovered Runner delivers a fresh,
// accepted result whose exact replay is a duplicate.
func TestPlatformVerifyOfflineRecovery(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX blocking command; covered by the runner's own unit tests elsewhere")
	}
	f := newPvFixture(t)
	script := &pvOriginScript{
		facts:    make(chan pvOriginFacts, 1),
		release1: make(chan struct{}),
		head2:    make(chan string, 1),
		release2: make(chan struct{}),
	}
	originDone, _ := f.startRunner(pvOriginRunnerName, true, script.run())
	var facts pvOriginFacts
	select {
	case facts = <-script.facts:
	case err := <-originDone:
		t.Fatalf("origin Runner ended early: %v", err)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	client := f.client(facts.Claim)

	// 90s of wait so the claimed lease (bounded by the request deadline)
	// keeps more than the runner's 15s execution margin after the first
	// poll tick, and the blocked command is killed by us, not by the bound.
	offline := f.request(client, "pv-offline-1", facts.Binding,
		p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}, 90,
		p.PlatformVerifyCommand{Name: "hang", Argv: []string{"sleep", "300"}})

	// The helper joins after the origin holds the claim and the request is
	// pending; it polls, claims and blocks inside the command.
	helperDone, stopHelper := f.startRunner(pvHelperRunnerName, false, nil)

	claimed := f.awaitHelperClaimed(client, offline.RequestID)
	lease := *claimed.LeaseUntil
	if lease.After(claimed.Deadline) {
		t.Fatalf("lease must stay inside the request deadline: %v >= %v", lease, claimed.Deadline)
	}

	// The Runner dies mid-execution; no receipt ever travels.
	f.awaitStop(stopHelper, helperDone, pvHelperRunnerName)

	// The lease expiry returns the request to pending and the reached
	// deadline ends it as an explicit untested/no-result conclusion.
	st := f.await(client, offline.RequestID, func(st p.PlatformVerifyStatus) bool {
		return st.State == p.PlatformVerifyUntested && st.Reason == p.PlatformVerifyReasonNoResult
	}, "offline untested conclusion")
	if st.Receipt != nil || len(st.Untested) != 1 || st.Untested[0] != "hang" || !st.Applicable {
		t.Fatalf("offline status must be explicit untested: %+v", st)
	}

	// A late receipt for the dead attempt is stale and leaves the current
	// conclusion untouched.
	code, body := f.postExec(p.PlatformVerifyReceiptPath, pvReceipt(offline, 1, p.PlatformVerifyPassed), p.PlatformVerifyLeaseHeader, "pv-late-lease")
	if code != http.StatusOK {
		t.Fatalf("late receipt answered %d: %s", code, body)
	}
	var late p.PlatformVerifyReceiptAck
	if err := json.Unmarshal(body, &late); err != nil || late.Outcome != p.PlatformVerifyReceiptStale {
		t.Fatalf("late receipt must be stale: %+v %v %s", late, err, body)
	}
	again, err := client.QueryPlatformVerify(f.ctx, p.PlatformVerifyQuery{RequestID: offline.RequestID})
	if err != nil || again.State != p.PlatformVerifyUntested || again.Reason != p.PlatformVerifyReasonNoResult || again.Receipt != nil {
		t.Fatalf("late receipt changed the conclusion: %+v %v", again, err)
	}

	// Recovery: a fresh helper takes a fresh request and the accepted
	// result is bound to the same candidate.
	recover := f.request(client, "pv-recover-1", facts.Binding,
		p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}, 90,
		p.PlatformVerifyCommand{Name: "smoke", Argv: []string{"true"}})
	recDone, stopRec := f.startRunner(pvHelperRunnerName, false, nil)
	defer func() { f.awaitStop(stopRec, recDone, "recovered "+pvHelperRunnerName) }()
	rst := f.await(client, recover.RequestID, func(st p.PlatformVerifyStatus) bool {
		return st.State == p.PlatformVerifyPassed
	}, "recovered receipt")
	if rst.Receipt == nil || rst.Receipt.Binding.Head != facts.Head || !rst.Applicable || rst.Attempt != 1 {
		t.Fatalf("recovered receipt must bind the same candidate: %+v", rst)
	}

	// The exact replay of the accepted receipt is a duplicate.
	code, body = f.postExec(p.PlatformVerifyReceiptPath, rst.Receipt, p.PlatformVerifyLeaseHeader, "pv-replay")
	if code != http.StatusOK {
		t.Fatalf("replay answered %d: %s", code, body)
	}
	var dup p.PlatformVerifyReceiptAck
	if err := json.Unmarshal(body, &dup); err != nil || dup.Outcome != p.PlatformVerifyReceiptDuplicate {
		t.Fatalf("exact replay must be a duplicate: %+v %v %s", dup, err, body)
	}

	// The original Team's claim ownership survived the whole detour.
	f.assertOwnership()
	close(script.release2)
	select {
	case err := <-originDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("origin Runner: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("origin Runner did not finish after release")
	}
}
