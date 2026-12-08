package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type taskBranchFields struct {
	declared    string
	diagnostic  string
	effective   string
	repoDefault string
}

func TestTaskBaseBranchAPI(t *testing.T) {
	db := openStore(t, 20)
	ctx := t.Context()
	const repo = "example/project"
	const override = "release/2.x"
	const malformed = "Base Branch metadata is blank"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{Repo: repo, IssueKey: repo + "#1", IssueNumber: 1, State: store.Queued, CreatedAt: now, BaseBranch: override},
		{Repo: repo, IssueKey: repo + "#2", IssueNumber: 2, State: store.Queued, CreatedAt: now},
		{Repo: repo, IssueKey: repo + "#3", IssueNumber: 3, State: store.Queued, CreatedAt: now, BaseBranchError: malformed},
	}, nil); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Parse([]byte(`{"node_id":"api-branches-test","state_dir":"state","repos":[{"repo":"example/project","base_branch":"dev"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	repos := service.Repos{Config: cfg, Store: db}
	handler := New(Options{Store: db, Token: "test-token",
		Repo: func(ctx context.Context, name string) (config.Repo, string, error) {
			return repos.Get(ctx, name)
		},
	})
	headers := map[string]string{"Authorization": authHeader}
	var ids [3]string
	checkSnapshot := func(handler http.Handler, want [3]taskBranchFields) {
		t.Helper()
		var list struct {
			Tasks []json.RawMessage `json:"tasks"`
		}
		rec := request(handler, http.MethodGet, "/api/v1/tasks?repo="+repo, "", headers)
		requireCode(t, rec, http.StatusOK)
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Tasks) != len(want) {
			t.Fatalf("task list = %s, error = %v", rec.Body, err)
		}
		for _, raw := range list.Tasks {
			var task store.Task
			if err := json.Unmarshal(raw, &task); err != nil || task.IssueNumber < 1 || task.IssueNumber > len(want) {
				t.Fatalf("task = %s, error = %v", raw, err)
			}
			i := task.IssueNumber - 1
			ids[i] = task.ID
			requireTaskBranchFields(t, raw, want[i])
			detail := request(handler, http.MethodGet, "/api/v1/tasks/"+task.ID, "", headers)
			requireCode(t, detail, http.StatusOK)
			requireTaskBranchFields(t, detail.Body.Bytes(), want[i])
		}
	}
	before := [3]taskBranchFields{{declared: override, repoDefault: "dev"}, {repoDefault: "dev"}, {diagnostic: malformed, repoDefault: "dev"}}
	checkSnapshot(handler, before)

	// Replay events from before the branch fields existed and after a partial
	// rollout. Even when the task is now bound, the stored payload is replayed.
	legacy := json.RawMessage(fmt.Sprintf(`{"id":%q,"state":"queued","human_reply":{"source":"feishu"}}`, ids[0]))
	partial := json.RawMessage(fmt.Sprintf(`{"id":%q,"base_branch":%q,"state":"queued"}`, ids[0], override))
	for _, raw := range []json.RawMessage{legacy, partial} {
		if err := db.AppendEvent(ctx, "task.updated", ids[0], raw); err != nil {
			t.Fatal(err)
		}
	}
	for i, target := range []string{override, "dev"} {
		if got, err := db.BindBaseBranch(ctx, ids[i], target); err != nil || got != target {
			t.Fatalf("bind %q = %q, error = %v", target, got, err)
		}
	}
	after := before
	after[0].effective, after[1].effective = override, "dev"
	checkSnapshot(handler, after)

	checkEvents := func(handler http.Handler, branch string) {
		t.Helper()
		events := readBranchEvents(t, handler, 7, "task.updated")
		// Discovery creates a snapshot per task before either binding.
		for _, raw := range events[:3] {
			var task store.Task
			if err := json.Unmarshal(raw, &task); err != nil || task.IssueNumber < 1 || task.IssueNumber > len(before) {
				t.Fatalf("discovery event = %s, error = %v", raw, err)
			}
			want := before[task.IssueNumber-1]
			want.repoDefault = branch
			requireTaskBranchFields(t, raw, want)
		}
		if string(events[3]) != string(legacy) || string(events[4]) != string(partial) {
			t.Fatalf("historical event payloads changed: %s and %s", events[3], events[4])
		}
		for i, raw := range events[5:] {
			want := after[i]
			want.repoDefault = branch
			requireTaskBranchFields(t, raw, want)
		}
	}
	stored, latest, resync, err := db.Events(ctx, 0)
	if err != nil || resync || len(stored) != 7 {
		t.Fatalf("stored events = %d, resync = %t, error = %v", len(stored), resync, err)
	}
	checkEvents(handler, "dev")

	// Present a changed authoritative config to the same API instance. The
	// previously bound task targets and the persisted events stay historical.
	repos.Config.Repos[0].BaseBranch = "integration"
	repoConfig := request(handler, http.MethodGet, "/api/v1/repos/"+repo+"/config", "", headers)
	requireCode(t, repoConfig, http.StatusOK)
	var envelope struct {
		Config config.Repo `json:"config"`
	}
	if err := json.Unmarshal(repoConfig.Body.Bytes(), &envelope); err != nil || envelope.Config.BaseBranch != "integration" {
		t.Fatalf("current repo config = %s, error = %v", repoConfig.Body, err)
	}
	changed := after
	for i := range changed {
		changed[i].repoDefault = envelope.Config.BaseBranch
	}
	checkSnapshot(handler, changed)
	checkEvents(handler, envelope.Config.BaseBranch)

	unavailable := after
	for i := range unavailable {
		unavailable[i].repoDefault = ""
	}
	missing := service.Repos{Store: db}
	missingHandler := New(Options{Store: db, Token: "test-token", Repo: missing.Get})
	checkSnapshot(missingHandler, unavailable)
	checkEvents(missingHandler, "")

	// An unreadable persisted override must not leak its payload or use the
	// file default as a fallback.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.PutOverride(repo, "", store.Override{Payload: []byte(`{"private_fixture_value":true}`), ETag: "fixture"})
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repos.Get(ctx, repo); err == nil {
		t.Fatal("expected persisted override read to fail")
	}
	checkSnapshot(handler, unavailable)
	checkEvents(handler, "")
	replayed, replayLatest, resync, err := db.Events(ctx, 0)
	if err != nil || resync || replayLatest != latest || len(replayed) != len(stored) {
		t.Fatalf("stored replay cursor = %d, events = %d, resync = %t, error = %v", replayLatest, len(replayed), resync, err)
	}
	for i, ev := range replayed {
		if ev.ID != stored[i].ID || string(ev.Payload) != string(stored[i].Payload) {
			t.Fatalf("projection modified persisted event %d", ev.ID)
		}
	}
}

func requireTaskBranchFields(t *testing.T, raw []byte, want taskBranchFields) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []struct {
		key, value string
		required   bool
	}{
		{"base_branch", want.declared, true},
		{"base_branch_error", want.diagnostic, false},
		{"effective_base_branch", want.effective, false},
		{"default_base_branch", want.repoDefault, true},
	} {
		var expected string
		if field.required || field.value != "" {
			expected = strconv.Quote(field.value)
		}
		if got := string(fields[field.key]); got != expected {
			t.Errorf("%s = %q, want %q in %s", field.key, got, expected, raw)
		}
	}
}

func TestProtectedBranchAttentionAPI(t *testing.T) {
	db := openStore(t, 20)
	task := insertTask(t, db)
	const prompt = "Target branch release/[REDACTED] is protected and requires approval."
	const refs = `{"protected_branch":"release/[REDACTED]"}`
	now := time.Now().UTC()
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		task.State = store.ReadyToMerge
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		// Seed the row and event the runtime worker will produce.
		if _, err := tx.Exec(`INSERT INTO attentions(task_id,kind,revision,prompt_text,created_at,external_refs_json)
			VALUES (?,?,?,?,?,?)`, task.ID, store.AttentionReadyToMerge, task.Revision, prompt, now.UnixNano(), refs); err != nil {
			return err
		}
		attention, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.Event("attention.changed", task.ID, attention.WithoutProtectedPaths())
	}); err != nil {
		t.Fatal(err)
	}

	handler := New(Options{Store: db, Token: "test-token"})
	headers := map[string]string{"Authorization": authHeader}
	rec := request(handler, http.MethodGet, "/api/v1/tasks/"+task.ID, "", headers)
	requireCode(t, rec, http.StatusOK)
	var detail struct {
		Attention json.RawMessage `json:"attention"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	event := readBranchEvents(t, handler, 1, "attention.changed")[0]
	for _, raw := range []json.RawMessage{detail.Attention, event} {
		var attention store.Attention
		if err := json.Unmarshal(raw, &attention); err != nil || attention.TaskID != task.ID ||
			attention.Kind != store.AttentionReadyToMerge || attention.Revision != task.Revision ||
			attention.Status != "open" || attention.Prompt != prompt ||
			attention.ExternalRefs["protected_branch"] != "release/[REDACTED]" {
			t.Fatalf("protected branch attention = %s, error = %v", raw, err)
		}
	}
}

func readBranchEvents(t *testing.T, handler http.Handler, count int, eventType string) []json.RawMessage {
	t.Helper()
	return readBranchEventsAfter(t, handler, count, eventType, 0, nil)
}

func readBranchEventsAfter(t *testing.T, handler http.Handler, count int, eventType string, after int64, connected func()) []json.RawMessage {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", authHeader)
	if after > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(after, 10))
	}
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream status = %d, headers = %v", res.StatusCode, res.Header)
	}
	if connected != nil {
		connected()
	}
	scanner := bufio.NewScanner(res.Body)
	events := make([]json.RawMessage, 0, count)
	var currentType string
	for len(events) < count && scanner.Scan() {
		line := scanner.Text()
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			currentType = name
		}
		if payload, ok := strings.CutPrefix(line, "data: "); ok && currentType == eventType {
			events = append(events, json.RawMessage(payload))
		}
	}
	if len(events) != count {
		t.Fatalf("received %d of %d %s events, error = %v", len(events), count, eventType, scanner.Err())
	}
	return events
}

