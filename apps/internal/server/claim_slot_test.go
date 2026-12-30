package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func slotRequest(ctx context.Context, s *Server, op string, w http.ResponseWriter) {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, execPath+op, nil)
	r.Header.Set("Authorization", "Bearer key")
	s.Handler("key", "admin", "pw", nil).ServeHTTP(w, r)
}

func slotJob(t *testing.T, s *Server, op string, want int) p.Job {
	t.Helper()
	w := httptest.NewRecorder()
	slotRequest(t.Context(), s, op, w)
	if w.Code != want {
		t.Fatalf("%s: got HTTP %d, want %d", op, w.Code, want)
	}
	var j p.Job
	if want == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil || j.Claim == "" {
			t.Fatalf("%s: missing job: %v", op, err)
		}
	}
	return j
}

func TestRestrictedClaims(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &pageHost{fixture: f, pages: [][]p.Issue{f.issues}}
	s.hosts[pr.Name] = h
	slotJob(t, s, "claim/queue", 204)
	if h.reads != 0 || len(h.gets) != 0 || len(s.active) != 0 {
		t.Fatal("queue poll reached ordinary selection")
	}
	parkOne(t, s, f, pr)
	f.issues = append(f.issues, p.Issue{ID: "second", Title: "work"})
	h.pages = [][]p.Issue{f.issues}
	j := slotJob(t, s, "claim/work", 200)
	if j.Queue != nil || j.Issue.ID != "second" || laneOf(t, pr, "opaque").Stage != laneWait {
		t.Fatal("work-only poll took the parked head")
	}
	reads := h.reads
	q := slotJob(t, s, "claim/queue", 200)
	if q.Queue == nil || q.Issue.ID != "opaque" || laneOf(t, pr, "opaque").Claim != q.Claim {
		t.Fatal("queue-only poll missed the head")
	}
	slotJob(t, s, "claim/queue", 204)
	if h.reads != reads || len(s.active) != 2 {
		t.Fatal("busy lane fell through to ordinary selection")
	}
}

func TestQueuePollResolvesHostedCIWithoutSelection(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f, state: "pending"}
	s.hosts[pr.Name] = gate
	j, r := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	f.issues = append(f.issues, p.Issue{ID: "second", Title: "work"})
	h := &pageHost{fixture: f, pages: [][]p.Issue{f.issues}}
	s.hosts[pr.Name] = h
	slotJob(t, s, "claim/queue", 204)
	if f.merges != 0 || len(h.gets) != 0 {
		t.Fatal("backoff bypassed")
	}
	advanceClock(t, s, waitBackoff(1, "checks")+time.Minute)
	slotJob(t, s, "claim/queue", 204)
	if f.merges != 1 || f.closes != 1 || !f.issues[0].Closed || h.reads != 0 || len(s.active) != 0 {
		t.Fatalf("merges=%d closes=%d pages=%d leases=%d", f.merges, f.closes, h.reads, len(s.active))
	}
	f.pr = p.PR{} // The fixture has one PR slot. The second issue has no PR.
	if job := slotJob(t, s, "claim", 200); job.Issue.ID != "second" || job.Queue != nil {
		t.Fatal("default claim lost the next team")
	}
}

func TestQueuePollDiscard(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"cancel", "write"} {
		t.Run(mode, func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			parkOne(t, s, f, pr)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "cancel" {
				// (#1133) The poll request no longer owns the claim: the
				// server lifecycle does. Cancel it as admission starts the
				// lease clock, after the lane transition — a shutdown must
				// still abort the claim and discard the turn cleanly.
				lifecycle, stopLifecycle := context.WithCancel(context.Background())
				defer stopLifecycle()
				s.SetLifecycle(lifecycle)
				now := s.now
				s.now = func() time.Time {
					if lane := laneOf(t, pr, "opaque"); lane != nil && lane.Stage == laneVerify {
						stopLifecycle()
					}
					return now()
				}
				w := httptest.NewRecorder()
				slotRequest(ctx, s, "claim/queue", w)
				s.now = now
				if lifecycle.Err() == nil || w.Code != 422 {
					t.Fatalf("cancelled=%v status=%d", lifecycle.Err(), w.Code)
				}
				// The discarded turn must redispatch once the server is
				// serving again.
				stopLifecycle()
				s.SetLifecycle(context.Background())
			} else {
				slotRequest(ctx, s, "claim/queue", failedClaimWriter{httptest.NewRecorder()})
			}
			d := readDecisionOr(t, t.Context(), pr, "opaque")
			files, err := os.ReadDir(filepath.Join(root, "leases"))
			if err != nil || len(files) != 0 || len(s.active) != 0 || d.Lane == nil || d.Lane.Stage != laneWait || d.Lane.Claim != "" || d.Drifts != 0 {
				t.Fatalf("discard failed: %v leases=%d active=%d lane=%+v drifts=%d", err, len(files), len(s.active), d.Lane, d.Drifts)
			}
			if slotJob(t, s, "claim/queue", 200).Queue == nil {
				t.Fatal("not redispatched")
			}
		})
	}
}

