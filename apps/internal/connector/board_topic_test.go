package connector

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type topicMockDesk struct {
	*mockDesk
	topicMu  sync.Mutex
	topicErr error
	topics   []protocol.BoardTopicRequest
}

func (d *topicMockDesk) CreateBoardTopic(_ context.Context, req protocol.BoardTopicRequest) (protocol.Post, error) {
	d.topicMu.Lock()
	defer d.topicMu.Unlock()
	d.topics = append(d.topics, req)
	if d.topicErr != nil {
		return protocol.Post{}, d.topicErr
	}
	expires := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	return protocol.Post{
		BoardRequest:  protocol.BoardRequest{ID: "human-topic-1", Agent: "human", Role: "human", Op: "post", Text: req.Text},
		Time:          time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
		Project:       req.Project,
		AuthorDisplay: "human",
		Pinned:        true,
		PinnedAt:      time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
		PinExpiresAt:  expires,
	}, nil
}

func TestBoardTopicConsoleContract(t *testing.T) {
	desk := &topicMockDesk{mockDesk: newMockDesk()}
	h, err := New(desk, testConfig(t, `目标分支？`))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)

	// Unsupported desk capability answers 501 through the plain mock server.
	plain := newClient(t, newTestServer(t, nil, ""))
	if res, raw := plain.do("POST", "/api/posts/topic", "application/json", `{"project":"demo","text":"x"}`, "alice"); res.StatusCode != http.StatusNotImplemented || !strings.Contains(string(raw), `"error"`) {
		t.Fatalf("plain desk topic: status %d body %s", res.StatusCode, raw)
	}

	// Non-JSON, cross-site, and wrong-method guards match the console contract.
	if res, _ := c.do("POST", "/api/posts/topic", "application/x-www-form-urlencoded", "project=demo", "alice"); res.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("form topic status: %d", res.StatusCode)
	}
	req, err := http.NewRequest("POST", srv.URL+"/api/posts/topic", strings.NewReader(`{"project":"demo","text":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.SetBasicAuth("alice", "pw")
	cross, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cross.Body.Close()
	if cross.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site topic status: %d", cross.StatusCode)
	}
	if res, _ := c.do("GET", "/api/posts/topic", "", "", "alice"); res.StatusCode != http.StatusMethodNotAllowed || res.Header.Get("Allow") != "POST" {
		t.Fatalf("GET topic status: %d allow=%q", res.StatusCode, res.Header.Get("Allow"))
	}

	// The connector only rejects malformed wire bodies before reaching the
	// desk; semantic validation is owned by the Server.
	for _, body := range []string{
		`{`,
		`{"project":"demo","text":"x"} trailing`,
		`{"project":"demo","text":"x","extra":1}`,
		`{"project":"demo","text":"x","ttl_hours":"24"}`,
		`{"project":"demo","text":"x","ttl_hours":null}`,
	} {
		if res, raw := c.do("POST", "/api/posts/topic", "application/json", body, "alice"); res.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), `"error"`) {
			t.Fatalf("expected 400 for %s, got %d %s", body, res.StatusCode, raw)
		}
	}
	desk.topicMu.Lock()
	if len(desk.topics) != 0 {
		t.Fatalf("malformed wire requests reached the desk: %+v", desk.topics)
	}
	desk.topicMu.Unlock()

	// Omitted ttl_hours passes through nil (Server supplies the 24h default)
	// and success is the direct Post, not a {post:...} wrapper.
	res, raw := c.do("POST", "/api/posts/topic", "application/json", `{"project":"demo","text":"open topic"}`, "alice")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("valid topic status: %d %s", res.StatusCode, raw)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if _, wrapped := envelope["post"]; wrapped {
		t.Fatalf("topic response must be direct Post: %s", raw)
	}
	var post protocol.Post
	if err := json.Unmarshal(raw, &post); err != nil || post.Role != "human" || post.Project != "demo" || post.Text != "open topic" || !post.Pinned || post.PinExpiresAt == "" {
		t.Fatalf("topic response mismatch: %s (%v)", raw, err)
	}
	desk.topicMu.Lock()
	if len(desk.topics) != 1 || desk.topics[0].Project != "demo" || desk.topics[0].Text != "open topic" || desk.topics[0].TTLHours != nil {
		t.Fatalf("omitted ttl must stay nil: %+v", desk.topics)
	}
	desk.topicMu.Unlock()

	ttl := 48.0
	if res, raw := c.do("POST", "/api/posts/topic", "application/json", `{"project":"demo","text":"max","ttl_hours":48}`, "alice"); res.StatusCode != http.StatusOK {
		t.Fatalf("48h topic status: %d %s", res.StatusCode, raw)
	}
	desk.topicMu.Lock()
	if len(desk.topics) != 2 || desk.topics[1].TTLHours == nil || *desk.topics[1].TTLHours != ttl {
		t.Fatalf("explicit ttl not forwarded: %+v", desk.topics[1])
	}
	desk.topicMu.Unlock()

	// Semantically invalid field values are forwarded verbatim: the Server
	// stays the single source of truth for project, text and TTL rules.
	desk.topicMu.Lock()
	desk.topics = nil
	desk.topicMu.Unlock()
	for _, body := range []string{
		`{"project":"","text":"x"}`,
		`{"project":"demo","text":""}`,
		`{"project":"demo","text":"x","ttl_hours":0}`,
		`{"project":"demo","text":"x","ttl_hours":-2}`,
		`{"project":"demo","text":"x","ttl_hours":48.001}`,
	} {
		if res, raw := c.do("POST", "/api/posts/topic", "application/json", body, "alice"); res.StatusCode != http.StatusOK {
			t.Fatalf("semantic request %s must be forwarded to the desk, got %d %s", body, res.StatusCode, raw)
		}
	}
	desk.topicMu.Lock()
	if len(desk.topics) != 5 {
		t.Fatalf("semantic requests not forwarded: %+v", desk.topics)
	}
	desk.topicMu.Unlock()

	// Desk failures map to clear statuses and redact secrets.
	cases := []struct {
		err  error
		code int
	}{
		{os.ErrNotExist, http.StatusNotFound},
		{os.ErrPermission, http.StatusForbidden},
		{os.ErrInvalid, http.StatusBadRequest},
		{errors.New("failed with secret=abc123"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		desk.topicMu.Lock()
		desk.topicErr = tc.err
		desk.topicMu.Unlock()
		res, raw := c.do("POST", "/api/posts/topic", "application/json", `{"project":"demo","text":"fail"}`, "alice")
		if res.StatusCode != tc.code || !strings.Contains(string(raw), `"error"`) {
			t.Fatalf("desk error %v: status %d body %s", tc.err, res.StatusCode, raw)
		}
		if strings.Contains(string(raw), "abc123") {
			t.Fatalf("desk error leaked secret: %s", raw)
		}
	}
}
