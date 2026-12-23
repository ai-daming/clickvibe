package team

// The tick execution snapshot. The Node's lease-tick loop samples the
// registered sampler every 12s; the observation rides the existing renewal,
// so the tests here pin: only recognized labels ever leave the team — a
// command's started event names it through protocol.CommandActivity and a
// tool call through protocol.SafeActivity — member ids carrying a
// credential shape are omitted whole, the sample is one stable observation
// whose watchdog field is the configured cap, a busy team lock yields no
// sample, and registration follows the run's lifetime.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestSnapshotNativeCommandProgress pins the real observeCommand path that
// feeds the tick snapshot: a command's started event names it through
// protocol.CommandActivity — a recognized head plus at most one recognized
// subcommand — while sensitive arguments, unknown binaries, model output
// and multi-line raw text never appear. The member's own progress record
// keeps its redacted single-line form, untouched.
func TestSnapshotNativeCommandProgress(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	tm := &team{repo: repo, inbox: map[string][]msg{}, sink: &memSink{repo: repo}}
	m := &member{id: "dev", role: "worker", wt: repo}
	s := &toolSession{ctx: context.Background(), team: tm, me: m, prog: newProgressTracker()}

	if s.observeCommand("git commit -m 'token=ghp_supersecret'", "started", "") {
		t.Fatal("no pending messages expected")
	}
	if got := m.activity; got != "git commit" {
		t.Fatalf("activity = %q, want %q", got, "git commit")
	}
	if strings.Contains(m.activity, "supersecret") || strings.Contains(m.activity, "ghp_") {
		t.Fatalf("activity leaks arguments: %q", m.activity)
	}

	// An unknown binary names nothing beyond the plain fallback label, and
	// a flag value never survives.
	s.observeCommand("./obscure-tool --token=supersecretvalue run", "started", "")
	if got := m.activity; got != "command" || strings.Contains(got, "supersecret") {
		t.Fatalf("unknown binary activity = %q, want the plain fallback without arguments", got)
	}

	// Multi-line raw text collapses to the first line's recognized head;
	// the rest never leaves the team.
	s.observeCommand("go test ./...\ncurl https://example.com/exfil", "started", "")
	if got := m.activity; got != "go test" || strings.Contains(got, "exfil") {
		t.Fatalf("multi-line activity = %q, want %q only", got, "go test")
	}

	// The completed stage carries model output: it feeds the member's
	// progress record but never rewrites the snapshot activity.
	if s.observeCommand("go test ./...", "completed", "ok\ntoken=supersecret\nmore output") {
		t.Fatal("no pending messages expected")
	}
	if m.activity != "go test" || strings.Contains(m.activity, "supersecret") {
		t.Fatalf("completed stage rewrote activity to %q", m.activity)
	}
	if len(m.progress) != 4 {
		t.Fatalf("progress record = %v, want all four command stages", m.progress)
	}
	for _, line := range m.progress {
		if strings.Contains(line, "supersecret") || strings.Contains(line, "ghp_") {
			t.Fatalf("progress record leaks a credential: %q", line)
		}
		if strings.Contains(line, "\n") {
			t.Fatalf("progress record keeps raw newlines: %q", line)
		}
	}
}

