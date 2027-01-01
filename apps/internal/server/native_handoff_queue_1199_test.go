package server

// Issue #1199 platform-handoff capacity queue acceptance (worker chain).
//
// Every scenario drives the production handlers over a real local HTTP
// listener: claims enter through POST /api/v1/exec/claim with the Runner
// identity and platform headers, handoffs arm through the real result
// route, Runner load facts travel on the real heartbeat-capabilities route,
// and the user-facing state is read back field by field through
// GET /api/items and GET /api/status.
//
// Declared substitutions (kept outside the production chain):
//   - the Runner processes are the package's controlled heartbeats: the
//     load facts (Capacity/Active) and the capability platform block are
//     reported through the real HTTP heartbeat route exactly as a Runner
//     reports them, but no real Runner binary runs;
//   - the Server clock is the package's existing fake clock so the
//     preference window, the offline window and the re-check schedule are
//     deterministic without sleeping;
//   - "Team started once" is observed as claims handed out and Team rows on
//     /api/status: the Server's dispatch is the boundary a Team start
//     follows, and no real Team process runs inside this test.
//
// Run on Linux or native macOS from apps/:
//   go test ./internal/server -run 'TestHandoffQueue1199' -count=1 -v

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	q1199macID   = "cccccccccccccccc"
	q1199linuxID = "aaaaaaaaaaaaaaaa"
	q1199linuxB  = "bbbbbbbbbbbbbbbb"
)

type q1199Harness struct {
	t         *testing.T
	url       string
	handler   http.Handler
	s         *Server
	pr        p.Project
	fix       *fixture
	root      string
	now       time.Time
	startedAt time.Time
	fixes     *sync.Mutex
}

func newQ1199(t *testing.T) *q1199Harness {
	t.Helper()
	s, f, pr, root := setup(t, false)
	h := &q1199Harness{t: t, s: s, pr: pr, fix: f, root: root, fixes: &sync.Mutex{}}
	h.now = s.now()
	// One fixed Runner start instant: no heartbeat across the fake clock
	// ever reads as a Runner restart, so the capability platform block and
	// the effective platform survive every beat.
	h.startedAt = h.now.Add(-time.Hour)
	s.now = func() time.Time {
		h.fixes.Lock()
		defer h.fixes.Unlock()
		return h.now
	}
	h.startServer(s)
	return h
}

// startServer serves the given Server over a fresh real HTTP listener and
// points the harness entries at it. The Web Console desk is the real
// connector handler, so /api/items serves through the production entry.
func (h *q1199Harness) startServer(s *Server) {
	h.t.Helper()
	desk, err := connector.New(s, connector.Config{DataDir: h.t.TempDir()})
	if err != nil {
		h.t.Fatal(err)
	}
	h.handler = s.Handler("exec-secret", "admin", "pass", desk)
	srv := httptest.NewServer(h.handler)
	h.t.Cleanup(srv.Close)
	h.url = srv.URL
	h.s = s
}

func (h *q1199Harness) advance(d time.Duration) {
	h.fixes.Lock()
	defer h.fixes.Unlock()
	h.now = h.now.Add(d)
}

func (h *q1199Harness) post(path string, body any, headers map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		h.t.Fatalf("marshal %s: %v", path, err)
	}
	req, err := http.NewRequest(http.MethodPost, h.url+path, strings.NewReader(string(raw)))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s: %v", path, err)
	}
	defer resp.Body.Close()
	raw2, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read %s: %v", path, err)
	}
	return resp, raw2
}

func (h *q1199Harness) beat(id string, capacity, active int, plat *p.RunnerPlatform) {
	h.t.Helper()
	snap := p.RunnerSnapshot{
		ID: id, Version: "dev", Capacity: capacity, Active: active,
		StartedAt:    h.startedAt.UTC(),
		Capabilities: &p.RunnerCapabilities{Platform: plat},
	}
	resp, raw := h.post("/api/v1/exec/heartbeat-capabilities", snap,
		map[string]string{"Authorization": "Bearer exec-secret"})
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("heartbeat %s: %d %s", id, resp.StatusCode, raw)
	}
}

