package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func runnerExec(h http.Handler, op, claim, runner, name string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, execPath+op, strings.NewReader("null"))
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set("X-ClickVibe-Claim", claim)
	r.Header.Set("X-ClickVibe-Runner-ID", runner)
	r.Header.Set("X-ClickVibe-Runner-Name", name)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func claimRemote(t *testing.T, h http.Handler, runner, name string) p.Job {
	t.Helper()
	w := runnerExec(h, p.ClaimAny, "", runner, name)
	var job p.Job
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &job) != nil || job.Claim == "" {
		t.Fatalf("claim: %d %s", w.Code, w.Body.String())
	}
	return job
}

func TestRemoteRunnerIdentityAndResume(t *testing.T) {
	t.Parallel()
	s, clock, h := statusServer(t, &deskProbe{})
	clock.cur = clock.cur.In(time.FixedZone("UTC+8", 8*3600))
	mac, ubuntu := nodeID("mac"), nodeID("ubuntu")
	notices := make(chan p.Comment, 4)
	s.OnIssueMessage(func(_ p.Item, c p.Comment) { notices <- c })
	j := claimRemote(t, h, mac, "Mac   研发")
	if err := s.Log(t.Context(), j.Claim, startEvent("start")); err != nil {
		t.Fatal(err)
	}
	if got := nextNotice(t, notices).Text; !strings.Contains(got, "已由 Mac 研发 上的 Team 领取") {
		t.Fatalf("notice has no Runner name: %s", got)
	}
	body := strings.Replace(snapJSON(mac, "dev", 2, 1), startedAt, "2026-12-20T08:00:00+08:00", 1)
	body = strings.Replace(body, `"capacity"`, `"name":"Mac\u0000 研发","capacity"`, 1)
	if w := heartbeatPost(h, "private", body); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := heartbeatPost(h, "private", strings.Replace(snapJSON(ubuntu, "dev", 1, 0), `"capacity"`, `"name":"private","capacity"`, 1)); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	v, wire := getStatus(t, h)
	if len(v.Runners) != 2 || len(v.Teams) != 1 || v.Teams[0].RunnerID != mac || v.Teams[0].RunnerName != "Mac 研发" {
		t.Fatalf("Runner ownership missing: %s", wire)
	}
	for _, runner := range v.Runners {
		if runner.ID == mac && runner.Name != "Mac 研发" {
			t.Fatal(runner)
		}
		if runner.ID == ubuntu && runner.Name != "" {
			t.Fatal("credential reached the Runner display")
		}
	}
	if strings.Contains(wire, "+08:00") || strings.Contains(wire, "private") {
		t.Fatalf("non-UTC time or credential on wire: %s", wire)
	}

	clock.Add(ttl)
	if v, _ := getStatus(t, h); len(v.Teams) != 0 {
		t.Fatal("lease remained active at its expiry boundary")
	}
	if w := runnerExec(h, "base", j.Claim, mac, "Mac 研发"); w.Code != 409 || w.Header().Get("X-ClickVibe-Lease-Expired") != "1" {
		t.Fatalf("expired project operation must be refused before dispatch: %d, %v", w.Code, w.Header())
	}
	if w := runnerExec(h, "tick", j.Claim, mac, "Mac 研发"); w.Code != 200 {
		t.Fatalf("uncontested tick: %d %s", w.Code, w.Body.String())
	}
	v, _ = getStatus(t, h)
	if len(v.Teams) != 1 || v.Teams[0].RunnerID != mac || v.Teams[0].TTLSeconds != int(ttl/time.Second) || !v.Teams[0].Started {
		t.Fatalf("Team did not resume with its prior state: %+v", v.Teams)
	}
	select {
	case got := <-notices:
		t.Fatalf("renewal must not repeat start: %+v", got)
	default:
	}
}

func TestRemoteRunnerClaimTiersAndPermanentPreemption(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	h := execH(s)
	clock.Add(time.Hour)
	f.issues[0].ID = "1"
	f.issues[0].CreatedAt = clock.Now().Add(-time.Hour)
	mac, ubuntu := nodeID("mac"), nodeID("ubuntu")
	first := claimRemote(t, h, mac, "mac")
	clock.Add(ttl)
	f.issues = append(f.issues,
		p.Issue{ID: "4", Title: "blocked", Body: "Depends-on: #1", CreatedAt: clock.Now().Add(-time.Minute)},
		p.Issue{ID: "3", Title: "newer", CreatedAt: clock.Now()},
		p.Issue{ID: "2", Title: "older", CreatedAt: clock.Now().Add(-time.Second)},
	)
	for _, want := range []string{"2", "3"} {
		job := claimRemote(t, h, ubuntu, "ubuntu")
		if job.Issue.ID != want {
			t.Fatalf("normal tier expected #%s, got #%s", want, job.Issue.ID)
		}
	}
	path := filepath.Join(root, "leases", first.Claim+".json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("normal claims removed the expired lease: %v", err)
	}
	replacement := claimRemote(t, h, ubuntu, "ubuntu")
	if replacement.Issue.ID != "1" || replacement.Claim == first.Claim {
		t.Fatalf("blocked normal tier did not fall back: %+v", replacement)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preemption left the old lease on disk: %v", err)
	}
	if err := s.Finish(t.Context(), replacement.Claim, p.Result{Status: "failed", Summary: "test"}); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, false)
	if err != nil {
		t.Fatal(err)
	}
	if w := runnerExec(execH(restarted), "tick", first.Claim, mac, "mac"); w.Code != 409 {
		t.Fatalf("old claim revived after successor finished: %d %s", w.Code, w.Body.String())
	}
}

