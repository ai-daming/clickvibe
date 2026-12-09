package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type mergedLifecycleOnly struct {
	runner.GitHub
	pr merge.PullRequest
}

func (m mergedLifecycleOnly) GetPRLifecycle(context.Context, config.Repo, int) (merge.PullRequest, error) {
	return m.pr, nil
}

func TestExternalMergeTaskDetailShowsUnknownAcceptanceAndOriginalHead(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	handler := New(Options{Store: db, Token: "test-token"})
	detail := func() map[string]json.RawMessage {
		rec := request(handler, http.MethodGet, "/api/v1/tasks/"+task.ID, "", map[string]string{"Authorization": authHeader})
		requireCode(t, rec, http.StatusOK)
		var got map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if _, present := detail()["external_merge"]; present {
		t.Fatal("historical task has external merge detail")
	}
	head, commit, old := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	task, err := db.UpdateTask(t.Context(), task.ID, store.Running, func(row *store.Task) error {
		row.State, row.PRNumber, row.PRURL, row.Branch = store.ReadyToMerge, 2, "https://github.com/example/project/pull/2", "task-1"
		row.ReviewedSHA = old
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	host := mergedLifecycleOnly{pr: merge.PullRequest{Number: 2, URL: task.PRURL, HeadBranch: task.Branch, BaseBranch: "main",
		State: "merged", SameRepositoryHead: true, HeadSHA: head, MergeCommitOID: commit}}
	engine := runner.Engine{Store: db, GitHub: host, ResolveRepo: func(context.Context, string) (config.Repo, error) {
		return config.Repo{Repo: task.Repo, BaseBranch: "main", Enabled: true}, nil
	}}
	if err := engine.ObserveExternalMerge(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	got := detail()
	if string(got["state"]) != `"merged"` || string(got["reviewed_sha"]) != `"`+old+`"` || string(got["attention"]) != "null" {
		t.Fatalf("unexpected task detail %v", got)
	}
	want := `{"source":"github_external","candidate_sha":"` + head + `","merge_commit_sha":"` + commit +
		`","independent_review":"missing","acceptance_evidence":"unknown","requirements":[]}`
	if string(got["external_merge"]) != want {
		t.Fatalf("external_merge = %s, want %s", got["external_merge"], want)
	}
}