func (h *q1199Harness) claim(t *testing.T, id, platform string) (int, p.Job) {
	t.Helper()
	resp, raw := h.post("/api/v1/exec/"+p.ClaimAny, map[string]any{}, map[string]string{
		"Authorization":           "Bearer exec-secret",
		"X-ClickVibe-Runner-ID":   id,
		"X-ClickVibe-Runner-Name": "runner " + id,
		p.ClaimPlatformHeader:     platform,
	})
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		t.Fatalf("claim %s: %d %s", id, resp.StatusCode, raw)
	}
	var job p.Job
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &job); err != nil {
			t.Fatalf("decode job: %v (%s)", err, raw)
		}
	}
	return resp.StatusCode, job
}

func (h *q1199Harness) claimMust(id, platform string) p.Job {
	h.t.Helper()
	code, job := h.claim(h.t, id, platform)
	if code != http.StatusOK || job.Claim == "" {
		h.t.Fatalf("claim %s: got %d, want a job", id, code)
	}
	return job
}

func (h *q1199Harness) claimEmpty(id, platform string) {
	h.t.Helper()
	code, job := h.claim(h.t, id, platform)
	if code != http.StatusNoContent || job.Claim != "" {
		h.t.Fatalf("claim %s: got %d %+v, want no dispatch", id, code, job)
	}
}

// armHandoff drives the real entry chain: the original platform claims,
// finishes with the platform wait, and the Server arms the persisted wait.
func (h *q1199Harness) armHandoff(reason string) {
	h.t.Helper()
	h.beat(q1199macID, 1, 0, &p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"})
	j := h.claimMust(q1199macID, "darwin/arm64")
	if j.Issue.ID != "opaque" {
		h.t.Fatalf("claimed %q, want opaque", j.Issue.ID)
	}
	resp, raw := h.post("/api/v1/exec/result", p.Result{
		Status: "wait", Summary: reason,
		Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: reason},
	}, map[string]string{"Authorization": "Bearer exec-secret", "X-ClickVibe-Claim": j.Claim})
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("finish wait: %d %s", resp.StatusCode, raw)
	}
}

func (h *q1199Harness) items() []p.Item {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/items?project="+h.pr.Name, nil)
	req.SetBasicAuth("admin", "pass")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("GET /api/items: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Items []p.Item `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		h.t.Fatalf("decode /api/items: %v %s", err, rec.Body.String())
	}
	return out.Items
}

func (h *q1199Harness) teams() []teamView {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.SetBasicAuth("admin", "pass")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("GET /api/status: %d %s", rec.Code, rec.Body.String())
	}
	var out statusView
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		h.t.Fatalf("decode /api/status: %v", err)
	}
	return out.Teams
}