func TestExpiredRunnerTickRacesPreemption(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	h := execH(s)
	owner := nodeID("mac")
	j := claimRemote(t, h, owner, "mac")
	clock.Add(ttl)
	begin := make(chan struct{})
	tick, claim := make(chan int, 1), make(chan int, 1)
	go func() {
		<-begin
		tick <- runnerExec(h, "tick", j.Claim, owner, "mac").Code
	}()
	go func() {
		<-begin
		claim <- runnerExec(h, p.ClaimAny, "", nodeID("ubuntu"), "ubuntu").Code
	}()
	close(begin)
	ticked, claimed := <-tick, <-claim
	// Claim may skip a project while tick holds its lock, or tick may
	// observe that claim won. Both must never acquire ownership.
	if !(ticked == 200 && claimed == 204) && !(ticked == 409 && claimed == 200) {
		t.Fatalf("tick=%d claim=%d", ticked, claimed)
	}
}

func TestExpiredRunnerCannotResumeAfterRevocationOrAdmissionChange(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"pause", "cancel", "close", "exclude", "block"} {
		t.Run(change, func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			clock := newClock()
			s.now = clock.Now
			h := execH(s)
			mac := nodeID("mac")
			j := claimRemote(t, h, mac, "mac")
			clock.Add(ttl)
			switch change {
			case "pause", "cancel":
				if err := s.Act(t.Context(), p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: change}); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(root, "leases", j.Claim+".json")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("operator action did not revoke the expired lease: %v", err)
				}
			case "close":
				f.issues[0].Closed = true
			case "exclude":
				f.issues[0].Labels = []string{"clickvibe:ignore"}
			case "block":
				f.issues[0].OpenBlockers = []string{"42"}
			}
			if w := runnerExec(h, "tick", j.Claim, mac, "mac"); w.Code != 409 {
				t.Fatalf("%s tick: %d %s", change, w.Code, w.Body.String())
			}
			if change == "close" || change == "exclude" {
				if next, err := s.Claim(t.Context()); err != nil || next.Claim != "" {
					t.Fatalf("claim for ineligible issue: %+v, %v", next, err)
				}
				if _, err := os.Stat(filepath.Join(root, "leases", j.Claim+".json")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("scan retained an ineligible lease: %v", err)
				}
			}
		})
	}
}

func TestExpiredQueueVerificationResumesAndYieldsToOrdinaryWork(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	parkOne(t, s, f, pr)
	h := execH(s)
	mac, ubuntu := nodeID("mac"), nodeID("ubuntu")
	verify := claimRemote(t, h, mac, "mac")
	if verify.Queue == nil {
		t.Fatal("expected queue verification")
	}
	clock.Add(ttl)
	if w := runnerExec(h, "tick", verify.Claim, mac, "mac"); w.Code != 200 {
		t.Fatalf("queue verification did not resume: %d %s", w.Code, w.Body.String())
	}
	clock.Add(ttl)
	f.issues = append(f.issues, p.Issue{ID: "regular", Title: "ordinary work"})
	if next := claimRemote(t, h, ubuntu, "ubuntu"); next.Queue != nil || next.Issue.ID != "regular" {
		t.Fatalf("expired verifier displaced ordinary work: %+v", next)
	}
	if next := claimRemote(t, h, ubuntu, "ubuntu"); next.Queue == nil || next.Issue.ID != verify.Issue.ID || next.Claim == verify.Claim {
		t.Fatalf("expired verifier was not immediately replaced: %+v", next)
	}
	if w := runnerExec(h, "tick", verify.Claim, mac, "mac"); w.Code != 409 {
		t.Fatalf("preempted verifier resumed: %d %s", w.Code, w.Body.String())
	}
}

func TestExpiredClaimYieldsAcrossProjects(t *testing.T) {
	t.Parallel()
	_, a, pa, root := setup(t, false)
	_, b, pb, _ := setup(t, false)
	pa.Name, pb.Name = "alpha", "beta"
	b.issues = nil
	s, err := New(root, []p.Project{pa, pb}, map[string]p.Host{pa.Name: a, pb.Name: b}, false)
	if err != nil {
		t.Fatal(err)
	}
	clock := newClock()
	s.now = clock.Now
	h := execH(s)
	job := claimRemote(t, h, nodeID("mac"), "mac")
	clock.Add(ttl)
	s.cursor = 0 // Start at alpha so this claim must look past its expired issue.
	b.issues = []p.Issue{{ID: "fresh", Title: "new work"}}
	if next := claimRemote(t, h, nodeID("ubuntu"), "ubuntu"); next.Project.Name != pb.Name {
		t.Fatalf("an expired issue in alpha displaced a fresh one in beta: %+v", next)
	}
	if w := runnerExec(h, "tick", job.Claim, nodeID("mac"), "mac"); w.Code != 200 {
		t.Fatalf("expired claim did not survive a fresh claim elsewhere: %d %s", w.Code, w.Body.String())
	}
}

func TestFailedLeaseReplacementPreservesTheOriginal(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	h := execH(s)
	mac := nodeID("mac")
	old := claimRemote(t, h, mac, "mac")
	clock.Add(ttl)
	next := old
	next.Claim = token()
	// A directory at the successor's path rejects the commit rename
	// after staging, exercising restoration without permission fixtures.
	if err := os.Mkdir(filepath.Join(root, "leases", next.Claim+".json"), 0700); err != nil {
		t.Fatal(err)
	}
	lock := s.pl(pr.Name)
	lock.Lock()
	err := s.admit(t.Context(), next)
	lock.Unlock()
	if err == nil {
		t.Fatal("replacement unexpectedly committed")
	}
	if w := runnerExec(h, "tick", old.Claim, mac, "mac"); w.Code != 200 {
		t.Fatalf("failed replacement revoked the original claim: %d %s", w.Code, w.Body.String())
	}
}
