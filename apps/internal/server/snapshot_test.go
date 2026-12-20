package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// snapFixture is one realistic tick snapshot the way a Team sends it.
const snapFixture = `{"used_seconds":120,"limit_seconds":3600,"paused":true,"watchdog_seconds":30,"rotate_bytes":2048,
"members":[{"id":"dev","role":"worker","state":"running","activity":"git commit","elapsed_seconds":45,"idle_seconds":3,"tool_active":true,"context_bytes":1024,"rotations":1},
{"id":"lead","role":"lead","state":"idle","activity":"cv_needs_input","elapsed_seconds":0,"idle_seconds":40,"tool_active":false,"context_bytes":512,"rotations":0}]}`

// tickPost posts one execution tick with an optional body the way the Team
// does: bearer token, claim header, any body ("" = the legacy empty body).
func tickPost(h http.Handler, token, claim, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/v1/exec/tick", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-ClickVibe-Claim", claim)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// execH builds the full handler the console and the Runner share.
func execH(s *Server) http.Handler {
	return s.Handler("private", "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
}

// leaseSnapshot reads a claim's stored snapshot straight off its lease:
// the snapshot lives on the lease alone — no second store to drift.
func leaseSnapshot(s *Server, key string) (p.TeamSnapshot, bool) {
	s.leases.Lock()
	defer s.leases.Unlock()
	l := s.active[key]
	if l == nil || l.snapshot == nil {
		return p.TeamSnapshot{}, false
	}
	return *l.snapshot, true
}

// leaseUntil reads a claim's current lease expiry.
func leaseUntil(s *Server, key string) time.Time {
	s.leases.Lock()
	defer s.leases.Unlock()
	return s.active[key].Until
}

// snapCount counts snapshots held across all leases: residue a released or
// expired claim must never keep.
func snapCount(s *Server) int {
	s.leases.Lock()
	defer s.leases.Unlock()
	n := 0
	for _, l := range s.active {
		if l.snapshot != nil {
			n++
		}
	}
	return n
}

// TestTickSnapshotLegacyAndLifecycle walks the tick contract: the legacy
// empty body renews without a snapshot, a real snapshot shows on the
// overview, the renewal really moves the expiry, and
// empty/null/malformed/unknown-field/non-array/oversized/trailing bodies
// never break the renewal that already succeeded nor disturb the last
// good snapshot.
func TestTickSnapshotLegacyAndLifecycle(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	h := execH(s)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err)
	}

	// Legacy empty body: renewal only, no snapshot on the wire.
	if w := tickPost(h, "private", j.Claim, ""); w.Code != 200 {
		t.Fatalf("empty-body tick must renew: %d", w.Code)
	}
	v, _ := getStatus(t, h)
	if len(v.Teams) != 1 || v.Teams[0].Snapshot != nil {
		t.Fatalf("an empty tick must renew without a snapshot: %+v", v.Teams)
	}
	// The renewal is real: the expiry moved forward to about one full TTL.
	if d := time.Until(leaseUntil(s, j.Claim)); d <= 0 || d > ttl {
		t.Fatalf("an empty tick must renew the lease to ~TTL: %s", d)
	}

	before := leaseUntil(s, j.Claim)
	if w := tickPost(h, "private", j.Claim, snapFixture); w.Code != 200 {
		t.Fatalf("snapshot tick must renew: %d %s", w.Code, w.Body.String())
	}
	if after := leaseUntil(s, j.Claim); !after.After(before) {
		t.Fatalf("a snapshot tick must still renew the lease: %s -> %s", before, after)
	}
	v, body := getStatus(t, h)
	if len(v.Teams) != 1 || v.Teams[0].Snapshot == nil {
		t.Fatalf("the tick snapshot must show on the overview: %+v", v.Teams)
	}
	snap := v.Teams[0].Snapshot
	if snap.UsedSeconds != 120 || snap.LimitSeconds != 3600 || !snap.Paused ||
		snap.WatchdogSeconds != 30 || snap.RotateBytes != 2048 || len(snap.Members) != 2 {
		t.Fatalf("snapshot facts lost: %+v", snap)
	}
	if m := snap.Members[0]; m.ID != "dev" || m.Role != "worker" || m.State != "running" ||
		m.Activity != "git commit" || m.ElapsedSeconds != 45 || m.IdleSeconds != 3 ||
		!m.ToolActive || m.ContextBytes != 1024 || m.Rotations != 1 {
		t.Fatalf("member snapshot lost: %+v", m)
	}
	if m := snap.Members[1]; m.Activity != "cv_needs_input" || m.IdleSeconds != 40 {
		t.Fatalf("member snapshot lost: %+v", m)
	}
	if !strings.Contains(body, `"snapshot":`) {
		t.Fatalf("teams[].snapshot must be on the wire: %s", body)
	}

	// Broken bodies: the renewal above already succeeded, so every one of
	// these answers 200 and leaves the last good snapshot untouched.
	for _, bad := range []struct{ name, body string }{
		{"malformed", `{"used_seconds":12`},
		{"unknown field", `{"bogus":1}`},
		{"members not an array", `{"members":{"dev":"x"}}`},
		{"oversized", `{"pad":"` + strings.Repeat("x", 80<<10) + `"}`},
		{"trailing", snapFixture + `{"used_seconds":5}`},
	} {
		if w := tickPost(h, "private", j.Claim, bad.body); w.Code != 200 {
			t.Fatalf("%s tick must never break the renewal: %d", bad.name, w.Code)
		}
		v, _ = getStatus(t, h)
		if len(v.Teams) != 1 || v.Teams[0].Snapshot == nil || v.Teams[0].Snapshot.UsedSeconds != 120 {
			t.Fatalf("%s body must keep the last good snapshot: %+v", bad.name, v.Teams)
		}
	}

	// A null body is no snapshot at all: renewal answers 200 and the last
	// good snapshot stays exactly as it was.
	if w := tickPost(h, "private", j.Claim, "null"); w.Code != 200 {
		t.Fatalf("null tick must renew: %d", w.Code)
	}
	if sn, ok := leaseSnapshot(s, j.Claim); !ok || sn.UsedSeconds != 120 {
		t.Fatalf("null body must not replace the snapshot: %+v", sn)
	}
	if v, _ = getStatus(t, h); len(v.Teams) != 1 || v.Teams[0].Snapshot == nil || v.Teams[0].Snapshot.UsedSeconds != 120 {
		t.Fatalf("null body must keep the last good snapshot: %+v", v.Teams)
	}

	// A stale claim is a conflict and stores nothing.
	if w := tickPost(h, "private", "bad", snapFixture); w.Code != 409 {
		t.Fatalf("stale tick must conflict: %d", w.Code)
	}
}

