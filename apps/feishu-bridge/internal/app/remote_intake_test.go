package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func remoteIntakeFixture(t *testing.T, handler http.HandlerFunc) (*App, config.Route, *daemonclient.Client) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	node := daemonclient.New("node-1", ts.URL, "test-token", nil)
	route := config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true}
	a := &App{Config: &config.Config{Routes: []config.Route{route}}, Store: db, Routing: map[string]*daemonclient.Client{route.Repo: node}, RemoteIntake: true}
	return a, route, node
}

func TestRemoteIntakeStartsNewTopicWithoutRevivingLegacy(t *testing.T) {
	requests := make(chan string, 4)
	a, route, _ := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path + " " + r.Header.Get("Idempotency-Key")
		var p struct {
			Repo   string
			Origin daemonclient.IntakeOrigin
			Input  daemonclient.IntakeInput
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			http.Error(w, "invalid JSON", 400)
			return
		}
		if p.Repo != "example/project" || p.Origin.Conversation != "chat/new-root" || p.Input.Actor != "owner" || p.Input.Text != "new requirement" {
			http.Error(w, "unexpected intake source", 400)
			return
		}
		_ = json.NewEncoder(w).Encode(daemonclient.IntakeSession{ID: "daemon-intake", Repo: p.Repo, Origin: &p.Origin, Status: "processing"})
	})
	ctx := t.Context()
	if _, err := a.Store.CreateIntake(ctx, store.Intake{ID: "archived", Bot: route.Bot, ChatID: route.ChatID, Repo: route.Repo, RootMessageID: "old-root", RequesterOpenID: "owner", State: store.IntakeCollecting}); err != nil {
		t.Fatal(err)
	}
	old := feishu.Message{RootID: "old-root", MessageID: "old-followup", ChatID: route.ChatID, SenderOpenID: "owner", MentionedBot: true, Text: "确认建单"}
	if _, err := a.handleInbound(ctx, route.Bot, old, false); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 0 {
		t.Fatal("archived intake made a remote request")
	}
	msg := feishu.Message{MessageID: "new-root", ChatID: route.ChatID, SenderOpenID: "owner", MentionedBot: true, Text: "new requirement", CreatedAt: time.Now()}
	if _, err := a.handleInbound(ctx, route.Bot, msg, false); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || <-requests != "POST /api/v1/intakes new-root" {
		t.Fatal("new message was not forwarded exclusively to Daemon with its stable ID")
	}
}

func TestRemoteIntakeRecognizesNativeFeishuTopicRoot(t *testing.T) {
	var creates int
	a, route, _ := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/intakes" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var p struct {
			Repo   string
			Origin daemonclient.IntakeOrigin
			Input  daemonclient.IntakeInput
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		creates++
		if p.Origin.Conversation != "chat/topic-root" || p.Input.ID != "topic-root" {
			t.Errorf("unexpected origin or message ID: %+v", p)
		}
		_ = json.NewEncoder(w).Encode(daemonclient.IntakeSession{
			ID: "native-topic", Repo: p.Repo, Origin: &p.Origin, Status: "processing",
		})
	})
	ctx := t.Context()
	msg := feishu.Message{ChatID: route.ChatID, ThreadID: "native-thread", MessageID: "reply",
		ParentID: "unknown-parent", SenderOpenID: "owner", MentionedBot: true, Text: "reply", CreatedAt: time.Now()}
	if _, err := a.handleInbound(ctx, route.Bot, msg, false); err != nil {
		t.Fatal(err)
	}
	if creates != 0 {
		t.Fatal("a reply to an unknown topic started an intake")
	}
	msg.MessageID, msg.ParentID, msg.Text = "topic-root", "", "new requirement"
	if _, err := a.handleInbound(ctx, route.Bot, msg, false); err != nil {
		t.Fatal(err)
	}
	if creates != 1 {
		t.Fatalf("native topic root produced %d create requests, want 1", creates)
	}
}

func TestRemoteIntakeAcknowledgesOnlyConfirmedPromptDelivery(t *testing.T) {
	sent := make(chan daemonclient.IntakeInput, 4)
	a, route, node := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/intakes/session/inputs" {
			http.NotFound(w, r)
			return
		}
		var in daemonclient.IntakeInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, "invalid JSON", 400)
			return
		}
		sent <- in
		_ = json.NewEncoder(w).Encode(daemonclient.IntakeSession{ID: "session"})
	})
	ctx := t.Context()
	s := daemonclient.IntakeSession{ID: "session", Repo: route.Repo, Status: "awaiting_confirmation", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:" + route.Bot, Conversation: "chat/root", Requester: "owner"}, Messages: []daemonclient.IntakeMessage{{ID: "prompt", Role: "assistant", Text: "请确认建单"}}, DeliveryID: "prompt"}
	if err := a.syncRemoteIntake(ctx, node, route, "root", s); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 0 {
		t.Fatal("reported delivery for pending outbox item")
	}
	key := remoteIntakeKey(s.ID, "prompt")
	// A transport success carries an actual Feishu receipt and its sent timestamp.
	at := int64(1700000000000)
	if err := a.Store.CompleteRemoteIntakeReply(ctx, key, "feishu-confirmed", "thread", at); err != nil {
		t.Fatal(err)
	}
	if err := a.reportRemoteIntakeDelivery(ctx, node, s); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 {
		t.Fatal("expected one delivery acknowledgment")
	}
	input := <-sent
	if input.Kind != "delivered" || input.DeliveryID != "prompt" || input.SentAt != at || input.Actor != "owner" {
		t.Fatalf("bad delivery acknowledgement: %+v", input)
	}
}