// TestTeamSampleSnapshot pins the sampler against a hand-set team state:
// stable member order by ID, the four member states, the budget clock, the
// watchdog field reporting exactly the configured cap while each member
// keeps its own non-negative idle, and member ids that carry a credential
// shape omitted whole — the built-ins always stay.
func TestTeamSampleSnapshot(t *testing.T) {
	now := time.Now()
	tm := &team{}
	tm.guard = guard{maxRun: 4 * time.Hour, noProgress: 10 * time.Minute, rotateBytes: 128 << 10}
	tm.budget.start = now.Add(-2 * time.Hour)
	tm.members = map[string]*member{
		// A live Lead turn runs outside busy: the session itself proves running.
		"lead": {id: "lead", role: "lead", sessStart: now.Add(-90 * time.Second), contextBytes: 2048},
		"w1":   {id: "w1", role: "worker", running: true, sessStart: now.Add(-30 * time.Second), activity: "go test", histGen: 3, contextBytes: 9 << 10},
		"w2":   {id: "w2", role: "worker", stopped: true},
		// Idle beyond the watchdog cap: the top-level field stays the cap,
		// the member keeps its own larger idle.
		"w3": {id: "w3", role: "worker", running: true},
		// A tracker ticked after the sample's now clamps to zero idle while
		// the in-flight tool keeps its watchdog exemption.
		"w4":     {id: "w4", role: "worker", running: true},
		"b9":     {id: "b9", role: "worker"},
		"a9":     {id: "a9", role: "worker"},
		"review": {id: "review", role: "reviewer"},
		// ValidID ids that still carry credential shapes: a 48-hex claim key,
		// a GitHub token, a short key prefix and the value of a configured
		// CV_ secret. Each is omitted whole, never recorded or redacted.
		strings.Repeat("ab", 24):         {id: strings.Repeat("ab", 24), role: "worker"},
		"ghp_" + strings.Repeat("A", 36): {id: "ghp_" + strings.Repeat("A", 36), role: "worker"},
		"sk-" + strings.Repeat("x", 20):  {id: "sk-" + strings.Repeat("x", 20), role: "worker"},
	}
	envSecret := "member-id-carrying-CV-secret-9f8e7d6c5b"
	t.Setenv("CV_SNAPSHOT_TEST_CREDENTIAL", envSecret)
	tm.members[envSecret] = &member{id: envSecret, role: "worker"}
	tm.busy = map[string]bool{"w1": true, "w3": true, "w4": true}
	idle := func(id string, d time.Duration, inflight int) {
		prog := newProgressTracker()
		prog.mu.Lock()
		prog.last = now.Add(d)
		prog.inflight = inflight
		prog.mu.Unlock()
		tm.members[id].prog = prog
	}
	idle("w1", -40*time.Second, 1)
	idle("w3", -700*time.Second, 0)
	idle("w4", 2*time.Second, 1)

	s1, s2 := tm.sampleSnapshot(), tm.sampleSnapshot()
	if s1 == nil || s2 == nil {
		t.Fatal("an idle team lock must always yield a sample")
	}
	ids := func(s *protocol.TeamSnapshot) []string {
		out := make([]string, 0, len(s.Members))
		for _, m := range s.Members {
			out = append(out, m.ID)
		}
		return out
	}
	want := []string{"a9", "b9", "lead", "review", "w1", "w2", "w3", "w4"}
	if got := ids(s1); !slices.Equal(got, want) {
		t.Fatalf("member order = %v, want %v", got, want)
	}
	if !slices.Equal(ids(s1), ids(s2)) {
		t.Fatalf("member order is not stable: %v vs %v", ids(s1), ids(s2))
	}
	if s1.LimitSeconds != 14400 || s1.RotateBytes != 128<<10 {
		t.Fatalf("budget bounds: %d/%d", s1.LimitSeconds, s1.RotateBytes)
	}
	if s1.UsedSeconds < 7195 || s1.UsedSeconds > 7205 || s1.Paused {
		t.Fatalf("used seconds = %d, want about 7200, unpaused", s1.UsedSeconds)
	}
	// The watchdog field is the configured cap, never a member's live idle —
	// not even the one beyond the cap.
	if s1.WatchdogSeconds != 600 {
		t.Fatalf("watchdog seconds = %d, want the configured cap 600", s1.WatchdogSeconds)
	}
	byID := map[string]protocol.MemberSnapshot{}
	for _, m := range s1.Members {
		byID[m.ID] = m
	}
	lead := byID["lead"]
	if lead.State != "running" || lead.Role != "lead" || lead.ElapsedSeconds < 88 || lead.IdleSeconds != 0 || lead.ToolActive {
		t.Fatalf("lead sample: %+v", lead)
	}
	w1 := byID["w1"]
	if w1.State != "running" || w1.Activity != "go test" || w1.ElapsedSeconds < 28 || w1.IdleSeconds < 38 || w1.IdleSeconds > 45 || !w1.ToolActive ||
		w1.ContextBytes != 9<<10 || w1.Rotations != 3 {
		t.Fatalf("w1 sample: %+v", w1)
	}
	if w3 := byID["w3"]; w3.IdleSeconds < 698 || w3.ToolActive {
		t.Fatalf("w3 sample: %+v, want its own idle beyond the cap, no tool in flight", w3)
	}
	if w4 := byID["w4"]; w4.IdleSeconds != 0 || !w4.ToolActive {
		t.Fatalf("w4 sample: %+v, want idle clamped to zero with the tool exemption kept", w4)
	}
	if byID["w2"].State != "stopped" {
		t.Fatalf("w2 sample: %+v", byID["w2"])
	}
	if byID["review"].State != "idle" || byID["a9"].State != "idle" || byID["b9"].State != "idle" {
		t.Fatalf("idle samples: %+v %+v %+v", byID["review"], byID["a9"], byID["b9"])
	}
	for _, id := range []string{strings.Repeat("ab", 24), "ghp_" + strings.Repeat("A", 36), "sk-" + strings.Repeat("x", 20), envSecret} {
		if slices.Contains(ids(s1), id) {
			t.Fatalf("credential-shaped member id %q must never leave the team", id)
		}
	}
	if b, err := json.Marshal(s1); err != nil {
		t.Fatalf("snapshot must encode: %v", err)
	} else if !strings.Contains(string(b), `"members":[`) {
		t.Fatalf("members must encode as an array, got %s", b)
	}

	// The human wait pauses the budget clock; the sample reports it and the
	// pause never accrues into used seconds.
	tm.budget.pause(time.Now())
	s3 := tm.sampleSnapshot()
	if !s3.Paused || s3.UsedSeconds > 7205 {
		t.Fatalf("paused sample: paused=%v used=%d", s3.Paused, s3.UsedSeconds)
	}
	tm.budget.resume(time.Now())
}

