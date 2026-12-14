package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// materialPNG is a valid 1x1 PNG so image downloads pass content sniffing.
var materialPNG = mustMaterialPNG()

func mustMaterialPNG() []byte {
	b, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	if err != nil {
		panic(err)
	}
	return b
}

// materialFeishuMock serves the Feishu token + message-resource endpoints.
type materialFeishuMock struct {
	srv *httptest.Server
	mu  sync.Mutex
	// bodies records the raw bytes served per resource key.
	bodies map[string][]byte
	// fails marks resource keys that answer 403 (missing permission).
	fails map[string]bool
	// hits counts resource fetches per key.
	hits map[string]int
}

func newMaterialFeishuMock(t *testing.T) *materialFeishuMock {
	t.Helper()
	m := &materialFeishuMock{bodies: map[string][]byte{}, fails: map[string]bool{}, hits: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-mat-token","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/{id}/resources/{key}", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		key := r.PathValue("key")
		m.hits[key]++
		if m.fails[key] {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		body, ok := m.bodies[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("type") == "image" {
			w.Header().Set("Content-Type", "image/png")
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		_, _ = w.Write(body)
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

// materialDaemonMock serves the Daemon intake + intake-material endpoints and
// records every request for assertions.
type materialDaemonMock struct {
	srv *httptest.Server
	mu  sync.Mutex
	req []string
	// createBody is the JSON payload of the last POST /api/v1/intakes.
	createBody []byte
	// lastConversation mirrors the conversation the caller scoped its
	// session listing to, so session echoes can answer origin-exactly.
	lastConversation string
	// failMaterialUpload makes the first standalone material POST answer 500.
	failMaterialUpload bool
	// lookups returns not_found on standalone operation lookups when false.
	lookupKnown map[string]string // operation_id -> material id
}

func newMaterialDaemonMock(t *testing.T) *materialDaemonMock {
	t.Helper()
	m := &materialDaemonMock{lookupKnown: map[string]string{}}
	mux := http.NewServeMux()
	requireToken := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("daemon bearer = %q", r.Header.Get("Authorization"))
			return false
		}
		return true
	}
	mux.HandleFunc("/api/v1/intake-materials", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.req = append(m.req, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		fail := m.failMaterialUpload
		known, has := m.lookupKnown[r.URL.Query().Get("operation_id")]
		m.mu.Unlock()
		if !requireToken(w, r) {
			return
		}
		switch r.Method {
		case http.MethodGet:
			if has {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":%q,"name":"a.png","content_type":"image/png","size":4,"state":"received"}`, known)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"no such operation"}}`)
		case http.MethodPost:
			if fail {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"error":{"code":"internal_error","message":"boom"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"mat_%s","name":%q,"content_type":%q,"size":4,"state":"received"}`, r.Header.Get("Idempotency-Key")[:8], r.URL.Query().Get("name"), r.Header.Get("Content-Type"))
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/api/v1/intakes", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.req = append(m.req, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		m.mu.Unlock()
		if !requireToken(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			m.mu.Lock()
			m.lastConversation = r.URL.Query().Get("conversation")
			conversation := m.lastConversation
			m.mu.Unlock()
			fmt.Fprintf(w, `{"intakes":[{"id":"sess-live","repo":"example/project","status":"collecting","origin":{"connector":"feishu:bot","conversation":%q,"requester":"ou_starter"}}]}`, conversation)
			return
		}
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.createBody = body
		m.mu.Unlock()
		fmt.Fprint(w, `{"id":"sess-new","repo":"example/project","status":"processing","origin":{"connector":"feishu:bot","conversation":"chat/new-root","requester":"ou_owner"}}`)
	})
	mux.HandleFunc("/api/v1/intakes/{id}/materials", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.req = append(m.req, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		m.mu.Unlock()
		if !requireToken(w, r) {
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"no such operation"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"mat_voice","intake_id":%q,"name":%q,"content_type":%q,"size":4,"state":"received"}`, r.PathValue("id"), r.URL.Query().Get("name"), r.Header.Get("Content-Type"))
	})
	mux.HandleFunc("/api/v1/intakes/{id}/inputs", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.req = append(m.req, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		m.mu.Unlock()
		if !requireToken(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		m.mu.Lock()
		conversation := m.lastConversation
		m.mu.Unlock()
		fmt.Fprintf(w, `{"id":"sess-live","repo":"example/project","status":"processing","revision":2,"origin":{"connector":"feishu:bot","conversation":%q,"requester":"ou_starter"}}`, conversation)
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *materialDaemonMock) requests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.req...)
}

func materialAppFixture(t *testing.T, feishuSrv, daemonSrv string) (*App, config.Route, *store.Store) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	node := daemonclient.New("node-1", daemonSrv, "test-token", nil)
	route := config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true}
	a := &App{
		Config:       &config.Config{Routes: []config.Route{route}},
		Store:        db,
		Routing:      map[string]*daemonclient.Client{route.Repo: node},
		Bots:         map[string]*feishu.Client{"bot": feishu.New(feishu.Options{AppID: "cli_mat", AppSecret: "local-test-secret", Domain: feishuSrv})},
		RemoteIntake: true,
	}
	return a, route, db
}

func materialOutboxText(t *testing.T, db *store.Store, key string) string {
	t.Helper()
	item, err := db.OutboxItem(t.Context(), key)
	if err != nil {
		t.Fatalf("outbox %s: %v", key, err)
	}
	var p store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	return p.Text
}

func TestRemoteIntakeFirstMessageUploadsMaterialsThenCreates(t *testing.T) {
	feishuMock := newMaterialFeishuMock(t)
	feishuMock.bodies["img_k1"] = materialPNG
	daemon := newMaterialDaemonMock(t)
	a, route, _ := materialAppFixture(t, feishuMock.srv.URL, daemon.srv.URL)
	ctx := t.Context()

	msg := feishu.Message{
		MessageID: "new-root", ChatID: route.ChatID, SenderOpenID: "ou_owner",
		MentionedBot: true, Text: "看这个截图", CreatedAt: time.Now(),
		Resources: []feishu.Resource{{Key: "img_k1", Kind: "image", Name: "截图.png"}},
	}
	if _, err := a.handleInbound(ctx, route.Bot, msg, false); err != nil {
		t.Fatal(err)
	}

	reqs := daemon.requests()
	var lookups, uploads, creates []string
	for _, r := range reqs {
		switch {
		case strings.HasPrefix(r, "GET /api/v1/intake-materials"):
			lookups = append(lookups, r)
		case strings.HasPrefix(r, "POST /api/v1/intake-materials"):
			uploads = append(uploads, r)
		case strings.HasPrefix(r, "POST /api/v1/intakes?") || r == "POST /api/v1/intakes":
			creates = append(creates, r)
		}
	}
	if len(lookups) != 1 || len(uploads) != 1 || len(creates) != 1 {
		t.Fatalf("requests = %v", reqs)
	}
	if upload := uploads[0]; !strings.Contains(upload, "create_key=new-root") ||
		!strings.Contains(upload, "repo=example%2Fproject") ||
		!strings.Contains(upload, "name=") ||
		!strings.Contains(upload, "connector=feishu%3Abot") ||
		!strings.Contains(upload, "conversation=chat%2Fnew-root") ||
		!strings.Contains(upload, "requester=ou_owner") {
		t.Fatalf("upload query = %s", upload)
	}

	// The success notice for the opening message is queued only after the
	// create actually carried the uploaded material id.
	openingKey := remoteIntakeKey("sess-new", "opening")
	if text := materialOutboxText(t, a.Store, openingKey); !strings.Contains(text, "收到") {
		t.Fatalf("opening notice = %q", text)
	}
}

func TestRemoteIntakeCreateCarriesMaterialRefsWithoutInlineBytes(t *testing.T) {
	feishuMock := newMaterialFeishuMock(t)
	feishuMock.bodies["img_k1"] = materialPNG
	daemon := newMaterialDaemonMock(t)
	a, route, _ := materialAppFixture(t, feishuMock.srv.URL, daemon.srv.URL)
	ctx := t.Context()

	msg := feishu.Message{
		MessageID: "new-root", ChatID: route.ChatID, SenderOpenID: "ou_owner",
		MentionedBot: true, Text: "看这个截图", CreatedAt: time.Now(),
		Resources: []feishu.Resource{{Key: "img_k1", Kind: "image", Name: "截图.png"}},
	}
	if _, err := a.handleInbound(ctx, route.Bot, msg, false); err != nil {
		t.Fatal(err)
	}
	if len(daemon.createBody) == 0 {
		t.Fatal("create request body was not captured")
	}
	var createBody map[string]any
	if err := json.Unmarshal(daemon.createBody, &createBody); err != nil {
		t.Fatalf("create payload: %v", err)
	}
	input := createBody["input"].(map[string]any)
	atts := input["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("attachments = %v", atts)
	}
	first := atts[0].(map[string]any)
	if id, _ := first["id"].(string); !strings.HasPrefix(id, "mat_") || first["data_base64"] != nil || first["name"] == "" || first["content_type"] != "image/png" {
		t.Fatalf("wire attachment = %v", first)
	}
}

func TestRemoteIntakeFollowUpUploadsToSessionWithOriginalRequester(t *testing.T) {
	ogg := append([]byte("OggS\x00"), []byte("OpusHead")...)
	feishuMock := newMaterialFeishuMock(t)
	feishuMock.bodies["vc_voice1"] = ogg
	daemon := newMaterialDaemonMock(t)
	a, route, _ := materialAppFixture(t, feishuMock.srv.URL, daemon.srv.URL)
	ctx := t.Context()

	// A different person follows up on the starter's topic with a voice note.
	msg := feishu.Message{
		MessageID: "follow-1", RootID: "root1", ChatID: route.ChatID, SenderOpenID: "ou_other",
		Text: "语音补充", CreatedAt: time.Now(),
		Resources: []feishu.Resource{{Key: "vc_voice1", Kind: "audio"}},
	}
	if _, err := a.handleInbound(ctx, route.Bot, msg, false); err != nil {
		t.Fatal(err)
	}

	var sessionUpload string
	for _, r := range daemon.requests() {
		if strings.HasPrefix(r, "POST /api/v1/intakes/sess-live/materials") {
			sessionUpload = r
		}
	}
	if sessionUpload == "" {
		t.Fatalf("no session material upload: %v", daemon.requests())
	}
	if !strings.Contains(sessionUpload, "requester=ou_starter") || strings.Contains(sessionUpload, "requester=ou_other") {
		t.Fatalf("session upload used the wrong requester: %s", sessionUpload)
	}
	if strings.Contains(sessionUpload, "create_key=") {
		t.Fatalf("session upload carried create_key: %s", sessionUpload)
	}
	if !strings.Contains(sessionUpload, "name=voice-note.opus") {
		t.Fatalf("voice upload name missing: %s", sessionUpload)
	}
}

func TestRemoteIntakeDownloadFailureNotifiesPhaseWithoutForwarding(t *testing.T) {
	feishuMock := newMaterialFeishuMock(t)
	feishuMock.fails["img_k1"] = true
	daemon := newMaterialDaemonMock(t)
	a, route, _ := materialAppFixture(t, feishuMock.srv.URL, daemon.srv.URL)
	ctx := t.Context()

	msg := feishu.Message{
		MessageID: "new-root", ChatID: route.ChatID, SenderOpenID: "ou_owner",
		MentionedBot: true, Text: "看这个截图", CreatedAt: time.Now(),
		Resources: []feishu.Resource{{Key: "img_k1", Kind: "image", Name: "截图.png"}},
	}
	if _, err := a.handleInbound(ctx, route.Bot, msg, false); err != nil {
		t.Fatalf("handled failure returned error: %v", err)
	}
	if reqs := daemon.requests(); len(reqs) != 0 {
		t.Fatalf("daemon saw %v on download failure", reqs)
	}
	key := remoteIntakeKey("material-failure/new-root", "download")
	text := materialOutboxText(t, a.Store, key)
	if !strings.Contains(text, "下载") || !strings.Contains(text, "403") {
		t.Fatalf("failure notice = %q, want phase and cause", text)
	}
	if !strings.Contains(text, "重新发送") {
		t.Fatalf("failure notice lacks an action: %q", text)
	}
}

func TestRemoteIntakeUploadFailureNotifiesPhaseWithoutCreate(t *testing.T) {
	feishuMock := newMaterialFeishuMock(t)
	feishuMock.bodies["img_k1"] = materialPNG
	daemon := newMaterialDaemonMock(t)
	daemon.failMaterialUpload = true
	a, route, _ := materialAppFixture(t, feishuMock.srv.URL, daemon.srv.URL)
	ctx := t.Context()

	msg := feishu.Message{
		MessageID: "new-root", ChatID: route.ChatID, SenderOpenID: "ou_owner",
		MentionedBot: true, Text: "看这个截图", CreatedAt: time.Now(),
		Resources: []feishu.Resource{{Key: "img_k1", Kind: "image", Name: "截图.png"}},
	}
	if _, err := a.handleInbound(ctx, route.Bot, msg, false); err != nil {
		t.Fatalf("handled failure returned error: %v", err)
	}
	for _, r := range daemon.requests() {
		if strings.HasPrefix(r, "POST /api/v1/intakes?") || r == "POST /api/v1/intakes" {
			t.Fatalf("create issued despite upload failure: %v", daemon.requests())
		}
	}
	key := remoteIntakeKey("material-failure/new-root", "upload")
	text := materialOutboxText(t, a.Store, key)
	if !strings.Contains(text, "上传") || !strings.Contains(text, "500") {
		t.Fatalf("failure notice = %q, want upload phase and cause", text)
	}
}
