package connector

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Web and each socket group have an independent store (and can all have
// conversation c1) but share one callback endpoint, including after restart.
func TestIntakeArchiveSharedSocketRegistry(t *testing.T) {
	root := t.TempDir()
	desk := newArchiveMockDesk()
	var rounds []dialog.Request
	start := func() (string, *Engine, map[string]*feishuHub) {
		cfg := archiveTestConfig(t, root, func(_ context.Context, q dialog.Request) (dialog.Response, error) {
			rounds = append(rounds, q)
			return dialog.Response{Question: "收到"}, nil
		})
		cfg.Feishu = FeishuConfig{}
		web := newArchiveHandler(t, desk, cfg)
		socket := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{
			"A": {Project: "demo"}, "B": {Project: "demo"},
		}}
		hubs, err := socketRoutes(desk, web.cfg, socket, "secret")
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(cfg.Registry)
		t.Cleanup(srv.Close)
		return srv.URL, web.eng, hubs
	}
	url, web, hubs := start()
	ctx := t.Context()
	if _, err := web.Talk(ctx, TalkInput{User: "web:basic:alice", Project: "demo", Text: "截图"}); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{"A", "B"} {
		if _, err := hubs[chat].eng.TalkByFeishu(ctx, FeishuRef{Chat: chat, Root: "root"}, "alice", "需求"); err != nil {
			t.Fatal(err)
		}
	}
	if len(rounds) != 3 {
		t.Fatalf("got %d rounds, want 3", len(rounds))
	}
	for _, phase := range []string{"live", "restart"} {
		if phase == "restart" {
			url, _, _ = start()
		}
		for i, q := range rounds {
			name := []string{"web", "A", "B"}[i]
			t.Run(phase+"/"+name, func(t *testing.T) {
				client := intakeapi.NewArchiveClient(url, "intake-test-only", q.ArchiveToken)
				att, err := client.ArchiveAttachment(ctx, "native", protocol.IntakeAttachmentMeta{Name: "session.jsonl"}, strings.NewReader(name))
				if err != nil {
					t.Fatalf("native upload: %+v", err)
				}
				got, err := client.ArchiveAttachmentBytes(ctx, att.Digest)
				if err != nil || string(got) != name {
					t.Fatalf("native read: %q %v", got, err)
				}
				other := intakeapi.NewArchiveClient(url, "intake-test-only", rounds[(i+1)%len(rounds)].ArchiveToken)
				var failure *intakeapi.Failure
				if _, err := other.ArchiveAttachmentBytes(ctx, att.Digest); !errors.As(err, &failure) || failure.Reason != "upstream HTTP 403" {
					t.Fatalf("foreign read: %v", err)
				}
			})
		}
	}
	if desk.uploads != 3 {
		t.Fatalf("got %d uploads after replay, want 3", desk.uploads)
	}
}

// Exercise the same durable Intake queue as the background retry loop.
// Once the Server returns, no new user turn or model invocation is required.
func TestIntakeArchiveWebNativeDrainWithSocket(t *testing.T) {
	root, spool := t.TempDir(), t.TempDir()
	desk := newArchiveMockDesk()
	start := func() (*Handler, intake.Config) {
		cfg := archiveTestConfig(t, root, nil)
		cfg.Feishu = FeishuConfig{}
		callback := httptest.NewServer(cfg.Registry)
		t.Cleanup(callback.Close)
		ic := intake.Config{Server: callback.URL, DataDir: spool, ModelTimeout: 10, Model: []string{
			writeScript(t, "pi", `set -eu
cat >/dev/null
mkdir -p "$PI_CODING_AGENT_DIR/sessions"
id=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--session-id" ] && [ $# -ge 2 ]; then id="$2"; fi
  shift
done
[ -n "$id" ]
printf '{"type":"session","id":"%s"}\n' "$id" > "$PI_CODING_AGENT_DIR/sessions/$id.jsonl"
echo received`), "-p",
		}}
		svc := httptest.NewServer(intake.Handler(ic, cfg.Token))
		t.Cleanup(svc.Close)
		cfg.Intake.URL = svc.URL
		web := newArchiveHandler(t, desk, cfg)
		socket := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{"A": {Project: "demo"}}}
		if _, err := socketRoutes(desk, web.cfg, socket, "secret"); err != nil {
			t.Fatal(err)
		}
		return web, ic
	}
	desk.setFail(true)
	web, _ := start()
	turn, err := web.eng.Talk(t.Context(), TalkInput{User: "web:basic:alice", Project: "demo", Text: "截图"})
	if err != nil {
		t.Fatal(err)
	}
	desk.setFail(false)
	restarted, ic := start()
	if n := intake.DrainPending(t.Context(), ic, "intake-test-only"); n != 1 {
		t.Fatalf("handed off %d pending calls, want 1", n)
	}
	if n := intake.DrainPending(t.Context(), ic, "intake-test-only"); n != 0 {
		t.Fatalf("replayed %d confirmed calls", n)
	}
	scope, ok := restarted.eng.ownerArchiveScope(turn.ConversationID, "web:basic:alice")
	if !ok {
		t.Fatal("lost web scope")
	}
	rows, err := desk.IntakeRecords(t.Context(), protocol.IntakeArchiveFilter{Scope: scope, Kind: protocol.IntakeKindCall})
	if err != nil || len(rows) != 1 || rows[0].Call == nil || len(rows[0].Call.Native) != 1 {
		t.Fatalf("missing call or native session: %+v %v", rows, err)
	}
	b, err := desk.IntakeAttachment(t.Context(), scope, rows[0].Call.Native[0].Digest)
	if err != nil {
		t.Fatalf("native original: %v", err)
	}
	var native map[string]any
	if json.Unmarshal(b, &native) != nil || native["type"] != "session" || native["id"] == "" {
		t.Fatalf("native original %q", b)
	}
}
