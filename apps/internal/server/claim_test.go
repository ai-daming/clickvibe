package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type pageHost struct {
	*fixture
	pages               [][]p.Issue
	since               time.Time
	prior, gets, probes []string
	reads               int
	cancel              context.CancelFunc
}

func (h *pageHost) OpenIssues(ctx context.Context, since time.Time, prior []string) iter.Seq2[[]p.Issue, error] {
	h.since, h.prior = since, prior
	return func(yield func([]p.Issue, error) bool) {
		for _, id := range prior {
			for _, i := range h.issues {
				if i.ID == id && !yield([]p.Issue{i}, nil) {
					return
				}
			}
		}
		for _, page := range h.pages {
			h.reads++
			if !yield(page, nil) {
				return
			}
		}
	}
}
func (h *pageHost) Get(ctx context.Context, id string) (p.Issue, error) {
	h.gets = append(h.gets, id)
	return h.fixture.Get(ctx, id)
}
func (h *pageHost) Blockers(_ context.Context, id string) ([]string, error) {
	h.probes = append(h.probes, id)
	if id == "changed" {
		return []string{"external/repo#1"}, nil
	}
	return nil, nil
}
func (h *pageHost) Comments(ctx context.Context, id string) ([]p.Comment, error) {
	if h.cancel != nil {
		h.cancel()
	}
	return h.fixture.Comments(ctx, id)
}

func TestClaimPagesFIFO(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &pageHost{fixture: f}
	s.hosts[pr.Name] = h
	start := time.Now().UTC()
	for n := 0; n < 205; n++ {
		if n%50 == 0 {
			h.pages = append(h.pages, nil)
		}
		i := p.Issue{ID: fmt.Sprint(n + 1), CreatedAt: start.Add(time.Duration(n) * time.Second), OpenBlockers: []string{"repo#1"}}
		if n%2 != 0 {
			i.OpenBlockers = []string{}
			i.Body = "Depends-on: demo#1"
		}
		if n == 2 {
			i.OpenBlockers = []string{}
			i.Body = "Dependencies: #50"
		}
		h.pages[n/50] = append(h.pages[n/50], i)
	}
	for _, id := range []string{"closed", "excluded", "changed", "edited", "first", "second"} {
		i := p.Issue{ID: id, Title: "listed", CreatedAt: start.Add(time.Duration(205+len(f.issues)) * time.Second), OpenBlockers: []string{}}
		h.pages[4] = append(h.pages[4], i)
		i.OpenBlockers = nil
		i.Title = "fresh"
		switch id {
		case "closed":
			i.Closed = true
		case "excluded":
			i.Labels = []string{"draft"}
		case "edited":
			i.Body = "Depends-on: #1"
		}
		f.issues = append(f.issues, i)
	}
	h.pages = append(h.pages, []p.Issue{{ID: "never"}})
	j, err := s.Claim(t.Context())
	if err != nil || j.Issue.ID != "first" || j.Issue.Title != "fresh" || h.reads != 5 || !slices.Equal(h.gets, []string{"closed", "excluded", "changed", "edited", "first"}) || !slices.Equal(h.probes, []string{"changed", "first"}) {
		t.Fatalf("job %s %v pages %d gets %v probes %v", j.Issue.ID, err, h.reads, h.gets, h.probes)
	}
}

func TestWatermarkSkewAndResume(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	now := time.Date(2026, 5, 2, 12, 30, 0, 0, time.FixedZone("local", 8*3600))
	s.now = func() time.Time { return now }
	at := now.Add(time.Hour)
	f.issues = nil
	for n := 0; n < 1001; n++ {
		f.issues = append(f.issues, p.Issue{ID: fmt.Sprint(n), CreatedAt: at.Add(time.Duration(n-1000) * time.Second)})
	}
	f.issues = append(f.issues, p.Issue{ID: "closed", Closed: true, CreatedAt: at.Add(time.Hour)})
	h := &pageHost{fixture: f}
	s.hosts[pr.Name] = h
	if err := s.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	var marker struct {
		At time.Time `json:"enrolled_at"`
	}
	data, err := os.ReadFile(filepath.Join(root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo)))
	if err != nil || json.Unmarshal(data, &marker) != nil || !marker.At.Equal(at) || marker.At.Location() != time.UTC {
		t.Fatalf("marker %s %v", data, err)
	}
	if refs := gitTest(t, pr.Path, "for-each-ref", "refs/clickvibe/decisions/"); refs != "" {
		t.Fatal("wrote historical decisions")
	}
	if item, err := s.Item(ctx, pr.Name, "1"); err != nil || item.Status != "paused" {
		t.Fatal(item, err)
	}
	f.issues = append(f.issues, p.Issue{ID: "new", CreatedAt: at.Add(time.Second)})
	h.pages = [][]p.Issue{{f.issues[0], f.issues[1000], f.issues[len(f.issues)-1]}}
	j, err := s.Claim(ctx)
	if err != nil || j.Issue.ID != "new" || !h.since.Equal(at) || !slices.Equal(h.gets, []string{"1", "new"}) {
		t.Fatal(j, err, h.since, h.gets)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "1", Action: "resume", ExpectedStatus: "paused"}); err != nil {
		t.Fatal(err)
	}
	s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	j, err = s.Claim(ctx)
	if err != nil || j.Issue.ID != "1" || !slices.Equal(h.prior, []string{"1"}) || !h.since.Equal(at) {
		t.Fatal(j, err, h.prior, h.since)
	}
}