// TestSnapshotEmptyRosterEncodesEmptyArray: a sample before any member is
// registered carries an empty members array — never null — and the
// watchdog cap of the configuration; a first round's used seconds of zero
// is a legitimate observation.
func TestSnapshotEmptyRosterEncodesEmptyArray(t *testing.T) {
	tm := &team{}
	tm.guard = guard{maxRun: time.Hour, noProgress: 10 * time.Minute}
	tm.budget.start = time.Now()
	s := tm.sampleSnapshot()
	if s == nil || s.Members == nil || len(s.Members) != 0 {
		t.Fatalf("empty roster sample: %+v, want an initialized empty member array", s)
	}
	if s.WatchdogSeconds != 600 {
		t.Fatalf("watchdog seconds = %d, want the configured cap 600", s.WatchdogSeconds)
	}
	if s.UsedSeconds > 1 || s.Paused {
		t.Fatalf("first-round sample: used=%d paused=%v, want about zero, unpaused", s.UsedSeconds, s.Paused)
	}
	if b, err := json.Marshal(s); err != nil || !strings.Contains(string(b), `"members":[]`) {
		t.Fatalf("empty roster must encode as [], got %s (%v)", b, err)
	}
}

// TestSnapshotBusyTeamLockYieldsNil: while the team works, the sampler
// gives up at once and the tick keeps its plain renewal — a snapshot never
// delays team work.
func TestSnapshotBusyTeamLockYieldsNil(t *testing.T) {
	tm := &team{}
	tm.guard = guard{maxRun: time.Hour, noProgress: 10 * time.Minute}
	tm.members = map[string]*member{"lead": {id: "lead", role: "lead"}}
	tm.mu.Lock() // team work in flight
	s := tm.sampleSnapshot()
	tm.mu.Unlock()
	if s != nil {
		t.Fatalf("a busy team lock must yield no sample, got %+v", s)
	}
}

// TestSnapshotSamplingConcurrentWithTeamWork: the run's own bookkeeping and
// the tick sampler take the same lock concurrently — under the race
// detector every yielded sample stays consistent: sorted ids, no
// credential-shaped id, the watchdog cap.
func TestSnapshotSamplingConcurrentWithTeamWork(t *testing.T) {
	tm := &team{}
	tm.guard = guard{maxRun: time.Hour, noProgress: 10 * time.Minute}
	tm.budget.start = time.Now()
	tm.members = map[string]*member{"lead": {id: "lead", role: "lead"}}
	tm.busy = map[string]bool{}
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			tm.mu.Lock()
			tm.order = []string{"a", "b"}
			tm.members["w1"] = &member{id: "w1", role: "worker", running: true}
			tm.mu.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()
	var samplers sync.WaitGroup
	for g := 0; g < 4; g++ {
		samplers.Add(1)
		go func() {
			defer samplers.Done()
			for i := 0; i < 100; i++ {
				s := tm.sampleSnapshot()
				if s == nil {
					continue // a busy lock legitimately yields no sample
				}
				for j := 1; j < len(s.Members); j++ {
					if s.Members[j-1].ID >= s.Members[j].ID {
						t.Errorf("member ids not strictly sorted: %v", s.Members)
						break
					}
				}
				if s.WatchdogSeconds != 600 {
					t.Errorf("watchdog seconds = %d, want the configured cap", s.WatchdogSeconds)
				}
			}
		}()
	}
	samplers.Wait()
	close(stop)
	writer.Wait()
}