func TestQueuePollSkipsBusyProject(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	parkOne(t, s, f, pr)
	busy := p.Project{Name: "alpha", Kind: "local", Path: testRepo(t), Base: "main"}
	s, err := New(s.root, []p.Project{busy, pr}, map[string]p.Host{busy.Name: &fixture{}, pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	lk := s.pl(busy.Name)
	lk.Lock()
	defer lk.Unlock()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		slotRequest(t.Context(), s, "claim/queue", w)
		done <- w
	}()
	select {
	case w := <-done:
		var j p.Job
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &j) != nil || j.Queue == nil || j.Project.Name != pr.Name {
			t.Fatal("failed to dispatch free project's queue", w.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queue poll blocked on busy project")
	}
}

// A real Runner with its only work slot occupied must still synthesize the
// parked patch, report its result and let the Server hold the unapproved
// synthesized candidate until a human approves that exact head.
func TestQueuePollFullRunner(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	candidateFile(t, pr, "one.txt", "one")
	j, r := parkOne(t, s, f, pr)
	f.issues = append(f.issues, p.Issue{ID: "second", Title: "work"})
	web := httptest.NewServer(s.Handler("key", "admin", "pw", nil))
	defer web.Close()
	cfg := node.Config{Runtime: t.TempDir(), Server: web.URL, Capacity: 1, Models: p.Models{Lead: []string{"no-lead"}, Worker: []string{"no-worker"}, Reviewer: []string{"no-reviewer"}}}
	held, err := node.Lock(filepath.Join(cfg.Runtime, strings.Repeat("a", 64)+".team"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// Use the server suite's Git fixture for synthesis. The integration
	// suite exercises the same saturated path through team.Dispatch.
	var syn string
	run := func(_ context.Context, job p.Job, _ p.Models, _ string, _ p.Sink, _ ...team.RunOption) (p.Result, error) {
		if job.Queue == nil || job.Issue.ID != j.Issue.ID || job.Head != r.Head || job.Project.Path != "" || job.LocalRepo == "" {
			t.Fatal("full runner received wrong job")
		}
		runnerProject := job.Project
		runnerProject.Path = job.LocalRepo
		syn = synth(t, runnerProject, job.Base, job.Head, job.Branch)
		if got := gitTest(t, pr.Path, "rev-parse", j.Branch); got != r.Head {
			t.Fatal("synthesis moved the Server branch before delivery")
		}
		return verifyResult(r, syn), nil
	}
	if err := node.Serve(ctx, cfg, "key", "", true, run); err != nil {
		t.Fatal(err)
	}
	if syn == "" {
		t.Fatal("saturated runner did not handle the queue job")
	}
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.Hold != "closed" || d.Delivery == nil || !d.Delivery.Authorized || d.Delivery.PR.Head != syn || d.Delivery.Approval != nil {
		t.Fatalf("the synthesized candidate must close without human credentials: %+v", d)
	}
	if f.merges != 1 || f.closes != 1 || !f.issues[0].Closed || f.issues[1].Closed || len(s.active) != 0 {
		t.Fatalf("merges=%d closes=%d leases=%d", f.merges, f.closes, len(s.active))
	}
	if got := gitTest(t, pr.Path, "rev-parse", j.Branch); got == r.Head || got != f.pr.Head {
		t.Fatal("delivery missed synthesized candidate")
	}
}
