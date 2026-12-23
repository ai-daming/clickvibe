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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// publishingHost keeps one Publish call in flight until released, so a slow
// PR publication is observable through the same Host contract the Server uses.
type publishingHost struct {
	*fixture
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *publishingHost) Publish(ctx context.Context, issue p.Issue, branch, head, base, summary string) (p.PR, error) {
	h.once.Do(func() { close(h.entered) })
	select {
	case <-h.release:
	case <-ctx.Done():
		return p.PR{}, ctx.Err()
	}
	return h.fixture.Publish(ctx, issue, branch, head, base, summary)
}

// A slow PR publication of issue A must not block issue B's five reads or its
// lease renewal in the same project. Every operation completes while Publish is
// still blocked, before the publication is released.
func TestPublishingDoesNotBlockSameProjectReadsOrRenewal(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	f.issues = append(f.issues, p.Issue{ID: "second", Title: "other work", Body: "goal"})
	host := &publishingHost{fixture: f, entered: make(chan struct{}), release: make(chan struct{})}
	s.hosts[pr.Name] = host
	ctx := t.Context()

	jA, rA := readyFor(t, s, "opaque", "a.txt")
	host.comments = map[string][]p.Comment{"second": {{ID: "c1", Role: "user", Author: "alice", Text: "read me"}}}
	jB, err := s.Claim(ctx)
	if err != nil || jB.Claim == "" || jB.Issue.ID != "second" {
		t.Fatalf("second claim: %+v %v", jB, err)
	}

	var wg sync.WaitGroup
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(host.release) }) }
	defer func() {
		unblock()
		wg.Wait()
	}()

	doneA := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		doneA <- s.Finish(ctx, jA.Claim, rA)
	}()
	select {
	case <-host.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("Publish never started")
	}
	select {
	case err := <-doneA:
		t.Fatalf("Finish returned while Publish was still blocked: %v", err)
	default:
	}

	run := func(name string, call func(context.Context) error) {
		done := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			done <- call(ctx)
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not finish while Publish was blocked", name)
		}
	}

	var comments []p.Comment
	run("comments", func(ctx context.Context) error {
		var err error
		comments, err = s.comments(ctx, jB.Claim)
		return err
	})
	if len(comments) != 1 || comments[0].Text != "read me" {
		t.Fatalf("second issue comments: %+v", comments)
	}

	var issue p.Issue
	run("issue", func(ctx context.Context) error {
		var err error
		issue, err = s.issue(ctx, jB.Claim)
		return err
	})
	if issue.ID != "second" || issue.Title != "other work" {
		t.Fatalf("second issue read: %+v", issue)
	}

	var detail p.Item
	run("detail", func(ctx context.Context) error {
		var err error
		detail, err = s.Item(ctx, pr.Name, jB.Issue.ID)
		return err
	})
	if detail.Issue.ID != "second" || detail.Project != pr.Name {
		t.Fatalf("second issue detail: %+v", detail)
	}

	var items []p.Item
	run("list", func(ctx context.Context) error {
		var err error
		items, err = s.Items(ctx, pr.Name)
		return err
	})
	found := false
	for _, it := range items {
		if it.Issue.ID == "second" {
			found = true
		}
	}
	if !found {
		t.Fatalf("list omitted the second issue: %+v", items)
	}

	var discussionItem p.Item
	var discussionComments []p.Comment
	run("discussion", func(ctx context.Context) error {
		var err error
		discussionItem, discussionComments, err = s.Discussion(ctx, pr.Name, jB.Issue.ID)
		return err
	})
	if discussionItem.Issue.ID != "second" || len(discussionComments) != 1 || discussionComments[0].Text != "read me" {
		t.Fatalf("second issue discussion: %+v %+v", discussionItem, discussionComments)
	}

	before := leaseUntil(s, jB.Claim)
	clock.Add(time.Second)
	run("renewal", func(context.Context) error {
		w := tickPost(execH(s), "private", jB.Claim, "")
		if w.Code != http.StatusOK {
			return errors.New("renewal failed: " + w.Body.String())
		}
		return nil
	})
	after := leaseUntil(s, jB.Claim)
	if !after.Equal(clock.Now().Add(ttl)) || !after.After(before) {
		t.Fatalf("lease was not renewed during Publish: before=%s after=%s", before, after)
	}

	select {
	case err := <-doneA:
		t.Fatalf("Finish returned before Publish was released: %v", err)
	default:
	}
	unblock()
	select {
	case err := <-doneA:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Finish did not complete after Publish was released")
	}
	if f.merges != 1 || f.closes != 1 || !f.issues[0].Closed {
		t.Fatalf("slow publication did not complete: %+v", f)
	}
}

// A slow read of one issue must not block an ordinary claim of another issue
// in the same project: the claim completes and owns its lease while every
// read is still held inside the Host.
func TestPollingAllowsOrdinaryClaim(t *testing.T) {
	t.Parallel()
	for _, kind := range []struct{ name, method string }{
		{"comments", "Comments"},
		{"issue", "Get"},
		{"Items", "List"},
		{"Item", "Get"},
		{"Discussion", "Get"},
		{"Discussion", "Comments"},
	} {
		t.Run(kind.name+"/"+kind.method, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			first := slotJob(t, s, p.ClaimAny, http.StatusOK)
			f.issues = append(f.issues, p.Issue{ID: "second", Title: "ordinary"})
			var read pollRead
			for _, candidate := range pollReads(s, first) {
				if candidate.name == kind.name && candidate.method == kind.method {
					read = candidate
					break
				}
			}
			if read.call == nil {
				t.Fatalf("missing read %s/%s", kind.name, kind.method)
			}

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
			released := false
			unblock := func() {
				if !released {
					released = true
					close(release)
				}
			}
			defer func() {
				unblock()
				readers.Wait()
			}()

			readDone := make(chan error, 1)
			readers.Add(1)
			go func() {
				defer readers.Done()
				readDone <- read.call(context.WithValue(ctx, blockMethod{}, read.method))
			}()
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

			claimed := slotJob(t, s, p.ClaimAny, http.StatusOK)
			if claimed.Issue.ID != "second" || claimed.Claim == "" || claimed.Claim == first.Claim || claimed.Queue != nil {
				t.Fatalf("ordinary claim did not receive the second issue: %+v", claimed)
			}
			if s.owner(pr.Name, "second") != claimed.Claim {
				t.Fatalf("ordinary claim did not own its lease: %q", s.owner(pr.Name, "second"))
			}
			select {
			case err := <-readDone:
				t.Fatalf("slow %s read returned before release: %v", read.name, err)
			default:
			}

			unblock()
			if err := <-readDone; err != nil {
				t.Fatalf("%s: %v", read.name, err)
			}
		})
	}
}
