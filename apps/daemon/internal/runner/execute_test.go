package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestDirectReviewerPersistsBackendModel(t *testing.T) {
	for _, tc := range []struct {
		name, configured, field, want string
	}{
		{"default", "default", `"model":" pi-fixture ",`, "pi-fixture"},
		{"explicit", "pinned-model", `"model":"pi-fixture",`, "pinned-model"},
		{"missing", "", "", ""},
		{"unknown", "default", `"model":{"id":"unknown"},`, "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, _, _, ws := newReviewerFixture(t)
			engine.Agent = CLI{}
			bin := t.TempDir()
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			writeScript(t, bin, "pi", `#!/bin/sh
while IFS= read -r line; do
    case "$line" in
    *'"type":"get_state"'*) printf '%s\n' '{"id":"1","success":true,"data":{"sessionId":"review-fixture"}}' ;;
    *'"type":"prompt"'*) printf '%s\n' '{"type":"message_end","message":{"role":"assistant",`+tc.field+`"content":[{"type":"text","text":"review complete"}]}}' '{"id":"2","success":true,"data":{"disposition":"handled"}}' ;;
    esac
done
`)
			err := engine.runAgent(t.Context(), &task, reviewerRecord(&task), AgentRequest{
				Role: config.Role{Backend: "pi", Model: tc.configured}, WorkDir: ws,
				ReadOnly: true, Prompt: "review",
			}, func(result Result, run *store.Run) error {
				active, err := engine.Store.Run(t.Context(), task.ID, run.ID)
				if err != nil || active.Status != "running" || active.Model != tc.want ||
					active.SessionID != "review-fixture" || result.Text != "review complete" {
					t.Fatalf("active run = %+v, result = %+v, err = %v", active, result, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			runs, err := engine.Store.Runs(t.Context(), task.ID, false)
			if err != nil || len(runs) != 1 || runs[0].Model != tc.want || runs[0].Status != "done" {
				t.Fatalf("reviewer history = %+v, err = %v", runs, err)
			}
		})
	}
}

func TestDirectReviewerPersistsHandshakeModelWhenPromptFails(t *testing.T) {
	engine, task, _, _, ws := newReviewerFixture(t)
	engine.Agent = CLI{}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, bin, "codex", `#!/bin/sh
while IFS= read -r line; do
    case "$line" in
    *'"method":"initialize"'*) printf '%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"thread/start"'*) printf '%s\n' '{"id":2,"result":{"thread":{"id":"thread"},"model":"gpt-fixture"}}' ;;
    *'"method":"turn/start"'*) printf '%s\n' '{"id":3,"error":{"message":"prompt rejected"}}' ;;
    esac
done
`)
	err := engine.runAgent(t.Context(), &task, reviewerRecord(&task), AgentRequest{
		Role: config.Role{Backend: "codex", Model: "default"}, WorkDir: ws,
		ReadOnly: true, Prompt: "review",
	}, func(Result, *store.Run) error {
		t.Fatal("completion called after a rejected prompt")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "prompt rejected") {
		t.Fatalf("run error = %v", err)
	}
	runs, err := engine.Store.Runs(t.Context(), task.ID, false)
	if err != nil || len(runs) != 1 || runs[0].Model != "gpt-fixture" || runs[0].Status != "failed" || runs[0].SessionID != "thread" {
		t.Fatalf("failed reviewer history = %+v, err = %v", runs, err)
	}
}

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

func TestFailResumeSecondFailKeepsCurrentReasonAndHistory(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	const repoName = "testorg/project"
	if _, err := db.GetOrStartCursor(ctx, repoName, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repoName, now, []store.Task{{IssueKey: repoName + "#5",
		Repo: repoName, IssueNumber: 5, Title: "reconcile history", State: store.Running,
		CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repoName, State: store.Running})
	if err != nil || len(seeded) != 1 {
		t.Fatalf("seeded running task: %v (%d)", err, len(seeded))
	}
	// Legacy stale bookkeeping must be overwritten with the current reason
	// and have its stale action cleared by the failure transition.
	if _, err := db.UpdateTask(ctx, seeded[0].ID, store.Running, func(t *store.Task) error {
		t.ReconcileReason, t.ReconcileAction = "过期旧原因", "resolve_unmerged"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, seeded[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	engine := &Engine{Store: db, ResolveRepo: func(context.Context, string) (config.Repo, error) {
		return config.Repo{}, errors.New("boom one")
	}}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	firstPrompt := "开发执行阶段暂停，需要核对：boom one"
	paused, _, attention, err := db.TaskDetails(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if paused.State != store.Reconcile || paused.ResumeState != store.Running ||
		paused.ReconcileReason != firstPrompt || paused.ReconcileAction != "" ||
		attention == nil || attention.Prompt != firstPrompt {
		t.Fatalf("first failure did not store the current pause reason: task=%+v attention=%+v", paused, attention)
	}

	var resumed store.Task
	if err := db.Change(ctx, func(tx *store.Tx) error {
		var err error
		resumed, err = hitl.Apply(ctx, tx, task.ID, "resume", hitl.ChannelControlAPI, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if resumed.State != store.Queued || resumed.ResumeState != store.Running ||
		resumed.ReconcileReason != "" || resumed.ReconcileAction != "resume" {
		t.Fatalf("resume did not requeue with the recovery stage: %+v", resumed)
	}
	claimed, found, err := db.Claim(ctx, 1, []string{repoName})
	if err != nil || !found || claimed.State != store.Running || claimed.ResumeState != "" {
		t.Fatalf("claim: found=%v task=%+v err=%v", found, claimed, err)
	}

	engine.ResolveRepo = func(context.Context, string) (config.Repo, error) {
		return config.Repo{}, errors.New("boom two")
	}
	if err := engine.Run(ctx, claimed); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	secondPrompt := "开发执行阶段暂停，需要核对：boom two"
	repause, _, open, err := db.TaskDetails(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if repause.State != store.Reconcile || repause.ResumeState != store.Running ||
		repause.ReconcileReason != secondPrompt || repause.ReconcileAction != "" ||
		open == nil || open.Prompt != secondPrompt {
		t.Fatalf("second failure did not save the current reason: task=%+v open=%+v", repause, open)
	}

	type attentionRow struct {
		id     int64
		status string
		prompt string
	}
	var history []attentionRow
	if err := db.Change(ctx, func(tx *store.Tx) error {
		rows, err := tx.Query("SELECT id, status, prompt_text FROM attentions WHERE task_id=? ORDER BY id", task.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row attentionRow
			if err := rows.Scan(&row.id, &row.status, &row.prompt); err != nil {
				return err
			}
			history = append(history, row)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].status != "resolved" || history[0].prompt != firstPrompt ||
		history[1].status != "open" || history[1].prompt != secondPrompt {
		t.Fatalf("prior attention history was not preserved: %+v", history)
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
