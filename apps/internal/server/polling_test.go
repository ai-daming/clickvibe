package server

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Only delay the selected read. The scheduler needs the same Host methods
// to reconcile a published head and to dispatch a parked candidate.
type pollingHost struct {
	p.Host
	before func(context.Context, string) error
}

func (h pollingHost) Get(ctx context.Context, id string) (p.Issue, error) {
	if err := h.before(ctx, "Get"); err != nil {
		return p.Issue{}, err
	}
	return h.Host.Get(ctx, id)
}

func (h pollingHost) List(ctx context.Context) ([]p.Issue, error) {
	if err := h.before(ctx, "List"); err != nil {
		return nil, err
	}
	return h.Host.List(ctx)
}

func (h pollingHost) Comments(ctx context.Context, id string) ([]p.Comment, error) {
	if err := h.before(ctx, "Comments"); err != nil {
		return nil, err
	}
	return h.Host.Comments(ctx, id)
}

type pollRead struct {
	name, method string
	call         func(context.Context) error
}

func pollReads(s *Server, j p.Job) []pollRead {
	n, id := j.Project.Name, j.Issue.ID
	discuss := func(ctx context.Context) error { _, _, err := s.Discussion(ctx, n, id); return err }
	return []pollRead{
		{"comments", "Comments", func(ctx context.Context) error { _, err := s.comments(ctx, j.Claim); return err }},
		{"issue", "Get", func(ctx context.Context) error { _, err := s.issue(ctx, j.Claim); return err }},
		{"Items", "List", func(ctx context.Context) error { _, err := s.Items(ctx, n); return err }},
		{"Item", "Get", func(ctx context.Context) error { _, err := s.Item(ctx, n, id); return err }},
		{"Discussion", "Get", discuss},
		{"Discussion", "Comments", discuss},
	}
}

func TestPollingAllowsQueueProgress(t *testing.T) {
	for _, op := range []string{p.ClaimAny, p.ClaimQueue} {
		for _, stage := range []string{"checks", "verify"} {
			t.Run(op+"/"+stage, func(t *testing.T) {
				s, f, pr, _ := setup(t, false)
				j, r := ready(t, s)
				f.issues = append(f.issues, p.Issue{ID: "other", Title: "active team"})
				team := slotJob(t, s, p.ClaimWork, http.StatusOK)
				if stage == "checks" {
					s.hosts[pr.Name] = &gated{fixture: f, state: "pending"}
				} else {
					advance(t, f, pr, "base0", "0")
				}
				if err := s.Finish(t.Context(), j.Claim, r); err != nil {
					t.Fatal(err)
				}
				if stage == "checks" {
					advanceClock(t, s, waitBackoff(1, "checks")+time.Second)
					if f.merges != 0 || laneOf(t, pr, j.Issue.ID) == nil {
						t.Fatal("expected a published head still waiting for CI")
					}
				}

				// Keep every poll inside the Host until the first claim has
				// completed. A skipped project also returns 204, so check the
				// merge and persisted lane, not just the HTTP status.
				type blockMethod struct{}
				entered, release := make(chan struct{}), make(chan struct{})
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				s.hosts[pr.Name] = pollingHost{f, func(ctx context.Context, method string) error {
					if ctx.Value(blockMethod{}) == method {
						select {
						case entered <- struct{}{}:
						case <-ctx.Done():
							return ctx.Err()
						}
						select {
						case <-release:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				}}
				var readers sync.WaitGroup
				defer readers.Wait()
				defer close(release)
				for _, read := range pollReads(s, team) {
					readers.Go(func() {
						if err := read.call(context.WithValue(ctx, blockMethod{}, read.method)); err != nil {
							t.Errorf("%s: %v", read.name, err)
						}
					})
					select {
					case <-entered:
					case <-ctx.Done():
						t.Fatalf("%s never reached %s", read.name, read.method)
					}
					lk := s.pl(pr.Name)
					if !lk.TryLock() {
						t.Fatalf("%s holds the project lock during %s", read.name, read.method)
					}
					lk.Unlock()
				}
				if stage == "checks" {
					slotJob(t, s, op, http.StatusNoContent)
					if f.merges != 1 || f.closes != 1 || !f.issues[0].Closed || laneOf(t, pr, j.Issue.ID) != nil {
						t.Fatal("claim skipped the CI-green head")
					}
				} else {
					q := slotJob(t, s, op, http.StatusOK)
					slot := laneOf(t, pr, j.Issue.ID)
					if q.Queue == nil || q.Issue.ID != j.Issue.ID || q.Head != r.Head || slot == nil || slot.Stage != laneVerify || slot.Claim != q.Claim {
						t.Fatal("claim missed the parked candidate")
					}
				}
			})
		}
	}
}

func TestPollingErrors(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j := slotJob(t, s, p.ClaimAny, http.StatusOK)
	if _, err := s.Item(ctx, "missing", "1"); err == nil {
		t.Error("Item accepted an unknown project")
	}
	if _, err := s.Items(ctx, "missing"); err == nil {
		t.Error("Items accepted an unknown project")
	}
	if _, _, err := s.Discussion(ctx, "missing", "1"); err == nil {
		t.Error("Discussion accepted an unknown project")
	}
	cause := errors.New("host unavailable")
	for _, read := range pollReads(s, j) {
		s.hosts[pr.Name] = pollingHost{f, func(_ context.Context, method string) error {
			if method == read.method {
				return cause
			}
			return nil
		}}
		if err := read.call(ctx); !errors.Is(err, cause) {
			t.Errorf("%s lost the %s error: %v", read.name, read.method, err)
		}
	}
}

func TestPollingDuringEnrollment(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j := slotJob(t, s, p.ClaimAny, http.StatusOK)
	f.issues = append(f.issues, p.Issue{ID: "prior", Dependencies: []string{"#opaque"}})
	if err := s.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	// Keep the active Team polling its own issue while the console reads
	// an unclaimed historical issue and enrollment reloads its marker.
	j.Issue.ID = "prior"
	start := make(chan struct{})
	var wg sync.WaitGroup
	run := func(name string, call func(context.Context) error) {
		wg.Go(func() {
			<-start
			for range 4 {
				if err := call(ctx); err != nil {
					t.Errorf("%s: %v", name, err)
					return
				}
			}
		})
	}
	run("Enroll", s.Enroll)
	run("Claim", func(ctx context.Context) error {
		got, err := s.Claim(ctx)
		if got.Claim != "" {
			t.Errorf("claimed historical or active issue %s", got.Issue.ID)
		}
		return err
	})
	for _, read := range pollReads(s, j) {
		run(read.name, read.call)
	}
	close(start)
	wg.Wait()
	if it, err := s.Item(ctx, pr.Name, "prior"); err != nil || it.Status != "paused" || len(it.BlockedBy) != 1 || it.BlockedBy[0] != pr.Name+"#opaque" {
		t.Fatalf("historical issue: %+v %v", it, err)
	}
}
