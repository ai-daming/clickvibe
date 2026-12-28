package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type fakeClock struct{ cur time.Time }

func newClock() *fakeClock               { return &fakeClock{cur: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)} }
func (c *fakeClock) Now() time.Time      { return c.cur }
func (c *fakeClock) Add(d time.Duration) { c.cur = c.cur.Add(d) }

type deskProbe struct{ calls int }

func (d *deskProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) { d.calls++ }

type channelDesk struct {
	deskProbe
	ch p.Channels
}

func (d *channelDesk) ChannelStatus() p.Channels { return d.ch }

const startedAt = "2026-12-20T00:00:00Z"

func statusServer(t *testing.T, desk http.Handler) (*Server, *fakeClock, http.Handler) {
	t.Helper()
	s, _, _, _ := setup(t, false)
	s.EnableConsoleLogin()
	clock := newClock()
	s.now = clock.Now
	return s, clock, s.Handler("private", "admin", "pass", desk)
}

func statusGet(h http.Handler, user, pw string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/api/status", nil)
	if user != "" {
		r.SetBasicAuth(user, pw)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func heartbeatPost(h http.Handler, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/v1/exec/heartbeat", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// getStatus decodes the answer into the statusView DTO; the raw body
// returns for the few wire-key and non-leak checks the DTO cannot express.
func getStatus(t *testing.T, h http.Handler) (statusView, string) {
	t.Helper()
	w := statusGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatalf("GET /api/status: %d %s", w.Code, w.Body.String())
	}
	var v statusView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("status JSON: %v — %s", err, w.Body.String())
	}
	return v, w.Body.String()
}

// nodeID mints a real-shaped runner id: 16 lowercase hex characters.
func nodeID(seed string) string { return hash("node", seed)[:16] }

func snapJSON(id, version string, capacity, active int) string {
	return fmt.Sprintf(`{"id":%q,"capacity":%d,"active":%d,"version":%q,"started_at":%q}`, id, capacity, active, version, startedAt)
}

func TestHeartbeatBoundaryAndFields(t *testing.T) {
	t.Parallel()
	s, clock, h := statusServer(t, &deskProbe{})
	id := nodeID("a")
	post := func(body string) *httptest.ResponseRecorder { return heartbeatPost(h, "private", body) }

	if w := heartbeatPost(h, "", snapJSON(id, "dev", 1, 0)); w.Code != 401 {
		t.Fatal("heartbeat without a bearer must be 401:", w.Code)
	}
	if w := heartbeatPost(h, "wrong", snapJSON(id, "dev", 1, 0)); w.Code != 401 {
		t.Fatal("heartbeat with a wrong bearer must be 401:", w.Code)
	}
	gr := httptest.NewRequest("GET", "/api/v1/exec/heartbeat", nil)
	gr.Header.Set("Authorization", "Bearer private")
	gw := httptest.NewRecorder()
	h.ServeHTTP(gw, gr)
	if gw.Code != 405 {
		t.Fatal("heartbeat is POST only:", gw.Code)
	}
	for _, body := range []string{
		"not json",
		`{"id":"` + id + `","extra":1}`,
		`{"id":"` + id + `"}{"id":"` + id + `"}`,
		`{"capacity":2}`,
	} {
		if w := post(body); w.Code != 422 {
			t.Fatalf("malformed heartbeat %s must be 422: %d", body, w.Code)
		}
	}
	// Only real Runner fields pass: the id is 16 lowercase hex, the version
	// is dev, a short hex revision or a v-prefixed module version.
	for _, body := range []string{
		snapJSON("runner-a", "dev", 1, 0),
		snapJSON(strings.ToUpper(id), "dev", 1, 0),
		snapJSON(id[:15], "dev", 1, 0),
		snapJSON(id, "1.2.3", 1, 0),
		snapJSON(id, "v", 1, 0),
		snapJSON(id, "dev", 0, 0),
		snapJSON(id, "dev", 1, -1),
		`{"id":"` + id + `","capacity":1,"active":0,"version":"dev"}`,
		// Go parses a +24:00 RFC3339 offset that it can never marshal back:
		// storing it would break the whole overview JSON.
		`{"id":"` + id + `","capacity":1,"active":0,"version":"dev","started_at":"2026-12-20T00:00:00+24:00"}`,
	} {
		if w := post(body); w.Code != 422 {
			t.Fatalf("invalid heartbeat %s must be 422: %d", body, w.Code)
		}
	}
	// The same offset parses but cannot be marshaled; the guard must fire
	// before storage even when the JSON decode let it through.
	badAt, err := time.Parse(time.RFC3339, "2026-12-20T00:00:00+24:00")
	if err != nil {
		t.Fatalf("+24:00 must parse for the guard to matter: %v", err)
	}
	if err := s.heartbeat(p.RunnerSnapshot{ID: id, Version: "dev", Capacity: 1, StartedAt: badAt}, "private", "pass"); err == nil {
		t.Fatal("an unrepresentable started_at must be refused before storage")
	}
	// Credentials — the execution token, the console password, a real claim
	// key, any 48-hex claim — are refused, and the refusal never echoes them.
	j, _ := ready(t, s)
	claimHex := strings.Repeat("ab", 24)
	for _, c := range []struct{ body, secret string }{
		{snapJSON(id, "v1.0-private", 1, 0), "private"},
		{snapJSON(id, "v1.0-pass", 1, 0), "pass"},
		{snapJSON(id, "v1.0-"+j.Claim, 1, 0), j.Claim},
		{snapJSON(id, "v1.0-"+claimHex, 1, 0), claimHex},
		{snapJSON(j.Claim, "dev", 1, 0), j.Claim},
	} {
		w := post(c.body)
		if w.Code != 422 || strings.Contains(w.Body.String(), c.secret) {
			t.Fatalf("credential-bearing heartbeat must be 422 without echo: %d %s", w.Code, w.Body.String())
		}
	}
	for _, version := range []string{"dev", "abcdef1", "abcdef123456", "v1.2.3", "v0.0.0-20260101000000-abcdef123456"} {
		if w := post(snapJSON(id, version, 2, 1)); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "{}" {
			t.Fatalf("valid heartbeat %s must answer 200 {}: %d %s", version, w.Code, w.Body.String())
		}
	}
	v, _ := getStatus(t, h)
	if len(v.Runners) != 1 {
		t.Fatalf("rejected attempts must not create records: %+v", v.Runners)
	}
	r := v.Runners[0]
	if r.ID != id || r.Capacity != 2 || r.Active != 1 || r.Version != "v0.0.0-20260101000000-abcdef123456" {
		t.Fatalf("the last snapshot must be recorded: %+v", r)
	}
	if !r.Online || !r.LastSeen.Equal(clock.Now()) {
		t.Fatalf("a fresh report is online at the reporting time: %+v", r)
	}
	st, _ := time.Parse(time.RFC3339, startedAt)
	if !r.StartedAt.Equal(st) {
		t.Fatalf("started_at must pass through: %+v", r.StartedAt)
	}
}

// TestHeartbeatShortCredentialEquality pins the fixed-shape comparisons: a
// one-character credential that merely appears inside the 16-hex id or a
// short hex version must not reject the heartbeat, while equality still
// would. The id "0123456789abcdef" is a valid 16-hex id containing both
// single-letter credentials used here (token "d", password "a").
func TestHeartbeatShortCredentialEquality(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	h := s.Handler("d", "admin", "a", &deskProbe{})
	id := "0123456789abcdef"
	for _, body := range []string{
		snapJSON(id, "dev", 1, 0),
		snapJSON(id, "abcdef1", 1, 0),
	} {
		if w := heartbeatPost(h, "d", body); w.Code != 200 {
			t.Fatalf("short credentials must not false-reject fixed shapes: %d %s", w.Code, w.Body.String())
		}
	}
	w := statusGet(h, "admin", "a")
	if w.Code != 200 {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	var v statusView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("status JSON: %v — %s", err, w.Body.String())
	}
	if len(v.Runners) != 1 || v.Runners[0].ID != id || v.Runners[0].Version != "abcdef1" {
		t.Fatalf("the last snapshot must be the only record: %+v", v.Runners)
	}
}

func TestStatusRunnersLifecycle(t *testing.T) {
	t.Parallel()
	_, clock, h := statusServer(t, &deskProbe{})
	a, b := nodeID("a"), nodeID("b")
	if w := heartbeatPost(h, "private", snapJSON(b, "dev", 1, 0)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := heartbeatPost(h, "private", snapJSON(a, "dev", 2, 1)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	v, body := getStatus(t, h)
	if len(v.Runners) != 2 || v.Runners[0].ID != a || v.Runners[1].ID != b {
		t.Fatalf("runners must be ordered by id: %+v", v.Runners)
	}
	if !v.Runners[0].Online || v.Runners[0].Capacity != 2 {
		t.Fatalf("fresh reports are online: %+v", v.Runners[0])
	}
	if !strings.Contains(body, `"last_seen"`) || !strings.Contains(body, `"online":true`) {
		t.Fatalf("runner wire keys missing: %s", body)
	}
	clock.Add(34 * time.Second)
	if v, _ = getStatus(t, h); !v.Runners[0].Online || !v.Runners[1].Online {
		t.Fatalf("34s silence must stay online: %+v", v.Runners)
	}
	clock.Add(2 * time.Second)
	if v, _ = getStatus(t, h); v.Runners[0].Online || v.Runners[1].Online {
		t.Fatalf("36s silence must be offline: %+v", v.Runners)
	}
	if w := heartbeatPost(h, "private", snapJSON(a, "dev", 2, 1)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if v, _ = getStatus(t, h); !v.Runners[0].Online || v.Runners[1].Online {
		t.Fatalf("only the reconnecting node returns online: %+v", v.Runners)
	}
	// A hundred simultaneously live nodes all stay listed: the registry no
	// longer drops anyone at an arbitrary count.
	for i := 0; i < 100; i++ {
		if w := heartbeatPost(h, "private", snapJSON(fmt.Sprintf("%016x", i), "dev", 1, 0)); w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	v, _ = getStatus(t, h)
	if len(v.Runners) != 102 {
		t.Fatalf("no online runner may be dropped: %d", len(v.Runners))
	}
	for _, r := range v.Runners {
		if strings.HasPrefix(r.ID, "0000") && !r.Online {
			t.Fatalf("all hundred new nodes must be online: %+v", r)
		}
	}
	// Silence beyond a day becomes reclaimable history, and only a new ID
	// reclaims it — a GET never cleans up.
	clock.Add(24*time.Hour + time.Second)
	v, _ = getStatus(t, h)
	if len(v.Runners) != 102 {
		t.Fatalf("a GET must not clean up history: %d", len(v.Runners))
	}
	if w := heartbeatPost(h, "private", snapJSON(nodeID("c"), "dev", 1, 0)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if v, _ = getStatus(t, h); len(v.Runners) != 1 || v.Runners[0].ID != nodeID("c") {
		t.Fatalf("stale history must be recycled on the next new id: %+v", v.Runners)
	}
}

func TestStatusTeamsTTLAndExpiry(t *testing.T) {
	t.Parallel()
	s, clock, h := statusServer(t, &deskProbe{})
	j, _ := ready(t, s)
	s.leases.Lock()
	s.active[j.Claim].Started, s.active[j.Claim].QuestionID = true, "q1"
	s.leases.Unlock()
	v, body := getStatus(t, h)
	if len(v.Teams) != 1 {
		t.Fatalf("one active lease expected: %+v", v.Teams)
	}
	tm := v.Teams[0]
	if tm.Project != "demo" || tm.Issue != "opaque" || tm.Title != "work" || !tm.Waiting || !tm.Started || tm.TTLSeconds != 90 {
		t.Fatalf("team projection wrong: %+v", tm)
	}
	if !strings.Contains(body, `"ttl_seconds":90`) {
		t.Fatalf("ttl wire key missing: %s", body)
	}
	// The optional title is a projection of the lease's issue title with the
	// same redaction as every other echoed field, and it stays absent when
	// the issue carries no title.
	claimTitle := "等待 ghp_supertokenvalue 合并"
	s.leases.Lock()
	s.active[j.Claim].Job.Issue.Title = claimTitle
	s.leases.Unlock()
	if v, body = getStatus(t, h); v.Teams[0].Title == claimTitle || strings.Contains(body, "ghp_supertokenvalue") {
		t.Fatalf("a credential in the title must stay redacted: %+v", v.Teams[0])
	}
	s.leases.Lock()
	s.active[j.Claim].Job.Issue.Title = ""
	s.leases.Unlock()
	if v, _ = getStatus(t, h); v.Teams[0].Title != "" {
		t.Fatalf("an empty title must stay off the wire: %+v", v.Teams[0])
	}
	// A raw claim key smuggled into the lease's issue id never reaches the
	// wire: the same redaction serves the queue and the lease views.
	claimHex := strings.Repeat("ef", 24)
	s.leases.Lock()
	s.active[j.Claim].Job.Issue.ID = claimHex
	s.leases.Unlock()
	if v, body = getStatus(t, h); v.Teams[0].Issue != "[redacted]" || strings.Contains(body, claimHex) {
		t.Fatalf("a raw claim as lease issue id must stay redacted: %+v", v.Teams[0])
	}
	clock.Add(89*time.Second + 800*time.Millisecond)
	if v, _ = getStatus(t, h); len(v.Teams) != 1 || v.Teams[0].TTLSeconds != 1 {
		t.Fatalf("0.2s remaining must stay alive and round up to 1s: %+v", v.Teams)
	}
	clock.Add(200 * time.Millisecond)
	if v, _ = getStatus(t, h); len(v.Teams) != 0 {
		t.Fatalf("an expired lease must be absent: %+v", v.Teams)
	}
	s.leases.Lock()
	_, alive := s.active[j.Claim]
	s.leases.Unlock()
	if !alive {
		t.Fatal("a read must never clean up the lease")
	}
	clock.Add(-time.Minute)
	if v, _ = getStatus(t, h); len(v.Teams) != 1 || !v.Teams[0].Waiting || !v.Teams[0].Started {
		t.Fatalf("the untouched lease must project again: %+v", v.Teams)
	}
}

func TestStatusQueueStagesAndCrossProject(t *testing.T) {
	t.Parallel()
	pd := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	pz := p.Project{Name: "zeta", Kind: "local", Path: testRepo(t), Base: "main"}
	fd := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	fz := &fixture{issues: []p.Issue{{ID: "z", Title: "zeta", Body: "goal"}}, base: seed.base}
	s, err := New(t.TempDir(), []p.Project{pd, pz}, map[string]p.Host{"demo": fd, "zeta": fz}, true)
	if err != nil {
		t.Fatal(err)
	}
	clock := newClock()
	s.now = clock.Now
	h := s.Handler("private", "admin", "pass", &deskProbe{})

	jd, _ := ready(t, s)
	jz, err := s.Claim(t.Context())
	if err != nil || jz.Claim == "" || jz.Issue.ID != "z" {
		t.Fatalf("the second project must claim in turn: %+v %v", jz, err)
	}
	head := gitTest(t, jz.Project.Path, "commit-tree", "HEAD^{tree}", "-p", jz.Base, "-m", "c")
	gitTest(t, jz.Project.Path, "update-ref", "refs/heads/"+jz.Branch, head)

	now := clock.Now()
	slot := func(stage, issue, claim string) *laneSlot {
		return &laneSlot{Stage: stage, Issue: issue, Claim: claim}
	}
	stages := []decision{
		{Seq: 1, Lane: slot(laneWait, "i1", jd.Claim)},
		{Seq: 2, Drifts: 2, Lane: &laneSlot{Stage: laneWait, Issue: "i2",
			Note: "已进入合并队列：等待前序候选按序合入。", Title: "私聊 supersecretvalue8"}, Delivery: &delivery{Issue: "i2"}},
		{Seq: 3, Drifts: 1, Lane: slot(laneVerify, "i3", "")},
		{Seq: 4, Lane: slot(laneChecks, "i4", "")},
		{Seq: 5, Lane: slot(lanePublish, "i5", "")},
		{Seq: 6, Lane: slot(laneWait, "i6", ""),
			Wait: &extWait{Kind: "checks", Count: 2, First: now, Next: now.Add(10 * time.Minute), Reason: "退避 ghp_supersecretvalue7"}},
		{Seq: 7, Lane: slot(laneVerify, "sk-leakedsecret6", "")},
		{Seq: 8, Lane: slot(laneVerify, strings.Repeat("cd", 24), "")},
	}
	for i, d := range stages {
		if err := d.save(t.Context(), pd, fmt.Sprintf("i%d", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := (&decision{Seq: 9, Lane: slot(lanePublish, "z2", "")}).save(t.Context(), pz, "z2"); err != nil {
		t.Fatal(err)
	}

	v, body := getStatus(t, h)
	if len(v.Teams) != 2 || v.Teams[0].Project != "demo" || v.Teams[1].Project != "zeta" {
		t.Fatalf("leases of both projects must show, ordered by project: %+v", v.Teams)
	}
	byName := map[string]projectView{}
	for _, pv := range v.Projects {
		byName[pv.Name] = pv
	}
	want := []struct {
		issue, stage, note string
		drifts             int
	}{
		{"i1", laneWait, "目标分支推进，等待按序重验", 0},
		{"i2", laneWait, "等待前序候选", 2},
		{"i3", laneVerify, "队列重验进行中", 1},
		{"i4", laneChecks, "等待托管 CI 结果", 0},
		{"i5", lanePublish, "正在按序合入", 0},
		{"i6", laneChecks, "等待托管 CI 结果", 0},
		{"[redacted]", laneVerify, "队列重验进行中", 0},
		{"[redacted]", laneVerify, "队列重验进行中", 0},
	}
	if demo := byName["demo"]; len(demo.Queue) != len(want) {
		t.Fatalf("queue must follow seq order: %+v", demo.Queue)
	} else {
		for i, w := range want {
			if e := demo.Queue[i]; e.Issue != w.issue || e.Stage != w.stage || e.Note != w.note || e.Drifts != w.drifts {
				t.Fatalf("entry %d = %+v, want %v/%v/%v/%d", i, e, w.issue, w.stage, w.note, w.drifts)
			}
		}
	}
	zeta := byName["zeta"]
	if len(zeta.Queue) != 1 || zeta.Queue[0].Stage != lanePublish || zeta.Queue[0].Note != "正在按序合入" {
		t.Fatalf("per-project queues must derive independently: %+v", zeta.Queue)
	}
	for _, secret := range []string{jd.Claim, "supersecretvalue8", "supersecretvalue7", "已进入合并队列", "leakedsecret6", strings.Repeat("cd", 24)} {
		if strings.Contains(body, secret) {
			t.Fatalf("status leaked %q", secret)
		}
	}
	if !strings.Contains(body, `"note":"等待托管 CI 结果"`) || !strings.Contains(body, `"drifts":1`) {
		t.Fatalf("queue wire keys missing: %s", body)
	}
	if !strings.Contains(body, `"wait":{"kind":"checks","fault":false,"count":2`) ||
		!strings.Contains(body, `"reason":"退避 [redacted]"`) {
		t.Fatalf("queue wait wire keys missing or unredacted: %s", body)
	}
}

func TestStatusQueueDegradation(t *testing.T) {
	t.Parallel()
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}}
	demo := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	bad := p.Project{Name: "bad", Kind: "local", Path: t.TempDir(), Base: "main"} // not a git repository
	s, err := New(t.TempDir(), []p.Project{demo, bad}, map[string]p.Host{"demo": f, "bad": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("private", "admin", "pass", &deskProbe{})
	if err := (&decision{Seq: 1, Lane: &laneSlot{Stage: laneVerify, Issue: "u1"}}).save(t.Context(), demo, "u1"); err != nil {
		t.Fatal(err)
	}
	if err := (&decision{Seq: 2, Lane: &laneSlot{Stage: laneChecks, Issue: "u2"}}).save(t.Context(), demo, "u2"); err != nil {
		t.Fatal(err)
	}
	// The unknown stage sits behind two normal entries and carries an armed,
	// unexpired wait: waiting() must not slip it past the stage check, and
	// the whole queue goes — never a partial one.
	now := time.Now()
	if err := (&decision{Seq: 3, Lane: &laneSlot{Stage: "future", Issue: "u3"},
		Wait: &extWait{Kind: "checks", Count: 1, First: now, Next: now.Add(time.Hour), Reason: "退避 supersecretvalue9"},
	}).save(t.Context(), demo, "u3"); err != nil {
		t.Fatal(err)
	}
	v, body := getStatus(t, h)
	if len(v.Projects) != 2 {
		t.Fatalf("both projects expected: %+v", v.Projects)
	}
	byName := map[string]projectView{}
	for _, pv := range v.Projects {
		byName[pv.Name] = pv
	}
	d := byName["demo"]
	if !d.QueueError || d.Queue == nil || len(d.Queue) != 0 {
		t.Fatalf("an unknown stage must degrade the project to a non-nil empty queue: %+v", d)
	}
	if b := byName["bad"]; !b.QueueError || b.Queue == nil || len(b.Queue) != 0 {
		t.Fatalf("a failed scan must report queue_error, never fake green: %+v", b)
	}
	if strings.Contains(body, `"future"`) || strings.Contains(body, "supersecretvalue9") ||
		strings.Contains(body, `"wait"`) {
		t.Fatalf("an unknown stage and its wait must never reach the wire: %s", body)
	}
}

func TestStatusAccessShapeAndChannels(t *testing.T) {
	t.Parallel()
	desk := &deskProbe{}
	_, _, h := statusServer(t, desk)
	if w := statusGet(h, "", ""); w.Code != 401 {
		t.Fatal("status without basic auth must be 401:", w.Code)
	}
	if w := statusGet(h, "admin", "bad"); w.Code != 401 {
		t.Fatal("status with a wrong password must be 401:", w.Code)
	}
	if w := statusGet(h, "runner", "private"); w.Code != 401 {
		t.Fatal("the execution token must not open the console:", w.Code)
	}
	if desk.calls != 0 {
		t.Fatal("status must be answered before desk forwarding")
	}
	if w := statusGet(h, "admin", "pass"); !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Fatal("status must be no-store")
	}
	v, body := getStatus(t, h)
	if !strings.Contains(body, `"runners":[]`) || !strings.Contains(body, `"teams":[]`) {
		t.Fatalf("empty arrays must stay [] on the wire: %s", body)
	}
	if len(v.Projects) != 1 {
		t.Fatalf("exactly the configured project expected: %+v", v.Projects)
	}
	pr := v.Projects[0]
	if pr.Name != "demo" || pr.Kind != "local" || pr.Base != "main" || pr.Manual || pr.RequireSpec || len(pr.Queue) != 0 {
		t.Fatalf("project summary wrong: %+v", pr)
	}
	if v.Channels.Intake.State != "disabled" || v.Channels.Feishu.State != "disabled" {
		t.Fatalf("channels must be disabled without a provider: %+v", v.Channels)
	}

	at := newClock().cur
	cd := &channelDesk{ch: p.Channels{
		Intake: p.ChannelStatus{State: "ok", At: &at},
		Feishu: p.ChannelStatus{State: "connected"},
	}}
	_, _, h2 := statusServer(t, cd)
	v, body = getStatus(t, h2)
	if v.Channels.Intake.State != "ok" || v.Channels.Intake.At == nil || !v.Channels.Intake.At.Equal(at) {
		t.Fatalf("intake channel must pass through: %+v", v.Channels.Intake)
	}
	if v.Channels.Feishu.State != "connected" || v.Channels.Feishu.At != nil {
		t.Fatalf("feishu channel must pass through: %+v", v.Channels.Feishu)
	}
	if !strings.Contains(body, `"at":"2026-12-20T00:00:00Z"`) {
		t.Fatalf("channel at must be RFC3339 on the wire: %s", body)
	}
}

func TestHeartbeatLegacyRunnerFlow(t *testing.T) {
	t.Parallel()
	s, clock, h := statusServer(t, &deskProbe{})
	if w := heartbeatPost(h, "private", snapJSON(nodeID("legacy"), "dev", 1, 1)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	j, r := ready(t, s)
	tick := httptest.NewRequest("POST", "/api/v1/exec/tick", strings.NewReader("{}"))
	tick.Header.Set("Authorization", "Bearer private")
	tick.Header.Set("X-ClickVibe-Claim", j.Claim)
	tw := httptest.NewRecorder()
	h.ServeHTTP(tw, tick)
	if tw.Code != 200 {
		t.Fatal("the legacy claim/tick loop must keep working:", tw.Code)
	}
	v, _ := getStatus(t, h)
	if len(v.Runners) != 1 || len(v.Teams) != 1 {
		t.Fatalf("claim and tick must not touch the registry or the lease: %+v %+v", v.Runners, v.Teams)
	}
	seen := v.Runners[0].LastSeen
	clock.Add(5 * time.Second)
	if v, _ = getStatus(t, h); !v.Runners[0].LastSeen.Equal(seen) {
		t.Fatal("tick must not refresh the runner record")
	}
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if v, _ = getStatus(t, h); len(v.Teams) != 0 {
		t.Fatalf("the delivered lease must be gone: %+v", v.Teams)
	}
}

func TestStatusConcurrentReadsAndHeartbeats(t *testing.T) {
	t.Parallel()
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}}
	pr := p.Project{Name: "demo", Kind: "local", Path: t.TempDir(), Base: "main"}
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("private", "admin", "pass", &deskProbe{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if w := heartbeatPost(h, "private", snapJSON(fmt.Sprintf("%016x", i%3), "dev", 1, 0)); w.Code != 200 {
				t.Errorf("heartbeat: %d", w.Code)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if w := statusGet(h, "admin", "pass"); w.Code != 200 {
				t.Errorf("status: %d", w.Code)
				return
			}
		}
	}()
	wg.Wait()
}

// TestStatusQueueWaitProjection pins the read-only wait projection (#692):
// only an unexpired wait is exposed; a genuine hosted-CI wait (checks with
// Fault false) presents the entry as checks, while a transient external
// fault keeps the original stage and is clearly distinguished; an expired
// wait leaves the original stage and fixed note untouched. Every text field
// is single-line, bounded and redacted at the read boundary — token shapes
// and raw 48-hex claim keys never reach the wire.
func TestStatusQueueWaitProjection(t *testing.T) {
	t.Parallel()
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}}
	demo := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	s, err := New(t.TempDir(), []p.Project{demo}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	clock := newClock()
	s.now = clock.Now
	h := s.Handler("private", "admin", "pass", &deskProbe{})

	now := clock.Now()
	claimHex := strings.Repeat("ab", 24)
	token := "ghp_waitleaksecret1"
	longToken := "sk-longwaitsecret2"
	records := []struct {
		issue string
		d     decision
	}{
		{"n1", decision{Seq: 1, Lane: &laneSlot{Stage: lanePublish, Issue: "n1"},
			Wait: &extWait{Kind: "checks", Fault: false, Count: 2, First: now,
				Next: now.Add(90 * time.Second), Reason: "CI 检查中\n等待查询 " + token}}},
		{"f1", decision{Seq: 2, Lane: &laneSlot{Stage: lanePublish, Issue: "f1"},
			Wait: &extWait{Kind: "checks", Fault: true, Count: 3, First: now,
				Next: now.Add(30 * time.Second), Reason: "门禁读取限流 token=hiddenvalue3"}}},
		{"f2", decision{Seq: 3, Lane: &laneSlot{Stage: laneVerify, Issue: "f2"},
			Wait: &extWait{Kind: "merge", Fault: false, Count: 1, First: now,
				Next: now.Add(2 * time.Minute), Reason: "合并回执读取失败 " + claimHex}}},
		{"e1", decision{Seq: 4, Lane: &laneSlot{Stage: lanePublish, Issue: "e1"},
			Wait: &extWait{Kind: "checks", Fault: false, Count: 1, First: now.Add(-time.Hour),
				Next: now.Add(-time.Second), Reason: "已到期 " + token}}},
		{"e2", decision{Seq: 5, Lane: &laneSlot{Stage: laneWait, Issue: "e2"}}},
		{"l1", decision{Seq: 6, Lane: &laneSlot{Stage: lanePublish, Issue: "l1"},
			Wait: &extWait{Kind: "remote", Fault: false, Count: 4, First: now,
				Next:   now.Add(4 * time.Minute),
				Reason: "外部读取失败 " + longToken + " " + claimHex + "\n第二行 " + strings.Repeat("超长日志", 200)}}},
		{"n2", decision{Seq: 7, Lane: &laneSlot{Stage: laneWait, Issue: "n2"},
			Wait: &extWait{Kind: "checks", Fault: false, Count: 1, First: now,
				Next: now.Add(time.Minute), Reason: "托管 CI 通过后自动合入"}}},
	}
	for _, r := range records {
		if err := r.d.save(t.Context(), demo, r.issue); err != nil {
			t.Fatal(err)
		}
	}

	v, body := getStatus(t, h)
	if len(v.Projects) != 1 || v.Projects[0].QueueError {
		t.Fatalf("one healthy project expected: %+v", v.Projects)
	}
	q := v.Projects[0].Queue
	if len(q) != len(records) {
		t.Fatalf("queue must keep every position: %d %+v", len(q), q)
	}

	// 1. Normal hosted-CI wait: projected as checks with the fixed checks note.
	n1 := q[0]
	if n1.Stage != laneChecks || n1.Note != "等待托管 CI 结果" {
		t.Fatalf("normal CI wait must present as checks: %+v", n1)
	}
	if n1.Wait == nil || n1.Wait.Kind != "checks" || n1.Wait.Fault ||
		n1.Wait.Count != 2 || !n1.Wait.Next.Equal(now.Add(90*time.Second)) {
		t.Fatalf("normal CI wait facts wrong: %+v", n1.Wait)
	}
	if n1.Wait.Reason != "CI 检查中 等待查询 [redacted]" {
		t.Fatalf("normal CI reason must be one redacted line: %q", n1.Wait.Reason)
	}

	// 2. External fault, even with Kind checks, keeps the original stage and
	// carries the fault flag, attempt count, next time and redacted cause.
	f1 := q[1]
	if f1.Stage != lanePublish || f1.Note != "等待外部故障自动重试" {
		t.Fatalf("faulted checks wait must not masquerade as CI: %+v", f1)
	}
	if f1.Wait == nil || f1.Wait.Kind != "checks" || !f1.Wait.Fault ||
		f1.Wait.Count != 3 || !f1.Wait.Next.Equal(now.Add(30*time.Second)) {
		t.Fatalf("faulted checks wait facts wrong: %+v", f1.Wait)
	}
	if strings.Contains(f1.Wait.Reason, "hiddenvalue3") || !strings.Contains(f1.Wait.Reason, "[redacted]") {
		t.Fatalf("faulted reason must be redacted: %q", f1.Wait.Reason)
	}

	// 3. A non-checks kind is an external fault even without Fault set.
	f2 := q[2]
	if f2.Stage != laneVerify || f2.Note != "等待外部故障自动重试" {
		t.Fatalf("non-checks wait must keep its stage and show external retry: %+v", f2)
	}
	if f2.Wait == nil || f2.Wait.Kind != "merge" || f2.Wait.Fault || f2.Wait.Count != 1 {
		t.Fatalf("merge wait facts wrong: %+v", f2.Wait)
	}
	if strings.Contains(f2.Wait.Reason, claimHex) || !strings.Contains(f2.Wait.Reason, "[redacted]") {
		t.Fatalf("raw claim key in wait reason must be redacted: %q", f2.Wait.Reason)
	}

	// 4. A due/expired wait is not projected; the original stage and fixed
	// note come back unchanged and the wait (with its reason) stays off wire.
	e1 := q[3]
	if e1.Stage != lanePublish || e1.Note != "正在按序合入" || e1.Wait != nil {
		t.Fatalf("expired wait must leave the original presentation: %+v", e1)
	}
	e2 := q[4]
	if e2.Stage != laneWait || e2.Note != "目标分支推进，等待按序重验" || e2.Wait != nil {
		t.Fatalf("waiter without wait must keep the old fixed note: %+v", e2)
	}

	// 5. Long, multiline and credential-bearing reasons stay single-line,
	// bounded and redacted.
	l1 := q[5]
	if l1.Stage != lanePublish || l1.Note != "等待外部故障自动重试" || l1.Wait == nil {
		t.Fatalf("remote wait entry wrong: %+v", l1)
	}
	lr := l1.Wait.Reason
	if lr == "" || len([]rune(lr)) > 401 || !strings.HasSuffix(lr, "…") {
		t.Fatalf("long reason must be bounded with its tail marker: len=%d %q", len([]rune(lr)), lr)
	}
	if strings.ContainsAny(lr, "\r\n") || strings.Contains(lr, "  ") ||
		strings.Contains(lr, longToken) || strings.Contains(lr, claimHex) ||
		!strings.Contains(lr, "[redacted]") {
		t.Fatalf("long reason must be single-line and redacted: %q", lr)
	}

	// 6. Normal CI wait overrides a laneWait slot's stage too.
	n2 := q[6]
	if n2.Stage != laneChecks || n2.Note != "等待托管 CI 结果" || n2.Wait == nil ||
		n2.Wait.Kind != "checks" || n2.Wait.Fault || n2.Wait.Count != 1 {
		t.Fatalf("CI wait on laneWait must present as checks: %+v", n2)
	}

	for _, secret := range []string{claimHex, token, longToken, "hiddenvalue3", "已到期", "已到期 "} {
		if strings.Contains(body, secret) {
			t.Fatalf("status leaked %q: %s", secret, body)
		}
	}
	for _, want := range []string{
		`"wait":{"kind":"checks","fault":false,"count":2,"next":"2026-12-20T00:01:30Z","reason":"CI 检查中 等待查询 [redacted]"}`,
		`"wait":{"kind":"checks","fault":true,"count":3,"next":"2026-12-20T00:00:30Z"`,
		`"wait":{"kind":"merge","fault":false,"count":1,"next":"2026-12-20T00:02:00Z"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("wait wire shape missing %s: %s", want, body)
		}
	}
	// Expired/no-wait entries must not carry a wait key at all: only the five
	// entries with an unexpired wait contribute one.
	if got := strings.Count(body, `"wait":`); got != 5 {
		t.Fatalf("expected 5 projected waits, got %d: %s", got, body)
	}
}
