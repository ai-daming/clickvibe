package store

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// seedV1 creates a database file with the exact version-1 schema plus legacy
// rows, bypassing migrate() via internal access, so Open has to migrate v1->v2.
func seedV1(t *testing.T, path string) {
	t.Helper()
	s, err := open(path, false)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := s.db.Exec(baseSchema); err != nil {
		t.Fatalf("create v1 schema: %v", err)
	}
	if _, err := s.db.Exec("PRAGMA user_version = 1"); err != nil {
		t.Fatalf("set version: %v", err)
	}
	now := ns(time.Now().UTC())
	seed := []string{
		`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at,resume_state,session_id)
		 VALUES ('t1','k1','org/repo',1,'legacy','evaluating',` + strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now, 10) + `,'executing','sess-old')`,
		`INSERT INTO task_runs(task_id,stage,session_id,backend,model,status,summary,started_at)
		 VALUES ('t1','evaluate','sess-old','claude','opus','running','did lead stuff',` + strconv.FormatInt(now, 10) + `)`,
		`INSERT INTO task_runs(task_id,stage,session_id,backend,model,status,summary,started_at,finished_at,tokens_in,tokens_out,duration_ms)
		 VALUES ('t1','wave','w1','codex','gpt','finished','worker output',` + strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now+1e9, 10) + `,10,20,1000)`,
		`INSERT INTO api_events(type,task_id,payload_json,created_at)
		 VALUES ('task.started','t1','{"task":"t1"}',` + strconv.FormatInt(now, 10) + `)`,
	}
	for _, stmt := range seed {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
	if err := s.db.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}
}

func TestMigrateFromV1PreservesAndNormalizes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	seedV1(t, path)
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open migrated: %v", err)
	}
	defer s.Close()

	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("version: %v", err)
	}
	if version != 2 {
		t.Fatalf("schema version = %d, want 2", version)
	}

	ctx := context.Background()
	runs, err := s.Runs(ctx, "t1", false)
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(runs))
	}
	if runs[0].Stage != "evaluate" || runs[0].Role != "lead" || runs[0].Summary != "did lead stuff" {
		t.Fatalf("legacy evaluate run not mapped: %+v", runs[0])
	}
	if runs[1].Stage != "wave" || runs[1].Role != "worker" || runs[1].Summary != "worker output" {
		t.Fatalf("legacy wave run not mapped: %+v", runs[1])
	}
	if runs[1].LogPath != "" {
		t.Fatalf("legacy runs must keep empty log_path: %+v", runs[1])
	}

	var state, resume, leadSession string
	if err := s.db.QueryRow(`SELECT state, resume_state, lead_session_id FROM tasks WHERE id='t1'`).
		Scan(&state, &resume, &leadSession); err != nil {
		t.Fatalf("task: %v", err)
	}
	if state != "running" || resume != "running" {
		t.Fatalf("state normalization failed: state=%s resume=%s", state, resume)
	}
	if leadSession != "" {
		t.Fatalf("lead_session_id should default empty, got %q", leadSession)
	}

	// Legacy summary values survive in the raw column while Run reads result_summary.
	var legacySummary string
	if err := s.db.QueryRow(`SELECT summary FROM task_runs WHERE stage='wave'`).Scan(&legacySummary); err != nil {
		t.Fatalf("raw summary: %v", err)
	}
	if legacySummary != "worker output" {
		t.Fatalf("raw legacy summary lost: %q", legacySummary)
	}

	// Pre-migration event keeps null run_id and stays readable.
	events, _, _, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].RunID != nil {
		t.Fatalf("legacy event mishandled: %+v", events)
	}
}

func TestMigrateFreshV0(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	defer s.Close()
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("version: %v", err)
	}
	if version != 2 {
		t.Fatalf("fresh schema version = %d, want 2", version)
	}
	// Fresh v0 path creates the v1 schema first, then migrates; verify the
	// tasks table gained lead_session_id without any destructive step.
	ctx := context.Background()
	if _, err := s.Runs(ctx, "none", false); err != nil {
		t.Fatalf("runs query: %v", err)
	}
}

