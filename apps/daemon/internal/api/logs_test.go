package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestRunTreeRawLogsAndUsage(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, 100)
	task := insertTask(t, db)
	logRoot := t.TempDir()
	lead, err := runlog.Open(ctx, db, logRoot, task, store.Run{
		TaskID: task.ID, Role: "lead", Backend: "codex", Model: "lead-model",
	}, "lead task")
	if err != nil {
		t.Fatal(err)
	}
	worker, err := runlog.Open(ctx, db, logRoot, task, store.Run{
		TaskID: task.ID, Role: "worker", ParentRunID: &lead.Run.ID, Backend: "pi", Model: "worker-model",
		TargetFiles: []string{"target.go"},
	}, "original worker task")
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Trace(ctx, runlog.Entry{
		Type: "file_edit", Action: "edit target.go", Detail: "native detail",
		TokensIn: 60, TokensOut: 10,
	}); err != nil {
		t.Fatal(err)
	}
	progress, err := db.Run(ctx, task.ID, worker.Run.ID)
	if err != nil || progress.LastAction != "edit target.go" || progress.TokensIn != 60 {
		t.Fatalf("run status = %+v, %v", progress, err)
	}
	for _, item := range []*runlog.Writer{worker, lead} {
		completed := item.Run
		completed.Status, completed.Summary = "done", "done"
		if item == worker {
			completed.TokensIn, completed.TokensOut = 60, 10
			completed.ChangedFiles = []string{"target.go"}
		} else {
			completed.TokensIn, completed.TokensOut = 20, 10
		}
		if err := item.Finish(ctx, completed); err != nil {
			t.Fatal(err)
		}
	}
	h := New(Options{
		Store: db, LogRoot: logRoot, Token: "fixture",
		Stats: func(ctx context.Context, span time.Duration) (any, error) {
			return db.Statistics(ctx, time.Now().Add(-span))
		},
	})
	headers := map[string]string{"Authorization": "Bearer fixture"}
	detailPath := "/api/v1/tasks/" + task.ID
	detail := request(h, http.MethodGet, detailPath, "", headers)
	requireCode(t, detail, 200)
	var document struct {
		RunTree []store.RunNode `json:"run_tree"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if roots := document.RunTree; len(roots) != 1 || roots[0].ID != lead.Run.ID ||
		len(roots[0].Children) != 1 || roots[0].Children[0].ID != worker.Run.ID ||
		len(roots[0].Children[0].ChangedFiles) != 1 {
		t.Fatalf("run tree = %+v", roots)
	}

	logsPath := fmt.Sprintf("%s/runs/%d/logs", detailPath, worker.Run.ID)
	first := request(h, http.MethodGet, logsPath+"?limit=1", "", headers)
	requireCode(t, first, 200)
	if first.Header().Get("Content-Type") != "application/x-ndjson" ||
		first.Header().Get("X-Next-Offset") != "1" || first.Header().Get("X-Has-More") != "true" ||
		!strings.Contains(first.Body.String(), "native detail") {
		t.Fatalf("first NDJSON page: %s, %v", first.Body, first.Header())
	}
	last := request(h, http.MethodGet, logsPath+"?offset=1&limit=1", "", headers)
	requireCode(t, last, 200)
	if last.Header().Get("X-Next-Offset") != "2" || last.Header().Get("X-Has-More") != "false" ||
		!strings.Contains(last.Body.String(), `"type":"result"`) {
		t.Fatalf("last NDJSON page: %s, %v", last.Body, last.Header())
	}
	prompt := request(h, http.MethodGet, logsPath+"?prompt=true", "", headers)
	requireCode(t, prompt, 200)
	if prompt.Body.String() != "original worker task" || prompt.Header().Get("Content-Type") != "text/markdown; charset=utf-8" {
		t.Fatalf("prompt response: %s, %v", prompt.Body, prompt.Header())
	}
	requireCode(t, request(h, http.MethodGet, logsPath, "", nil), 401)
	requireCode(t, request(h, http.MethodGet, fmt.Sprintf("/api/v1/tasks/missing/runs/%d/logs", worker.Run.ID), "", headers), 404)
	requireCode(t, request(h, http.MethodGet, logsPath+"?limit=-1", "", headers), 400)

	usage := request(h, http.MethodGet, "/api/v1/stats", "", headers)
	requireCode(t, usage, 200)
	var report struct {
		Stats store.Statistics `json:"stats"`
	}
	if err := json.Unmarshal(usage.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if rows := report.Stats.Usage; len(rows) != 2 || rows[0].Role != "lead" || rows[0].TokensIn != 20 ||
		rows[1].Role != "worker" || rows[1].TokensIn != 60 ||
		report.Stats.WorkerTokenShare == nil || *report.Stats.WorkerTokenShare != 0.7 {
		t.Fatalf("role statistics = %+v", report.Stats)
	}
}