// TestTickSnapshotRedaction pins the server-side display validation: the
// snapshot is redacted and bounded, claim keys never pass, configured
// credentials never pass, an activity can only be a whitelisted tool or
// command summary — never arguments, flags, quoting or prose — and a
// display number never exceeds what a console can read exactly.
func TestTickSnapshotRedaction(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	h := execH(s)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err)
	}
	body := `{"used_seconds":-5,"members":[
		{"id":"` + strings.Repeat("ab", 24) + `","role":"worker","state":"running","activity":"git commit"},
		{"id":"dev","role":"worker","state":"running","activity":"curl token ghp_zzz111 then ` + "`rm -rf /`" + `"},
		{"id":"dev2","role":"worker","state":"running","activity":"use private credential now"},
		{"id":"dev3","role":"worker","state":"nonsense","activity":"go\ntest"},
		{"id":"dev4","role":"worker","state":"running","activity":"git commit -m injected args"},
		{"id":"","role":"worker","state":"running","activity":"git status"},
		{"id":"dev5","role":"worker","state":"running","activity":"` + strings.Repeat("w", 500) + `"}
	]}`
	if w := tickPost(h, "private", j.Claim, body); w.Code != 200 {
		t.Fatalf("a hostile snapshot must not break the renewal: %d", w.Code)
	}
	v, _ := getStatus(t, h)
	if len(v.Teams) != 1 || v.Teams[0].Snapshot == nil {
		t.Fatalf("sanitized snapshot missing: %+v", v.Teams)
	}
	ms := v.Teams[0].Snapshot.Members
	if len(ms) != 6 {
		t.Fatalf("exactly the identified members survive: %+v", ms)
	}
	if v.Teams[0].Snapshot.UsedSeconds != 0 {
		t.Fatalf("negative display numbers must clamp to zero: %+v", v.Teams[0].Snapshot)
	}
	if ms[0].ID != "[redacted]" {
		t.Fatalf("a claim key must never pass through: %+v", ms[0])
	}
	if ms[1].Activity != "" {
		t.Fatalf("credential-bearing activity must be dropped: %+v", ms[1])
	}
	if ms[2].Activity != "" {
		t.Fatalf("the exec token value must never be echoed: %+v", ms[2])
	}
	if ms[3].State != "" || ms[3].Activity != "go test" {
		t.Fatalf("undocumented states blank, activity single-line: %+v", ms[3])
	}
	if ms[4].Activity != "" {
		t.Fatalf("command arguments must be refused: %+v", ms[4])
	}
	if ms[5].Activity != "" {
		t.Fatalf("over-long activity must be dropped: %+v", ms[5])
	}

	// Display numbers stay inside what every console reads exactly, and
	// negatives stay zero: bad data is ignored, never surfaced.
	nums := `{"members":[{"id":"big","elapsed_seconds":9007199254740993},{"id":"neg","elapsed_seconds":-7}]}`
	if w := tickPost(h, "private", j.Claim, nums); w.Code != 200 {
		t.Fatalf("out-of-range numbers must not break the renewal: %d", w.Code)
	}
	if sn, ok := leaseSnapshot(s, j.Claim); !ok || len(sn.Members) != 2 ||
		sn.Members[0].ElapsedSeconds != 9007199254740991 || sn.Members[1].ElapsedSeconds != 0 {
		t.Fatalf("display numbers must clamp: %+v", sn)
	}

	// Membership is only bounded by the tick body itself: a team of many
	// identified members is stored whole — no invented cap drops members.
	long := `{"members":[`
	for i := 0; i < 70; i++ {
		long += `{"id":"m` + strconv.Itoa(i) + `","role":"worker","state":"idle"},`
	}
	long = strings.TrimSuffix(long, ",") + `]}`
	if w := tickPost(h, "private", j.Claim, long); w.Code != 200 {
		t.Fatalf("bounded tick must renew: %d", w.Code)
	}
	if sn, ok := leaseSnapshot(s, j.Claim); !ok || len(sn.Members) != 70 {
		t.Fatalf("every identified member must be stored: %d", len(sn.Members))
	}
}

