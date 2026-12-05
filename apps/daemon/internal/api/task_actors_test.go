package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestTaskActorsResponseAndPrivacy(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	lead := store.Actor{
		ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Label: "Lead for /srv/private/lead",
		Backend: "pi", Model: "provider/model", WorktreePath: "/srv/private/lead-worktree", BaseSHA: "base-sha",
		SessionID: "private-session-id", SessionDir: "/var/private/session",
		TargetFiles:  []string{"cmd/main.go", "README.md", "/home/private/target"},
		ChangedFiles: []string{"internal/api/api.go", "C:\\private\\changed", "../outside"},
		LastAction:   "review", LastSummary: "Checked cmd/main.go at /tmp/internal/review; " +
			"Authorization: Bearer hidden-auth password=hidden-password https://user:hidden-url@example.com/path?token=hidden-query " +
			"ghp_hidden_github_token OPENAI_API_KEY=hidden-env C:\\internal\\review private-session-id test-token",
	}
	worker := store.Actor{ID: "worker-a", TaskID: task.ID, Role: "worker", WorktreePath: "tasks/worker-a"}
	var delivered, pending store.ActorMessage
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE task_actors SET pid=?,process_start_time=? WHERE id=?",
			654321, "private-process-start", lead.ID); err != nil {
			return err
		}
		var err error
		delivered, err = tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: lead.ID, FromActorID: worker.ID, Kind: "worker_finished", Interrupt: true,
			Payload: json.RawMessage(`{"input":"private-message","path":"/var/private/message"}`),
		})
		if err != nil {
			return err
		}
		if err := tx.MarkActorMessagesDelivered(task.ID, lead.ID, []int64{delivered.ID}); err != nil {
			return err
		}
		pending, err = tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: lead.ID, Kind: "human_reply", Payload: json.RawMessage(`{"text":"another-private-message"}`),
		})
		if err != nil {
			return err
		}
		worker.State = store.ActorClosed
		return tx.SaveActor(&worker)
	}); err != nil {
		t.Fatal(err)
	}

	h := New(Options{Store: db, Token: "test-token"})
	path := "/api/v1/tasks/" + task.ID + "/actors"
	rec := nodeRequest(h, http.MethodGet, path, "", nil)
	requireCode(t, rec, http.StatusOK)
	raw := rec.Body.Bytes()
	var response taskActorsResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	if response.TaskID != task.ID || len(response.Actors) != 2 || len(response.Mailbox) != 2 {
		t.Fatalf("unexpected response: %s", raw)
	}
	a := response.Actors[0]
	if a.ID != lead.ID || a.Role != "lead" || a.State != store.ActorIdle || a.Backend != "pi" ||
		a.Model != "provider/model" || a.BaseSHA != lead.BaseSHA || a.WorktreePath != "lead-worktree" ||
		a.LastAction != "review" || !strings.HasPrefix(a.Label, "Lead for ") ||
		!strings.HasPrefix(a.LastSummary, "Checked cmd/main.go ") ||
		!a.CreatedAt.Equal(lead.CreatedAt) || !a.UpdatedAt.Equal(lead.UpdatedAt) || !a.ClosedAt.IsZero() {
		t.Fatalf("lead actor = %+v", a)
	}
	if !reflect.DeepEqual(a.TargetFiles, []string{"cmd/main.go", "README.md"}) ||
		!reflect.DeepEqual(a.ChangedFiles, []string{"internal/api/api.go"}) {
		t.Fatalf("repository files = %v, %v", a.TargetFiles, a.ChangedFiles)
	}
	b := response.Actors[1]
	if b.ID != worker.ID || b.State != store.ActorClosed || !b.ClosedAt.Equal(worker.ClosedAt) ||
		b.WorktreePath != "tasks/worker-a" || b.TargetFiles == nil || b.ChangedFiles == nil {
		t.Fatalf("worker actor = %+v", b)
	}
	m := response.Mailbox[0]
	if m.ID != delivered.ID || m.TaskID != task.ID || m.ToActorID != lead.ID || m.FromActorID != worker.ID ||
		m.Kind != "worker_finished" || !m.Interrupt || m.Status != "delivered" ||
		!m.CreatedAt.Equal(delivered.CreatedAt) || m.DeliveredAt.Before(m.CreatedAt) {
		t.Fatalf("delivered message = %+v", m)
	}
	m = response.Mailbox[1]
	if m.ID != pending.ID || m.FromActorID != "" || m.Interrupt || m.Status != "pending" || !m.DeliveredAt.IsZero() {
		t.Fatalf("pending message = %+v", m)
	}
	for _, private := range []string{"/srv/private", "/var/private", "/tmp/internal", "/home/private", "C:\\\\private",
		"../outside", "private-session-id", "private-process-start", "654321", "private-message", "hidden-auth",
		"hidden-password", "hidden-url", "hidden-query", "hidden_github_token", "hidden-env", "C:\\\\internal", "test-token"} {
		if strings.Contains(string(raw), private) {
			t.Errorf("response contains private value %q", private)
		}
	}

	envelope := requireJSONKeys(t, raw, "task_id actors mailbox")
	for _, group := range []struct{ field, keys string }{
		{"actors", "id role label backend model state worktree_path base_sha target_files changed_files last_action last_summary created_at updated_at closed_at"},
		{"mailbox", "id task_id to_actor_id from_actor_id kind interrupt status created_at delivered_at"},
	} {
		var items []json.RawMessage
		if err := json.Unmarshal(envelope[group.field], &items); err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			requireJSONKeys(t, item, group.keys)
		}
	}

	rec = nodeRequest(h, http.MethodGet, path+"?mailbox_limit=1", "", nil)
	requireCode(t, rec, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Actors) != 2 || len(response.Mailbox) != 1 || response.Mailbox[0].ID != pending.ID {
		t.Fatalf("limited response = %s", rec.Body)
	}
}