// snapSink extends memSink with the Node client's optional registration:
// the Team registers its sampler when the run starts and must withdraw it
// when the run exits. Samples are taken from the goroutine that logs a
// member's tool_call and command events, so the lead and the worker sample
// each other's live state under the race detector. A busy team lock makes
// the sampler yield nil, so the sink retries briefly: a real run must
// always land its sample instead of racing the assertion.
type snapSink struct {
	memSink
	mu           sync.Mutex
	fn           func() *protocol.TeamSnapshot
	first        map[string]*protocol.TeamSnapshot // first sample per member
	firstCommand map[string]*protocol.TeamSnapshot // first sample per member at a command event
	lastLead     *protocol.TeamSnapshot
}

func (s *snapSink) SetTeamSnapshot(fn func() *protocol.TeamSnapshot) {
	s.mu.Lock()
	s.fn = fn
	s.mu.Unlock()
}

func (s *snapSink) Log(ctx context.Context, e protocol.Event) error {
	if e.Kind == "tool_call" || e.Kind == "command" {
		s.sample(e.Agent, e.Kind)
	}
	return s.memSink.Log(ctx, e)
}

func (s *snapSink) sample(agent, kind string) {
	s.mu.Lock()
	fn := s.fn
	s.mu.Unlock()
	if fn == nil {
		return
	}
	for i := 0; i < 100; i++ {
		snap := fn()
		if snap == nil {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.first == nil {
			s.first = map[string]*protocol.TeamSnapshot{}
		}
		if s.first[agent] == nil {
			s.first[agent] = snap
		}
		if kind == "command" {
			if s.firstCommand == nil {
				s.firstCommand = map[string]*protocol.TeamSnapshot{}
			}
			if s.firstCommand[agent] == nil {
				s.firstCommand[agent] = snap
			}
		}
		if agent == "lead" {
			s.lastLead = snap
		}
		return
	}
}

func (s *snapSink) snapshotFor(agent string) *protocol.TeamSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.first[agent]
}

func (s *snapSink) commandSampleFor(agent string) *protocol.TeamSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstCommand[agent]
}

func (s *snapSink) registered() func() *protocol.TeamSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fn
}

func membersOf(s *protocol.TeamSnapshot) []protocol.MemberSnapshot {
	if s == nil {
		return nil
	}
	return s.Members
}

// TestRunRegistersAndWithdrawsSnapshotSampler drives one real run whose
// sink offers the registration: both sessions are sampled live, the lead's
// later sample sees the settled roster in stable ID order, and the sampler
// is withdrawn before Run returns.
func TestRunRegistersAndWithdrawsSnapshotSampler(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/snap"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"verify"}]}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"verified with no commits"}}`})
	worker := fakeModelIn(t, bin, "worker", "git status --short", []string{
		`{"name":"cv_done","arguments":{"summary":"verified with no commits"}}`})
	sink := &snapSink{memSink: memSink{repo: repo}}
	models := protocol.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30, MaxRunSeconds: 3600}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	res, err := Run(ctx, j, models, dir, sink)
	if err != nil || res.Status != "no_changes" {
		t.Fatalf("run: %v %+v", err, res)
	}
	leadSnap := sink.snapshotFor("lead")
	devSnap := sink.snapshotFor("dev")
	if leadSnap == nil || devSnap == nil {
		t.Fatalf("no live samples: lead=%v dev=%v", leadSnap, devSnap)
	}
	if leadSnap.LimitSeconds != 3600 || leadSnap.RotateBytes != 128<<10 || leadSnap.UsedSeconds >= leadSnap.LimitSeconds || leadSnap.Paused {
		t.Fatalf("lead sample budget: %+v", leadSnap)
	}
	// Sampled from the tool_call event: the activity is already the
	// recognized tool label, the round is live and a tool is in flight.
	if got := membersOf(leadSnap); len(got) != 1 || got[0].ID != "lead" || got[0].State != "running" || got[0].Activity != "cv_assign" || !got[0].ToolActive || got[0].ContextBytes == 0 {
		t.Fatalf("lead first sample: %+v", got)
	}
	// Members leave in stable ID order, roster orders notwithstanding.
	if got := membersOf(devSnap); len(got) != 2 || got[0].ID != "dev" || got[1].ID != "lead" ||
		got[0].State != "running" || got[0].Activity != "cv_done" || !got[0].ToolActive {
		t.Fatalf("worker sample: %+v", got)
	}
	// The lead's latest sample (the closing no_changes tool call) sees the
	// settled roster: the worker is registered and idle again.
	sink.mu.Lock()
	last := sink.lastLead
	sink.mu.Unlock()
	var dev *protocol.MemberSnapshot
	for i := range membersOf(last) {
		if last.Members[i].ID == "dev" {
			dev = &last.Members[i]
		}
	}
	if last == nil || len(last.Members) != 2 || dev == nil || dev.State != "idle" {
		t.Fatalf("lead last sample: %+v", last)
	}
	if sink.registered() != nil {
		t.Fatal("sampler not withdrawn after the run exited")
	}
}

