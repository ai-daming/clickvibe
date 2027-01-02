package server

// Issue #1199 platform-handoff adjudication acceptance (worker chain).
//
// Every scenario drives the production handlers over a real local HTTP
// listener: claims enter through POST /api/v1/exec/claim with the Runner
// identity and platform headers, handoffs arm through the real result
// route, Runner load and capability facts travel on the real
// heartbeat-capabilities route, and the user-facing state is read back
// field by field through GET /api/items and GET /api/status.
//
// Declared substitutions (kept outside the production chain):
//   - the Runner processes are the package's controlled heartbeats: the
//     load facts (Capacity/Active) and the capability blocks are reported
//     through the real HTTP heartbeat route exactly as a Runner reports
//     them, but no real Runner binary runs;
//   - the Server clock is the package's existing fake clock so the armed
//     backoff and the offline window are deterministic without sleeping;
//     after a slot is released no artificial time advance is ever needed —
//     the first claim pass hands the issue out;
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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	q1199macID   = "cccccccccccccccc"
	q1199macB    = "eeeeeeeeeeeeeeee"
	q1199linuxID = "aaaaaaaaaaaaaaaa"
	q1199linuxB  = "bbbbbbbbbbbbbbbb"
	q1199linuxC  = "dddddddddddddddd"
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

// beat reports a heartbeat with a declared platform block.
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

// beatUnknown reports a heartbeat with no capability block at all: the
// Runner declares nothing — an unknown condition, never a judged fact.
func (h *q1199Harness) beatUnknown(id string, capacity, active int) {
	h.t.Helper()
	snap := p.RunnerSnapshot{ID: id, Version: "dev", Capacity: capacity, Active: active, StartedAt: h.startedAt.UTC()}
	resp, raw := h.post("/api/v1/exec/heartbeat-capabilities", snap,
		map[string]string{"Authorization": "Bearer exec-secret"})
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("heartbeat %s: %d %s", id, resp.StatusCode, raw)
	}
}

// claudeCaps builds a declared capability block whose claude CLI probe is
// concluded available, configured and sandboxed, with the given model
// catalog — the minimum live fact set a model requirement judges.
func claudeCaps(plat *p.RunnerPlatform, models []string) *p.RunnerCapabilities {
	return &p.RunnerCapabilities{
		Platform: plat,
		CLITools: []p.CLIToolObservation{{
			Name: "claude", State: p.ObservationAvailable,
			Auth:    &p.CLIToolAuth{State: p.AuthConfigured},
			Sandbox: &p.SandboxObservation{State: p.ObservationAvailable},
		}},
		ModelCatalog: []p.CLIModels{{CLI: "claude", Models: models}},
	}
}

// beatCap reports a heartbeat with a full declared capability block.
func (h *q1199Harness) beatCap(id string, capacity, active int, caps *p.RunnerCapabilities) {
	h.t.Helper()
	snap := p.RunnerSnapshot{ID: id, Version: "dev", Capacity: capacity, Active: active, StartedAt: h.startedAt.UTC(), Capabilities: caps}
	resp, raw := h.post("/api/v1/exec/heartbeat-capabilities", snap,
		map[string]string{"Authorization": "Bearer exec-secret"})
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("heartbeat %s: %d %s", id, resp.StatusCode, raw)
	}
}

// requireModel writes the project identity catalog before its first read:
// the demo project's local identity resolves to one concrete CLI → model
// requirement, so the fleet's live capability facts judge every Runner.
func (h *q1199Harness) requireModel(cli, model string) {
	h.t.Helper()
	cat := map[string]any{
		"initialized": true,
		"global":      map[string]any{},
		"projects": map[string]any{
			h.pr.Name: map[string]any{
				"local": []map[string]any{{
					"id": "builder", "name": "builder", "role": "worker",
					"model": map[string]string{"cli": cli, "model": model},
				}},
			},
		},
	}
	raw, err := json.Marshal(cat)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.root, "identities.json"), raw, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// proveCPUCondition configures the project's checks and commits a proved
// hard cpu=arm64 condition into its baseline: the exact tree the next
// dispatch would run on excludes every amd64 machine.
func (h *q1199Harness) proveCPUCondition() {
	h.t.Helper()
	h.pr.Checks = [][]string{{"npm", "ci"}}
	h.s.projects[h.pr.Name] = h.pr
	write(h.t, h.pr.Path, "package.json", `{"engines":{"cpu":["arm64"]}}`)
	h.fix.base = commitAll(h.t, h.pr)
}

// dropCPUCondition moves the baseline onto a commit without the condition:
// the same Runner re-judges against the changed tree on the next pass.
func (h *q1199Harness) dropCPUCondition() {
	h.t.Helper()
	write(h.t, h.pr.Path, "package.json", `{"name":"demo"}`)
	h.fix.base = commitAll(h.t, h.pr)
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
	h.finishHandoff(reason)
}