func TestRemoteIntakeQueuesReceiptAndScanBeforeBound(t *testing.T) {
	for _, reused := range []bool{false, true} {
		name := "created"
		if reused {
			name = "reused"
		}
		t.Run(name, func(t *testing.T) {
			const issueKey = "example/project#7"
			var db *store.Store
			bound := make(chan daemonclient.IntakeInput, 2)
			a, route, node := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				var input daemonclient.IntakeInput
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					http.Error(w, "bad input", 400)
					return
				}
				binding, err := db.BindingByIssue(r.Context(), issueKey)
				if err != nil || binding.RootMessageID != "root" {
					t.Errorf("original topic was not committed before callback: %+v, %v", binding, err)
				}
				if _, err := db.OutboxItem(r.Context(), remoteIntakeKey("session", "result")); err != nil {
					t.Errorf("user receipt was not committed before callback: %v", err)
				}
				scan, err := db.OutboxItem(r.Context(), "scan:"+issueKey)
				var payload store.OutboundPayload
				if err != nil || json.Unmarshal(scan.Payload, &payload) != nil || payload.ScanRepo != "example/project" {
					t.Errorf("repo scan was not committed before callback: %+v, %v", scan, err)
				}
				bound <- input
				_ = json.NewEncoder(w).Encode(daemonclient.IntakeSession{ID: "session"})
			})
			db = a.Store
			s := daemonclient.IntakeSession{
				ID: "session", Repo: route.Repo, Status: "completed", Revision: 3, IssueKey: issueKey, IssueReused: reused,
				Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "owner"},
			}
			for range 2 {
				if err := a.syncRemoteIntake(t.Context(), node, route, "root", s); err != nil {
					t.Fatal(err)
				}
			}
			if len(bound) != 2 {
				t.Fatalf("expected two delivery attempts, got %d", len(bound))
			}
			first, second := <-bound, <-bound
			if first.Kind != "bound" || first.Actor != "owner" || first.ID != second.ID {
				t.Fatalf("binding acknowledgement did not replay safely: %+v, %+v", first, second)
			}
			items, err := db.PendingOutbox(t.Context(), 10)
			if err != nil || len(items) != 2 {
				t.Fatalf("replay should have one receipt and one scan: %+v, %v", items, err)
			}
		})
	}
}

func TestRemoteIntakeReportsVerifiedReuseConflict(t *testing.T) {
	const issueKey = "example/project#7"
	reports := make(chan daemonclient.IntakeInput, 2)
	a, route, node := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var input daemonclient.IntakeInput
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "bad input", 400)
			return
		}
		reports <- input
		_ = json.NewEncoder(w).Encode(daemonclient.IntakeSession{ID: "session"})
	})
	ctx := t.Context()
	original := store.Binding{IssueKey: issueKey, Bot: "bot", ChatID: "chat", RootMessageID: "other-root", RequesterOpenID: "other-owner"}
	originalReceipt := store.Outbox{Key: "original-receipt", Bot: original.Bot, ChatID: original.ChatID, RootMessageID: original.RootMessageID, IssueKey: issueKey}
	if err := a.Store.BindRemoteIntake(ctx, original, originalReceipt); err != nil {
		t.Fatal(err)
	}
	s := daemonclient.IntakeSession{
		ID: "session", Repo: route.Repo, Status: "completed", Revision: 3, IssueKey: issueKey,
		Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "owner"},
	}
	if err := a.syncRemoteIntake(ctx, node, route, "root", s); !errors.Is(err, store.ErrConflict) || len(reports) != 0 {
		t.Fatalf("a newly created Issue conflict cannot reopen intake: %v, reports=%d", err, len(reports))
	}
	s.IssueReused = true
	for range 2 {
		if err := a.syncRemoteIntake(ctx, node, route, "root", s); err != nil {
			t.Fatal(err)
		}
	}
	if len(reports) != 2 {
		t.Fatalf("expected conflict callbacks, got %d", len(reports))
	}
	first, second := <-reports, <-reports
	if first.Kind != "binding_conflict" || first.Actor != "owner" || first.Revision != s.Revision || first.ID != second.ID {
		t.Fatalf("bad binding conflict callbacks: %+v, %+v", first, second)
	}
	if _, err := a.Store.OutboxItem(ctx, remoteIntakeKey(s.ID, "result")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("conflicting reuse must not queue a success receipt: %v", err)
	}
	bound, err := a.Store.BindingByIssue(ctx, issueKey)
	if err != nil || bound.RootMessageID != original.RootMessageID || bound.RequesterOpenID != original.RequesterOpenID {
		t.Fatalf("original binding was changed: %+v, %v", bound, err)
	}
}