// TestTickSnapshotExpiryAndResidue: an expired claim's snapshot vanishes
// from display immediately and from memory when the dead lease is swept.
func TestTickSnapshotExpiryAndResidue(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	h := execH(s)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err)
	}
	if w := tickPost(h, "private", j.Claim, snapFixture); w.Code != 200 {
		t.Fatal(w.Code)
	}
	realNow := s.now
	s.now = func() time.Time { return realNow().Add(ttl + time.Minute) }

	if w := tickPost(h, "private", j.Claim, snapFixture); w.Code != 409 {
		t.Fatalf("an expired lease cannot renew: %d", w.Code)
	}
	v, _ := getStatus(t, h)
	if len(v.Teams) != 0 {
		t.Fatalf("an expired lease must be absent from the overview: %+v", v.Teams)
	}

	// The next claim sweeps the dead lease; its snapshot is gone with it.
	if _, err = s.Claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	if sn, ok := leaseSnapshot(s, j.Claim); ok {
		t.Fatalf("an expired claim must not keep a snapshot: %+v", sn)
	}
	if n := snapCount(s); n != 0 {
		t.Fatalf("only valid leases hold snapshots, found %d", n)
	}

	// A tick of a claim that lost its lease conflicts and stores nothing.
	if w := tickPost(h, "private", j.Claim, snapFixture); w.Code != 409 {
		t.Fatalf("stale claim tick: %d", w.Code)
	}
	if n := snapCount(s); n != 0 {
		t.Fatalf("a failed renewal must store nothing, found %d", n)
	}
}

// TestTickSnapshotRelease pins the revocation side of the invariant: the
// moment the claim is released, the snapshot is gone everywhere.
func TestTickSnapshotRelease(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	h := execH(s)
	j, r := ready(t, s)
	if w := tickPost(h, "private", j.Claim, snapFixture); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if v, _ := getStatus(t, h); len(v.Teams) != 1 || v.Teams[0].Snapshot == nil {
		t.Fatalf("running team snapshot missing: %+v", v.Teams)
	}
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if v, _ := getStatus(t, h); len(v.Teams) != 0 {
		t.Fatalf("a delivered lease must be gone: %+v", v.Teams)
	}
	if _, ok := leaseSnapshot(s, j.Claim); ok {
		t.Fatal("a released claim must not keep a snapshot")
	}
}

