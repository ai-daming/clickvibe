package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
)

func TestReviewTakeoverChangesRequestedWriteBoundary(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)
	admin, err := db.SetupWebAuth(ctx, "admin", "fixture hash", [32]byte{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	binding := store.ReviewBinding{PRNumber: 17, CandidateSHA: "head", BaseSHA: "base", BaseBranch: "main", IssueDigest: "digest"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		task.PRNumber, task.ReviewedBaseSHA, task.ResumeState = binding.PRNumber, binding.BaseSHA, store.Reviewing
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		return tx.NewReviewTakeover(task, store.ReviewTakeover{ReviewBinding: binding, Reason: "Reviewing: fixture interruption"})
	}); err != nil {
		t.Fatal(err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	passRaw, err := json.Marshal(store.ReviewSubmission{
		ReviewBinding: binding, AttentionID: attention.ID, Revision: attention.Revision,
		Verdict: "pass", Summary: "Checks look fine to me.",
	})
	if err != nil {
		t.Fatal(err)
	}
	changesRaw, err := json.Marshal(store.ReviewSubmission{
		ReviewBinding: binding, AttentionID: attention.ID, Revision: attention.Revision,
		Verdict: "changes_requested", Summary: "Cover the missing failure path.",
	})
	if err != nil {
		t.Fatal(err)
	}
	apply := func(ctx context.Context, channel string, raw []byte) error {
		return db.Change(ctx, func(tx *store.Tx) error {
			_, err := Apply(ctx, tx, task.ID, store.ActionReviewTakeover, channel, raw)
			return err
		})
	}
	observed := store.WithReviewObservation(ctx, store.ReviewObservation{TaskID: task.ID, Binding: binding, Head: binding.CandidateSHA})
	if err := apply(observed, ChannelControlAPI, changesRaw); !errors.Is(err, store.ErrReviewForbidden) {
		t.Fatalf("unverified write = %v", err)
	}
	// The fixture Issue declares no named CI requirement, yet the runner
	// snapshot reports pending or failing hosted checks on the live candidate.
	notGreen := store.WithReviewObservation(ctx, store.ReviewObservation{
		TaskID: task.ID, Binding: binding, Head: binding.CandidateSHA, HostedChecksNotGreen: true,
	})
	authorized := webauth.WithVerifiedAdmin(notGreen, admin.User.ID)
	if err := apply(authorized, ChannelGitHubComment, changesRaw); !errors.Is(err, store.ErrReviewForbidden) {
		t.Fatalf("comment write = %v", err)
	}
	// A human pass must not accept or persist while hosted checks are not
	// green, even without named CI requirements in the Issue.
	if err := apply(authorized, ChannelControlAPI, passRaw); !errors.Is(err, store.ErrReviewChecksNotGreen) {
		t.Fatalf("pass under not-green hosted checks = %v", err)
	}
	audit, err := db.LatestHumanReview(ctx, task.ID)
	if err != nil || audit != nil {
		t.Fatalf("audit after rejected pass = %+v (%v)", audit, err)
	}
	reopened, err := db.OpenAttention(ctx, task.ID)
	if err != nil || reopened.ID != attention.ID || reopened.Revision != attention.Revision {
		t.Fatalf("attention after rejected pass = %+v (%v)", reopened, err)
	}
	if err := apply(authorized, ChannelControlAPI, changesRaw); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.State != store.Queued || current.ResumeState != store.Running || current.ReviewedSHA != "" {
		t.Fatalf("change request = %+v (%v)", current, err)
	}
	messages, err := db.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(messages) != 1 || messages[0].Kind != store.MailboxIndependentReview {
		t.Fatalf("Lead mailbox = %+v (%v)", messages, err)
	}
	audit, err = db.LatestHumanReview(ctx, task.ID)
	if err != nil || audit == nil || audit.Verdict != "changes_requested" || audit.SubmitterID != admin.User.ID {
		t.Fatalf("human verdict audit = %+v (%v)", audit, err)
	}
	if err := apply(authorized, ChannelControlAPI, changesRaw); !errors.Is(err, store.ErrReviewStale) {
		t.Fatalf("duplicate writes = %v", err)
	}
}
