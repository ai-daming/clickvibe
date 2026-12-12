package app

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

// A remote intake failure notice must keep the Daemon's actual failure phase
// and diagnostic. The #429 pilot showed write_unknown with a plain
// "TLS handshake timeout" diagnostic rendering as "unknown persistence
// failure" because the Bridge ran the daemon text through its local
// persistence classifier.
func TestRemoteIntakeStatusNoteKeepsFailurePhaseAndCause(t *testing.T) {
	a, route, node := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	ctx := t.Context()
	s := daemonclient.IntakeSession{
		ID: "session", Repo: route.Repo, Status: "write_unknown", Revision: 5,
		Error:  "创建 Issue 结果待核对，请联系管理员（TLS handshake timeout）",
		Origin: &daemonclient.IntakeOrigin{Connector: "feishu:" + route.Bot, Conversation: "chat/root", Requester: "owner"},
	}
	if err := a.syncRemoteIntake(ctx, node, route, "root", s); err != nil {
		t.Fatal(err)
	}
	item, err := a.Store.OutboxItem(ctx, remoteIntakeKey(s.ID, "status/"+s.Status+"/"+strconv.FormatInt(s.Revision, 10)))
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.Text, "TLS handshake timeout") {
		t.Fatalf("failure phase and diagnostic were masked: %q", payload.Text)
	}
	if strings.Contains(payload.Text, "unknown persistence failure") {
		t.Fatalf("local persistence classifier leaked into a daemon diagnostic: %q", payload.Text)
	}
	if item.Bot != route.Bot || item.ChatID != route.ChatID || item.RootMessageID != "root" || payload.ReplyTo != "root" {
		t.Fatalf("failure notice left the original topic binding: %+v payload=%+v", item, payload)
	}
}

// The status notice may only advertise actions the Daemon reports as valid
// for the current state: write_unknown asks for administrator verification
// only, and retrying promises nothing beyond a scheduled safe retry.
func TestRemoteIntakeStatusNoteOffersOnlyValidActions(t *testing.T) {
	cases := []struct {
		name    string
		session daemonclient.IntakeSession
		want    []string
		avoid   []string
	}{
		{
			name: "write unknown asks for administrator verification only",
			session: daemonclient.IntakeSession{Status: "write_unknown", Revision: 7,
				Error: "创建 Issue 结果待核对，请联系管理员（TLS handshake timeout）"},
			want:  []string{"请联系管理员核对，避免重复写入。", "TLS handshake timeout"},
			avoid: []string{"继续处理", "稍后自动重试"},
		},
		{
			name: "paused with resume action advertises continue",
			session: daemonclient.IntakeSession{Status: "paused", Revision: 3,
				Actions: []string{"resume", "cancel"}, Error: "需求澄清：model timeout"},
			want:  []string{"继续处理", "需求澄清：model timeout"},
			avoid: []string{"unknown persistence failure"},
		},
		{
			name: "paused without resume action stays quiet about continue",
			session: daemonclient.IntakeSession{Status: "paused", Revision: 3,
				Actions: []string{"cancel"}, Error: "需求澄清：model timeout"},
			want:  []string{"需求澄清：model timeout"},
			avoid: []string{"继续处理"},
		},
		{
			name: "retrying only promises a scheduled safe retry",
			session: daemonclient.IntakeSession{Status: "retrying", Revision: 4,
				Actions: []string{"pause", "cancel"}, Error: "核对建单授权：TLS handshake timeout"},
			want:  []string{"稍后自动重试", "核对建单授权：TLS handshake timeout"},
			avoid: []string{"继续处理", "请联系管理员"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, route, node := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				http.NotFound(w, r)
			})
			ctx := t.Context()
			tc.session.ID = "session"
			tc.session.Repo = route.Repo
			tc.session.Origin = &daemonclient.IntakeOrigin{Connector: "feishu:" + route.Bot, Conversation: "chat/root", Requester: "owner"}
			if err := a.syncRemoteIntake(ctx, node, route, "root", tc.session); err != nil {
				t.Fatal(err)
			}
			key := remoteIntakeKey("session", "status/"+tc.session.Status+"/"+strconv.FormatInt(tc.session.Revision, 10))
			item, err := a.Store.OutboxItem(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			var payload store.OutboundPayload
			if err := json.Unmarshal(item.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(payload.Text, want) {
					t.Fatalf("status notice missed %q: %q", want, payload.Text)
				}
			}
			for _, avoid := range tc.avoid {
				if strings.Contains(payload.Text, avoid) {
					t.Fatalf("status notice offered an invalid action or masked cause %q: %q", avoid, payload.Text)
				}
			}
			if item.Bot != route.Bot || item.ChatID != route.ChatID || item.RootMessageID != "root" || payload.ReplyTo != "root" {
				t.Fatalf("status notice left the original topic binding: %+v payload=%+v", item, payload)
			}
		})
	}
}

