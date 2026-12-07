package mergequeue

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type deletedAfterPublish struct {
	*Git
	t         *testing.T
	candidate string
	calls     int
}

func (g *deletedAfterPublish) Publish(ctx context.Context, remote, branch string, candidate *Candidate) error {
	g.calls++
	if err := g.Git.Publish(ctx, remote, branch, candidate); err != nil {
		return err
	}
	g.candidate = candidate.Head
	sh(g.t, remote, "update-ref", "-d", "refs/heads/"+branch)
	return ErrPublishUnknown
}

func TestQueueDeletedTargetAfterUncertainPublishPreservesIntent(t *testing.T) {
	git, remote, seed := newFixture(t)
	req := testRequest(0)
	req.Remote, req.Branch, req.CheckCommand = remote, "dev", "true"
	req.Lane = Lane("local/project", req.Branch, remote)
	req.Head = pushChange(t, seed, req.TaskID, "change.txt")
	db, err := store.Open(filepath.Join(t.TempDir(), "queue.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queue := New(db, *git, 2)
	wrapped := &deletedAfterPublish{Git: git, t: t}
	for _, queue := range []*Queue{queue, New(db, *git, 2)} {
		queue.git = wrapped
		if _, err := queue.Submit(t.Context(), req); !errors.Is(err, ErrPublishUnknown) || !errors.Is(err, ErrTargetMissing) {
			t.Fatalf("deleted branch under an uncertain write must require reconciliation: %v", err)
		}
		entry, err := db.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
		if err != nil || entry.State != store.MergePublishing || entry.Candidate != wrapped.candidate || wrapped.calls != 1 {
			t.Fatalf("publish was replayed or its intent was lost: %+v, calls=%d, %v", entry, wrapped.calls, err)
		}
	}
	sh(t, remote, "update-ref", "refs/heads/dev", wrapped.candidate)
	result, err := queue.Submit(t.Context(), req)
	if err != nil || result.Candidate != wrapped.candidate || wrapped.calls != 1 {
		t.Fatalf("restored candidate was not reconciled read-only: %+v, calls=%d, %v", result, wrapped.calls, err)
	}
}
