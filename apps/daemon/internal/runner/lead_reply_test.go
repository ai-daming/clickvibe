package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestLeadReplySeedAndPublicProgress(t *testing.T) {
	const recap = "我会先核验蓝色方案，只修改配置。"
	const secret = "opaqueReplyCredential"
	for _, backend := range []string{"codex", "claude", "acp", "pi"} {
		t.Run(backend, func(t *testing.T) {
			db, task, repo, root := newDetachedStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := db.SetAttention(ctx, task.ID, store.Running, store.NeedsInput, hitl.KindNeedsInput, "选择执行范围"); err != nil {
				t.Fatal(err)
			}
			// No Lead actor yet: the fresh answer is seeded without mailbox input.
			reply, verdict := "蓝色方案，只改配置", "done"
			if backend == "pi" {
				reply, verdict = "无需继续改动，结单", "no_changes"
			}
			replyToNeedsInput(t, ctx, db, task.ID, reply)
			task, claimed, err := db.Claim(ctx, 1, []string{repo.Repo})
			if err != nil || !claimed {
				t.Fatalf("claim: %v %v", claimed, err)
			}
			repo.Roles.Lead.Backend = backend
			cfg := detachedConfig(db, task, repo, root, nil)
			cfg.LeadIssueUnavailable = backend == "acp"
			cfg.LeadPrompt = leadPrompt(repo, discovery.Issue{Number: task.IssueNumber, Body: "调整配置"}, cfg.Workspace.BaseSHA, nil, task.ReplyText, "")
			session, exit, controller := runReplyLead(t, ctx, cfg)
			prompt := nextValue(t, ctx, session.initial)
			actorID := store.LeadActorID(task.ID)
			turn, err := db.ActiveActorTurn(ctx, task.ID, actorID)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(prompt, leadReplyRecap) || !strings.Contains(prompt, task.ReplyText) ||
				!strings.Contains(prompt, fmt.Sprintf("reply-recap --turn %d --message-file PATH", turn.ID)) {
				t.Fatalf("fresh reply prompt = %q", prompt)
			}

			if err := controller.ReportReplyRecap(ctx, turn.ID+1, "Unrelated turn"); err == nil {
				t.Fatal("accepted a mismatched turn reference")
			}
			if err := controller.ReportReplyRecap(ctx, turn.ID, "\n\t\x00"); err == nil {
				t.Fatal("accepted an empty progress report")
			}
			early := SessionEvent{Kind: SessionActivity, SourceSeq: 5, SourceIndex: 1,
				Trace: runlog.Entry{Type: "thinking", Action: "thinking", Detail: "private early commentary", TokensIn: 11}}
			session.events <- early
			session.events <- SessionEvent{Kind: SessionActivity, SourceSeq: 6,
				Trace: runlog.Entry{Type: "bash", Action: "git status", Detail: "private early tool trace"}}
			session.events <- SessionEvent{Kind: SessionActivity, SourceSeq: 7,
				Trace: runlog.Entry{Type: "transport", Action: "connected", Detail: "private early transport", TokensIn: 13}}
			waitForReplyTrace(t, ctx, db, turn, 13)
			if actions := replyProgressActions(t, ctx, db, turn.ID); len(actions) != 0 {
				t.Fatalf("early traces were public: %v", actions)
			}
			fixture := recap + "\n-----BEGIN OPENSSH PRIVATE KEY-----\n" + secret + strings.Repeat("s", 180) + "\n-----END OPENSSH PRIVATE KEY-----\nBearer " + secret + " trailing text " + strings.Repeat("字", 160)
			if err := controller.ReportReplyRecap(ctx, turn.ID, fixture); err != nil {
				t.Fatal(err)
			}
			if err := controller.ReportReplyRecap(ctx, turn.ID, "Duplicate same-turn report"); err != nil {
				t.Fatal(err)
			}

			// Recover eligibility from the recorded prompt and try the same
			// publication using a reopened ActorLog, as hot adoption does.
			actor, err := db.Actor(ctx, task.ID, actorID)
			if err != nil {
				t.Fatal(err)
			}
			adoptedLog, err := runlog.ResumeActorLog(cfg.LogRoot, task, actor, &turn)
			if err != nil {
				t.Fatal(err)
			}
			if !adoptedLog.PromptHasPrefix(cfg.LogRoot, leadReplyRecapPrompt(turn.ID, "")) {
				t.Fatal("adopted turn lost recap eligibility")
			}
			if err := adoptedLog.RecordReplyRecap(ctx, db, "Duplicate after reattach"); err != nil {
				t.Fatal(err)
			}
			if err := adoptedLog.Close(); err != nil {
				t.Fatal(err)
			}
			session.events <- early // Shim replay after publication must stay private.
			session.events <- SessionEvent{Kind: SessionActivity, SourceSeq: 7, SourceIndex: 1,
				Trace: runlog.Entry{Type: "thinking", Action: "after_recap", TokensIn: 17}}
			waitForReplyTrace(t, ctx, db, turn, 17)
			if got := replyProgressActions(t, ctx, db, turn.ID); !slices.Equal(got, []string{"reply_recap", "after_recap"}) {
				t.Fatalf("public progress order: %v", got)
			}

			terminal := fmt.Sprintf(`{"status":%q,"summary":"Verified the configuration"}`, verdict)
			if backend == "pi" {
				if err := controller.SubmitLeadDecision(ctx, turn.ID, terminal); err != nil {
					t.Fatal(err)
				}
				wire := NewSessionDriver("").(*stdioDriver)
				wire.proto = piProtocol{}
				wire.turn = &driverTurn{done: make(chan struct{})}
				frame := map[string]any{"type": "message_end", "message": fixtureMessage(terminal)}
				data, err := json.Marshal(frame)
				if err != nil {
					t.Fatal(err)
				}
				wire.onLine(data)
				wire.onLine([]byte(`{"type":"agent_settled"}`))
				for _, event := range wire.queue {
					if event.Kind == SessionTurnFinished {
						session.settle(t, event)
					} else {
						session.events <- event
					}
				}
			} else {
				session.finish(t, terminal)
			}
			if got := nextValue(t, ctx, exit); got.err != nil || got.outcome.Verdict.Status != verdict || got.outcome.LeadTurnID != turn.ID {
				t.Fatalf("recap and same-turn %s: %+v", verdict, got)
			}

			events, _, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			recaps := 0
			for _, event := range events {
				if event.Type != "run.progress" {
					continue
				}
				var progress struct {
					Role    string
					Type    string
					Action  string
					Summary string `json:"analysis_summary"`
				}
				if err := json.Unmarshal(event.Payload, &progress); err != nil {
					t.Fatal(err)
				}
				if public := string(event.Payload); strings.Contains(public, secret) || strings.Contains(public, task.ReplyText) ||
					strings.Contains(public, "Verified the configuration") {
					t.Fatalf("private content in progress: %s", public)
				}
				if progress.Action != "reply_recap" {
					continue
				}
				recaps++
				if event.RunID == nil || *event.RunID != turn.ID || progress.Role != "lead" || progress.Type != "thinking" ||
					!strings.HasPrefix(progress.Summary, recap+" ") || !strings.Contains(progress.Summary, "[REDACTED] Bearer [REDACTED] trailing text") ||
					!strings.HasSuffix(progress.Summary, "…") || utf8.RuneCountInString(progress.Summary) != 160 || strings.ContainsAny(progress.Summary, "\n\t") {
					t.Fatalf("invalid public recap event: %s", event.Payload)
				}
			}
			if recaps != 1 {
				t.Fatalf("expected one public progress event, got %d", recaps)
			}
			raw, err := os.ReadFile(turn.LogPath)
			if err != nil || strings.Contains(string(raw), recap) || strings.Contains(string(raw), secret) {
				t.Fatalf("raw turn log contains recap or could not be read: %v", err)
			}
			for _, detail := range []string{"private early commentary", "private early tool trace", "private early transport"} {
				if !strings.Contains(string(raw), detail) {
					t.Errorf("raw log lost %q", detail)
				}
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
					if _, err := hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, []byte(`{"text":"continue"}`)); err != nil {
						return err
					}
					leadID := store.LeadActorID(task.ID)
					messages, err := tx.PendingActorMessages(task.ID, leadID)
					if err != nil {
						return err
					}
					if len(messages) != 1 || messages[0].Kind != store.MailboxHumanReply {
						return fmt.Errorf("expected one human reply in Lead mailbox, got %+v", messages)
					}
					return tx.MarkActorMessagesDelivered(task.ID, leadID, []int64{messages[0].ID})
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
			session, exit, controller := runReplyLead(t, ctx, cfg)
			if prompt := nextValue(t, ctx, session.initial); strings.Contains(prompt, leadReplyRecap) {
				t.Fatalf("old answer triggered a recap: %q", prompt)
			}
			turn, err := db.ActiveActorTurn(ctx, task.ID, store.LeadActorID(task.ID))
			if err != nil {
				t.Fatal(err)
			}
			if err := controller.ReportReplyRecap(ctx, turn.ID, "Stale answer"); err == nil {
				t.Fatal("accepted a recap during a turn without a fresh answer")
			}
			session.finish(t, `{"status":"done","summary":"Verified"}`)
			if got := nextValue(t, ctx, exit); got.err != nil || got.outcome.Verdict.Status != "done" {
				t.Fatalf("completion: %+v", got)
			}
		})
	}
}