func TestLegacyEnrollmentAndDecisionPrecedence(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{true, false} {
		t.Run(fmt.Sprint(legacy), func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			ctx := t.Context()
			f.issues = []p.Issue{{ID: "held", CreatedAt: time.Unix(1, 0)}, {ID: "resumed", CreatedAt: time.Unix(2, 0)}}
			for _, i := range f.issues {
				d := decision{}
				if i.ID == "held" {
					d.Hold = "paused"
				}
				if err := d.save(ctx, pr, i.ID); err != nil {
					t.Fatal(err)
				}
			}
			h := &pageHost{fixture: f}
			s.hosts[pr.Name] = h
			if legacy {
				if err := s.atomicWrite(filepath.Join(root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo)), true); err != nil {
					t.Fatal(err)
				}
				h.pages = [][]p.Issue{f.issues}
			}
			if err := s.Enroll(ctx); err != nil {
				t.Fatal(err)
			}
			j, err := s.Claim(ctx)
			if err != nil || j.Issue.ID != "resumed" || h.since.IsZero() != legacy || !slices.Equal(h.gets, []string{"resumed"}) {
				t.Fatal(j, err, h.since, h.gets)
			}
			if d := readDecisionOr(t, ctx, pr, "held"); d.Hold != "paused" {
				t.Fatal(d)
			}
		})
	}
}

func TestCancelledClaimDoesNotLease(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := &pageHost{fixture: f, pages: [][]p.Issue{f.issues}, cancel: cancel}
	s.hosts[pr.Name] = h
	j, err := s.Claim(ctx)
	if j.Claim != "" || !errors.Is(err, context.Canceled) || len(s.active) != 0 {
		t.Fatal(j, err, s.active)
	}
	if files, err := os.ReadDir(filepath.Join(root, "leases")); err != nil || len(files) > 0 {
		t.Fatal(files, err)
	}
	h.cancel = nil
	if j, err := s.Claim(t.Context()); err != nil || j.Claim == "" {
		t.Fatal(j, err)
	}
}

type failedClaimWriter struct{ *httptest.ResponseRecorder }

func (w failedClaimWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestClaimHTTPFailedHandoff(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	f.issues = []p.Issue{{ID: "newer", CreatedAt: time.Unix(2, 0)}, {ID: "oldest", CreatedAt: time.Unix(1, 0)}}
	handler := s.Handler("key", "admin", "pw", nil)
	claim := func(w http.ResponseWriter) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, execPath+"claim", nil)
		r.Header.Set("Authorization", "Bearer key")
		handler.ServeHTTP(w, r)
	}
	claim(failedClaimWriter{httptest.NewRecorder()})
	if s.owner(pr.Name, "oldest") != "" || len(s.active) != 0 {
		t.Fatal("lost response stranded a lease")
	}
	if files, err := os.ReadDir(filepath.Join(root, "leases")); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	w := httptest.NewRecorder()
	claim(w)
	var j p.Job
	if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil || w.Code != http.StatusOK || j.Issue.ID != "oldest" || j.Claim == "" || s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatal(w.Code, j, err)
	}
}

func TestClaimCancellationDuringAdmission(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := &pageHost{fixture: f, pages: [][]p.Issue{f.issues}}
	s.hosts[pr.Name] = h
	// After prepare reads comments, the next clock read starts the lease TTL.
	h.cancel = func() { s.now = func() time.Time { cancel(); return time.Now() } }
	j, err := s.Claim(ctx)
	if !errors.Is(err, context.Canceled) || j.Claim != "" || len(s.active) > 0 {
		t.Fatal(j, err)
	}
	restored, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.active) != 0 {
		t.Fatal("restart resurrected a cancelled claim")
	}
}

