package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/api"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestRetainedWorkerReplyRollsBackOnSQLite1811(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	if err := db.SetAttention(ctx, task.ID, store.Running, store.NeedsInput, KindNeedsInput, "Continue?"); err != nil {
		t.Fatal(err)
	}
	before, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	old, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		worker := store.Actor{ID: task.ID + ":worker:fixture", TaskID: task.ID, Role: "worker"}
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		if err := tx.StartActorTurn(&store.ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}, nil); err != nil {
			return err
		}
		_, err := tx.Exec(`CREATE TRIGGER reject_retained_reply BEFORE UPDATE ON tasks
			WHEN OLD.state='needs_input' AND NEW.state='running'
			BEGIN SELECT RAISE(ABORT, 'fixture reply rejected'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, cursor, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Change(ctx, func(tx *store.Tx) error {
		_, err := Apply(ctx, tx, task.ID, "reply", ChannelControlAPI, []byte(`{"text":"Continue"}`))
		return err
	})
	if diagnostic, ok := store.StorageDiagnostic(err); !ok || diagnostic != "SQLite error (code 1811)" {
		t.Fatalf("expected SQLite trigger failure, got %v", err)
	}
	after, err := db.Task(ctx, task.ID)
	if err != nil || after.State != before.State || after.Revision != before.Revision ||
		after.ExecutionGeneration != before.ExecutionGeneration || after.ReplyText != before.ReplyText {
		t.Fatalf("failed reply changed task: %+v (%v)", after, err)
	}
	open, err := db.OpenAttention(ctx, task.ID)
	if err != nil || open.ID != old.ID || open.Revision != old.Revision {
		t.Fatalf("failed reply changed blocker: %+v (%v)", open, err)
	}
	mail, err := db.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(mail) != 0 {
		t.Fatalf("failed reply published mailbox input: %+v (%v)", mail, err)
	}
	events, afterCursor, _, err := db.Events(ctx, cursor)
	if err != nil || len(events) != 0 || afterCursor != cursor {
		t.Fatalf("failed reply published events: %+v (%v)", events, err)
	}
}

func TestControlAPIReplacesBlockerAndRendersReconcileNotice(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	if err := db.SetAttention(ctx, task.ID, store.Running, store.NeedsInput, KindNeedsInput, "Which option?"); err != nil {
		t.Fatal(err)
	}
	old, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := Apply(ctx, tx, task.ID, "reply", ChannelControlAPI, []byte(`{"text":"Please continue"}`))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{task.Repo})
	if err != nil || !ok {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	retained, err := db.OpenAttention(ctx, task.ID)
	if err != nil || retained.ID != old.ID || retained.Revision != old.Revision {
		t.Fatalf("plain reply changed blocker: %+v (%v)", retained, err)
	}
	channel := ControlAPI{Store: db, ProduceReconcileEvidence: ReconcileCauseEvidence(context.DeadlineExceeded)}
	note := store.Attention{Kind: KindReconcileRequired, Prompt: "base fetch: context deadline exceeded"}
	stale := task
	task, err = db.UpdateTask(ctx, task.ID, store.Running, func(current *store.Task) error {
		current.Steering = append(current.Steering, "keep current revision")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := channel.Notify(ctx, note, stale); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale same-state pause was accepted: %v", err)
	}
	if err := channel.Notify(ctx, note, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
	if _, err := poller.PollResponses(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := poller.PollResponses(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.posts != 1 || len(fake.comments) != 1 {
		t.Fatalf("expected one notification, got %d", fake.posts)
	}
	body := fake.comments[0].Body
	if !strings.Contains(body, "Development") || !strings.Contains(body, "deadline exceeded") ||
		!strings.Contains(body, "/resume") || strings.Contains(body, "/retry-merge") {
		t.Fatalf("wrong development pause notice: %s", body)
	}
	active, err := db.OpenAttention(ctx, task.ID)
	if err != nil || active.ID == old.ID || active.Kind != KindReconcileRequired {
		t.Fatalf("wrong active blocker: %+v (%v)", active, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		body := fmt.Sprintf(`{"text":"/resume","attention_id":%d,"revision":%d}`, active.ID, active.Revision)
		_, err := Apply(ctx, tx, task.ID, "resume", ChannelControlAPI, []byte(body))
		return err
	}); err != nil {
		t.Fatalf("advertised resume was rejected: %v", err)
	}
}

func TestControlAPIReplySourceIsEventOnly(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.NewAttention(task, KindNeedsInput, "Continue?")
	}); err != nil {
		t.Fatal(err)
	}
	_, cursor, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	handler := api.New(api.Options{Store: db, Token: "fixture-token",
		ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, body []byte) (store.Task, error) {
			return Apply(ctx, tx, id, action, ChannelControlAPI, body)
		},
	})
	taskPath := "/api/v1/tasks/" + task.ID
	for _, tc := range []struct {
		method, path, body, token string
		status                    int
	}{
		{http.MethodPost, taskPath + "/reply", `{"text":"continue","reply_source":"feishu"}`, "", http.StatusUnauthorized},
		{http.MethodPost, taskPath + "/reply", `{"text":"continue","reply_source":"feishu"}`, "fixture-token", http.StatusOK},
		{http.MethodPost, taskPath + "/reply", `{"text":"continue","reply_source":"feishu"}`, "fixture-token", http.StatusOK},
		{http.MethodGet, taskPath, "", "fixture-token", http.StatusOK},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		req.Header.Set("Idempotency-Key", "fixture-reply")
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != tc.status || strings.Contains(resp.Body.String(), "human_reply") {
			t.Fatalf("%s %s returned %d: %s", tc.method, tc.path, resp.Code, resp.Body)
		}
	}
	events, _, _, err := db.Events(ctx, cursor)
	if err != nil || len(events) != 1 || events[0].Type != "task.updated" || !strings.Contains(string(events[0].Payload), `"human_reply":{"source":"feishu","summary":"continue"}`) {
		t.Fatalf("expected one accepted-reply update, events = %v, err = %v", events, err)
	}
}

func TestReplyTaskUpdatedMetadata(t *testing.T) {
	const secret = "privateOpaqueCredential"
	longReply := " 先用蓝色\r\n\tBearer " + secret + " \x00再核验\u2028" + strings.Repeat("边", 130)
	for _, tc := range []struct {
		name, state, channel, marker, reply, source, summary string
		retain                                               bool
	}{
		{"web console", store.NeedsInput, ChannelControlAPI, "", "继续验证", "web_console", "继续验证", false},
		{"github ignores override", store.NeedsInput, ChannelGitHubComment, "feishu", "继续验证", "github_comment", "继续验证", false},
		{"feishu retained slot", store.NeedsInput, ChannelControlAPI, "feishu", longReply, "feishu", "", true},
		{"unknown marker", store.NeedsInput, ChannelControlAPI, "future", "继续验证", "web_console", "继续验证", false},
		{"rework", store.ReadyToMerge, ChannelControlAPI, "feishu", "缩小范围\nBearer " + secret, "feishu", "缩小范围 Bearer [REDACTED]", false},
		{"private field before clipping", store.NeedsInput, ChannelControlAPI, "", "沿用原配置 \"privateKey\":\"" + secret + strings.Repeat("密", 145) + "\", 再核验", "web_console", "沿用原配置 \"privateKey\":\"[REDACTED]\", 再核验", false},
		{"private PEM before folding", store.NeedsInput, ChannelGitHubComment, "", "保留\r\n-----BEGIN EC PRIVATE KEY-----\r\n" + secret + "\r\n-----END EC PRIVATE KEY-----\r\n再核验", "github_comment", "保留 [REDACTED] 再核验", false},
		{"private field with controls", store.NeedsInput, ChannelControlAPI, "", "保留 private_\x00\u202eKey\u0085=" + secret + " 再核验", "web_console", "保留 private_ Key =[REDACTED] 再核验", false},
		{"empty display", store.NeedsInput, ChannelControlAPI, "", "\x00\x1b", "web_console", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, task := fixture(t, tc.state)
			if err := db.Change(ctx, func(tx *store.Tx) error {
				if tc.retain {
					actor := store.Actor{ID: "running-worker", TaskID: task.ID, Role: "worker", Label: "worker", Backend: "pi", State: store.ActorIdle}
					if err := tx.CreateActor(&actor); err != nil {
						return err
					}
					turn := store.ActorTurn{ActorID: actor.ID, TaskID: task.ID, TriggerKind: "initial"}
					if err := tx.StartActorTurn(&turn, nil); err != nil {
						return err
					}
				}
				if tc.state == store.ReadyToMerge {
					task.Steering = []string{"keep existing tests"}
					if err := tx.SaveTask(&task); err != nil {
						return err
					}
				}
				return tx.NewAttention(task, tc.state, "如何继续？")
			}); err != nil {
				t.Fatal(err)
			}
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]string{"reply": tc.reply, "reply_source": tc.marker})
			if err != nil {
				t.Fatal(err)
			}
			var updated store.Task
			if err := db.Change(ctx, func(tx *store.Tx) error {
				var err error
				updated, err = Apply(ctx, tx, task.ID, "reply", tc.channel, body)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			events, _, _, err := db.Events(ctx, cursor)
			if err != nil || len(events) != 1 || events[0].Type != "task.updated" {
				t.Fatalf("reply events = %v, err = %v", events, err)
			}
			attention, err := db.OpenAttention(ctx, task.ID)
			if err != nil || attention.Status != "open" || attention.Response != "" {
				t.Fatalf("dialogue changed its attention: %+v (%v)", attention, err)
			}
			var event struct {
				store.Task
				HumanReply *struct {
					Source  string `json:"source"`
					Summary string `json:"summary"`
				} `json:"human_reply"`
			}
			if err := json.Unmarshal(events[0].Payload, &event); err != nil {
				t.Fatal(err)
			}
			wantState := store.Queued
			if tc.retain {
				wantState = store.Running
			}
			if event.State != wantState || event.ID != task.ID || event.Revision != updated.Revision ||
				event.HumanReply == nil || event.HumanReply.Source != tc.source {
				t.Fatalf("unexpected task event: %s", events[0].Payload)
			}
			summary := event.HumanReply.Summary
			if tc.retain {
				if utf8.RuneCountInString(summary) != 120 || !strings.HasSuffix(summary, "…") ||
					!strings.HasPrefix(summary, "先用蓝色 Bearer [REDACTED] 再核验 ") {
					t.Fatalf("summary was not redacted, folded and clipped: %q", summary)
				}
			} else if summary != tc.summary {
				t.Fatalf("summary = %q, want %q", summary, tc.summary)
			}
			if strings.ContainsFunc(summary, func(r rune) bool {
				return unicode.IsControl(r) || (unicode.IsSpace(r) && r != ' ')
			}) || strings.Contains(string(events[0].Payload), secret) {
				t.Fatalf("unsafe task.updated event: %s", events[0].Payload)
			}
			got, err := db.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range []store.Task{updated, got} {
				data, err := json.Marshal(task)
				if err != nil || strings.Contains(string(data), "human_reply") {
					t.Fatalf("normal task representation = %s, err = %v", data, err)
				}
			}
			if tc.state == store.ReadyToMerge {
				if !slices.Equal(got.Steering, []string{"keep existing tests", tc.reply}) ||
					!slices.Equal(event.Steering, []string{"keep existing tests"}) {
					t.Fatal("rework must remain steering internally and omit only the reply text in the reply event")
				}
				if _, claimed, err := db.Claim(ctx, 1, []string{task.Repo}); err != nil || !claimed {
					t.Fatalf("claim rework: claimed = %v, err = %v", claimed, err)
				}
				events, _, _, err := db.Events(ctx, events[0].ID)
				if err != nil || len(events) != 1 || events[0].Type != "task.updated" ||
					strings.Contains(string(events[0].Payload), secret) || strings.Contains(string(events[0].Payload), "human_reply") {
					t.Fatalf("unexpected follow-up events = %v, err = %v", events, err)
				}
			}
		})
	}
}

func TestInvalidReplyAndOtherActionsOmitReplyMetadata(t *testing.T) {
	for _, tc := range []struct{ action, state, effect string }{
		{"cancel", store.NeedsInput, ""},
		{"steer", store.Running, ""},
		{"approve_merge", store.ReadyToMerge, ""},
		{"resume", store.Reconcile, "push:abc123"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			ctx, db, task := fixture(t, tc.state)
			if err := db.Change(ctx, func(tx *store.Tx) error {
				task.ReviewedSHA, task.PendingEffect = "approved-head", tc.effect
				if task.State == store.Reconcile {
					task.ResumeState = store.Running
				}
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				switch task.State {
				case store.Running:
					return nil
				case store.Reconcile:
					return tx.NewReconcileAttention(task, "Continue?", nil)
				default:
					return tx.NewAttention(task, task.State, "Continue?")
				}
			}); err != nil {
				t.Fatal(err)
			}
			_, cursor, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Change(ctx, func(tx *store.Tx) error {
				_, err := Apply(ctx, tx, task.ID, "reply", ChannelControlAPI, []byte(`{"text":" \n\t","reply_source":"feishu"}`))
				return err
			})
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("blank reply error = %v", err)
			}
			if events, _, _, err := db.Events(ctx, cursor); err != nil || len(events) != 0 {
				t.Fatalf("blank reply produced events = %v, err = %v", events, err)
			}
			body := `{"reply_source":"feishu"}`
			if tc.action == "steer" {
				body = `{"text":"prefer fewer edits","reply_source":"feishu"}`
			}
			if err := db.Change(ctx, func(tx *store.Tx) error {
				_, err := Apply(ctx, tx, task.ID, tc.action, ChannelControlAPI, []byte(body))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			events, _, _, err := db.Events(ctx, cursor)
			if err != nil || len(events) == 0 || events[len(events)-1].Type != "task.updated" ||
				strings.Contains(string(events[len(events)-1].Payload), "human_reply") {
				t.Fatalf("non-reply action events = %v, err = %v", events, err)
			}
		})
	}
}

func TestActiveReviewRepliesReachStableLeadInOrder(t *testing.T) {
	ctx, db, task := fixture(t, store.Reviewing)
	for _, input := range []struct{ action, text string }{
		{"reply", "How is review going?"},
		{"steer", "Apply the confirmed scope to tests."},
	} {
		body, err := json.Marshal(map[string]string{"text": input.text})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			got, err := Apply(ctx, tx, task.ID, input.action, ChannelControlAPI, body)
			if err == nil && got.State != store.Reviewing {
				t.Fatalf("an active review must settle safely before routing to Lead: %+v", got)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	leadID := store.LeadActorID(task.ID)
	messages, err := db.PendingActorMessages(ctx, task.ID, leadID)
	if err != nil || len(messages) != 2 {
		t.Fatalf("pending Lead mailbox: %+v (%v)", messages, err)
	}
	for n, want := range []string{"How is review going?", "Apply the confirmed scope to tests."} {
		var payload store.LeadReply
		message := messages[n]
		if err := json.Unmarshal(message.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if message.Kind != store.MailboxHumanReply || payload.Phase != store.Reviewing ||
			payload.Message != want || payload.AttentionID != nil {
			t.Fatalf("unexpected Lead message %d: %+v %+v", n, message, payload)
		}
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		routed, err := tx.RoutePendingLeadReply(&current)
		if err == nil && (!routed || current.State != store.Running || current.ResumeState != store.Reviewing) {
			t.Fatalf("reply did not route to Lead after the review boundary: %+v", current)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProtectedApprovalReplacesRetainedQuestion(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	if err := db.SetAttention(ctx, task.ID, store.Running, store.NeedsInput, KindNeedsInput, "Old question"); err != nil {
		t.Fatal(err)
	}
	old, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := Apply(ctx, tx, task.ID, "reply", ChannelControlAPI, []byte(`{"text":"Proceed"}`))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{task.Repo})
	if err != nil || !ok {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		task.State, task.ReviewedSHA = store.ReadyToMerge, "reviewed-head"
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		return tx.NewProtectedPathsAttention(task, "Approve the protected path", []string{"AGENTS.md"})
	}); err != nil {
		t.Fatal(err)
	}
	approval, err := db.OpenAttention(ctx, task.ID)
	if err != nil || approval.ID == old.ID || approval.Revision != task.Revision ||
		approval.Kind != KindReadyToMerge || !slices.Equal(approval.ProtectedPaths(), []string{"AGENTS.md"}) {
		t.Fatalf("wrong approval blocker: %+v (%v)", approval, err)
	}
	approve := func(att store.Attention) error {
		return db.Change(ctx, func(tx *store.Tx) error {
			body := fmt.Sprintf(`{"attention_id":%d,"revision":%d}`, att.ID, att.Revision)
			_, err := Apply(ctx, tx, task.ID, "approve_merge", ChannelControlAPI, []byte(body))
			return err
		})
	}
	if err := approve(old); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("old question authorized merge: %v", err)
	}
	if err := approve(approval); err != nil {
		t.Fatalf("live approval failed: %v", err)
	}
}
