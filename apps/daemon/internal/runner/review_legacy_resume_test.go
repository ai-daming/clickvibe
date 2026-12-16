package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
)

func TestResumeReviewerLegacyBodyCannotApprove(t *testing.T) {
	for _, backend := range []string{config.BackendPi, config.BackendClaude} {
		t.Run(backend, func(t *testing.T) {
			engine, task, repo, _, wsDir := newReviewerFixture(t)
			repo.Roles.Reviewer.Backend = backend
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			run := seedHotDetachedReview(t, engine, &task, repo, wsDir, &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"})
			binding, err := loadReviewContinuation(run, &task)
			if err != nil {
				t.Fatal(err)
			}
			binding.StructuredOutput = false
			binding.DecisionFile = ""
			binding.Result = nil
			if err := saveReviewContinuation(run, binding); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "exit.json"), []byte(`{"exit_code":0,"finished_at":"2026-01-01T00:00:00Z","last_seq":9}`), 0600); err != nil {
				t.Fatal(err)
			}
			events := make(chan SessionEvent, 1)
			events <- SessionEvent{Kind: SessionTurnFinished, Text: approveVerdictText(), SessionID: "sess-2"}
			session := &fakeDetachable{events: events, sessionID: "sess-2"}
			engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
				return session, nil
			}
			probe := resumeProbe{}
			meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex, RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: dir}
			if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err != nil {
				t.Fatal(err)
			}
			if !(probe.calls == 1 && probe.err == nil && session.closes > 0) {
				t.Fatalf("probe.calls=%d probe.err=%v session.closes=%d", probe.calls, probe.err, session.closes)
			}
			completed, err := engine.Store.Run(t.Context(), task.ID, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !(completed.Status == "failed" && strings.Contains(completed.Summary, "formal")) {
				t.Fatalf("status=%q summary=%q", completed.Status, completed.Summary)
			}
			fresh, err := engine.Store.Task(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !(fresh.ReviewedSHA == "" && fresh.ApprovedSHA == "" && fresh.ReviewReport == "" && fresh.ReviewRounds == 0) {
				t.Fatalf("fresh.ReviewedSHA=%q fresh.ApprovedSHA=%q fresh.ReviewReport=%q fresh.ReviewRounds=%d", fresh.ReviewedSHA, fresh.ApprovedSHA, fresh.ReviewReport, fresh.ReviewRounds)
			}
		})
	}
}