func TestTaskActorsAuthorization(t *testing.T) {
	h := New(Options{Token: "test-token"})
	for _, auth := range []string{"", "Bearer invalid"} {
		rec := request(h, http.MethodGet, "/api/v1/tasks/task-id/actors", "", map[string]string{"Authorization": auth})
		requireAPIError(t, rec, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
		if challenge := rec.Header().Get("WWW-Authenticate"); challenge != "Bearer" {
			t.Errorf("WWW-Authenticate = %q", challenge)
		}
	}
}

func TestTaskActorsQuotedCredentials(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead"}
	if err := db.Change(t.Context(), func(tx *store.Tx) error { return tx.CreateActor(&lead) }); err != nil {
		t.Fatal(err)
	}
	h := New(Options{Store: db, Token: "test-token"})
	path := "/api/v1/tasks/" + task.ID + "/actors"
	for _, tc := range []struct{ name, summary, want string }{
		{"json key", `Tool output: {"password":"synthetic json-tail", "status":"done"}`,
			`Tool output: {[REDACTED], "status":"done"}`},
		{"json cookie key", `Tool output: {"Cookie":"color=synthetic; view=synthetic", "status":"done"}`,
			`Tool output: {[REDACTED], "status":"done"}`},
		{"escaped double quote", `before OPENAI_API_KEY="synthetic \"double-tail"; after`,
			`before [REDACTED]; after`},
		{"escaped single quote", `before --password 'synthetic \'single-tail'; after`,
			`before [REDACTED]; after`},
		{"cli equals and escaped backslash", `before --api-key="synthetic cli-tail\\"; after`,
			`before [REDACTED]; after`},
		{"authorization scheme and URL", `before Authorization: Bearer "https://example.test/\" auth-tail"; after`,
			`before [REDACTED]; after`},
		{"adjacent credentials", `before cookie='synthetic cookie-tail',Bearer "synthetic bearer-tail"; after`,
			`before [REDACTED],[REDACTED]; after`},
		{"unfinished double quote", "before password=\"synthetic\ndouble-tail\\", `before [REDACTED]`},
		{"unfinished single quote", `before token='synthetic \'unfinished-tail`, `before [REDACTED]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lead.LastSummary = tc.summary
			if err := db.Change(t.Context(), func(tx *store.Tx) error { return tx.SaveActor(&lead) }); err != nil {
				t.Fatal(err)
			}
			rec := nodeRequest(h, http.MethodGet, path, "", nil)
			requireCode(t, rec, http.StatusOK)
			var response taskActorsResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if len(response.Actors) != 1 {
				t.Fatalf("actor count = %d, want 1", len(response.Actors))
			}
			if got := response.Actors[0].LastSummary; got != tc.want {
				t.Errorf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTaskActorsCookieHeaders(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	lead := store.Actor{
		ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead",
		Label: `Cookie: alpha="synthetic-label-first"; beta=synthetic-label-last`,
		LastSummary: "Request details\n" +
			"Sent cOoKiE: color=synthetic-first; region=synthetic-second; view=synthetic-third\n" +
			"Request completed\r\n" +
			"sEt-CoOkIe: theme=synthetic-response; Path=/\r\n" +
			"\t; zone=synthetic-folded\r\n" +
			" ; locale=synthetic-folded-again\r\n" +
			"Response completed\n" +
			`Set-Cookie: "layout=synthetic-quoted"; Secure; density=synthetic-after-quote` + "\n" +
			"Cookie: \"layout=synthetic-folded-quote\" \r\n\t; density=synthetic-after-fold\r\n" +
			`Received Cookie: "layout=synthetic-whole; density=synthetic-whole-tail"; done`,
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error { return tx.CreateActor(&lead) }); err != nil {
		t.Fatal(err)
	}

	h := New(Options{Store: db, Token: "test-token"})
	rec := nodeRequest(h, http.MethodGet, "/api/v1/tasks/"+task.ID+"/actors", "", nil)
	requireCode(t, rec, http.StatusOK)
	if strings.Contains(rec.Body.String(), "synthetic-") {
		t.Error("actor response contains a synthetic cookie value")
	}
	var response taskActorsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Actors) != 1 {
		t.Fatalf("actor count = %d, want 1", len(response.Actors))
	}
	actor := response.Actors[0]
	if want := "[REDACTED]"; actor.Label != want {
		t.Errorf("label = %q, want %q", actor.Label, want)
	}
	want := "Request details\nSent [REDACTED]\nRequest completed\r\n[REDACTED]\r\n" +
		"Response completed\n[REDACTED]\n[REDACTED]\r\nReceived [REDACTED]; done"
	if actor.LastSummary != want {
		t.Errorf("summary = %q, want %q", actor.LastSummary, want)
	}
}

func TestTaskActorsMissingAndEmptyTask(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	h := New(Options{Store: db, Token: "test-token"})

	rec := nodeRequest(h, http.MethodGet, "/api/v1/tasks/missing/actors", "", nil)
	requireAPIError(t, rec, http.StatusNotFound, "not_found", "resource not found")

	rec = nodeRequest(h, http.MethodGet, "/api/v1/tasks/"+task.ID+"/actors", "", nil)
	requireCode(t, rec, http.StatusOK)
	envelope := requireJSONKeys(t, rec.Body.Bytes(), "task_id actors mailbox")
	if string(envelope["actors"]) != "[]" || string(envelope["mailbox"]) != "[]" {
		t.Fatalf("response did not include empty arrays: %s", rec.Body)
	}
}

func TestTaskActorsMailboxLimit(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead"}
	var first, last int64
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		for i := range 201 {
			m, err := tx.EnqueueActorMessage(store.ActorMessage{
				TaskID: task.ID, ToActorID: lead.ID, Kind: "human_reply", Payload: json.RawMessage(`{}`),
			})
			if err != nil {
				return err
			}
			if i == 0 {
				first = m.ID
			}
			last = m.ID
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := New(Options{Store: db, Token: "test-token"})
	path := "/api/v1/tasks/" + task.ID + "/actors"
	for _, tc := range []struct {
		query string
		count int
		first int64
	}{
		{"", 200, first + 1},
		{"?mailbox_limit=1", 1, last},
		{"?mailbox_limit=1000", 201, first},
	} {
		rec := nodeRequest(h, http.MethodGet, path+tc.query, "", nil)
		requireCode(t, rec, http.StatusOK)
		var response taskActorsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		mailbox := response.Mailbox
		if len(mailbox) != tc.count || mailbox[0].ID != tc.first || mailbox[len(mailbox)-1].ID != last {
			t.Errorf("query %q returned an unexpected mailbox window of %d messages", tc.query, len(mailbox))
		}
	}
	for _, query := range []string{
		"mailbox_limit", "mailbox_limit=", "mailbox_limit=bad", "mailbox_limit=%ZZ", "mailbox_limit=2.0",
		"mailbox_limit=1001", "mailbox_limit=0", "mailbox_limit=-1", "mailbox_limit=999999999999999999999",
		"mailbox_limit=1&mailbox_limit=2",
	} {
		t.Run(query, func(t *testing.T) {
			rec := nodeRequest(h, http.MethodGet, path+"?"+query, "", nil)
			requireAPIError(t, rec, http.StatusBadRequest, "invalid_request", "invalid request")
		})
	}
}

func TestTaskActorsSQLiteFailuresAreGeneric(t *testing.T) {
	for _, table := range []string{"tasks", "task_actors", "actor_mailbox"} {
		t.Run(table, func(t *testing.T) {
			db := openStore(t, 100)
			task := insertTask(t, db)
			if err := db.Change(t.Context(), func(tx *store.Tx) error {
				_, err := tx.Exec("ALTER TABLE " + table + " RENAME TO unavailable_" + table)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			h := New(Options{Store: db, Token: "test-token"})
			rec := nodeRequest(h, http.MethodGet, "/api/v1/tasks/"+task.ID+"/actors", "", nil)
			requireAPIError(t, rec, http.StatusInternalServerError, "internal_error", "internal error")
		})
	}
}

func requireJSONKeys(t *testing.T, raw []byte, keys string) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	expected := strings.Fields(keys)
	if len(fields) != len(expected) {
		t.Fatalf("expected keys %v in %s", expected, raw)
	}
	for _, key := range expected {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing key %q in %s", key, raw)
		}
	}
	return fields
}

func TestTaskDetailShowsResolvedActorAndReviewerModels(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	ctx := t.Context()
	lead := store.Actor{
		ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead",
		Backend: "codex", Model: "default", SessionID: "lead-session",
	}
	turn := store.ActorTurn{TaskID: task.ID, ActorID: lead.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		_, err := tx.ResolveActorModel(turn, "gpt-fixture")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	reviewer, err := db.StartRun(ctx, store.Run{
		TaskID: task.ID, Role: "reviewer", Backend: "pi", SessionID: "review-session",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ResolveRunModel(ctx, reviewer, "review-fixture"); err != nil {
		t.Fatal(err)
	}
	h := New(Options{Store: db, Token: "test-token"})
	check := func(leadStatus, reviewStatus string) {
		t.Helper()
		rec := nodeRequest(h, http.MethodGet, "/api/v1/tasks/"+task.ID, "", nil)
		requireCode(t, rec, http.StatusOK)
		var detail struct {
			Runs []store.Run
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if len(detail.Runs) != 2 {
			t.Fatalf("run history = %+v", detail.Runs)
		}
		for _, run := range detail.Runs {
			switch run.ID {
			case turn.ID:
				if run.ActorID != lead.ID || run.Model != "gpt-fixture" || run.Status != leadStatus {
					t.Fatalf("lead history = %+v", run)
				}
			case reviewer.ID:
				if run.Role != "reviewer" || run.Model != "review-fixture" || run.Status != reviewStatus {
					t.Fatalf("reviewer history = %+v", run)
				}
			default:
				t.Fatalf("unexpected run %+v", run)
			}
		}
	}
	check("running", "starting")
	lead.State, turn.Status = store.ActorIdle, store.TurnDone
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.FinishActorTurn(&turn, lead) }); err != nil {
		t.Fatal(err)
	}
	reviewer.Status = "done"
	if err := db.FinishRun(ctx, reviewer); err != nil {
		t.Fatal(err)
	}
	check("done", "done")
}