// Source quote evidence rides on forwarded intake inputs. An ordinary thread
// reply answers the routed topic root itself, so that parent must be
// normalized away — the topic root is never misread as a quote — while a
// distinct quoted message travels as evidence and inputs stay free of
// invented evidence when Feishu reports no parent.
func TestRemoteIntakeForwardsQuoteEvidence(t *testing.T) {
	postings := make(chan string, 8)
	a, route, _ := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/intakes":
			_ = json.NewEncoder(w).Encode(map[string]any{"intakes": []daemonclient.IntakeSession{{
				ID: "session", Repo: "example/project", Status: "collecting",
				Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "owner"},
			}}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/intakes/session/inputs":
			postings <- string(b)
			_ = json.NewEncoder(w).Encode(daemonclient.IntakeSession{ID: "session", Repo: "example/project", Status: "collecting",
				Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "owner"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/intakes":
			var req struct {
				Repo   string
				Origin daemonclient.IntakeOrigin
				Input  daemonclient.IntakeInput
			}
			if err := json.Unmarshal(b, &req); err != nil {
				http.Error(w, "invalid JSON", 400)
				return
			}
			postings <- string(b)
			_ = json.NewEncoder(w).Encode(daemonclient.IntakeSession{ID: "session", Repo: req.Repo, Status: "collecting", Origin: &req.Origin})
		default:
			http.NotFound(w, r)
		}
	})
	ctx := t.Context()
	// Ordinary thread reply: the parent is the routed topic root itself.
	reply := feishu.Message{ChatID: route.ChatID, RootID: "root", ParentID: "root", MessageID: "reply-1", SenderOpenID: "owner", Text: "补充说明"}
	if _, err := a.handleInbound(ctx, route.Bot, reply, false); err != nil {
		t.Fatal(err)
	}
	if body := <-postings; strings.Contains(body, "parent_message_id") {
		t.Fatalf("ordinary thread reply transported the topic root as quote evidence: %s", body)
	}
	// Current quote transport: a distinct quoted message rides as evidence.
	quote := feishu.Message{ChatID: route.ChatID, RootID: "root", ParentID: "assistant:3", MessageID: "reply-2", SenderOpenID: "owner", Text: "可以，就这么建"}
	if _, err := a.handleInbound(ctx, route.Bot, quote, false); err != nil {
		t.Fatal(err)
	}
	if body := <-postings; !strings.Contains(body, `"parent_message_id":"assistant:3"`) {
		t.Fatalf("quote evidence was dropped: %s", body)
	}
	// Old transport: events without a parent id stay free of invented evidence.
	old := feishu.Message{ChatID: route.ChatID, RootID: "root", MessageID: "reply-3", SenderOpenID: "owner", Text: "继续"}
	if _, err := a.handleInbound(ctx, route.Bot, old, false); err != nil {
		t.Fatal(err)
	}
	if body := <-postings; strings.Contains(body, "parent_message_id") {
		t.Fatalf("missing parent produced invented evidence: %s", body)
	}
	// A brand-new topic creates with no quote evidence at all.
	fresh := feishu.Message{ChatID: route.ChatID, MessageID: "fresh-root", SenderOpenID: "owner", MentionedBot: true, Text: "新需求", CreatedAt: time.Now()}
	if _, err := a.handleInbound(ctx, route.Bot, fresh, false); err != nil {
		t.Fatal(err)
	}
	if body := <-postings; strings.Contains(body, "parent_message_id") {
		t.Fatalf("new topic carried quote evidence: %s", body)
	}
}

