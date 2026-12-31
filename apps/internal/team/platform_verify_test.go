package team

// #828 team-side platform verify: the Lead's cv_platform_verify binds the
// claim's current uploaded candidate, requests one bounded cross-platform
// re-run and classifies the outcome. These tests run entirely on the fake
// origin seam — no real Runner, Server or Git is involved — and cover the
// explicit failure contract: no matching Runner, execution failure, an
// interrupted echo, late/duplicate receipts and the legacy 404 end.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fakePlatformVerify scripts one origin seam. Statuses are built from the
// request the team actually sent, so every scripted answer answers the exact
// wire request the tool produced.
type fakePlatformVerify struct {
	mu          sync.Mutex
	binding     protocol.PlatformVerifyBinding
	bindErr     error
	requestErr  error
	queryErr    error // every query fails with this once set
	requestFn   func(protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus
	queryScript []func(protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus
	bindCalls   []protocol.Job
	bindHeads   [][2]string
	requests    []protocol.PlatformVerifyRequest
	queries     int
}

func (f *fakePlatformVerify) PlatformVerifyBinding(ctx context.Context, job protocol.Job, head, base string) (protocol.PlatformVerifyBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bindCalls = append(f.bindCalls, job)
	f.bindHeads = append(f.bindHeads, [2]string{head, base})
	if f.bindErr != nil {
		return protocol.PlatformVerifyBinding{}, f.bindErr
	}
	return f.binding, nil
}

func (f *fakePlatformVerify) RequestPlatformVerify(ctx context.Context, req protocol.PlatformVerifyRequest) (protocol.PlatformVerifyStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.requestErr != nil {
		return protocol.PlatformVerifyStatus{}, f.requestErr
	}
	if fn := f.requestFn; fn != nil {
		return fn(req), nil
	}
	return protocol.PlatformVerifyStatus{}, errors.New("fake: no request status scripted")
}

func (f *fakePlatformVerify) QueryPlatformVerify(ctx context.Context, q protocol.PlatformVerifyQuery) (protocol.PlatformVerifyStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.queries
	f.queries++
	if f.queryErr != nil {
		return protocol.PlatformVerifyStatus{}, f.queryErr
	}
	var last protocol.PlatformVerifyRequest
	if len(f.requests) > 0 {
		last = f.requests[len(f.requests)-1]
	}
	if i >= len(f.queryScript) {
		i = len(f.queryScript) - 1
	}
	if i < 0 {
		return protocol.PlatformVerifyStatus{}, errors.New("fake: no query status scripted")
	}
	return f.queryScript[i](last), nil
}

// pvOID builds a full, distinct Git OID.
func pvOID(n int) string {
	b := []byte(strings.Repeat("0", 40))
	b[0] = byte('0' + n)
	return string(b)
}

// pvFixture builds a team whose lead can call cv_platform_verify against a
// scripted fake seam, with the claim already holding a bound uploaded
// candidate. The waits are capped so every bounded window is instant.
func pvFixture(t *testing.T) (*team, *toolSession, *fakePlatformVerify) {
	t.Helper()
	prevPoll, prevCap := platformVerifyPoll, platformVerifyWaitCap
	platformVerifyPoll, platformVerifyWaitCap = time.Millisecond, 60*time.Millisecond
	t.Cleanup(func() { platformVerifyPoll, platformVerifyWaitCap = prevPoll, prevCap })
	job := protocol.Job{Claim: "pvclaim01", Digest: "issue-digest-1",
		Project: protocol.Project{Name: "proj"}, Issue: protocol.Issue{ID: "828"}}
	ref, err := protocol.ProgressRef(job.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	snap := protocol.JobProgress{Ref: ref, Candidate: pvOID(1), Base: pvOID(2), Version: pvOID(3),
		Digest: job.Digest, Sources: []string{pvOID(4)}}
	binding, err := protocol.PlatformVerifyBindingFor(job, snap)
	if err != nil {
		t.Fatalf("binding: %v", err)
	}
	fake := &fakePlatformVerify{binding: binding}
	tm := &team{sink: &memSink{}, dir: t.TempDir(), job: job, session: "sess",
		members:        map[string]*member{"lead": {id: "lead", role: "lead"}},
		inbox:          map[string][]msg{},
		platformVerify: fake,
		pvHead:         snap.Candidate, pvBase: snap.Base}
	sess := newSession(context.Background(), tm, tm.members["lead"], false)
	return tm, sess, fake
}

func pvArgs(goarch, commands string) json.RawMessage {
	arch := ""
	if goarch != "" {
		arch = fmt.Sprintf(`,"goarch":%q`, goarch)
	}
	return json.RawMessage(fmt.Sprintf(`{"goos":"darwin"%s,"commands":%s,"scope":"macOS acceptance for the CLI build"}`, arch, commands))
}

// pvClaimed builds the protocol-valid in-flight status of a matched Runner.
func pvClaimed(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
	lease := time.Now().Add(time.Minute)
	return protocol.PlatformVerifyStatus{Request: req, State: protocol.PlatformVerifyClaimed,
		Attempt: 1, LeaseUntil: &lease, Deadline: time.Now().Add(req.WaitDuration()), Applicable: true}
}

// pvReceipt builds a valid receipt answering req: outcomes maps each command
// name to "pass", "fail:<cause>" or "untested:<cause>".
func pvReceipt(req protocol.PlatformVerifyRequest, attempt int, actual protocol.PlatformTarget, outcomes map[string]string) protocol.PlatformVerifyReceipt {
	start, end := time.Now().Add(-time.Minute), time.Now()
	ranAny, allPassed := false, true
	commands := make([]protocol.PlatformVerifyCommandResult, len(req.Commands))
	for i, c := range req.Commands {
		o := outcomes[c.Name]
		r := protocol.PlatformVerifyCommandResult{Name: c.Name, Argv: c.Argv}
		switch {
		case o == "pass":
			zero := 0
			r.Outcome, r.ExitCode, r.StartedAt, r.EndedAt = protocol.PlatformVerifyPassed, &zero, start, end
			ranAny = true
		case strings.HasPrefix(o, "fail:"):
			one := 1
			r.Outcome, r.ExitCode, r.Cause, r.StartedAt, r.EndedAt = protocol.PlatformVerifyFailed, &one, strings.TrimPrefix(o, "fail:"), start, end
			ranAny, allPassed = true, false
		case strings.HasPrefix(o, "untested:"):
			r.Outcome, r.Cause = protocol.PlatformVerifyUntested, strings.TrimPrefix(o, "untested:")
			allPassed = false
		default:
			panic("pvReceipt: unknown outcome " + o)
		}
		commands[i] = r
	}
	rec := protocol.PlatformVerifyReceipt{RequestID: req.RequestID, Binding: req.Binding, Attempt: attempt,
		Actual: actual, Entry: protocol.PlatformVerifyEntry, Scope: req.Scope,
		Outcome: protocol.PlatformVerifyOutcome(commands), Commands: commands}
	if ranAny {
		rec.StartedAt, rec.EndedAt = start, end
	}
	if !allPassed {
		rec.Cause = "bounded cause: " + rec.Outcome
	}
	return rec
}

// pvTerminal builds a protocol-valid terminal status with its receipt.
func pvTerminal(req protocol.PlatformVerifyRequest, state string, attempt int, actual protocol.PlatformTarget, outcomes map[string]string) protocol.PlatformVerifyStatus {
	rec := pvReceipt(req, attempt, actual, outcomes)
	var untested []string
	for _, c := range rec.Commands {
		if c.Outcome == protocol.PlatformVerifyUntested {
			untested = append(untested, c.Name)
		}
	}
	st := protocol.PlatformVerifyStatus{Request: req, State: state, Attempt: attempt, Receipt: &rec,
		Untested: untested, Deadline: time.Now().Add(req.WaitDuration()), Applicable: true}
	if err := st.Validate(); err != nil {
		panic("pvTerminal: " + err.Error())
	}
	return st
}

// pvUntestedNoMatch builds the explicit no-matching-Runner outcome: every
// requested command stays untested with the reason named.
func pvUntestedNoMatch(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
	var names []string
	for _, c := range req.Commands {
		names = append(names, c.Name)
	}
	return protocol.PlatformVerifyStatus{Request: req, State: protocol.PlatformVerifyUntested,
		Untested: names, Reason: protocol.PlatformVerifyReasonNoMatchingRunner,
		Deadline: time.Now().Add(req.WaitDuration()), Applicable: true}
}

func pvQueries(t *testing.T, fake *fakePlatformVerify) int {
	t.Helper()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.queries
}

// A receipt that lands late is reported once it lands, and a duplicate
// replay of the same invocation stays idempotent: the rebuilt request is an
// exact replay (same idempotency key and facts) and the conclusion does not
// regress.
func TestPlatformVerifyLateThenDuplicateReceipt(t *testing.T) {
	_, sess, fake := pvFixture(t)
	actual := protocol.PlatformTarget{HostOS: "darwin", HostArch: "arm64"}
	fake.requestFn = pvClaimed
	fake.queryScript = []func(protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus{
		pvClaimed,
		func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
			return pvTerminal(req, protocol.PlatformVerifyPassed, 1, actual, map[string]string{"cmd1": "pass"})
		},
	}
	args := pvArgs("arm64", `[["go","test","./..."]]`)
	out, err := sess.invoke("cv_platform_verify", args)
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for _, want := range []string{"passed", "darwin/arm64", "cmd1", "platform-verify", "exit 0"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	if queries := pvQueries(t, fake); queries < 2 {
		t.Fatalf("the late receipt needed at least two queries, got %d", queries)
	}
	fake.mu.Lock()
	if len(fake.bindHeads) != 1 || fake.bindHeads[0] != [2]string{pvOID(1), pvOID(2)} {
		t.Fatalf("binding did not pin the tracked candidate pair: %+v", fake.bindHeads)
	}
	// The receipt has landed: a replay now answers from the current status.
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		return pvTerminal(req, protocol.PlatformVerifyPassed, 1, actual, map[string]string{"cmd1": "pass"})
	}
	fake.mu.Unlock()
	out2, err := sess.invoke("cv_platform_verify", args)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !strings.Contains(out2, "passed") {
		t.Fatalf("duplicate replay lost the conclusion:\n%s", out2)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.requests) != 2 || !fake.requests[0].Equal(fake.requests[1]) {
		t.Fatalf("re-invocation is not an idempotent replay: %+v", fake.requests)
	}
}

// A failed command fails the verification with its real exit code and cause,
// and later commands that never ran stay explicitly untested.
func TestPlatformVerifyExecutionFailure(t *testing.T) {
	_, sess, fake := pvFixture(t)
	actual := protocol.PlatformTarget{HostOS: "darwin", HostArch: "amd64"}
	fake.requestFn = pvClaimed
	fake.queryScript = []func(protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus{
		func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
			return pvTerminal(req, protocol.PlatformVerifyFailed, 1, actual, map[string]string{
				"cmd1": "fail:build error on darwin", "cmd2": "untested:previous command failed"})
		},
	}
	out, err := sess.invoke("cv_platform_verify", pvArgs("", `[["go","build","./..."],["go","test","./..."]]`))
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for _, want := range []string{"failed", "build error on darwin", "exit 1", "Untested: cmd2", "Cause:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "passed") {
		t.Fatalf("a failed verification must never read as passed:\n%s", out)
	}
}

// No matching Runner ends explicitly untested with the reason named, and no
// open wait remains: the terminal answer arrives without a single query.
// #1163: the report must name the missing independent matching Runner
// explicitly, list every untested command, and direct a replay only after a
// new independent matching Runner is later confirmed online — never a retry
// against this Runner's own machine and never a wait for one. The same
// reason code arrives from an older Server (after its own deadline), so the
// wording keys on the code alone. The work-start capability context is only
// a start-time hint when available, never later live confirmation.
func TestPlatformVerifyNoMatchingRunner(t *testing.T) {
	_, sess, fake := pvFixture(t)
	fake.requestFn = pvUntestedNoMatch
	out, err := sess.invoke("cv_platform_verify", pvArgs("", `[["go","build","./..."],["go","test","./..."]]`))
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for _, want := range []string{
		"untested", "no-matching-runner", "SSH alias",
		"No independent Runner on the target platform claimed this request",
		"the origin Runner cannot claim its own verification request",
		"does not by itself prove the platform is offline",
		"If the work-start capability context hint was available",
		"start-time observation of other online platform(s) excluding this Runner, not later confirmation",
		"A Runner name or SSH alias cannot route the request",
		"do not retry against this Runner's own machine",
		"Replay the identical request only after an independent matching Runner is later confirmed online",
		"otherwise record the commands below as untested with post-deployment checks and residual risks",
		"missing evidence is never a pass",
		// every requested command named untested
		"Untested: cmd1, cmd2",
		"- cmd1 [go build ./...]: no result",
		"- cmd2 [go test ./...]: no result",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	for _, banned := range []string{
		"passed", "re-query", "invoke cv_platform_verify again",
		"Every command above", "already lists", "live capability context",
	} {
		if strings.Contains(out, banned) {
			t.Fatalf("a missing-environment report must not suggest waiting, a pass, or later capability confirmation (%q):\n%s", banned, out)
		}
	}
	if n := pvQueries(t, fake); n != 0 {
		t.Fatalf("a terminal status needs no wait, got %d queries", n)
	}
}

// An interrupted echo is unknown, not failed and not passed: the bounded
// wait ends, the request id and the last known state stay named for a later
// re-query.
func TestPlatformVerifyEchoInterruptedUnknown(t *testing.T) {
	_, sess, fake := pvFixture(t)
	fake.requestFn = pvClaimed
	fake.queryErr = errors.New("post platform-verify/query: connection reset by peer")
	out, err := sess.invoke("cv_platform_verify", pvArgs("", `[["go","test","./..."]]`))
	if err != nil {
		t.Fatalf("an unknown echo is a status, not a tool error: %v", err)
	}
	for _, want := range []string{"unknown", "claimed", "pv-", "Never treat this as passed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.requests) != 1 {
		t.Fatalf("exactly one request expected, got %d", len(fake.requests))
	}
	if fake.queries < 2 {
		t.Fatalf("the bounded wait retried the echo, got %d queries", fake.queries)
	}
}

// A legacy end answering 404 — on the binding or on the request — degrades
// to an explicit unavailable and never blocks ordinary delivery, whichever
// half answers first.
func TestPlatformVerifyLegacyEndUnsupported(t *testing.T) {
	unsupported := errors.New("platform verify: not supported by this Server: request")
	_, sess, fake := pvFixture(t)
	fake.requestErr = unsupported
	out, err := sess.invoke("cv_platform_verify", pvArgs("", `[["go","test","./..."]]`))
	if err != nil {
		t.Fatalf("an unsupported end is a degradation, not a tool error: %v", err)
	}
	for _, want := range []string{"unavailable", "untested", "delivery continue"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	_, sess2, fake2 := pvFixture(t)
	fake2.bindErr = errors.New("platform verify: not supported by this Server: query")
	out2, err := sess2.invoke("cv_platform_verify", pvArgs("", `[["go","test","./..."]]`))
	if err != nil {
		t.Fatalf("binding-level 404 is a degradation, not a tool error: %v", err)
	}
	if !strings.Contains(out2, "unavailable") {
		t.Fatalf("binding-level 404 must degrade:\n%s", out2)
	}
	fake2.mu.Lock()
	defer fake2.mu.Unlock()
	if len(fake2.requests) != 0 {
		t.Fatalf("no request may be posted past an unsupported binding, got %d", len(fake2.requests))
	}
}

// A result the current facts no longer cover is history, never current
// evidence: the platform item stays untested for the current candidate.
func TestPlatformVerifyStaleResultNotReused(t *testing.T) {
	_, sess, fake := pvFixture(t)
	actual := protocol.PlatformTarget{HostOS: "darwin", HostArch: "arm64"}
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		st := pvTerminal(req, protocol.PlatformVerifyPassed, 1, actual, map[string]string{"cmd1": "pass"})
		st.Applicable, st.StaleReason = false, protocol.PlatformVerifyStaleCandidate
		return st
	}
	out, err := sess.invoke("cv_platform_verify", pvArgs("", `[["go","test","./..."]]`))
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for _, want := range []string{"no longer applies", "candidate-changed", "remains untested", "history"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
}

// Without the seam the capability is explicitly unavailable, and without an
// uploaded candidate nothing is requested at all.
func TestPlatformVerifyWithoutSeamOrCandidate(t *testing.T) {
	tm, sess, fake := pvFixture(t)
	tm.platformVerify = nil
	out, err := sess.invoke("cv_platform_verify", pvArgs("", `[["go","test","./..."]]`))
	if err != nil {
		t.Fatalf("a missing seam is a degradation, not a tool error: %v", err)
	}
	if !strings.Contains(out, "unavailable") {
		t.Fatalf("a missing seam must be unavailable:\n%s", out)
	}
	tm.platformVerify = fake
	tm.progressMu.Lock()
	tm.pvHead, tm.pvBase = "", ""
	tm.progressMu.Unlock()
	out, err = sess.invoke("cv_platform_verify", pvArgs("", `[["go","test","./..."]]`))
	if err != nil {
		t.Fatalf("a missing candidate is a status, not a tool error: %v", err)
	}
	if !strings.Contains(out, "untested") || !strings.Contains(out, "no uploaded candidate") {
		t.Fatalf("a missing candidate must stay explicitly untested:\n%s", out)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.requests) != 0 || len(fake.bindCalls) != 0 {
		t.Fatalf("nothing may be bound or requested without a candidate: %d binds, %d requests", len(fake.bindCalls), len(fake.requests))
	}
}

// Misused arguments are refused before anything is bound or shipped: a bad
// GOOS token, an empty command vector, and an argument that already carries
// credential material never leave the team.
func TestPlatformVerifyRefusesMisusedArguments(t *testing.T) {
	t.Setenv("CV_PV_TOKEN", "pv-secret-token-value")
	_, sess, fake := pvFixture(t)
	cases := []struct {
		name string
		args json.RawMessage
		want string
	}{
		{"uppercase goos", json.RawMessage(`{"goos":"Darwin","commands":[["go","test","./..."]],"scope":"s"}`), "GOOS token"},
		{"empty argv", json.RawMessage(`{"goos":"darwin","commands":[["go","test","./..."],[]],"scope":"s"}`), "bounded argv"},
		{"empty scope", json.RawMessage(`{"goos":"darwin","commands":[["go","test","./..."]],"scope":"  "}`), "scope"},
		{"credential in argv", json.RawMessage(`{"goos":"darwin","commands":[["sh","-c","echo pv-secret-token-value"]],"scope":"s"}`), "credential"},
	}
	for _, tc := range cases {
		_, err := sess.invoke("cv_platform_verify", tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: want refusal mentioning %q, got %v", tc.name, tc.want, err)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.requests) != 0 || len(fake.bindCalls) != 0 {
		t.Fatalf("a refused call must bind and request nothing: %d binds, %d requests", len(fake.bindCalls), len(fake.requests))
	}
}