func TestStartLoggedRunAndFinish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logged.db")
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	err = s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
			VALUES ('t9','k9','org/repo',9,'x','running',?,?)`, ns(now), ns(now))
		if err != nil {
			return err
		}
		_, err = result.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatalf("seed task: %v", err)
	}

	logPath := filepath.Join(t.TempDir(), "runs", "t9", "lead.log")
	run, err := s.StartLoggedRun(ctx, Run{
		TaskID: "t9", Stage: "lead", Role: "lead", Backend: "claude", Model: "opus", Label: "lead-round-1",
	}, func(r *Run) error {
		r.LogPath = logPath
		return nil
	})
	if err != nil {
		t.Fatalf("StartLoggedRun: %v", err)
	}
	if run.ID == 0 || run.LogPath != logPath || run.Role != "lead" {
		t.Fatalf("prepared run wrong: %+v", run)
	}

	// run.started must be durably published with a bound run_id.
	events, _, _, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].Type != "run.started" || events[0].RunID == nil || *events[0].RunID != run.ID {
		t.Fatalf("run.started missing: %+v", events)
	}

	run.Status, run.SessionID = "finished", "s9"
	if err := s.FinishRun(ctx, run); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	events, _, _, err = s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events after finish: %v", err)
	}
	found := false
	for _, e := range events {
		if e.Type == "run.finished" && e.RunID != nil && *e.RunID == run.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("run.finished not emitted: %+v", events)
	}
	fetched, err := s.Run(ctx, "t9", run.ID)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if fetched.Status != "finished" || fetched.SessionID != "s9" || fetched.Role != "lead" {
		t.Fatalf("fetched run wrong: %+v", fetched)
	}
	if _, err := s.Run(ctx, "other", run.ID); err != ErrNotFound {
		t.Fatalf("Run scoping: err=%v want ErrNotFound", err)
	}
}

func TestLegacyFinishRunEmitsNoEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seedV1(t, path)
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	runs, err := s.Runs(ctx, "t1", false)
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	run := runs[0]
	run.Status = "finished"
	if err := s.FinishRun(ctx, run); err != nil {
		t.Fatalf("legacy FinishRun: %v", err)
	}
	events, _, _, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	for _, e := range events {
		if e.Type == "run.finished" {
			t.Fatalf("legacy run must not emit run.finished: %+v", e)
		}
	}
}

func TestStartLoggedRunRejectsCrossTaskLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "links.db")
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	err = s.Change(ctx, func(tx *Tx) error {
		for _, id := range []string{"ta", "tb"} {
			if _, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
				VALUES (?,'k'||?,'org/repo',1,'x','running',?,?)`, id, id, ns(now), ns(now)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	parent, err := s.StartLoggedRun(ctx, Run{TaskID: "ta", Stage: "lead", Role: "lead"}, nil)
	if err != nil {
		t.Fatalf("parent: %v", err)
	}
	if _, err := s.StartLoggedRun(ctx, Run{TaskID: "tb", Stage: "worker", Role: "worker", ParentRunID: &parent.ID}, nil); err != ErrConflict {
		t.Fatalf("cross-task parent: err=%v want ErrConflict", err)
	}
	if _, err := s.StartLoggedRun(ctx, Run{TaskID: "tb", Stage: "worker", Role: "worker", ResumedFrom: &parent.ID}, nil); err != ErrConflict {
		t.Fatalf("cross-task resumed-from: err=%v want ErrConflict", err)
	}
}

func TestRunEventAppendsScoped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runevent.db")
	s, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := s.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
			VALUES ('tz','kz','org/repo',7,'x','running',?,?)`, ns(now), ns(now)); err != nil {
			return err
		}
		if err := tx.RunEvent("run.progress", "tz", 42, map[string]string{"step": "compile"}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("RunEvent: %v", err)
	}
	if err := s.AppendRunEvent(ctx, "run.progress", "tz", 42, map[string]string{"step": "test"}); err != nil {
		t.Fatalf("AppendRunEvent: %v", err)
	}
	events, _, _, err := s.Events(ctx, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	for _, e := range events {
		if e.Type != "run.progress" || e.RunID == nil || *e.RunID != 42 || e.TaskID != "tz" {
			t.Fatalf("run event wrong: %+v", e)
		}
	}
}