// TestSnapshotRunNamesCommandWithoutArguments drives a real cv_exec round:
// the command event's sample names the recognized head — never the
// arguments — and no sample of the whole run ever carries the secret the
// command line contained.
func TestSnapshotRunNamesCommandWithoutArguments(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/snapexec"
	secret := "ghp_CommandSecretValue123456789"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"scratch only"}}`})
	worker := fakeModelIn(t, bin, "dev", "", []string{
		`{"name":"cv_exec","arguments":{"command":"git status --short #` + secret + `"}}`,
		`{"name":"cv_done","arguments":{"summary":"ok"}}`})
	sink := &snapSink{memSink: memSink{repo: repo}}
	models := protocol.Models{Lead: lead, Worker: worker, ShellFallback: []string{worker[0]}, TimeoutSeconds: 30, MaxRunSeconds: 3600}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	res, err := Run(ctx, j, models, dir, sink)
	if err != nil || res.Status != "no_changes" {
		t.Fatalf("run: %v %+v", err, res)
	}
	// The first command event is `git status`'s started event, whose
	// activity is already the recognized head, not the tool name.
	dev := sink.commandSampleFor("dev")
	if dev == nil {
		t.Fatal("no sample landed at the worker's command event")
	}
	var act string
	for _, m := range membersOf(dev) {
		if m.ID == "dev" {
			act = m.Activity
		}
	}
	if act != "git status" {
		t.Fatalf("worker activity at the command event = %q, want %q", act, "git status")
	}
	// No sample of the whole run — tool call, command, or the lead's last
	// view — ever carries the command line's secret.
	sink.mu.Lock()
	all := append([]*protocol.TeamSnapshot{}, sink.first["dev"], sink.first["lead"], sink.firstCommand["dev"], sink.lastLead)
	sink.mu.Unlock()
	for _, s := range all {
		if s == nil {
			continue
		}
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("sample must encode: %v", err)
		}
		if strings.Contains(string(b), secret) {
			t.Fatalf("a sample leaks the command secret: %s", b)
		}
	}
	if sink.registered() != nil {
		t.Fatal("sampler not withdrawn after the run exited")
	}
}

// TestSnapshotRunWithoutRegistrarUnchanged: a sink that does not offer the
// registration keeps the old path — no registration attempt, no panic, an
// ordinary result.
func TestSnapshotRunWithoutRegistrarUnchanged(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/plain"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to change"}}`})
	res, err := Run(t.Context(), j, protocol.Models{Lead: lead, TimeoutSeconds: 30}, dir, &memSink{repo: repo})
	if err != nil || res.Status != "no_changes" {
		t.Fatalf("run: %v %+v", err, res)
	}
}

// TestTeamSampleSnapshotUnlimitedBudget: with no total-run limit
// (max_run_seconds unset or 0) the run clock is still reported — the
// elapsed active time stays visible while limit_seconds stays 0 and must
// never be misread as a zero-second bound or an immediate stop.
func TestTeamSampleSnapshotUnlimitedBudget(t *testing.T) {
	now := time.Now()
	tm := &team{}
	tm.guard = guard{maxRun: 0, noProgress: 10 * time.Minute, rotateBytes: 128 << 10}
	tm.budget.start = now.Add(-2 * time.Hour)
	tm.members = map[string]*member{
		"lead": {id: "lead", role: "lead", sessStart: now.Add(-90 * time.Second)},
	}
	snap := tm.sampleSnapshot()
	if snap == nil {
		t.Fatal("an idle team lock must yield a sample")
	}
	if snap.LimitSeconds != 0 {
		t.Fatalf("limit seconds = %d, want 0 for an unlimited run", snap.LimitSeconds)
	}
	if snap.UsedSeconds < 7195 || snap.UsedSeconds > 7205 {
		t.Fatalf("used seconds = %d, want about 7200", snap.UsedSeconds)
	}
	if snap.Paused {
		t.Fatal("the run clock must not read paused without a human wait")
	}
}