func runReplyLead(t *testing.T, ctx context.Context, cfg ControllerConfig) (*mockSession, <-chan controllerExit, *TaskController) {
	t.Helper()
	session := newMockSession()
	cfg.NewDriver = func(config.Role) (SessionDriver, error) { return session, nil }
	controller := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() {
		outcome, err := controller.Run(ctx)
		exit <- controllerExit{outcome, err}
	}()
	return session, exit, controller
}

func TestLeadReplyRecapPublishFailureIsOptional(t *testing.T) {
	for _, attempt := range []bool{true, false} {
		t.Run(fmt.Sprintf("attempt=%t", attempt), func(t *testing.T) {
			testLeadReplyRecapOptional(t, attempt)
		})
	}
}

func testLeadReplyRecapOptional(t *testing.T, attempt bool) {
	t.Helper()
	db, task, repo, root := newDetachedStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := db.SetAttention(ctx, task.ID, store.Running, store.NeedsInput, hitl.KindNeedsInput, "Confirm scope"); err != nil {
		t.Fatal(err)
	}
	replyToNeedsInput(t, ctx, db, task.ID, "Continue work")
	task, claimed, err := db.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !claimed {
		t.Fatalf("claim: %t %v", claimed, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER reject_recap BEFORE INSERT ON api_events
			WHEN NEW.type='run.progress' AND json_extract(NEW.payload_json,'$.action')='reply_recap'
			BEGIN SELECT RAISE(ABORT, 'private fixture failure'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	session, exit, controller := runReplyLead(t, ctx, detachedConfig(db, task, repo, root, nil))
	nextValue(t, ctx, session.initial)
	turn, err := db.ActiveActorTurn(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil {
		t.Fatal(err)
	}
	session.events <- SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{Type: "thinking", Action: "before", TokensIn: 3}}
	waitForReplyTrace(t, ctx, db, turn, 3)
	var want []string
	if attempt {
		if err := controller.ReportReplyRecap(ctx, turn.ID, "I will verify the requested change."); err == nil ||
			err.Error() != "reply recap publication failed: progress persistence" {
			t.Fatalf("unsafe or missing recap failure: %v", err)
		}
		session.events <- SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{Type: "thinking", Action: "after_failure", TokensIn: 5}}
		waitForReplyTrace(t, ctx, db, turn, 5)
		want = []string{"after_failure"}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec("DROP TRIGGER reject_recap")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := controller.ReportReplyRecap(ctx, turn.ID, "Late recap"); err == nil {
			t.Fatal("late recap accepted after ordinary progress")
		}
	}
	session.finish(t, doneVerdict())
	if got := nextValue(t, ctx, exit); got.err != nil || got.outcome.Verdict.Status != "done" || got.outcome.LeadTurnID != turn.ID {
		t.Fatalf("optional progress failure stopped the current turn: %+v", got)
	}
	if got := replyProgressActions(t, ctx, db, turn.ID); !slices.Equal(got, want) {
		t.Fatalf("public progress: got %v, want %v", got, want)
	}
}

func TestLeadReplyRecapGateOnAdoption(t *testing.T) {
	for _, state := range []string{"pending", "claimed", "published", "ordinary progress"} {
		t.Run(state, func(t *testing.T) {
			db, task, repo, root := newDetachedStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			actor, _ := persistRunningLead(t, db, task, repo, root)
			turn, err := db.ActiveActorTurn(ctx, task.ID, actor.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(turn.PromptPath, []byte(leadReplyRecapPrompt(turn.ID, "Continue work")), 0600); err != nil {
				t.Fatal(err)
			}
			cfg := detachedConfig(db, task, repo, root, nil)
			log, err := runlog.ResumeActorLog(cfg.LogRoot, task, actor, &turn)
			if err != nil {
				t.Fatal(err)
			}
			oldTrace := runlog.Entry{Type: "thinking", Action: "early_replay", TokensIn: 3, SourceSeq: 2}
			if err := log.TracePrivate(ctx, db, oldTrace); err != nil {
				t.Fatal(err)
			}
			var want []string
			switch state {
			case "claimed":
				// A durable claim can survive a rolled-back publication.
				if err := os.WriteFile(turn.LogPath+".reply-recap", nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "published":
				if err := log.RecordReplyRecap(ctx, db, "Check configuration"); err != nil {
					t.Fatal(err)
				}
				want = append(want, "reply_recap")
			case "ordinary progress":
				// A previous daemon already reported ordinary progress.
				if err := log.Trace(ctx, db, runlog.Entry{Type: "thinking", Action: "older_progress"}); err != nil {
					t.Fatal(err)
				}
				want = append(want, "older_progress")
			}
			if err := log.Close(); err != nil {
				t.Fatal(err)
			}

			session := newMockDetached()
			cfg.Detached = &DetachedSessions{Attach: func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
				return session, nil
			}}
			cfg.Adopted = map[string]shim.Meta{actor.ID: {TaskID: task.ID, ActorID: actor.ID, Role: "lead"}}
			ready := make(chan error, 1)
			cfg.Ready = func(err error) { ready <- err }
			controller := NewTaskController(cfg)
			exit := make(chan controllerExit, 1)
			go func() {
				outcome, err := controller.Run(ctx)
				exit <- controllerExit{outcome, err}
			}()
			if err := nextValue(t, ctx, ready); err != nil {
				t.Fatal(err)
			}

			session.events <- SessionEvent{Kind: SessionActivity, SourceSeq: 2, Trace: oldTrace}
			session.events <- SessionEvent{Kind: SessionActivity, SourceSeq: 3,
				Trace: runlog.Entry{Type: "thinking", Action: "after_attach", TokensIn: 5}}
			waitForReplyTrace(t, ctx, db, turn, 5)
			if state != "pending" {
				want = append(want, "after_attach")
			}
			if got := replyProgressActions(t, ctx, db, turn.ID); !slices.Equal(got, want) {
				t.Fatalf("progress before adopted recap: got %v, want %v", got, want)
			}
			err = controller.ReportReplyRecap(ctx, turn.ID, "Check configuration")
			switch state {
			case "pending":
				if err != nil {
					t.Fatal(err)
				}
				want = append(want, "reply_recap")
			case "published":
				if err != nil {
					t.Fatalf("duplicate published recap: %v", err)
				}
			default:
				if err == nil {
					t.Fatal("adopted turn accepted a late recap")
				}
			}
			if err := controller.SubmitLeadDecision(ctx, turn.ID, doneVerdict()); err != nil {
				t.Fatal(err)
			}
			session.events <- SessionEvent{Kind: SessionTurnFinished, Text: "已完成"}
			if got := nextValue(t, ctx, exit); got.err != nil || got.outcome.LeadTurnID != turn.ID {
				t.Fatalf("adopted turn completion: %+v", got)
			}
			if got := replyProgressActions(t, ctx, db, turn.ID); !slices.Equal(got, want) {
				t.Fatalf("adopted progress: got %v, want %v", got, want)
			}
		})
	}
}

func waitForReplyTrace(t *testing.T, ctx context.Context, db *store.Store, turn store.ActorTurn, tokens int) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		stored, err := db.ActiveActorTurn(ctx, turn.TaskID, turn.ActorID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.TokensIn >= tokens {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("trace was not consumed: %v", ctx.Err())
		}
	}
}

func replyProgressActions(t *testing.T, ctx context.Context, db *store.Store, turnID int64) []string {
	t.Helper()
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, event := range events {
		if event.Type == "run.progress" && event.RunID != nil && *event.RunID == turnID {
			var progress struct{ Action string }
			if err := json.Unmarshal(event.Payload, &progress); err != nil {
				t.Fatal(err)
			}
			actions = append(actions, progress.Action)
		}
	}
	return actions
}
