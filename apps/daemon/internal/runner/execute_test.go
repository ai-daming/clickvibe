package runner

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestStageLabel(t *testing.T) {
	for state, want := range map[string]string{
		store.Running:   "开发执行",
		store.Reviewing: "代码审查",
		store.Merging:   "合并交付",
		"custom_state":  "custom_state",
		"":              "",
	} {
		if got := stageLabel(state); got != want {
			t.Errorf("stageLabel(%q) = %q, want %q", state, got, want)
		}
	}
}

func TestFailPromptStoresReadableStage(t *testing.T) {
	for _, tc := range []struct {
		state     string
		wantLabel string
	}{
		{store.Running, "开发执行阶段暂停"},
		{store.Reviewing, "代码审查阶段暂停"},
		{store.Merging, "合并交付阶段暂停"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			root := t.TempDir()
			db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := t.Context()
			now := time.Now().UTC()
			const repo = "testorg/project"
			if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
				t.Fatal(err)
			}
			task := store.Task{IssueKey: repo + "#7", Repo: repo, IssueNumber: 7,
				Title: "fixture", State: tc.state, CreatedAt: now}
			if err := db.CommitDiscovery(ctx, repo, now, []store.Task{task}, nil); err != nil {
				t.Fatal(err)
			}
			seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repo, State: tc.state})
			if err != nil || len(seeded) != 1 {
				t.Fatalf("seeded task: %v (%d)", err, len(seeded))
			}
			task = seeded[0]
			engine := &Engine{Store: db, ResolveRepo: func(context.Context, string) (config.Repo, error) {
				return config.Repo{}, errors.New("boom")
			}}
			if err := engine.Run(ctx, task); err != nil {
				t.Fatalf("Run: %v", err)
			}
			stored, _, attention, err := db.TaskDetails(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.State != store.Reconcile {
				t.Fatalf("state = %q, want %q", stored.State, store.Reconcile)
			}
			want := tc.wantLabel + "，需要核对：boom"
			if stored.ReconcileReason != want {
				t.Fatalf("reconcile reason = %q, want %q", stored.ReconcileReason, want)
			}
			if attention == nil || attention.Prompt != want {
				t.Fatalf("reconcile attention = %+v, want prompt %q", attention, want)
			}
		})
	}
}

func TestParseLeadResult(t *testing.T) {
	for _, raw := range []string{
		`{"status":"done","summary":"done"}`,
		`{"status":"needs_input","question":"Which plan?","options":["a","b"]}`,
		"```json\n" + `{"status":"done","summary":"verified"}` + "\n```",
	} {
		if _, err := parseLeadResult(raw); err != nil {
			t.Errorf("valid result rejected: %q: %v", raw, err)
		}
	}
	for _, raw := range []string{
		`{"status":"done","summary":"done"} {}`,
		`{"status":"done","summary":"done","question":"still open"}`,
		`{"status":"needs_input"}`,
		`{"status":"done"}`,
		`{"status":"unknown","summary":"done"}`,
		"```json\n" + `{"status":"done","summary":"verified"}`,
	} {
		if _, err := parseLeadResult(raw); err == nil {
			t.Errorf("invalid result accepted: %q", raw)
		}
	}
}

func TestParseReviewVerdict(t *testing.T) {
	v, err := review.Parse(`{"decision":"APPROVE","baseline":"head","breakerState":"NORMAL","scopeAudit":"COMPLETE","summary":"ok"}`)
	if err != nil || v.Decision != review.Approve {
		t.Fatalf("approve: %v %+v", err, v)
	}
	invalid := []string{
		`{"decision":"APPROVE","baseline":"head","breakerState":"NORMAL","scopeAudit":"INCOMPLETE","summary":"x"}`,
		`{"decision":"APPROVE","baseline":"head","breakerState":"NORMAL","scopeAudit":"COMPLETE","summary":"x","structuredFindings":[{"severity":"CRITICAL"}]}`,
		`{"decision":"CHANGES_REQUIRED","baseline":"head","summary":"x"} {}`,
		`{"decision":"CHANGES_REQUIRED","summary":"x"}`,
	}
	for _, raw := range invalid {
		if _, err := review.Parse(raw); err == nil {
			t.Errorf("invalid review accepted: %s", raw)
		}
	}
}