// The delivered acknowledgment carries the real Feishu message id the
// delivered prompt received, and only after the existing scope, text and
// delivery verification.
func TestRemoteIntakeDeliveryCarriesPlatformMessageID(t *testing.T) {
	var raw string
	delivered := make(chan struct{}, 1)
	a, route, node := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/intakes/session/inputs" {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		raw = string(b)
		delivered <- struct{}{}
		_ = json.NewEncoder(w).Encode(daemonclient.IntakeSession{ID: "session"})
	})
	ctx := t.Context()
	s := daemonclient.IntakeSession{ID: "session", Repo: route.Repo, Status: "awaiting_confirmation", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:" + route.Bot, Conversation: "chat/root", Requester: "owner"}, Messages: []daemonclient.IntakeMessage{{ID: "prompt", Role: "assistant", Text: "请确认建单"}}, DeliveryID: "prompt"}
	if err := a.syncRemoteIntake(ctx, node, route, "root", s); err != nil {
		t.Fatal(err)
	}
	at := int64(1700000000000)
	if err := a.Store.CompleteRemoteIntakeReply(ctx, remoteIntakeKey(s.ID, "prompt"), "feishu-confirmed", "thread", at); err != nil {
		t.Fatal(err)
	}
	if err := a.reportRemoteIntakeDelivery(ctx, node, s); err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 1 {
		t.Fatal("expected one delivery acknowledgment")
	}
	var input daemonclient.IntakeInput
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		t.Fatal(err)
	}
	if input.Kind != "delivered" || input.DeliveryID != "prompt" || input.DeliveredMessageID != "feishu-confirmed" || input.SentAt != at || input.Actor != "owner" {
		t.Fatalf("delivery acknowledgment lost the platform message id: %s", raw)
	}
}

// A payload written by an older Bridge version keeps working: delivery
// evidence is read from the outbox message id, never from new payload keys.
func TestRemoteIntakeDeliveryReadsLegacyPayload(t *testing.T) {
	const legacy = `{"text":"请确认建单","reply_to":"root"}`
	delivered := make(chan daemonclient.IntakeInput, 1)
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
		delivered <- in
		_ = json.NewEncoder(w).Encode(daemonclient.IntakeSession{ID: "session"})
	})
	ctx := t.Context()
	key := remoteIntakeKey("session", "prompt")
	if _, err := a.Store.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: route.Bot, ChatID: route.ChatID, RootMessageID: "root", Payload: []byte(legacy)}); err != nil {
		t.Fatal(err)
	}
	at := int64(1700000000000)
	if err := a.Store.CompleteRemoteIntakeReply(ctx, key, "feishu-legacy-confirmed", "thread", at); err != nil {
		t.Fatal(err)
	}
	s := daemonclient.IntakeSession{ID: "session", Repo: route.Repo, Status: "awaiting_confirmation", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:" + route.Bot, Conversation: "chat/root", Requester: "owner"}, Messages: []daemonclient.IntakeMessage{{ID: "prompt", Role: "assistant", Text: "请确认建单"}}, DeliveryID: "prompt"}
	if err := a.reportRemoteIntakeDelivery(ctx, node, s); err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 1 {
		t.Fatal("legacy payload did not produce a delivery acknowledgment")
	}
	input := <-delivered
	if input.DeliveredMessageID != "feishu-legacy-confirmed" || input.SentAt != at {
		t.Fatalf("legacy payload broke the delivery evidence: %+v", input)
	}
}