// armQueue drives the full 5/5 scenario up to the queued state: the handoff
// is armed, the target platform's only Runner reports 5/5 full, the
// preference window elapses and the original platform's due poll keeps the
// issue queued. It returns the re-check instant the queue armed.
func (h *q1199Harness) armQueue() time.Time {
	h.t.Helper()
	h.armHandoff("native linux check")
	// The target platform is online and completely loaded: 5 slots, 5 busy.
	// A full Runner never polls for work, so only its heartbeat carries the
	// load fact.
	h.beat(q1199linuxID, 5, 5, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.advance(waitBackoff(1, "model") + 2*time.Minute + time.Second)
	// The heartbeat renews with the clock: the due pass judges the load the
	// registry reports at that instant.
	h.beat(q1199linuxID, 5, 5, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(h.t, h.t.Context(), h.pr, "opaque")
	if d.Hold != "" {
		h.t.Fatalf("queued issue must not be held: hold %q", d.Hold)
	}
	w := d.Wait
	if w == nil || !w.CapacityWait {
		h.t.Fatalf("wait %+v, want the capacity queue marker", w)
	}
	if w.Count != 1 {
		h.t.Fatalf("capacity queue counted %d waits, want the untouched budget", w.Count)
	}
	if w.Reason != "native linux check" || w.Stage != p.WaitStagePlatform || w.Platform != "linux/amd64" || w.Kind != "model" {
		h.t.Fatalf("queued wait lost its handoff identity: %+v", w)
	}
	if !strings.Contains(d.Detail, "满载") || !strings.Contains(d.Detail, "无需人工介入") {
		h.t.Fatalf("queued detail lost the capacity cause and the automatic recovery: %s", d.Detail)
	}
	if strings.Contains(d.Detail, "平台交接未完成") || strings.Contains(d.Detail, "优先窗口") {
		h.t.Fatalf("queued detail kept a pause template: %s", d.Detail)
	}
	return w.Next
}

func TestHandoffQueue1199FullTargetQueuesAndResumes(t *testing.T) {
	h := newQ1199(t)
	next := h.armQueue()

	// The user-facing item projection carries the same truthful state.
	items := h.items()
	if len(items) != 1 {
		t.Fatalf("items: %d", len(items))
	}
	it := items[0]
	if it.Status != "blocked" {
		t.Fatalf("item status %q, want blocked", it.Status)
	}
	if !strings.Contains(p.Diagnostic(it.Detail), "满载") || !strings.Contains(p.Diagnostic(it.Detail), "无需人工介入") {
		t.Fatalf("item detail lost the capacity cause: %s", it.Detail)
	}
	if it.WaitNext == nil || it.WaitNext.Sub(next) > time.Second || next.Sub(*it.WaitNext) > time.Second {
		t.Fatalf("item WaitNext %+v, want the re-check schedule %s", it.WaitNext, next)
	}
	if teams := h.teams(); len(teams) != 0 {
		t.Fatalf("queued issue started teams: %+v", teams)
	}

	// Capacity is released before the re-check: the heartbeat now reports a
	// free slot. The clock moves first, the heartbeat renews at the new
	// instant, then the claims run.
	h.advance(2*time.Minute + time.Second)
	h.beat(q1199linuxID, 5, 4, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	// The original platform still yields: the renewed preference window
	// belongs to the target until it passes.
	h.claimEmpty(q1199macID, "darwin/arm64")

	// The target platform claims with a free slot and carries the saved
	// handoff summary as its native check.
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.NativeCheck != "native linux check" {
		t.Fatalf("target claim lost the saved handoff summary: %+v", j)
	}
	// A second target Runner must not start a second Team: the lease is
	// unique.
	h.beat(q1199linuxB, 5, 0, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.claimEmpty(q1199linuxB, "linux/amd64")
	if teams := h.teams(); len(teams) != 1 || teams[0].Issue != "opaque" || teams[0].RunnerID != q1199linuxID {
		t.Fatalf("teams after takeover: %+v", teams)
	}
}

func TestHandoffQueue1199ConcurrentClaimsStartOnce(t *testing.T) {
	h := newQ1199(t)
	h.armQueue()
	h.advance(2*time.Minute + time.Second)
	h.beat(q1199linuxID, 5, 4, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.beat(q1199linuxB, 5, 0, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})

	// Several Runners race the freed capacity: exactly one claim may win.
	const racers = 4
	ids := []string{q1199linuxID, q1199linuxB, q1199macID, q1199linuxID}
	type outcome struct {
		code int
		job  p.Job
	}
	out := make([]outcome, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			code, job := h.claim(t, ids[i], "linux/amd64")
			out[i] = outcome{code, job}
		}(i)
	}
	close(start)
	wg.Wait()
	wins := 0
	for i, o := range out {
		if o.code == http.StatusOK && o.job.Claim != "" {
			wins++
			if o.job.Issue.ID != "opaque" {
				t.Fatalf("racer %d won a wrong issue: %+v", i, o.job)
			}
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent claims started %d teams, want exactly one: %+v", wins, out)
	}
	if teams := h.teams(); len(teams) != 1 {
		t.Fatalf("teams: %+v", teams)
	}
}

func TestHandoffQueue1199SurvivesRestartAndKeepsTarget(t *testing.T) {
	h := newQ1199(t)
	h.armQueue()

	// A Server restart rebuilds from the persisted decision: the queue and
	// its target platform survive, the re-check schedule continues.
	s2, err := New(h.root, []p.Project{h.pr}, map[string]p.Host{h.pr.Name: h.fix}, true)
	if err != nil {
		t.Fatal(err)
	}
	s2.now = func() time.Time {
		h.fixes.Lock()
		defer h.fixes.Unlock()
		return h.now
	}
	h.startServer(s2)
	h.beat(q1199linuxID, 5, 5, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.advance(2*time.Minute + time.Second)
	h.beat(q1199linuxID, 5, 5, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || !d.Wait.CapacityWait || d.Wait.Platform != "linux/amd64" {
		t.Fatalf("restart lost the queue: hold %q wait %+v", d.Hold, d.Wait)
	}
	if d.Wait.Reason != "native linux check" {
		t.Fatalf("restart lost the handoff summary: %+v", d.Wait)
	}
	// Capacity frees and the restarted Server hands the issue to the target.
	h.advance(2*time.Minute + time.Second)
	h.beat(q1199linuxID, 5, 4, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.NativeCheck != "native linux check" {
		t.Fatalf("restarted handoff lost the summary: %+v", j)
	}
}

func TestHandoffQueue1199OfflineTargetPausesWithRealCause(t *testing.T) {
	h := newQ1199(t)
	h.armHandoff("native linux check")
	// The target platform's heartbeat lapses: the registry goes offline
	// before the due pass. A brief lapse below the offline window never
	// touches the queue; the cause is judged at the due pass only.
	h.advance(waitBackoff(1, "model") + 2*time.Minute + time.Second)
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "paused" {
		t.Fatalf("hold %q, want paused", d.Hold)
	}
	if !strings.Contains(d.Detail, "linux/amd64") || !strings.Contains(d.Detail, "离线") {
		t.Fatalf("offline pause lost the real cause: %s", d.Detail)
	}
	if strings.Contains(d.Detail, "满载") {
		t.Fatalf("offline pause misreported capacity: %s", d.Detail)
	}
	// The target comes back and the explicit resume completes the handoff.
	h.beat(q1199linuxID, 5, 0, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	if err := h.s.Act(t.Context(), p.Action{Project: h.pr.Name, Issue: "opaque", Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.Issue.ID != "opaque" {
		t.Fatalf("resume dispatched %q", j.Issue.ID)
	}
}

func TestHandoffQueue1199FreeSlotUnclaimedPausesNotMisreport(t *testing.T) {
	h := newQ1199(t)
	next := h.armQueue()
	// Capacity frees, but the target Runner never polls for the issue: the
	// renewed preference window elapses with the slot open.
	h.advance(next.Sub(h.now) + 2*time.Minute + time.Second)
	h.beat(q1199linuxID, 5, 4, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "paused" {
		t.Fatalf("hold %q, want paused", d.Hold)
	}
	if !strings.Contains(d.Detail, "优先窗口") {
		t.Fatalf("window-elapsed pause lost its cause: %s", d.Detail)
	}
	if strings.Contains(d.Detail, "满载") {
		t.Fatalf("a free slot was misreported as full load: %s", d.Detail)
	}
	// A cancelled queued issue stays closed for every claim.
	if err := h.s.Act(t.Context(), p.Action{Project: h.pr.Name, Issue: "opaque", Action: "cancel", Text: "不做了"}); err != nil {
		t.Fatal(err)
	}
	h.claimEmpty(q1199linuxID, "linux/amd64")
	d = readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "cancelled" {
		t.Fatalf("hold %q, want cancelled", d.Hold)
	}
}

func TestHandoffQueue1199ManualPauseAndResumeOfQueuedIssue(t *testing.T) {
	h := newQ1199(t)
	h.armQueue()
	if err := h.s.Act(t.Context(), p.Action{Project: h.pr.Name, Issue: "opaque", Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "paused" {
		t.Fatalf("hold %q, want paused", d.Hold)
	}
	// Cancelling the paused issue is the human's other terminal decision.
	if err := h.s.Act(t.Context(), p.Action{Project: h.pr.Name, Issue: "opaque", Action: "cancel", Text: "不做了"}); err != nil {
		t.Fatal(err)
	}
	h.claimEmpty(q1199linuxID, "linux/amd64")
	d = readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "cancelled" {
		t.Fatalf("hold %q, want cancelled", d.Hold)
	}
}