// TestTickSnapshotRestoredAfterRestart: the snapshot is memory-only —
// nothing on disk carries it, a restarted Server shows the lease without a
// snapshot, and the team's next tick restores it.
func TestTickSnapshotRestoredAfterRestart(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	h := execH(s)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err)
	}
	if w := tickPost(h, "private", j.Claim, snapFixture); w.Code != 200 {
		t.Fatal(w.Code)
	}
	// Persist the lease again while the previous snapshot is attached.
	if w := tickPost(h, "private", j.Claim, "null"); w.Code != 200 {
		t.Fatal(w.Code)
	}
	// Nothing on disk may carry the snapshot.
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "used_seconds") {
			t.Fatalf("a snapshot must never be persisted: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	s2, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	h2 := execH(s2)
	v, _ := getStatus(t, h2)
	if len(v.Teams) != 1 || v.Teams[0].Snapshot != nil {
		t.Fatalf("after restart the lease shows, the snapshot does not: %+v", v.Teams)
	}
	if w := tickPost(h2, "private", j.Claim, snapFixture); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if v, _ = getStatus(t, h2); len(v.Teams) != 1 || v.Teams[0].Snapshot == nil {
		t.Fatalf("the next tick must restore the snapshot: %+v", v.Teams)
	}
}

// TestCollaborationSnapshotAndLatestEvent: the collaboration view carries
// the optional live snapshot and the newest archived event's safe
// metadata — three strings, no body — and both stay absent (never an
// error) for quiet issues. A claim key or credential pasted into an agent
// never passes through, a bad recorded time is stepped over, and the
// metadata is read from the response that actually carries it.
func TestCollaborationSnapshotAndLatestEvent(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	// No history, no lease: both optional facts absent, no error.
	w := collaborationGet(t, s, "admin", "pass", pr.Name, "opaque")
	if w.Code != 200 {
		t.Fatalf("quiet issue collaboration: %d", w.Code)
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	if rep.Snapshot != nil || rep.LatestEvent != nil {
		t.Fatalf("quiet issue must omit both optional facts: %+v", rep)
	}

	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	t4 := t3.Add(time.Minute)
	for _, e := range []p.Event{
		{ID: "e1", Agent: "dev", Role: "worker", Kind: "talk", Time: t1.Format(time.RFC3339Nano), Text: "working"},
		{ID: "e2", Agent: "lead", Role: "lead", Kind: "assign", To: "dev", Delegation: 1, Time: t2.Format(time.RFC3339Nano), Text: "add the button"},
		{ID: "e3", Agent: j.Claim + "-worker", Role: "worker", Kind: "talk", Time: t3.Format(time.RFC3339Nano), Text: "claim-key agent"},
		{ID: "e4", Agent: "Bearer ghp_leak777", Role: "worker", Kind: "talk", Time: t4.Format(time.RFC3339Nano), Text: "credential agent"},
		{ID: "e5", Agent: "dev", Role: "worker", Kind: "talk", Time: "not-a-time", Text: "bad clock"},
	} {
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	if w := tickPost(execH(s), "private", j.Claim, snapFixture); w.Code != 200 {
		t.Fatal(w.Code)
	}
	w = collaborationGet(t, s, "admin", "pass", pr.Name, "opaque")
	if w.Code != 200 {
		t.Fatalf("collaboration after events: %d", w.Code)
	}
	rep = decodeCollaboration(t, w.Body.Bytes())
	if rep.Snapshot == nil || len(rep.Snapshot.Members) != 2 || rep.Snapshot.Members[0].Activity != "git commit" {
		t.Fatalf("the collaboration view must show the live snapshot: %+v", rep.Snapshot)
	}
	le := rep.LatestEvent
	if le == nil || le.Agent != "[redacted]" || le.Kind != "talk" || le.Time != t4.Format(time.RFC3339Nano) {
		t.Fatalf("latest archived event metadata wrong: %+v", le)
	}
	if _, err := time.Parse(time.RFC3339, le.Time); err != nil {
		t.Fatalf("latest_event time must be RFC3339: %v", err)
	}
	// Metadata only, from the response that carries it: no event text, no
	// claim key, no credential — and a bad recorded clock is stepped over,
	// never surfaced.
	for _, leak := range []string{"add the button", "working", "claim-key agent", "credential agent", "bad clock", j.Claim, "ghp_leak777", "not-a-time"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("latest_event must never carry %q: %s", leak, w.Body.String())
		}
	}
}

func TestSnapshotDisplayBoundaries(t *testing.T) {
	snap := p.TeamSnapshot{Members: []p.MemberSnapshot{
		{ID: "dev-runner-token", Role: "worker", State: "running"},
		{ID: "_qa", Role: "private text", State: "private text", Activity: "git status"},
	}}
	sanitizeSnapshot(&snap, "runner-token", "console-password")
	if len(snap.Members) != 2 || snap.Members[0].ID != "[redacted]" || snap.Members[1].ID != "_qa" ||
		snap.Members[1].Role != "" || snap.Members[1].State != "" || snap.Members[1].Activity != "git status" {
		t.Fatalf("unexpected display fields: %+v", snap)
	}
	e := latestEvent([]p.Event{{Time: time.Now().Format(time.RFC3339Nano), Agent: "console-password", Kind: "runner-token"}}, "runner-token", "console-password")
	if e == nil || e.Agent != "[redacted]" || e.Kind != "[redacted]" {
		t.Fatalf("metadata leaked credentials: %+v", e)
	}
}
