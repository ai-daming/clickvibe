package team

// The synchronous binding push. Team.Run pushes one explicit-snapshot lease
// renewal before any member session starts — at Lead registration, before a
// worker roster's sessions and before a reviewer roster's sessions — so the
// Server's board identity binding names every member from its very first
// action, and startup never archives an unbound identity. The tests here
// pin the ordering with real member sessions that refuse to act before
// their own marker (written by the push) exists.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// bindingSink records every synchronous push and writes one ordering marker
// per pushed member, so a session gated on its own marker proves the push
// preceded the session.
type bindingSink struct {
	memSink
	mu     sync.Mutex
	pushes []*protocol.TeamSnapshot
	marker string
}

func (s *bindingSink) SyncSnapshot(_ context.Context, get func() *protocol.TeamSnapshot) error {
	snap := get()
	if snap == nil {
		return errors.New("no sample available")
	}
	s.mu.Lock()
	s.pushes = append(s.pushes, snap)
	s.mu.Unlock()
	for _, m := range snap.Members {
		if err := os.WriteFile(filepath.Join(s.marker, "bound-"+m.ID+"-"+m.Role), []byte("1"), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (s *bindingSink) named(id, role string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.pushes, func(snap *protocol.TeamSnapshot) bool {
		return slices.ContainsFunc(snap.Members, func(m protocol.MemberSnapshot) bool {
			return m.ID == id && m.Role == role
		})
	})
}

// waitMarker is the session-side half of the ordering proof: a model script
// that fails its turn if its binding marker never appears.
const waitMarker = `i=0
while [ ! -f %q ] && [ $i -lt 600 ]; do sleep 0.05; i=$((i+1)); done
[ -f %q ] || { echo "binding marker never appeared" >&2; exit 9; }
`

func awaitMarker(path string) string { return fmt.Sprintf(waitMarker, path, path) }

// TestBindingPushBeforeMemberSessions drives a full run where the Lead, the
// worker and the reviewer each refuse to act until the binding push has
// named them: the run only completes when the push precedes every session.
func TestBindingPushBeforeMemberSessions(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", awaitMarker(filepath.Join(bin, "bound-lead-lead")), []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", awaitMarker(filepath.Join(bin, "bound-api-worker"))+"\necho done > done.txt\n", []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", awaitMarker(filepath.Join(bin, "bound-review-reviewer")), []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &bindingSink{memSink: memSink{repo: repo}, marker: bin}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 60}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/binding"
	if _, err := Run(context.Background(), job, models, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, m := range [][2]string{{"lead", "lead"}, {"api", "worker"}, {"review", "reviewer"}} {
		if !sink.named(m[0], m[1]) {
			t.Fatalf("binding push never named %s/%s", m[0], m[1])
		}
	}
	if len(sink.pushes) < 3 {
		t.Fatalf("expected pushes at Lead, worker and reviewer registration: %d", len(sink.pushes))
	}
}

// failingBindingSink fails the n-th synchronous binding push (1-based),
// after still sampling the roster so the test proves the run stops before
// any session starts unbound.
type failingBindingSink struct {
	memSink
	mu     sync.Mutex
	calls  int
	failAt int
}

func (s *failingBindingSink) SyncSnapshot(_ context.Context, get func() *protocol.TeamSnapshot) error {
	if get != nil {
		_ = get()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.calls == s.failAt {
		return errors.New("binding unavailable")
	}
	return nil
}

// TestBindingPushFailureStopsBeforeSession covers the failure path of the
// earliest registration: when the Lead's binding push fails, no Lead model
// session starts; when a dynamic worker's roster push fails, the worker's
// session never starts either.
func TestBindingPushFailureStopsBeforeSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failAt  int
		lead    []string
		absent  string
		wantErr string
	}{
		{
			name:   "lead registration",
			failAt: 1,
			lead: []string{
				`{"name":"cv_needs_input","arguments":{"summary":"must not reach the model"}}`,
			},
			absent: "lead.in-1.md",
		},
		{
			name:   "dynamic worker registration",
			failAt: 2,
			lead: []string{
				`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}]}}`,
			},
			absent: "worker.in-1.md",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, bin, dir := parallelFixture(t)
			job := baseJob(repo)
			job.Base = headSHA(t, repo)
			job.Branch = "clickvibe/bind-fail"
			lead := fakeModelIn(t, bin, "lead", "", tc.lead)
			worker := fakeModelIn(t, bin, "worker", "", []string{
				`{"name":"cv_done","arguments":{"summary":"must not run"}}`,
			})
			reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
				`{"name":"cv_approve","arguments":{"summary":"must not run"}}`,
			})
			sink := &failingBindingSink{memSink: memSink{repo: repo}, failAt: tc.failAt}
			models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
			_, err := Run(context.Background(), job, models, dir, sink)
			if err == nil || !strings.Contains(err.Error(), "binding unavailable") {
				t.Fatalf("failed binding push must fail the run: %v", err)
			}
			if _, statErr := os.Stat(filepath.Join(bin, tc.absent)); !os.IsNotExist(statErr) {
				t.Fatalf("session %s must never start unbound: %v", tc.absent, statErr)
			}
		})
	}
}
