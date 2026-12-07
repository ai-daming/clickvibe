package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func applyProtectedApproval(t *testing.T, f *strictFixture, attention store.Attention, revision int64) error {
	t.Helper()
	answer := fmt.Appendf(nil, `{"text":"/approve","attention_id":%d,"revision":%d}`, attention.ID, revision)
	return f.db.Change(f.ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(f.ctx, tx, f.taskID, "approve_merge", hitl.ChannelGitHubComment, answer)
		return err
	})
}

func TestProtectedBranchRequiresApprovalForDirectMergeAndReplay(t *testing.T) {
	for _, attempt := range []string{"fresh", "explicit replay", "moved head", "deleted target"} {
		t.Run(attempt, func(t *testing.T) {
			f, head, base := newProofFixture(t)
			f.repo.ProtectedBranches = []string{"main", "release/*"}
			effect, action := "", ""
			if attempt == "explicit replay" {
				effect, action = "merge:"+head, "resolve_unmerged"
			}
			seedProofAdmission(f, head, base, effect, action)
			_, last, _, err := f.db.Events(f.ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
				t.Fatal(err)
			}
			task, err := f.db.Task(f.ctx, f.taskID)
			if err != nil || task.State != store.ReadyToMerge || task.PendingEffect != "" ||
				task.ReconcileAction != "" || task.ReviewedSHA != head || task.ApprovedSHA != "" || f.host.mergeCalls != 0 {
				t.Fatalf("merge or replay passed the branch gate: %+v, writes=%d, %v", task, f.host.mergeCalls, err)
			}
			attention, err := f.db.OpenAttention(f.ctx, f.taskID)
			if err != nil || attention.ExternalRefs["protected_branch"] != "main" || !strings.Contains(attention.Prompt, "受保护") {
				t.Fatalf("branch reason or marker missing: %+v, %v", attention, err)
			}
			events, _, _, err := f.db.Events(f.ctx, last)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, event := range events {
				if event.Type == "attention.changed" {
					var payload store.Attention
					if err := json.Unmarshal(event.Payload, &payload); err != nil {
						t.Fatal(err)
					}
					found = payload.ExternalRefs["protected_branch"] == "main"
				}
			}
			if !found {
				t.Fatal("attention.changed dropped the protected target")
			}
			if err := applyProtectedApproval(t, f, attention, attention.Revision+1); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("stale approval was accepted: %v", err)
			}
			if err := applyProtectedApproval(t, f, attention, attention.Revision); err != nil {
				t.Fatal(err)
			}
			admitted := f.claimMerging()
			if admitted.ApprovedSHA != head {
				t.Fatalf("approval bound to %q, want %s", admitted.ApprovedSHA, head)
			}
			switch attempt {
			case "moved head":
				f.commitCandidate("moved after approval")
			case "deleted target":
				f.git(f.origin, "update-ref", "-d", "refs/heads/main")
			}
			if err := f.engine.Run(f.ctx, admitted); err != nil {
				t.Fatal(err)
			}
			task, err = f.db.Task(f.ctx, f.taskID)
			if err != nil {
				t.Fatal(err)
			}
			switch attempt {
			case "moved head":
				if task.State != store.Queued || task.ResumeState != store.Reviewing || task.ApprovedSHA != "" || f.host.mergeCalls != 0 {
					t.Fatalf("stale HEAD approval survived: %+v, writes=%d", task, f.host.mergeCalls)
				}
			case "deleted target":
				if task.State != store.Reconcile || task.PendingEffect != "" || !strings.Contains(task.ReconcileReason, "couldn't find remote ref") || f.host.mergeCalls != 0 {
					t.Fatalf("deleted target did not pause before intent: %+v, writes=%d", task, f.host.mergeCalls)
				}
			default:
				if task.State != store.Merged || f.host.mergeCalls != 1 {
					t.Fatalf("exact approval did not merge once: %+v, writes=%d", task, f.host.mergeCalls)
				}
			}
		})
	}
}