// finishHandoff arms the handoff from an already-registered original Runner
// — used when the harness has reported richer capability facts for it.
func (h *q1199Harness) finishHandoff(reason string) {
	h.t.Helper()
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

// armQueued drives the full scenario up to the queued state: the handoff
// is armed, the target platform's only Runner reports 5/5 full, the armed
// backoff elapses and the original platform's due poll keeps the issue
// queued on the adjudicated wait. The wait's own schedule stays untouched.
func (h *q1199Harness) armQueued() time.Time {
	h.t.Helper()
	h.armHandoff("native linux check")
	// The target platform is online and completely loaded: 5 slots, 5 busy.
	// A full Runner never polls for work, so only its heartbeat carries the
	// load fact.
	h.beat(q1199linuxID, 5, 5, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.advance(waitBackoff(1, "model") + time.Second)
	// The heartbeat renews with the clock: the due pass judges the load the
	// registry reports at that instant.
	h.beat(q1199linuxID, 5, 5, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(h.t, h.t.Context(), h.pr, "opaque")
	if d.Hold != "" {
		h.t.Fatalf("queued issue must not be held: hold %q", d.Hold)
	}
	w := d.Wait
	if w == nil || w.Count != 1 || w.Load == "" {
		h.t.Fatalf("wait %+v, want the queued handoff phrase on an untouched budget", w)
	}
	if w.Reason != "native linux check" || w.Stage != p.WaitStagePlatform || w.Platform != "linux/amd64" || w.Kind != "model" {
		h.t.Fatalf("queued wait lost its handoff identity: %+v", w)
	}
	if !strings.Contains(w.Load, "合格但满载 1 台") || strings.Contains(w.Load, "满载 2") {
		h.t.Fatalf("queued phrase lost the observed load: %s", w.Load)
	}
	if !strings.Contains(d.Detail, "无需人工介入") {
		h.t.Fatalf("queued detail lost the automatic recovery: %s", d.Detail)
	}
	if strings.Contains(d.Detail, "平台交接未完成") || strings.Contains(d.Detail, "优先窗口") {
		h.t.Fatalf("queued detail kept a pause template: %s", d.Detail)
	}
	return w.Next
}

// The full target is a temporary load, not a missing target: the issue
// stays queued with progress kept, no slot consumed, no Team started and
// no failure counted — and a released slot is taken by the target's very
// next claim pass, with no artificial time advance after the release.
func TestHandoffQueue1199FullTargetQueuesAndResumes(t *testing.T) {
	h := newQ1199(t)
	h.armQueued()

	// The user-facing item projection carries the same truthful state and
	// no fake re-check clock.
	items := h.items()
	if len(items) != 1 {
		t.Fatalf("items: %d", len(items))
	}
	it := items[0]
	if it.Status != "blocked" {
		t.Fatalf("item status %q, want blocked", it.Status)
	}
	if !strings.Contains(p.Diagnostic(it.Detail), "合格但满载") || !strings.Contains(p.Diagnostic(it.Detail), "无需人工介入") {
		t.Fatalf("item detail lost the adjudicated cause: %s", it.Detail)
	}
	if it.WaitNext != nil {
		t.Fatalf("item WaitNext %+v, want no fake re-check clock", *it.WaitNext)
	}
	if teams := h.teams(); len(teams) != 0 {
		t.Fatalf("queued issue started teams: %+v", teams)
	}

	// Capacity is released: the heartbeat now reports a free slot. The very
	// next claim pass hands the issue out — no clock advance.
	h.beat(q1199linuxID, 5, 4, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	// The original platform still yields: the target keeps the issue until
	// it actually claims.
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
	h.armQueued()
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
	h.armQueued()

	// A Server restart rebuilds from the persisted decision: the queue and
	// its target platform survive. The restarted registry is empty — the
	// target platform was never observed in it — so the queue names the
	// platform unobserved, an automatic wait, never a pause and never a
	// proved offline verdict (#1199).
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
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Platform != "linux/amd64" || d.Wait.Reason != "native linux check" {
		t.Fatalf("restart lost the queue: hold %q wait %+v", d.Hold, d.Wait)
	}
	if !strings.Contains(d.Wait.Load, "未观测") || strings.Contains(d.Wait.Load, "离线") {
		t.Fatalf("restart queue misjudged the empty registry: %s", func() string {
			if d.Wait != nil {
				return d.Wait.Load
			}
			return ""
		}())
	}
	// The target returns with a free slot and the restarted Server hands
	// the issue over — no clock advance, no human step.
	h.beat(q1199linuxID, 5, 4, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.NativeCheck != "native linux check" {
		t.Fatalf("restarted handoff lost the summary: %+v", j)
	}
}

// An offline target is an automatic wait: the due pass keeps the handoff
// with the real cause, and the target's return completes it without any
// human step.
func TestHandoffQueue1199OfflineTargetAutoWaitsAndReturns(t *testing.T) {
	h := newQ1199(t)
	h.armHandoff("native linux check")
	// The target platform registers fully loaded, then its heartbeat
	// lapses before the due pass: the registry still attributes the
	// platform, and every attributed Runner's heartbeat is expired — the
	// proved offline verdict. A brief lapse below the offline window never
	// touches the queue; the cause is judged at the due pass only.
	h.beat(q1199linuxID, 5, 5, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.advance(waitBackoff(1, "model") + runnerOfflineAfter + time.Second)
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" {
		t.Fatalf("hold %q, want an automatic wait", d.Hold)
	}
	if !strings.Contains(d.Detail, "linux/amd64") || !strings.Contains(d.Detail, "离线") {
		t.Fatalf("offline wait lost the real cause: %s", d.Detail)
	}
	if strings.Contains(d.Detail, "满载") || strings.Contains(d.Detail, "平台交接未完成") {
		t.Fatalf("offline wait misreported the fleet or kept a pause template: %s", d.Detail)
	}
	// The target comes back and completes the handoff directly — no resume.
	h.beat(q1199linuxID, 5, 0, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.Issue.ID != "opaque" || j.NativeCheck != "native linux check" {
		t.Fatalf("offline return dispatched %q", j.Issue.ID)
	}
}

// A released slot the target never polls for stays an automatic wait that
// names the open slot — never a window-elapsed pause — and an explicit
// human cancel still ends it.
func TestHandoffQueue1199FreeSlotUnclaimedAutoWaitsAndCancels(t *testing.T) {
	h := newQ1199(t)
	h.armQueued()
	// Capacity frees, but the target Runner never polls for the issue.
	h.beat(q1199linuxID, 5, 4, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("wait %+v hold %q, want the untouched queued handoff", d.Wait, d.Hold)
	}
	if !strings.Contains(d.Detail, "合格且有空位 1 台") {
		t.Fatalf("queue line lost the open slot: %s", d.Detail)
	}
	if strings.Contains(d.Detail, "优先窗口") || strings.Contains(d.Detail, "平台交接未完成") {
		t.Fatalf("queue line kept a pause template: %s", d.Detail)
	}
	items := h.items()
	if len(items) != 1 || items[0].Status != "blocked" || items[0].WaitNext != nil {
		t.Fatalf("item projection: %+v", items)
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

// The explicit human pause and resume of a queued issue keep working: the
// pause holds every claim, the resume re-opens the handoff and the target
// takes the issue.
func TestHandoffQueue1199ManualPauseAndResumeOfQueuedIssue(t *testing.T) {
	h := newQ1199(t)
	h.armQueued()
	if err := h.s.Act(t.Context(), p.Action{Project: h.pr.Name, Issue: "opaque", Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	h.claimEmpty(q1199macID, "darwin/arm64")
	h.claimEmpty(q1199linuxID, "linux/amd64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "paused" {
		t.Fatalf("hold %q, want paused", d.Hold)
	}
	if err := h.s.Act(t.Context(), p.Action{Project: h.pr.Name, Issue: "opaque", Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	h.beat(q1199linuxID, 5, 0, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.Issue.ID != "opaque" {
		t.Fatalf("resume dispatched %q", j.Issue.ID)
	}
}

// A full target platform whose every Runner the issue's proved platform
// condition excludes is a proved mismatch, never a合格满载: the platform
// string alone never confirms eligibility. The queue names the mismatch,
// the mismatched Runner never claims, and a changed baseline recovers the
// same Runner into an eligible full load that then hands the issue over.
func TestHandoffQueue1199FullButConditionMismatchRecovers(t *testing.T) {
	h := newQ1199(t)
	h.proveCPUCondition()
	h.armHandoff("native linux check")
	h.beat(q1199linuxID, 5, 5, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.advance(waitBackoff(1, "model") + time.Second)
	h.beat(q1199linuxID, 5, 5, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("wait %+v hold %q, want the queued handoff", d.Wait, d.Hold)
	}
	if !strings.Contains(d.Wait.Load, "明确能力不符 1 台") || strings.Contains(d.Wait.Load, "满载") {
		t.Fatalf("a condition-excluded full Runner was misreported as eligible load: %s", d.Wait.Load)
	}
	// The mismatched Runner's real claim is refused by admission too.
	h.claimEmpty(q1199linuxID, "linux/amd64")

	// The baseline changes: the same Runner re-judges as eligible against
	// the changed tree, its full load queues the issue again, and the
	// released slot hands the issue over on the next pass.
	h.dropCPUCondition()
	h.claimEmpty(q1199macID, "darwin/arm64")
	if d := readDecisionOr(t, t.Context(), h.pr, "opaque"); !strings.Contains(d.Wait.Load, "合格但满载 1 台") {
		t.Fatalf("changed baseline did not re-judge the Runner eligible: %s", d.Wait.Load)
	}
	h.beat(q1199linuxID, 5, 4, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.NativeCheck != "native linux check" {
		t.Fatalf("recovered claim lost the summary: %+v", j)
	}
}

// Eligible-full and provably-ineligible-idle Runners of one target platform
// are shown as two separate known categories: the ineligible idle Runner
// never takes the issue despite its free slot, and the queue never reads
// one full Runner as a confirmed whole fleet.
func TestHandoffQueue1199MixedEligibleFullAndIneligibleIdle(t *testing.T) {
	h := newQ1199(t)
	h.requireModel("claude", "opus-4")
	// The original platform's Runner satisfies the requirement, so the
	// project gate lets the handoff arm at all.
	h.beatCap(q1199macID, 1, 0, claudeCaps(&p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"}, []string{"opus-4"}))
	h.finishHandoff("native linux check")
	// Target Runner A: requirement satisfied, 5/5 full.
	h.beatCap(q1199linuxID, 5, 5, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	// Target Runner B: live facts prove the required model absent — idle,
	// but provably ineligible.
	h.beatCap(q1199linuxB, 5, 0, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"other-model"}))
	h.advance(waitBackoff(1, "model") + time.Second)
	h.beatCap(q1199linuxID, 5, 5, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	h.beatCap(q1199linuxB, 5, 0, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"other-model"}))
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("wait %+v hold %q, want the queued handoff", d.Wait, d.Hold)
	}
	if !strings.Contains(d.Wait.Load, "合格但满载 1 台") || !strings.Contains(d.Wait.Load, "明确能力不符 1 台") {
		t.Fatalf("mixed fleet lost its two known categories: %s", d.Wait.Load)
	}
	if strings.Contains(d.Wait.Load, "事实不足") || strings.Contains(d.Wait.Load, "满载 2") {
		t.Fatalf("mixed fleet invented unknown or over-counted load: %s", d.Wait.Load)
	}
	// The ineligible idle Runner's claim is refused despite its free slot,
	// the page data stays visible and recoverable, and no Team starts.
	h.claimEmpty(q1199linuxB, "linux/amd64")
	items := h.items()
	if len(items) != 1 || items[0].Status != "blocked" ||
		!strings.Contains(p.Diagnostic(items[0].Detail), "明确能力不符") {
		t.Fatalf("item projection lost the mixed cause: %+v", items)
	}
	if teams := h.teams(); len(teams) != 0 {
		t.Fatalf("queued issue started teams: %+v", teams)
	}
	// Only the eligible Runner's release hands the issue over.
	h.beatCap(q1199linuxID, 5, 4, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.NativeCheck != "native linux check" {
		t.Fatalf("eligible claim lost the summary: %+v", j)
	}
}

// A full target Runner whose facts prove nothing — no platform declaration,
// no capability block — stays 事实不足待确认: the queue must not read a full
// load or a platform match as a confirmed eligible fleet.
func TestHandoffQueue1199EvidenceThinFullStaysUnconfirmed(t *testing.T) {
	h := newQ1199(t)
	h.requireModel("claude", "opus-4")
	h.beatCap(q1199macID, 1, 0, claudeCaps(&p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"}, []string{"opus-4"}))
	h.finishHandoff("native linux check")
	// Target Runner C: 5/5 full by heartbeat, but it declares nothing.
	h.beatUnknown(q1199linuxC, 5, 5)
	h.advance(waitBackoff(1, "model") + time.Second)
	h.beatUnknown(q1199linuxC, 5, 5)
	// C's own poll records its effective platform without declaring one.
	h.claimEmpty(q1199linuxC, "linux/amd64")
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("wait %+v hold %q, want the queued handoff", d.Wait, d.Hold)
	}
	if !strings.Contains(d.Wait.Load, "事实不足待确认 1 台") {
		t.Fatalf("an undeclared full Runner was not kept unconfirmed: %s", d.Wait.Load)
	}
	if strings.Contains(d.Wait.Load, "满载") || strings.Contains(d.Wait.Load, "不符") {
		t.Fatalf("missing facts were reported as judged categories: %s", d.Wait.Load)
	}
	// C's real claim is refused by admission too, and no Team starts.
	h.claimEmpty(q1199linuxC, "linux/amd64")
	if teams := h.teams(); len(teams) != 0 {
		t.Fatalf("queued issue started teams: %+v", teams)
	}
}

// When the project's model gate refuses every request early — no online
// Runner satisfies the requirement — the queued issue still shows its
// current target facts: the gate refusal must not freeze the page on the
// last adjudicated fleet verdict. The gate-refusal pass refreshes the
// display without granting any claim eligibility, so no Team starts,
// nothing re-arms, and the original platform never reclaims; once a
// target Runner proves the required capability with a free slot, the same
// target completes the handoff with no human step.
func TestHandoffQueue1199ProjectGateKeepsReasonVisible(t *testing.T) {
	h := newQ1199(t)
	h.requireModel("claude", "opus-4")
	h.beatCap(q1199macID, 1, 0, claudeCaps(&p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"}, []string{"opus-4"}))
	h.beatCap(q1199linuxID, 5, 5, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	h.finishHandoff("native linux check")
	h.advance(waitBackoff(1, "model") + time.Second)
	h.beatCap(q1199linuxID, 5, 5, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || !strings.Contains(d.Wait.Load, "合格但满载 1 台") {
		t.Fatalf("wait %+v hold %q, want the queued full-load handoff", d.Wait, d.Hold)
	}

	// Both satisfying Runners lapse; only an unsatisfying one remains. The
	// project gate refuses every request before any dispatch — including
	// the target-platform poller itself — so the ordinary due pass never
	// runs: the gate-refusal pass refreshes the display from the current
	// facts instead, naming the capability-unconfirmed online target as
	// unknown rather than repeating the stale full-load verdict.
	h.advance(runnerOfflineAfter + time.Second)
	h.beatUnknown(q1199linuxC, 5, 0)
	h.claimEmpty(q1199linuxC, "linux/amd64")
	h.claimEmpty(q1199macID, "darwin/arm64")
	d = readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Count != 1 ||
		!strings.Contains(d.Wait.Load, "事实不足待确认 1 台") ||
		strings.Contains(d.Wait.Load, "满载") {
		t.Fatalf("gate refusal froze the stale display: hold %q wait %+v", d.Hold, d.Wait)
	}
	items := h.items()
	if len(items) != 1 || items[0].Status != "blocked" ||
		!strings.Contains(p.Diagnostic(items[0].Detail), "事实不足待确认") {
		t.Fatalf("gate refusal hid the current target facts: %+v", items)
	}
	if teams := h.teams(); len(teams) != 0 {
		t.Fatalf("gate refusal started teams: %+v", teams)
	}

	// The refusal never dissolved the binding nor consumed the budget: the
	// same target proves the required capability with a free slot, and the
	// next request completes the handoff with no human step. The original
	// platform's own polls stay refused and empty throughout — it can
	// never reclaim the issue.
	h.beatCap(q1199linuxC, 1, 0, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	h.claimEmpty(q1199macID, "darwin/arm64")
	d = readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || !strings.Contains(d.Wait.Load, "合格且有空位 1 台") {
		t.Fatalf("unclaimed qualified vacancy lost the current target facts: hold %q wait %+v", d.Hold, d.Wait)
	}
	j := h.claimMust(q1199linuxC, "linux/amd64")
	if j.Issue.ID != "opaque" || j.NativeCheck != "native linux check" {
		t.Fatalf("recovered claim lost the handoff: %+v", j)
	}
	if teams := h.teams(); len(teams) != 1 {
		t.Fatalf("teams after recovery: %+v", teams)
	}
}

// The heartbeat's load report lags the Runner's real slots: a node updates
// its stats and claims its slots synchronously while the heartbeat travels
// separately. Under a stale 5/5 full report the target Runner's own poll
// still hands out exactly one lease — the actual claim rules decide — and
// no second Runner starts a second Team.
func TestHandoffQueue1199StaleFullHeartbeatStillClaimsOnce(t *testing.T) {
	h := newQ1199(t)
	h.armQueued()

	// The heartbeat still says 5/5 full: the target Runner's real claim is
	// never refused on that stale count alone.
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.Issue.ID != "opaque" || j.NativeCheck != "native linux check" {
		t.Fatalf("stale-full claim lost the handoff: %+v", j)
	}
	// A second target Runner and the original platform must both come away
	// empty: the lease is unique.
	h.beat(q1199linuxB, 5, 0, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.claimEmpty(q1199linuxB, "linux/amd64")
	h.claimEmpty(q1199macID, "darwin/arm64")
	if teams := h.teams(); len(teams) != 1 || teams[0].RunnerID != q1199linuxID {
		t.Fatalf("teams after the stale-full claim: %+v", teams)
	}
}

// A proved refusal of the target-platform request — here a dependency the
// target reads on its claim — never dissolves the handoff binding: the
// wait keeps its target identity, the original platform's polls stay
// isolated, and once the block clears the same target completes the
// handoff without any human step.
func TestHandoffQueue1199TargetRefusalKeepsBinding(t *testing.T) {
	h := newQ1199(t)
	h.armQueued()
	if _, err := h.fix.Create(t.Context(), "dep", "blocking dependency", "depq"); err != nil {
		t.Fatal(err)
	}
	// The blocker stays open but never claimable itself: one exclusion label
	// keeps it out of dispatch while its dependency still blocks the target.
	h.fix.mu.Lock()
	for i := range h.fix.issues {
		if h.fix.issues[i].ID == "depq" {
			h.fix.issues[i].Labels = []string{"draft"}
		}
	}
	h.fix.mu.Unlock()
	var body string
	h.fix.mu.Lock()
	for i := range h.fix.issues {
		if h.fix.issues[i].ID == "opaque" {
			body = h.fix.issues[i].Body
			h.fix.issues[i].Body = body + "\n\nDepends-on: #depq\n"
		}
	}
	h.fix.mu.Unlock()

	// The target's claim request is refused by the dependency block, and
	// the persisted wait keeps the handoff's identity on the refusal chain.
	h.beat(q1199linuxID, 5, 4, &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"})
	h.claimEmpty(q1199linuxID, "linux/amd64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" {
		t.Fatalf("hold %q, want the queued handoff preserved", d.Hold)
	}
	w := d.Wait
	// The refusal preserves the queued handoff and consumes no failure
	// budget: the count stays at the queued value, so repeated refusals
	// can never reach the pause threshold.
	if w == nil || w.Count != 1 || w.Stage != p.WaitStagePlatform || w.Platform != "linux/amd64" ||
		w.Reason != "native linux check" || w.Kind != "model" {
		t.Fatalf("refused claim lost the handoff binding: %+v", w)
	}
	if !strings.Contains(w.Load, "目标领取请求被拒绝") {
		t.Fatalf("refused claim lost the actual blocker display: %s", w.Load)
	}
	// The original platform stays isolated while the target blocks, and a
	// repeated poll keeps the real dependency reason visible without
	// rewriting the queued decision: the persisted wait, its load phrase
	// and its revision stay exactly as the refusal left them.
	h.claimEmpty(q1199macID, "darwin/arm64")
	before := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if before.Wait == nil || !strings.Contains(before.Wait.Load, "目标领取请求被拒绝") {
		t.Fatalf("original-platform poll lost the actual blocker display: %+v", before.Wait)
	}
	h.claimEmpty(q1199macID, "darwin/arm64")
	after := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if after.revision != before.revision || after.Wait == nil || after.Wait.Load != before.Wait.Load {
		t.Fatalf("repeated original-platform poll rewrote the queued decision: rev %q -> %q, load %q -> %+v", before.revision, after.revision, before.Wait.Load, after.Wait)
	}
	// Refusals are independent of the failure budget: the loop advances no
	// clock at all and alternates the target and the original platform, and
	// every round leaves the hold empty, the count at its queued value and
	// the target binding exactly as the refusal wrote it — repeated
	// refusals can never manufacture a human pause.
	for n := 0; n < maxWaitCount+2; n++ {
		h.claimEmpty(q1199linuxID, "linux/amd64")
		h.claimEmpty(q1199macID, "darwin/arm64")
		rd := readDecisionOr(t, t.Context(), h.pr, "opaque")
		if rd.Hold != "" {
			t.Fatalf("round %d turned the refusal into a hold %q", n, rd.Hold)
		}
		if rd.Wait == nil || rd.Wait.Count != 1 || rd.Wait.Stage != p.WaitStagePlatform ||
			rd.Wait.Platform != "linux/amd64" || rd.Wait.Reason != "native linux check" ||
			rd.Wait.Kind != "model" || !strings.Contains(rd.Wait.Load, "目标领取请求被拒绝") {
			t.Fatalf("round %d dissolved the handoff binding: %+v", n, rd.Wait)
		}
	}
	// The real /api/items view names the refusal reason and the actual
	// waited-on dependency, field by field — no fake re-check clock.
	items := h.items()
	var blocked *p.Item
	for idx := range items {
		if items[idx].Issue.ID == "opaque" {
			blocked = &items[idx]
		}
	}
	if blocked == nil {
		t.Fatal("opaque item missing from /api/items")
	}
	if blocked.Status != "blocked" || blocked.WaitKind != "model" {
		t.Fatalf("items status/kind: %q/%q, want blocked/model", blocked.Status, blocked.WaitKind)
	}
	if !strings.Contains(blocked.Detail, "目标领取请求被拒绝") || !strings.Contains(blocked.Detail, "waiting for dependency") || !strings.Contains(blocked.Detail, "#depq") {
		t.Fatalf("items detail lost the real dependency reason: %q", blocked.Detail)
	}
	if want := []string{h.pr.Name + "#depq"}; !slices.Equal(blocked.WaitingFor, want) {
		t.Fatalf("items waiting_for %+v, want %v", blocked.WaitingFor, want)
	}
	if blocked.WaitNext != nil {
		t.Fatalf("items WaitNext %+v, want no fake re-check clock", *blocked.WaitNext)
	}

	// The block clears: the same target completes the handoff on the first
	// normal request — no clock advance, no supplementary heartbeat, no
	// human step, summary preserved.
	h.fix.mu.Lock()
	for i := range h.fix.issues {
		if h.fix.issues[i].ID == "opaque" {
			h.fix.issues[i].Body = body
		}
	}
	h.fix.mu.Unlock()
	h.claimEmpty(q1199macID, "darwin/arm64")
	if d3 := readDecisionOr(t, t.Context(), h.pr, "opaque"); d3.Wait == nil || strings.Contains(d3.Wait.Load, "目标领取请求被拒绝") {
		t.Fatalf("recovered poll still shows the stale refusal: %+v", d3.Wait)
	}
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.Issue.ID != "opaque" || j.NativeCheck != "native linux check" {
		t.Fatalf("recovered claim lost the handoff: %+v", j)
	}
	if teams := h.teams(); len(teams) != 1 {
		t.Fatalf("teams after recovery: %+v", teams)
	}
}

// A target platform whose only registered Runner's heartbeat lapsed is a
// proved offline verdict: the queue names the expired heartbeat as the
// known blocker, stays on the persisted target, and completes the moment
// the target asks again.
func TestHandoffQueue1199ExpiredHeartbeatStaysOffline(t *testing.T) {
	h := newQ1199(t)
	h.armQueued()
	// The linux Runner's heartbeat lapses; only the darwin Runner stays
	// registered and live. The target platform is observed but expired.
	h.advance(runnerOfflineAfter + time.Second)
	h.beat(q1199macID, 1, 0, &p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"})
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" {
		t.Fatalf("hold %q, want the automatic wait", d.Hold)
	}
	if d.Wait == nil || d.Wait.Platform != "linux/amd64" || d.Wait.Reason != "native linux check" {
		t.Fatalf("expired platform lost the target: %+v", d.Wait)
	}
	if d.Wait.Load == "" || !strings.Contains(d.Wait.Load, "当前离线") ||
		!strings.Contains(d.Wait.Load, "心跳超时") {
		t.Fatalf("expired heartbeat lost the offline detection: %q", func() string {
			if d.Wait != nil {
				return d.Wait.Load
			}
			return ""
		}())
	}
	if strings.Contains(d.Detail, "满载") || strings.Contains(d.Detail, "不符") {
		t.Fatalf("expired platform was misjudged as load or mismatch: %s", d.Detail)
	}
	// The target platform appears and completes the handoff directly.
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.NativeCheck != "native linux check" {
		t.Fatalf("appearing target lost the summary: %+v", j)
	}
}

// A target platform nobody has observed — the registry holds only other
// platforms — is an unknown state, not a proved offline verdict: the queue
// names the platform unobserved, stays on the persisted target, and
// completes the moment the target appears.
func TestHandoffQueue1199UnobservedOnlyOtherPlatformStaysUnknown(t *testing.T) {
	h := newQ1199(t)
	h.armQueued()
	// Retire every existing record and keep exactly one live Runner on
	// another platform: the registry holds nothing attributable to the
	// target platform.
	h.advance(runnerRetention + time.Hour)
	h.beat(q1199macB, 1, 0, &p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"})
	h.claimEmpty(q1199macB, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" {
		t.Fatalf("hold %q, want the automatic wait", d.Hold)
	}
	if d.Wait == nil || d.Wait.Platform != "linux/amd64" || d.Wait.Reason != "native linux check" {
		t.Fatalf("unobserved platform lost the target: %+v", d.Wait)
	}
	if d.Wait.Load == "" || !strings.Contains(d.Wait.Load, "未观测") ||
		strings.Contains(d.Wait.Load, "离线") || strings.Contains(d.Wait.Load, "满载") ||
		strings.Contains(d.Wait.Load, "不符") {
		t.Fatalf("unobserved platform was misjudged: %q", func() string {
			if d.Wait != nil {
				return d.Wait.Load
			}
			return ""
		}())
	}
	if teams := h.teams(); len(teams) != 0 {
		t.Fatalf("unobserved platform started teams: %+v", teams)
	}
	// The target platform appears and completes the handoff directly.
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.NativeCheck != "native linux check" {
		t.Fatalf("appearing target lost the summary: %+v", j)
	}
}

// A live registry record that carries no attributable platform evidence —
// a restarted Runner reporting no capability block — proves nothing about
// the target platform either: the queue stays unknown, never offline.
// Every record attributable to the target platform is retired first, so
// nothing in the registry speaks for it at all.
func TestHandoffQueue1199UnattributedRecordStaysUnknown(t *testing.T) {
	h := newQ1199(t)
	h.armQueued()
	h.advance(runnerRetention + time.Hour)
	// One live darwin Runner reclaims the stale history: every
	// target-platform record leaves the registry.
	h.beat(q1199macB, 1, 0, &p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"})
	h.claimEmpty(q1199macB, "darwin/arm64")
	// The darwin Runner restarts and reports no capability block at all:
	// its registry record loses its platform attribution. Its poll carries
	// no platform header either, so nothing re-attributes it.
	h.advance(runnerOfflineAfter + time.Second)
	snap := p.RunnerSnapshot{ID: q1199macB, Version: "dev", Capacity: 1, Active: 0, StartedAt: h.startedAt.Add(time.Minute).UTC()}
	resp, raw := h.post("/api/v1/exec/heartbeat-capabilities", snap,
		map[string]string{"Authorization": "Bearer exec-secret"})
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("heartbeat %s: %d %s", q1199macB, resp.StatusCode, raw)
	}
	resp, raw = h.post("/api/v1/exec/"+p.ClaimAny, map[string]any{}, map[string]string{
		"Authorization":           "Bearer exec-secret",
		"X-ClickVibe-Runner-ID":   q1199macB,
		"X-ClickVibe-Runner-Name": "runner " + q1199macB,
	})
	if resp.StatusCode != http.StatusNoContent {
		h.t.Fatalf("claim %s: %d %s", q1199macB, resp.StatusCode, raw)
	}
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || d.Wait.Platform != "linux/amd64" || d.Wait.Reason != "native linux check" {
		t.Fatalf("unattributed record lost the target: hold %q wait %+v", d.Hold, d.Wait)
	}
	if d.Wait.Load == "" || !strings.Contains(d.Wait.Load, "未观测") ||
		strings.Contains(d.Wait.Load, "离线") || strings.Contains(d.Wait.Load, "满载") ||
		strings.Contains(d.Wait.Load, "不符") {
		t.Fatalf("unattributed record was misjudged: %q", d.Wait.Load)
	}
	// The target platform appears and completes the handoff directly.
	j := h.claimMust(q1199linuxID, "linux/amd64")
	if j.NativeCheck != "native linux check" {
		t.Fatalf("appearing target lost the summary: %+v", j)
	}
}

// The gate-refusal pass must never clear a real dependency refusal the
// target's claim wrote: the refresh reads the listed issue with its body,
// so the note's live dependency references are re-proved against the same
// open facts the ordinary pass uses — the refusal stays while the blocker
// holds and the ordinary phrase resumes the first poll after it clears
// (#1199). A full gate-refused pass that dropped the body would see no
// references at all, clear the wait and overwrite the real blocker.
func TestHandoffQueue1199GateRefusalKeepsDependencyRefusal(t *testing.T) {
	h := newQ1199(t)
	// The model requirement is configured before the catalog's first read:
	// every Runner below carries the satisfying opus-4 catalog until it
	// deliberately lapses, so the target can still be refused by its real
	// dependency before the gate takes over.
	h.requireModel("claude", "opus-4")
	h.beatCap(q1199macID, 1, 0, claudeCaps(&p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"}, []string{"opus-4"}))
	h.beatCap(q1199linuxID, 5, 5, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	h.finishHandoff("native linux check")
	h.advance(waitBackoff(1, "model") + time.Second)
	h.beatCap(q1199linuxID, 5, 5, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	h.claimEmpty(q1199macID, "darwin/arm64")
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || !strings.Contains(d.Wait.Load, "合格但满载 1 台") {
		t.Fatalf("wait %+v hold %q, want the queued full-load handoff", d.Wait, d.Hold)
	}
	if _, err := h.fix.Create(t.Context(), "dep", "blocking dependency", "depq"); err != nil {
		t.Fatal(err)
	}
	h.fix.mu.Lock()
	for i := range h.fix.issues {
		if h.fix.issues[i].ID == "depq" {
			h.fix.issues[i].Labels = []string{"draft"}
		}
		if h.fix.issues[i].ID == "opaque" {
			h.fix.issues[i].Body += "\n\nDepends-on: #depq\n"
		}
	}
	h.fix.mu.Unlock()
	// The target's own claim is refused by the open dependency: the wait
	// keeps the handoff binding and the note carries the real blocker.
	h.beatCap(q1199linuxID, 5, 4, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	h.claimEmpty(q1199linuxID, "linux/amd64")
	d = readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || !strings.Contains(d.Wait.Load, "目标领取请求被拒绝") {
		t.Fatalf("dependency refusal lost the binding: hold %q wait %+v", d.Hold, d.Wait)
	}

	// Both satisfying Runners lapse and only an unsatisfying one remains,
	// so the project gate refuses every request — including the original
	// platform's poll — and only the gate-refusal pass runs. The refusal
	// backoff has elapsed with the same advance, so the pass actually
	// reaches the display refresh instead of leaving the wait untouched.
	h.advance(runnerOfflineAfter + time.Second)
	h.beatUnknown(q1199linuxC, 5, 0)
	before := readDecisionOr(t, t.Context(), h.pr, "opaque")
	h.claimEmpty(q1199macID, "darwin/arm64")
	after := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if after.revision != before.revision || after.Wait == nil ||
		after.Wait.Load != before.Wait.Load || after.Wait.Platform != "linux/amd64" {
		t.Fatalf("gate refusal cleared the dependency refusal: rev %q -> %q, %+v -> %+v", before.revision, after.revision, before.Wait, after.Wait)
	}
	if !strings.Contains(after.Wait.Load, "目标领取请求被拒绝") {
		t.Fatalf("gate refusal overwrote the real blocker: %+v", after.Wait)
	}

	// The dependency clears: the very next gate-refused poll re-proves
	// recovery through the same listed body and resumes the ordinary
	// phrase from the target's current facts.
	h.fix.mu.Lock()
	for i := range h.fix.issues {
		if h.fix.issues[i].ID == "opaque" {
			h.fix.issues[i].Body = strings.Replace(h.fix.issues[i].Body, "\n\nDepends-on: #depq\n", "", 1)
		}
	}
	h.fix.mu.Unlock()
	h.claimEmpty(q1199macID, "darwin/arm64")
	d = readDecisionOr(t, t.Context(), h.pr, "opaque")
	if d.Hold != "" || d.Wait == nil || strings.Contains(d.Wait.Load, "目标领取请求被拒绝") {
		t.Fatalf("cleared dependency kept the stale refusal: hold %q wait %+v", d.Hold, d.Wait)
	}

	// The handoff still completes end to end once a Runner satisfies the
	// requirement: no human step, no lost binding.
	h.beatCap(q1199linuxC, 1, 0, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	j := h.claimMust(q1199linuxC, "linux/amd64")
	if j.Issue.ID != "opaque" || j.NativeCheck != "native linux check" {
		t.Fatalf("recovered claim lost the handoff: %+v", j)
	}
}

// The gate-refusal pass lists the host only when the pass's own decision
// snapshots hold an actual due queued plain handoff (#1199): a project
// with none — the common refusal — never touches the listing, so a lost
// list read cannot turn an ordinary #1085 refusal into an HTTP failure.
func TestHandoffQueue1199GateRefusalSkipsListingWithoutQueuedHandoff(t *testing.T) {
	h := newQ1199(t)
	h.requireModel("claude", "opus-9")
	h.beatCap(q1199macID, 1, 0, claudeCaps(&p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"}, []string{"opus-4"}))
	h.fix.mu.Lock()
	h.fix.failList = true
	h.fix.mu.Unlock()
	// No queued handoff anywhere: the refusal stays a plain empty answer
	// even though the host's list is unreadable.
	h.claimEmpty(q1199macID, "darwin/arm64")
}

// Where the scan does run — the pass's snapshots hold a due plain handoff
// — its external I/O failure stays fail-closed: a display that cannot
// prove the target's current facts is not written on a half-read pass.
func TestHandoffQueue1199GateRefusalListFailureStaysFailClosed(t *testing.T) {
	h := newQ1199(t)
	h.requireModel("claude", "opus-4")
	h.beatCap(q1199macID, 1, 0, claudeCaps(&p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"}, []string{"opus-4"}))
	h.beatCap(q1199linuxID, 5, 5, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	h.finishHandoff("native linux check")
	h.advance(waitBackoff(1, "model") + time.Second)
	h.beatCap(q1199linuxID, 5, 5, claudeCaps(&p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, []string{"opus-4"}))
	h.claimEmpty(q1199macID, "darwin/arm64")
	h.advance(runnerOfflineAfter + time.Second)
	h.beatUnknown(q1199linuxC, 5, 0)
	h.fix.mu.Lock()
	h.fix.failList = true
	h.fix.mu.Unlock()
	resp, raw := h.post("/api/v1/exec/"+p.ClaimAny, map[string]any{}, map[string]string{
		"Authorization":           "Bearer exec-secret",
		"X-ClickVibe-Runner-ID":   q1199macID,
		"X-ClickVibe-Runner-Name": "runner " + q1199macID,
		p.ClaimPlatformHeader:     "darwin/arm64",
	})
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		t.Fatalf("unreadable list with a due handoff: %d %s", resp.StatusCode, raw)
	}
}

// The lock, not the scan snapshot, decides what the gate-refusal pass
// writes: a snapshot captured before the lock never rewrites the target,
// reason or plan the reloaded record holds (#1199).
func TestHandoffQueue1199GateRefusalUsesReloadedWait(t *testing.T) {
	h := newQ1199(t)
	h.armQueued()
	d := readDecisionOr(t, t.Context(), h.pr, "opaque")
	stale := d
	stale.Wait.Platform = "darwin/arm64"
	records := map[string]decision{decisionRef("opaque"): stale}
	if err := h.s.refreshQueuedHandoffDisplays(t.Context(), h.pr, records, map[string]bool{}, map[string]string{}, false); err != nil {
		t.Fatal(err)
	}
	nd := readDecisionOr(t, t.Context(), h.pr, "opaque")
	if nd.Hold != "" || nd.Wait == nil || nd.Wait.Platform != "linux/amd64" || nd.Wait.Reason != "native linux check" {
		t.Fatalf("stale snapshot rewrote the reloaded wait: hold %q wait %+v", nd.Hold, nd.Wait)
	}
	if !strings.Contains(nd.Wait.Load, "满载") || !strings.Contains(nd.Wait.Load, "linux/amd64") {
		t.Fatalf("refresh judged the wrong platform: %+v", nd.Wait)
	}
}
