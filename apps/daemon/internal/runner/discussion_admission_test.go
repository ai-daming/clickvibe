package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/google/uuid"
)

func TestDiscussionLeadAdmission(t *testing.T) {
	for _, tc := range []string{"native", "github", "legacy", "new-base", "different-route", "wrong-branch", "missing-file", "existing-lead", "later-round"} {
		t.Run(tc, func(t *testing.T) {
			db, task, repo, root := newDetachedStore(t)
			repo.Roles.Lead = config.Role{Backend: config.BackendPi, Model: "qa-flash", Provider: "qa"}
			repo.ModelConnections = map[string]config.ModelConnection{"qa": {BaseURL: "http://example.invalid/v1"}}
			repo.BaseBranch = "dev"
			cfg := detachedConfig(db, task, repo, root, nil)
			cfg.DiscussionRoot = filepath.Join(root, "intake", "repos", "lead")
			id := uuid.NewString()
			ref := &leadsession.Ref{ID: id, Key: strings.Repeat("a", 64), Repo: repo.Repo, Branch: repo.BaseBranch, Backend: "pi", Provider: "qa", Model: "qa-flash", BaseSHA: cfg.Workspace.BaseSHA, Fingerprint: leadsession.Fingerprint(repo.Roles.Lead, repo.ModelConnections)}
			dir := filepath.Join(cfg.DiscussionRoot, ref.Key)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			head, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": id, "cwd": filepath.Join(dir, "repo"), "timestamp": "2026-12-16T14:00:00.000Z"})
			content := string(head) + "\n" + `{"type":"message","id":"d5a7c123","message":{"role":"user","content":"use the per-post label"}}` + "\n"
			if tc != "missing-file" {
				if err := os.WriteFile(filepath.Join(dir, "pi.jsonl"), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			switch tc {
			case "legacy":
				ref = nil
			case "new-base":
				ref.BaseSHA = "older"
			case "different-route":
				cfg.Repo.ModelConnections["qa"] = config.ModelConnection{BaseURL: "http://different.invalid/v1"}
			case "wrong-branch":
				ref.Branch = "other"
			case "later-round":
				cfg.Task.DeliveryHistory = []store.TaskDeliveryRound{{}}
			}
			if tc != "github" {
				raw, _ := json.Marshal(map[string]any{"issue_key": task.IssueKey, "native_lead": ref})
				err := db.Change(t.Context(), func(tx *store.Tx) error {
					if err := tx.InsertIntake(store.IntakeRow{ID: "topic", Repo: repo.Repo, Status: "completed", Owner: "web:1", Data: raw}); err != nil {
						return err
					}
					if tc == "existing-lead" {
						actor := newLeadActor(task.ID, repo, cfg.LeadSessionDir, cfg.Workspace)
						actor.SessionID = "already-running"
						if err := tx.CreateActor(&actor); err != nil {
							return err
						}
					}
					return tx.BindIssue(task.IssueKey, "topic", 1, false, false)
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			c := NewTaskController(cfg)
			c.ctx = t.Context()
			err := c.initialize()
			if tc == "wrong-branch" || tc == "different-route" || tc == "missing-file" {
				if err == nil || !strings.Contains(err.Error(), "Lead") {
					t.Fatalf("wanted a clear handoff failure, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			rt := c.actors[c.leadID]
			request := c.sessionConfig(rt)
			if tc == "existing-lead" {
				if request.SessionID != "already-running" {
					t.Fatalf("overwrote live session: %q", request.SessionID)
				}
				return
			}
			if tc == "github" || tc == "legacy" || tc == "later-round" {
				if request.Resume || request.SessionID != "" {
					t.Fatalf("adopted an unrelated session: %q", request.SessionID)
				}
				return
			}
			if !request.Resume || request.SessionID != id {
				t.Fatalf("expected resume of %s, got %q", id, request.SessionID)
			}
			if err := c.bindSessionRoute(rt, &request); err != nil {
				t.Fatal(err)
			}
			args, err := piArgs(request)
			if err != nil || !strings.Contains(strings.Join(args, " "), "--session ") {
				t.Fatalf("Pi resume: %v %v", args, err)
			}
			data, err := os.ReadFile(args[len(args)-1])
			if err != nil || !strings.Contains(string(data), "per-post label") {
				t.Fatalf("lost discussion evidence: %v", err)
			}
			fresh, err := db.Task(t.Context(), task.ID)
			if err != nil || fresh.LeadSessionID != id {
				t.Fatalf("task binding %q %v", fresh.LeadSessionID, err)
			}
			if err := os.Remove(filepath.Join(dir, "pi.jsonl")); err != nil {
				t.Fatal(err)
			}
			cfg.Task = fresh
			next := NewTaskController(cfg)
			next.ctx = t.Context()
			if err := next.initialize(); err != nil {
				t.Fatal(err)
			}
			if got := next.actors[next.leadID].actor.SessionID; got != id {
				t.Fatalf("restarted before dispatch: got %q", got)
			}
		})
	}
}
