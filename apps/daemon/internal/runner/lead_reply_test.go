package runner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestLeadReplySeedAndPublicProgress(t *testing.T) {
	const recap = "我会先核验蓝色方案，只修改配置。"
	const private = "private deliberation that must stay local"
	for _, tc := range []struct {
		name         string
		protocol     driverProtocol
		frame        string
		withoutIssue bool
	}{
		{"codex", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"agentMessage","phase":"commentary","text":"` + recap + ` Bearer opaqueReplyCredential"}}}`, false},
		{"pi", piProtocol{}, `{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"thinking","thinking":"` + private + `"},{"type":"text","text":"` + recap + ` Bearer opaqueReplyCredential"}]}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, repo, root := newDetachedStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := db.SetAttention(ctx, task.ID, store.Running, store.NeedsInput, hitl.KindNeedsInput, "选择执行范围"); err != nil {
				t.Fatal(err)
			}
			// The pause preceded the first Lead launch, so there is no mailbox.
			if err := db.Change(ctx, func(tx *store.Tx) error {
				_, err := hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, []byte(`{"text":"蓝色方案，只改配置","reply_source":"feishu"}`))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			task, claimed, err := db.Claim(ctx, 1, []string{repo.Repo})
			if err != nil || !claimed {
				t.Fatalf("claim: %v %v", claimed, err)
			}
			repo.Roles.Lead.Backend = tc.name
			cfg := detachedConfig(db, task, repo, root, nil)
			cfg.LeadIssueUnavailable = tc.withoutIssue
			cfg.LeadPrompt = leadPrompt(repo, discovery.Issue{Number: task.IssueNumber, Body: "调整配置"}, cfg.Workspace.BaseSHA, nil, task.ReplyText, "")
			session, exit := runReplyLead(t, ctx, cfg)
			if prompt := nextValue(t, ctx, session.initial); !strings.HasPrefix(prompt, leadReplyRecap) ||
				!strings.Contains(prompt, task.ReplyText) {
				t.Fatalf("fresh reply prompt = %q", prompt)
			}

			wire := NewSessionDriver("").(*stdioDriver)
			wire.proto = tc.protocol
			wire.turn = &driverTurn{done: make(chan struct{})}
			if tc.name == "codex" {
				wire.onLine([]byte(`{"method":"item/completed","params":{"item":{"type":"reasoning","summary":[],"content":["` + private + `"]}}}`))
			}
			wire.onLine([]byte(tc.frame))
			for _, event := range wire.queue {
				if event.Kind == SessionActivity {
					session.events <- event
				}
			}
			session.finish(t, `{"status":"done","summary":"Verified the configuration"}`)
			if got := nextValue(t, ctx, exit); got.err != nil || got.outcome.Verdict.Status != "done" {
				t.Fatalf("the recap must allow completion in the same turn: %+v", got)
			}
			events, _, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, event := range events {
				if event.Type != "run.progress" {
					continue
				}
				public := string(event.Payload)
				if strings.Contains(public, private) || strings.Contains(public, "opaqueReplyCredential") || strings.Contains(public, task.ReplyText) {
					t.Fatalf("private content in progress: %s", public)
				}
				found = found || strings.Contains(public, recap) && strings.Contains(public, "[REDACTED]")
			}
			if !found {
				t.Fatal("public recap did not reach the existing run.progress stream")
			}
		})
	}
}

func TestLeadReplySeedIgnoresOldAnswers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reviewed bool
	}{
		{"stored text alone", false},
		{"answer already used for reviewer retry", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, repo, root := newDetachedStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if tc.reviewed {
				if err := db.Change(ctx, func(tx *store.Tx) error {
					task.State, task.ResumeState = store.NeedsInput, store.Reviewing
					if err := tx.SaveTask(&task); err != nil {
						return err
					}
					if err := tx.NewAttention(task, hitl.KindNeedsInput, "Review blocker"); err != nil {
						return err
					}
					_, err := hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, []byte(`{"text":"continue"}`))
					return err
				}); err != nil {
					t.Fatal(err)
				}
				run, err := db.StartRun(ctx, store.Run{TaskID: task.ID, Role: roleReview})
				if err != nil {
					t.Fatal(err)
				}
				run.Status = "done"
				if err := db.FinishRun(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
			current, err := db.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			task, err = db.UpdateTask(ctx, task.ID, current.State, func(row *store.Task) error {
				row.State, row.ResumeState, row.ReplyText = store.Running, "", "continue"
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg := detachedConfig(db, task, repo, root, nil)
			session, exit := runReplyLead(t, ctx, cfg)
			if prompt := nextValue(t, ctx, session.initial); strings.Contains(prompt, leadReplyRecap) {
				t.Fatalf("old answer triggered a recap: %q", prompt)
			}
			session.finish(t, `{"status":"done","summary":"Verified"}`)
			if got := nextValue(t, ctx, exit); got.err != nil || got.outcome.Verdict.Status != "done" {
				t.Fatalf("completion: %+v", got)
			}
		})
	}
}

func runReplyLead(t *testing.T, ctx context.Context, cfg ControllerConfig) (*mockSession, <-chan controllerExit) {
	t.Helper()
	session := newMockSession()
	cfg.NewDriver = func(config.Role) (SessionDriver, error) { return session, nil }
	controller := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() {
		outcome, err := controller.Run(ctx)
		exit <- controllerExit{outcome, err}
	}()
	return session, exit
}