// Evidence fields stay optional on the wire so old senders and old payloads
// keep decoding unchanged.
func TestRemoteIntakeInputEvidenceStaysOptional(t *testing.T) {
	var in daemonclient.IntakeInput
	if err := json.Unmarshal([]byte(`{"id":"op","kind":"message","text":"hi"}`), &in); err != nil {
		t.Fatal(err)
	}
	if in.ParentMessageID != "" || in.DeliveredMessageID != "" {
		t.Fatalf("old input decoded with evidence set: %+v", in)
	}
	out, err := json.Marshal(daemonclient.IntakeInput{ID: "op", Kind: "message"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "parent_message_id") || strings.Contains(string(out), "delivered_message_id") {
		t.Fatalf("empty evidence leaked into the wire payload: %s", out)
	}
}

// The Bridge-side sanitizer keeps a daemon-supplied diagnostic on one
// bounded, credential-redacted line even if the value arrives unsanitized.
func TestRemoteIntakeCauseLineStaysBoundedSingleLine(t *testing.T) {
	line := remoteIntakeCauseLine("需求澄清：token=supersecretvalue\nTLS handshake timeout\x1b[31m")
	if strings.ContainsAny(line, "\n\r\x1b") {
		t.Fatalf("cause kept control characters: %q", line)
	}
	if strings.Contains(line, "supersecretvalue") {
		t.Fatalf("cause kept an unsanitized credential: %q", line)
	}
	if !strings.Contains(line, "TLS handshake timeout") {
		t.Fatalf("diagnostic text was lost: %q", line)
	}
	if utf8.RuneCountInString(line) > remoteIntakeCauseBudget+1 { // the truncation terminator sits beyond the budget
		t.Fatalf("cause exceeded the %d rune budget: %d", remoteIntakeCauseBudget, utf8.RuneCountInString(line))
	}
	long := strings.Repeat("TLS handshake timeout ", 100)
	got := remoteIntakeCauseLine(long)
	if utf8.RuneCountInString(got) > remoteIntakeCauseBudget+1 || !strings.HasSuffix(got, "…") {
		t.Fatalf("long cause was not bounded with a terminator: %d runes, %q", utf8.RuneCountInString(got), got)
	}
	if got := remoteIntakeCauseLine("创建 Issue 结果待核对，请联系管理员（TLS handshake timeout）"); got != "创建 Issue 结果待核对，请联系管理员（TLS handshake timeout）" {
		t.Fatalf("already-redacted daemon text was altered: %q", got)
	}
}

// TestRemoteIntakeWriteUnknownNoticeKeepsValidationReason proves the
// write_unknown topic notice carries the Daemon's validation reason from a
// recognized GitHub error envelope through remoteIntakeCauseLine, keeps the
// original topic binding and offers only the administrator-verification
// action. The session fixture composes the Daemon's persisted write_unknown
// failure exactly as the intake package proves it persists it for an
// adapter message the github package proves it renders for a recognized 422
// envelope — composed boundary fixtures, not a single end-to-end run.
func TestRemoteIntakeWriteUnknownNoticeKeepsValidationReason(t *testing.T) {
	a, route, node := remoteIntakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	ctx := t.Context()
	s := daemonclient.IntakeSession{
		ID: "session", Repo: route.Repo, Status: "write_unknown", Revision: 9,
		Error:  "创建 Issue 结果待核对，请联系管理员（create intake issue: GitHub returned HTTP 422 (Validation Failed; Issue title missing_field)）",
		Origin: &daemonclient.IntakeOrigin{Connector: "feishu:" + route.Bot, Conversation: "chat/root", Requester: "owner"},
	}
	if err := a.syncRemoteIntake(ctx, node, route, "root", s); err != nil {
		t.Fatal(err)
	}
	item, err := a.Store.OutboxItem(ctx, remoteIntakeKey(s.ID, "status/"+s.Status+"/"+strconv.FormatInt(s.Revision, 10)))
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"请联系管理员核对，避免重复写入。", // write_unknown offers admin verification only
		"GitHub returned HTTP 422",
		"Validation Failed",
		"Issue title missing_field",
	} {
		if !strings.Contains(payload.Text, want) {
			t.Fatalf("write_unknown notice lost %q: %q", want, payload.Text)
		}
	}
	// The reason survived unclipped: the persisted cause ends at the Daemon's
	// closing bracket after the adapter's own ASCII paren, so the notice must
	// end with the same tail.
	if !strings.HasSuffix(payload.Text, "Issue title missing_field)）") {
		t.Fatalf("write_unknown notice clipped the envelope reason: %q", payload.Text)
	}
	for _, avoid := range []string{"继续处理", "稍后自动重试"} {
		if strings.Contains(payload.Text, avoid) {
			t.Fatalf("write_unknown notice offered an action invalid for the state %q: %q", avoid, payload.Text)
		}
	}
	if item.Bot != route.Bot || item.ChatID != route.ChatID || item.RootMessageID != "root" || payload.ReplyTo != "root" {
		t.Fatalf("write_unknown notice left the original topic binding: %+v payload=%+v", item, payload)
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