func TestWatermarkReceiptOffList(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint(legacy), func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			ctx := t.Context()
			f.issues[0].Closed = true
			f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: true}
			d := decision{Hold: "needs_input", Delivery: &delivery{Issue: "opaque", Pending: "close", PR: f.pr}}
			d.Delivery.PR.Merged = false
			if err := d.save(ctx, pr, "opaque"); err != nil {
				t.Fatal(err)
			}
			h := &pageHost{fixture: f}
			s.hosts[pr.Name] = h
			if legacy {
				if err := s.atomicWrite(filepath.Join(root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo)), true); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Enroll(ctx); err != nil {
				t.Fatal(err)
			}
			if j, err := s.Claim(ctx); j.Claim != "" || err != nil {
				t.Fatal(j, err)
			}
			got := readDecisionOr(t, ctx, pr, "opaque")
			if got.Hold != "closed" || got.Delivery == nil || got.Delivery.Pending != "" || f.closes != 0 {
				t.Fatal(got, f.closes)
			}
		})
	}
}

type latestHost struct {
	*fixture
	err error
}

func (h latestHost) LatestOpen(context.Context) (time.Time, error) { return time.Unix(1, 0), h.err }
func (h latestHost) List(context.Context) ([]p.Issue, error) {
	return nil, errors.New("unexpected full list")
}

func TestEnrollmentFailureAndClock(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	marker := filepath.Join(root, "enrolled-"+hash(pr.Name, pr.Path, pr.Repo))
	cause := waitErr("rate limit exceeded")
	s.hosts[pr.Name] = latestHost{f, cause}
	if err := s.Enroll(ctx); !errors.Is(err, cause) {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("failed read recorded enrollment", err)
	}
	s.hosts[pr.Name] = latestHost{f, nil}
	now := time.Unix(12345, 678)
	s.now = func() time.Time { return now }
	if err := s.Enroll(ctx); err != nil || !s.pl(pr.Name).enrolledAt().Equal(now) {
		t.Fatal(err, s.pl(pr.Name).enrolledAt())
	}
	if err := os.WriteFile(marker, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(ctx); err == nil {
		t.Fatal("accepted corrupt enrollment marker")
	}
}

func TestClaimKnownOpenBeforeUnlistedDependencies(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.Repo = "acme/demo"
	s.projects[pr.Name] = pr
	h := &pageHost{fixture: f, pages: [][]p.Issue{{{ID: "1", Body: "Dependencies: #unlisted acme/demo#2"}, {ID: "2", Labels: []string{"draft"}}}}}
	s.hosts[pr.Name] = h
	if j, err := s.Claim(t.Context()); j.Claim != "" || err != nil || len(h.gets) != 0 || len(h.probes) != 0 {
		t.Fatal(j, err, h.gets, h.probes)
	}
}

func TestClaimDiscardRestoresQueue(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j := p.Job{Project: pr, Issue: f.issues[0], Claim: token(), Queue: &p.QueueVerify{}}
	d := decision{Hold: "queue", Lane: &laneSlot{Stage: laneVerify, Claim: j.Claim, Issue: j.Issue.ID}}
	if err := d.save(t.Context(), pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.admitClaim(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	if err := s.discardClaim(j); err != nil {
		t.Fatal(err)
	}
	restored := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if restored.Lane == nil || restored.Lane.Claim != "" || restored.Lane.Stage != laneWait || restored.Drifts != 0 || len(s.active) != 0 {
		t.Fatal(restored, s.active)
	}
}

func TestClaimMissingAndCrossRepoDependencies(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.issues[0].Body = "Dependencies: #offlist other/repo#opaque"
	f.issues = append(f.issues, p.Issue{ID: "offlist", Closed: true})
	h := &pageHost{fixture: f, pages: [][]p.Issue{f.issues[:1]}}
	s.hosts[pr.Name] = h
	other := &fixture{issues: []p.Issue{{ID: "opaque", Closed: true}}}
	s.projects["other"] = p.Project{Name: "other", Repo: "other/repo", Path: testRepo(t), Base: "main"}
	s.hosts["other"] = other
	j, err := s.Claim(t.Context())
	if err != nil || j.Issue.ID != "opaque" || !slices.Equal(h.gets, []string{"offlist", "opaque"}) || other.gets.Load() != 1 {
		t.Fatal(j, err, h.gets, other.gets.Load())
	}
}
