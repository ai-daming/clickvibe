package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"golang.org/x/net/websocket"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

func TestChannelObservations(t *testing.T) {
	web, err := New(newMockDesk(), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if c := web.ChannelStatus(); c.Intake.State != "disabled" || c.Feishu.State != "disabled" {
		t.Fatal(c)
	}
	responses := make(chan string, 2)
	responses <- `{}`
	responses <- `{"Question":"private answer"}`
	close(responses)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, <-responses)
	}))
	defer upstream.Close()
	cfg := Config{Intake: Endpoint{URL: upstream.URL}, Registry: intakeapi.NewRegistry("secret"), Token: "secret"}
	web, err = New(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	socket := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{"g": {Project: "demo"}}}
	groups, err := socketRoutes(web.eng.desk, web.cfg, socket, "socket-key")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := web.eng.Talk(t.Context(), TalkInput{Project: "demo", User: "web", Text: "private"}); err != unavailable {
		t.Fatal("expected invalid response", err)
	}
	if c := web.ChannelStatus(); c.Intake.State != "error" || c.Intake.At == nil {
		t.Fatal("invalid response reported as healthy", c)
	}
	group := groups["g"].eng
	turn, err := group.TalkByFeishu(t.Context(), FeishuRef{Chat: "g", Root: "thread"}, "user", "private question")
	if err != nil || turn.Reply != "private answer" {
		t.Fatal(turn, err)
	}
	c := web.ChannelStatus()
	if c.Intake.State != "ok" || c.Intake.At == nil {
		t.Fatal(c)
	}
	raw, err := json.Marshal(c)
	if err != nil || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "secret") {
		t.Fatal("unexpected channel data", err)
	}
}

// Exercise the SDK callbacks against a local gateway, without an app or
// external network. Hold the connection until the console sees it.
func TestSocketConnectionStatus(t *testing.T) {
	web, err := New(newMockDesk(), Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	drop := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc(larkws.GenEndpointUri, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"code":0,"data":{"URL":"ws://%s/connect?service_id=1"}}`, r.Host)
	})
	mux.Handle("/connect", websocket.Server{Handler: func(c *websocket.Conn) {
		select {
		case <-drop:
		case <-ctx.Done():
		}
	}})
	gateway := httptest.NewServer(mux)
	defer gateway.Close()
	cfg := SocketConfig{AppID: "local"}
	client := cfg.socketClient(nil, "socket-secret", web.cfg.health)
	larkws.WithDomain(gateway.URL)(client)
	larkws.WithAutoReconnect(false)(client)
	done := make(chan error, 1)
	go func() { done <- client.Start(ctx) }()
	for web.ChannelStatus().Feishu.State != "connected" {
		select {
		case err := <-done:
			t.Fatal("did not connect", err)
		case <-ctx.Done():
			t.Fatal("no ready callback")
		case <-time.After(10 * time.Millisecond):
		}
	}
	close(drop)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("socket stayed open")
	}
	if c := web.ChannelStatus().Feishu; c.State != "disconnected" || c.At == nil {
		t.Fatal(c)
	}
}
