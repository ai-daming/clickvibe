package intake

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// readyScript calls cv_ready once and then answers in plain text, like a
// model that judged the scope converged without drafting anything.
func readyScript() []string {
	return []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ready","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
printf '%s' '范围已经清楚，可以点「开始开发」。'`}
}

func TestReadyMarksConvergedRound(t *testing.T) {
	m := &modelRunner{argv: readyScript(), timeout: 10 * time.Second}
	actions := &chatActions{}
	out, err := m.discuss(t.Context(), "prompt", "对，就这样", nil, nil, actions, nil, nil)
	if err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if !out.Ready || out.Title != "" || out.Create || out.Question == "" {
		t.Fatalf("expected converged plain reply, got %+v", out)
	}
	// The round's own action request suppresses the button offer.
	blocked := &chatActions{pending: &draft{Title: "t", Body: "b"}}
	out, err = m.discuss(t.Context(), "prompt", "对", nil, nil, blocked, nil, nil)
	if err != nil || out.Ready {
		t.Fatalf("pending draft round must not offer start, got %+v err=%v", out, err)
	}
}

// The served tools/list must advertise cv_ready exactly once: source.go and
// model.go both touch the tool set, a duplicate registration would show twice.
func TestToolsListServesCvReadyOnce(t *testing.T) {
	m := &modelRunner{argv: []string{"/bin/sh", "-c", `n=$(curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' "$CLICKVIBE_MCP" | grep -o '"name":"cv_ready"' | wc -l)
[ "$n" -eq 1 ] || exit 23`}, timeout: 10 * time.Second}
	if _, err := m.discuss(t.Context(), "prompt", "对", nil, nil, &chatActions{}, nil, nil); err != nil {
		t.Fatalf("discuss: %v", err)
	}
}

func TestDraftRoundIsNotReady(t *testing.T) {
	m := &modelRunner{argv: draftScript(testDraftJSON), timeout: 10 * time.Second}
	out, err := m.discuss(t.Context(), "prompt", "预览一下", nil, nil, &chatActions{}, nil, nil)
	if err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if out.Ready || out.Title == "" {
		t.Fatalf("draft round must not be Ready, got %+v", out)
	}
}

// createScript calls cv_create_issue with the shared draft and records the
// whole prompt it was given, so tests can inspect the injected instruction.
func createScript(promptPath string) []string {
	return []string{"/bin/sh", "-c", `cat > "$2"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_create_issue","arguments":'"$1"'}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 已提交建单请求。`, "create", testDraftJSON, promptPath}
}

func TestStartButtonAuthorizesCreateWithoutRecheck(t *testing.T) {
	promptFile := filepath.Join(t.TempDir(), "prompt.txt")
	m := &modelRunner{argv: createScript(promptFile), timeout: 10 * time.Second}
	actions := &chatActions{authorized: true}
	// The button click carries no new words; the natural-language re-check
	// would refuse empty text, so only the explicit authorization path can
	// produce this create.
	out, err := m.discuss(t.Context(), "prompt", "", nil, nil, actions, nil, nil)
	if err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if !out.Create || out.Title == "" {
		t.Fatalf("expected authorized create, got %+v", out)
	}
	raw, err := os.ReadFile(promptFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "# 本轮授权") || !strings.Contains(string(raw), "cv_create_issue") {
		t.Fatalf("prompt missing button authorization instruction: %s", raw)
	}
	// The converged marker must not leak into a create round.
	if out.Ready {
		t.Fatalf("create round must not be Ready: %+v", out)
	}
}

func TestEmptyTextWithoutButtonStaysDiscussion(t *testing.T) {
	promptFile := filepath.Join(t.TempDir(), "prompt.txt")
	m := &modelRunner{argv: createScript(promptFile), timeout: 10 * time.Second}
	out, err := m.discuss(t.Context(), "prompt", "", nil, nil, &chatActions{}, nil, nil)
	if err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if out.Create || out.Title != "" || out.Question != "我们继续讨论，暂时没有建单。" {
		t.Fatalf("empty text must not authorize a create, got %+v", out)
	}
}

func TestDiscussRejectsStartWithConfirmOrNoMessages(t *testing.T) {
	for _, body := range []string{
		`{"scope":"s","project":"p","next_version":1,"start":true}`,
		`{"scope":"s","project":"p","next_version":1,"start":true,"confirm":true,"pending":{"version":1,"title":"t","body":"b"}}`,
	} {
		r := httptest.NewRequest("POST", "/v1/discuss", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer private")
		w := httptest.NewRecorder()
		Handler(Config{}, "private").ServeHTTP(w, r)
		if w.Code != 400 || w.Body.Len() != 0 {
			t.Fatalf("body %s: got %d %q", body, w.Code, w.Body.String())
		}
	}
}
