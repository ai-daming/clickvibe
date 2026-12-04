package hitl

// Permanent regressions for the HITL reconcile outlet:
//
// F15 — the substitute prompt renders the phase through the shared trusted
// state-to-phase mapping on the actual task (task.ResumeState is the stored
// original phase), so a known phase survives the real POST even after the
// resolved-reply history expires the audit publisher's bounded read and the
// prompt itself fails closed; the phase is never derived from the prompt
// text, the dynamic cause renders exactly once, and the recovery commands —
// offering and parsing — are unchanged.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// seedResolvedReplies records n resolved responses without touching the task
// row, so the durable reply history exceeds the audit publisher's bounded
// history read (64 newest) and its privacy envelope fails closed.
func seedResolvedReplies(t *testing.T, db *store.Store, ctx context.Context, taskID string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		err := db.Change(ctx, func(tx *store.Tx) error {
			current, err := tx.Task(taskID)
			if err != nil {
				return err
			}
			if err := tx.NewAttention(current, KindNeedsInput, "history volume drill"); err != nil {
				return err
			}
			open, err := tx.OpenAttention(taskID)
			if err != nil {
				return err
			}
			return tx.ResolveAttention(open, ChannelControlAPI, fmt.Sprintf("synthetic private reply %d", i))
		})
		if err != nil {
			t.Fatalf("seed resolved reply %d: %v", i, err)
		}
	}
}

// TestGitHubReconcilePostKeepsKnownPhaseAfterHistoryCap walks the real
// channel: with 65 resolved replies (one past the bounded history read) the
// substitute prompt fails closed, yet the actual POST still names the known
// review phase resolved from the task's stored original phase, offers only
// the phase-valid recovery commands, keeps its attention marker, and an
// authorized /resume still parses afterwards.
func TestGitHubReconcilePostKeepsKnownPhaseAfterHistoryCap(t *testing.T) {
	ctx, db, task := fixture(t, store.Reviewing)
	seedResolvedReplies(t, db, ctx, task.ID, 65)
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired,
		Prompt: "代码审查阶段暂停，需要核对：remote merge refused (HTTP 502)"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("reconcile prompt not posted: err=%v posts=%d", err, fake.posts)
	}
	body := fake.comments[0].Body
	if !strings.Contains(body, "Phase: independent review") {
		t.Fatalf("known phase lost after the history cap:\n%s", body)
	}
	if strings.Contains(body, "HTTP 502") || strings.Contains(body, "阶段暂停") {
		t.Fatalf("over-cap prompt detail leaked:\n%s", body)
	}
	if !strings.Contains(body, "`/resume`") || strings.Contains(body, "`/resolve-unmerged`") {
		t.Fatalf("recovery commands changed:\n%s", body)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !hasMarkerLine(body, attentionMarker(attention)) {
		t.Fatalf("prompt lost the attention marker:\n%s", body)
	}
	// The phase-valid command still parses after the new body format.
	fake.comments = append(fake.comments, github.Comment{
		ID: 11, Author: "maintainer", Body: "/resume", CreatedAt: fake.comments[0].CreatedAt,
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.ReconcileAction != "resume" ||
		got.ResumeState != store.Reviewing {
		t.Fatalf("/resume did not parse after the capped-history prompt: %+v err=%v", got, err)
	}
}

// TestGitHubReconcilePhaseFromTaskNotPromptAndCauseOnce pins the phase
// source: even when the prompt carries no phase at all (or an invented one),
// the actual POST resolves the phase from the task's stored original state;
// a covered prompt renders its dynamic cause exactly once, and an over-cap
// history keeps the phase while the cause fails closed.
func TestGitHubReconcilePhaseFromTaskNotPromptAndCauseOnce(t *testing.T) {
	t.Run("phase from the task, cause once", func(t *testing.T) {
		ctx, db, task := fixture(t, store.Merging)
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired,
			Prompt: "pause for verification: SYNTHETIC-PUBLIC-CAUSE-TOKEN"}, task); err != nil {
			t.Fatal(err)
		}
		fake := &fakeGitHub{}
		poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("prompt not posted: err=%v posts=%d", err, fake.posts)
		}
		body := fake.comments[0].Body
		if !strings.Contains(body, "Phase: merge delivery") {
			t.Fatalf("phase not resolved from the task:\n%s", body)
		}
		if n := strings.Count(body, "SYNTHETIC-PUBLIC-CAUSE-TOKEN"); n != 1 {
			t.Fatalf("dynamic cause rendered %d times:\n%s", n, body)
		}
	})
	t.Run("invented prompt phase never becomes the phase line", func(t *testing.T) {
		ctx, db, task := fixture(t, store.Merging)
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired,
			Prompt: "<b>invented stage</b> paused, please check"}, task); err != nil {
			t.Fatal(err)
		}
		fake := &fakeGitHub{}
		poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("prompt not posted: err=%v posts=%d", err, fake.posts)
		}
		body := fake.comments[0].Body
		if !strings.Contains(body, "Phase: merge delivery") ||
			strings.Contains(body, "Phase: <b>") || strings.Contains(body, "Phase: invented") {
			t.Fatalf("phase line derived from the prompt:\n%s", body)
		}
	})
	t.Run("over-cap history keeps phase, withholds cause", func(t *testing.T) {
		ctx, db, task := fixture(t, store.Merging)
		seedResolvedReplies(t, db, ctx, task.ID, 65)
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired,
			Prompt: "pause for verification: SYNTHETIC-PUBLIC-CAUSE-TOKEN"}, task); err != nil {
			t.Fatal(err)
		}
		fake := &fakeGitHub{}
		poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("prompt not posted: err=%v posts=%d", err, fake.posts)
		}
		body := fake.comments[0].Body
		if !strings.Contains(body, "Phase: merge delivery") || strings.Contains(body, "SYNTHETIC-PUBLIC-CAUSE-TOKEN") {
			t.Fatalf("over-cap prompt lost the phase or leaked the cause:\n%s", body)
		}
	})
}
