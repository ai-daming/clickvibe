package audit

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestReview406YAMLSequencePrivacy(t *testing.T) {
	for _, tc := range []struct{ name, key, item, body string }{
		{"indented literal list", "credentials:", "  - |", "    "},
		{"indentless folded list", "credentials:", "- >-", "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const fixture = "SYNTHETIC_SEQUENCE_BODY"
			quoted := tc.key + "\n" + tc.item + "\n" + tc.body + fixture + "\nnext: safe"
			db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
			task := seedPublisherTask(t, db)
			ctx := t.Context()
			requirePublisherOK(t, db.Change(ctx, func(tx *store.Tx) error {
				if err := tx.NewAttention(task, store.NeedsInput, "fixture"); err != nil {
					return err
				}
				attention, err := tx.OpenAttention(task.ID)
				if err != nil {
					return err
				}
				return tx.ResolveAttention(attention, "control_api", quoted)
			}))
			var request github.PRReviewRequest
			publisher := NewPublisher(db, reviewEndpoint{
				commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
					return github.Comment{ID: 1}, nil
				},
				review: func(_ context.Context, _ config.Repo, _ int, req github.PRReviewRequest) (github.PRReviewResult, error) {
					request = req
					return github.PRReviewResult{ID: 1}, nil
				},
			}, nil, nil)
			verdict := review.Verdict{Decision: review.Wait, DecisionBrief: "Read the supplied example", Summary: "Operator quoted:\n" + quoted}
			requirePublisherOK(t, publisher.EnqueueReview(ctx, task, 51, 1, 7, publisherHead, verdict))
			pending, err := db.AuditEvents(ctx, 10)
			requirePublisherOK(t, err)
			if len(pending) != 1 || !publisher.dispatchNext(ctx) || request.Body == "" {
				t.Fatal("no rendered review evidence")
			}
			if strings.Contains(pending[0].Evidence, fixture) {
				t.Error("synthetic credential retained in SQLite review evidence")
			}
			if strings.Contains(request.Body, fixture) {
				t.Error("synthetic credential retained in outgoing GitHub review payload")
			}
		})
	}
}