func TestRepoProtectedBranchesAPI(t *testing.T) {
	db := openStore(t, 20)
	cfg, err := config.Parse([]byte(`{
		"node_id":"api-branches-test","state_dir":"state",
		"defaults":{"protected_branches":["main","release/*"]},
		"repos":[
			{"repo":"acme/inherited"},
			{"repo":"acme/replaced","protected_branches":["hotfix/**"]},
			{"repo":"acme/cleared","protected_branches":[]}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	repos := service.Repos{Config: cfg, Store: db}
	handler := New(Options{Store: db, Token: "test-token", Repo: repos.Get,
		UpdateRepo: func(ctx context.Context, tx *store.Tx, repo, tag string, payload []byte) (config.Repo, string, error) {
			updated, next, err := repos.Update(ctx, tx, repo, tag, payload)
			if errors.Is(err, service.ErrInvalidConfig) {
				err = fmt.Errorf("%w: %v", ErrInvalid, err)
			}
			return updated, next, err
		},
	})
	checkPatterns := func(rec *httptest.ResponseRecorder, want []string) {
		t.Helper()
		requireCode(t, rec, http.StatusOK)
		var envelope struct {
			Config map[string]json.RawMessage `json:"config"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		raw, present := envelope.Config["protected_branches"]
		if want == nil {
			if present {
				t.Fatalf("protected_branches should be omitted, got %s", raw)
			}
			return
		}
		var got []string
		if err := json.Unmarshal(raw, &got); err != nil || !slices.Equal(got, want) {
			t.Fatalf("protected_branches = %s, want %v, error = %v", raw, want, err)
		}
	}

	headers := map[string]string{"Authorization": authHeader}
	inherited := []string{"main", "release/*"}
	path := "/api/v1/repos/acme/inherited/config"
	initial := request(handler, http.MethodGet, path, "", headers)
	checkPatterns(initial, inherited)
	checkPatterns(request(handler, http.MethodGet, "/api/v1/repos/acme/replaced/config", "", headers), []string{"hotfix/**"})
	checkPatterns(request(handler, http.MethodGet, "/api/v1/repos/acme/cleared/config", "", headers), nil)

	headers["If-Match"] = initial.Header().Get("ETag")
	rejected := request(handler, http.MethodPut, path, `{"protected_branches":[]}`, headers)
	requireAPIError(t, rejected, http.StatusBadRequest, "invalid_request", "invalid request")
	unchanged := request(handler, http.MethodGet, path, "", headers)
	checkPatterns(unchanged, inherited)
	if unchanged.Header().Get("ETag") != headers["If-Match"] {
		t.Fatal("rejected hot edit changed ETag")
	}
	checkPatterns(request(handler, http.MethodPut, path, `{"merge_policy":"auto-if-green"}`, headers), inherited)
}
