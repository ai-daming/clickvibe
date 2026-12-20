package server

import (
	"context"
	"errors"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// countingHost records which host methods a claim entry reached, so the
// stale-window test can prove a revoked claim neither read nor wrote.
type countingHost struct {
	*fixture
	get, base, post, read int
}

func (h *countingHost) Get(ctx context.Context, id string) (p.Issue, error) {
	h.get++
	return h.fixture.Get(ctx, id)
}
func (h *countingHost) Base(ctx context.Context) (string, error) {
	h.base++
	return h.fixture.Base(ctx)
}
func (h *countingHost) Comment(ctx context.Context, id string, c p.Comment) error {
	h.post++
	return h.fixture.Comment(ctx, id, c)
}
func (h *countingHost) Comments(ctx context.Context, id string) ([]p.Comment, error) {
	h.read++
	return h.fixture.Comments(ctx, id)
}

// TestStaleClaimNeverPassesTheProjectLock pins the window every
// current-then-project-lock entry must close: a lease that is revoked or
// expires while the entry waits for a busy project lock fails with
// ErrStale once the lock is granted — it never reads the host, never
// writes a decision and never posts as Lead. Both revocation and expiry
// are driven by bounded synchronization (the entry's own clock read marks
// that it passed the pre-lock lease check and is parked on the lock), so
// no sleep decides the outcome.
func TestStaleClaimNeverPassesTheProjectLock(t *testing.T) {
	specSaved := func(what string) func(t *testing.T, s *Server, f *fixture) {
		return func(t *testing.T, s *Server, f *fixture) {
			if d, err := readDecision(t.Context(), s.projects["demo"], "opaque"); err != nil || d.Spec != "" {
				t.Fatalf("%s claim must not record a spec: %+v %v", what, d, err)
			}
		}
	}
	for _, tc := range []struct {
		name  string
		mode  string // "revoke" deletes the lease; "expire" moves the clock
		call  func(s *Server, key string) error
		write func(t *testing.T, s *Server, f *fixture)
	}{
		{"base", "revoke", func(s *Server, key string) error { _, err := s.base(t.Context(), key); return err }, nil},
		{"base", "expire", func(s *Server, key string) error { _, err := s.base(t.Context(), key); return err }, nil},
		{"issue", "revoke", func(s *Server, key string) error { _, err := s.issue(t.Context(), key); return err }, nil},
		{"issue", "expire", func(s *Server, key string) error { _, err := s.issue(t.Context(), key); return err }, nil},
		{"comments", "revoke", func(s *Server, key string) error { _, err := s.comments(t.Context(), key); return err }, nil},
		{"comments", "expire", func(s *Server, key string) error { _, err := s.comments(t.Context(), key); return err }, nil},
		{"recordSpec", "revoke", func(s *Server, key string) error { return s.recordSpec(t.Context(), key, "v", "plan") }, specSaved("a revoked")},
		{"recordSpec", "expire", func(s *Server, key string) error { return s.recordSpec(t.Context(), key, "v", "plan") }, specSaved("an expired")},
		{"proposeBody", "revoke", func(s *Server, key string) error {
			return s.proposeBody(t.Context(), key, p.Proposal{Title: "t", Body: "b"})
		}, func(t *testing.T, s *Server, f *fixture) {
			if d, err := readDecision(t.Context(), s.projects["demo"], "opaque"); err != nil || d.Proposal != nil {
				t.Fatalf("a revoked claim must not record a proposal: %+v %v", d, err)
			}
		}},
		{"recordRound", "revoke", func(s *Server, key string) error {
			return s.recordRound(t.Context(), key, p.Review{Round: 1, Decision: "approve", Object: "c", Head: "h", Base: "b", Digest: "d", Message: "ok"})
		}, func(t *testing.T, s *Server, f *fixture) {
			if d, err := readDecision(t.Context(), s.projects["demo"], "opaque"); err != nil || len(d.Rounds) != 0 {
				t.Fatalf("a revoked claim must not record a review round: %+v %v", d, err)
			}
		}},
		{"leadComment", "revoke", func(s *Server, key string) error {
			return s.leadComment(t.Context(), key, p.Comment{Role: "lead", Text: "note", RequestID: "r1"})
		}, func(t *testing.T, s *Server, f *fixture) {
			if len(f.comments["opaque"]) != 0 {
				t.Fatalf("a revoked claim must not post as Lead: %+v", f.comments)
			}
		}},
		{"leadComment", "expire", func(s *Server, key string) error {
			return s.leadComment(t.Context(), key, p.Comment{Role: "lead", Text: "note", RequestID: "r1"})
		}, func(t *testing.T, s *Server, f *fixture) {
			if len(f.comments["opaque"]) != 0 {
				t.Fatalf("an expired claim must not post as Lead: %+v", f.comments)
			}
		}},
	} {
		t.Run(tc.name+"/"+tc.mode, func(t *testing.T) {
			pr := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
			f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
			h := &countingHost{fixture: f}
			s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"demo": h}, false)
			if err != nil {
				t.Fatal(err)
			}
			j, err := s.Claim(t.Context())
			if err != nil || j.Claim == "" {
				t.Fatalf("claim: %+v %v", j, err)
			}
			saw := [4]int{h.get, h.base, h.post, h.read}
			// Park the entry on the project lock: hold the lock, arm a
			// marker on the server clock so the closed channel proves the
			// entry passed its pre-lock lease check with a valid lease and
			// is now waiting.
			lk := s.pl(pr.Name)
			lk.Lock()
			real := s.now
			armed := make(chan struct{})
			s.now = func() time.Time {
				select {
				case <-armed:
				default:
					close(armed)
				}
				return real()
			}
			done := make(chan error, 1)
			go func() { done <- tc.call(s, j.Claim) }()
			<-armed
			switch tc.mode {
			case "revoke":
				s.leases.Lock()
				delete(s.active, j.Claim)
				s.leases.Unlock()
			case "expire":
				s.now = func() time.Time { return real().Add(ttl + time.Second) }
			}
			lk.Unlock()
			if err := <-done; !errors.Is(err, ErrStale) {
				t.Fatalf("the claim was %s while it waited for the project lock; want ErrStale, got %v", tc.mode, err)
			}
			if h.get != saw[0] || h.base != saw[1] || h.post != saw[2] || h.read != saw[3] {
				t.Fatalf("the %s claim must not touch the host after its lease died: get +%d base +%d post +%d read +%d",
					tc.mode, h.get-saw[0], h.base-saw[1], h.post-saw[2], h.read-saw[3])
			}
			if tc.write != nil {
				tc.write(t, s, f)
			}
		})
	}
}
