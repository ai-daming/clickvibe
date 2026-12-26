//go:build workbench

package integration

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// TestWorkbenchServe hosts the same real Server / Intake / temporary Git
// fixture as TestWorkbenchReplies, but keeps it running so a real browser
// can drive the built Web Console entry (apps/web/embed/dist). Run it while
// a browser acceptance script is active:
//
//	WORKBENCH_SERVE_ADDR=127.0.0.1:18081 go test -tags workbench ./integration -run '^TestWorkbenchServe$' -count=1 -v
//
// The test blocks until the go test process is stopped (the acceptance
// runner bounds it with a timeout) or the environment variable is unset.
// The Team side stays idle: the browser acceptance script starts the
// questions itself through POST /fixture/{step}, exactly like the jsdom
// run's Go fixture.
//
// GET /fixture/facts answers the acceptance script's read-back needs with
// repository facts only (issue status, current question, user comments, the
// live claim's received comments) plus the serving candidate's git HEAD, so
// every browser record can cite runtime-proven versions instead of
// hardcoded ones.
func TestWorkbenchServe(t *testing.T) {
	addr := os.Getenv("WORKBENCH_SERVE_ADDR")
	if addr == "" {
		t.Skip("WORKBENCH_SERVE_ADDR not set")
	}
	ctx := t.Context()
	pr := repo(t)
	// A second local project backs the cross-project switching scenario:
	// selections and quotes must never cross projects.
	otherDir := t.TempDir()
	git(t, otherDir, "init", "-b", "main")
	git(t, otherDir, "config", "user.name", "ClickVibe Fixture")
	git(t, otherDir, "config", "user.email", "fixture@example.org")
	git(t, otherDir, "config", "commit.gpgsign", "false")
	git(t, otherDir, "commit", "--allow-empty", "-m", "base")
	other := p.Project{Name: "other", Path: otherDir, Base: "main", Kind: "local", Checks: [][]string{{"test", "-f", "feature.txt"}}}
	otherHost, err := host.Open(other, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prHost, err := host.Open(pr, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desk, err := server.New(t.TempDir(), []p.Project{pr, other}, map[string]p.Host{pr.Name: prHost, other.Name: otherHost}, true)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	// A persisted connector data directory pre-seeded with a 91-day-old
	// unbound web conversation, so the product's own startup sweepArchive
	// (90-day idle gate) performs the real archive before the browser
	// connects — the archived-history recovery scenario (#953) needs a
	// genuinely archived conversation and the idle gate cannot be forced
	// through the API.
	mux.Handle("/", draftConsoleSeed(t, desk, true))
	if host, _, e := net.SplitHostPort(addr); e != nil {
		t.Fatalf("WORKBENCH_SERVE_ADDR must be a loopback address, got %q", addr)
	} else if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Fatalf("WORKBENCH_SERVE_ADDR must be a loopback address, got %q", addr)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	runtime := t.TempDir()
	var mu sync.Mutex
	var live, live2 *node.Client
	var issue, issue2 string
	ask := map[string]p.Comment{
		"pause": {RequestID: "hold-question", Role: "lead", NeedsInput: true, Text: "需要哪种格式？"},
		"ask":   {RequestID: "live-question", Role: "lead", NeedsInput: true, Text: "每页多少条？"},
		// Two coexisting unanswered holds on one claim (#876 replacement
		// semantics): the second ask supersedes the displayed question while
		// the first stays unanswered in the conversation history.
		"ask2": {RequestID: "hold-question-2", Role: "lead", NeedsInput: true, Text: "是否需要附件上传？"},
	}
	advance := func(step string) error {
		// Same live-question holds as the jsdom run (#876): one claim,
		// replacement asks with fresh request ids.
		if live == nil {
			j, e := desk.Claim(ctx)
			if e != nil {
				return e
			}
			if j.Claim == "" {
				return errors.New("claim is empty")
			}
			issue = j.Issue.ID
			live = node.NewClient(srv.URL, "exec", j.Claim, runtime)
		}
		if err := live.Log(ctx, p.Event{Agent: "team", Role: "system", Kind: "start", ID: "team." + step}); err != nil {
			return err
		}
		c, ok := ask[step]
		if !ok {
			if step == "claim2" {
				// A second claim on the unbound issue holds its own Lead
				// question at the same time as the first claim's question,
				// so two tickets owe an answer at once.
				j, e := desk.Claim(ctx)
				if e != nil {
					return e
				}
				if j.Claim == "" {
					return errors.New("second claim is empty")
				}
				issue2 = j.Issue.ID
				if live2 == nil {
					live2 = node.NewClient(srv.URL, "exec", j.Claim, t.TempDir())
				}
				if err := live2.Log(ctx, p.Event{Agent: "team", Role: "system", Kind: "start", ID: "team.claim2"}); err != nil {
					return err
				}
				return live2.Comment(ctx, p.Comment{RequestID: "hold-question-3", Role: "lead", NeedsInput: true, Text: "第二张工单：样式规范由谁确认？"})
			}
			if step != "unbound" {
				return fmt.Errorf("unexpected step %q", step)
			}
			// A plain repository issue with no source conversation: the
			// no-source entry must still show the record and offer a quote.
			i, e := desk.Create(ctx, pr.Name, "导出PDF", "导出PDF格式的报表", "fixture-unbound")
			if e != nil {
				return e
			}
			t.Logf("unbound fixture issue %s created", i.ID)
			return nil
		}
		return live.Comment(ctx, c)
	}
	mux.HandleFunc("POST /fixture/{step}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if err := advance(r.PathValue("step")); err != nil {
			http.Error(w, err.Error(), 500)
		}
	})
	mux.HandleFunc("GET /fixture/facts", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		facts := map[string]any{"head": servingHead(t), "projects": []string{pr.Name, other.Name}}
		if issue == "" {
			writeJSONFix(w, facts)
			return
		}
		it, cs, err := desk.Discussion(r.Context(), pr.Name, issue)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		var users []string
		for _, c := range cs {
			if c.Role == "user" {
				users = append(users, c.Text)
			}
		}
		claim := map[string]any{}
		if live != nil {
			received, err := live.Comments(r.Context())
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			texts := make([]string, 0, len(received))
			for _, c := range received {
				texts = append(texts, c.Text)
			}
			claim["comments"] = texts
		}
		facts["issue"] = map[string]any{"id": issue, "status": it.Status, "question_id": it.QuestionID, "user_comments": users}
		facts["claim"] = claim
		if issue2 != "" {
			it2, cs2, err := desk.Discussion(r.Context(), pr.Name, issue2)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			var users2 []string
			for _, c := range cs2 {
				if c.Role == "user" {
					users2 = append(users2, c.Text)
				}
			}
			facts["issue2"] = map[string]any{"id": issue2, "status": it2.Status, "question_id": it2.QuestionID, "user_comments": users2}
		}
		writeJSONFix(w, facts)
	})
	t.Logf("workbench fixture ready and serving on http://%s", l.Addr())
	<-ctx.Done()
}

// servingHead resolves the git HEAD of the candidate actually serving this
// fixture, derived from this file's location at runtime — never hardcoded.
func servingHead(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return ""
	}
	// apps/integration/serve_workbench_test.go -> repository root.
	root := filepath.Dir(filepath.Dir(filepath.Dir(file)))
	out, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func writeJSONFix(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		return
	}
}

// draftConsoleSeed is draftConsole with a persisted connector data directory
// that is pre-seeded with one 91-day-old unbound web conversation, so the
// product's own startup sweepArchive (90-day idle gate) performs the real
// archive before the browser connects — the archived-history recovery
// scenario needs a genuinely archived conversation.
func draftConsoleSeed(t *testing.T, desk *server.Server, webDiscussion bool) http.Handler {
	t.Helper()
	dataDir := t.TempDir()
	seedArchivedConversation(t, filepath.Join(dataDir, "connector-state.json"))
	token := "intake-integration-test"
	registry := intakeapi.NewRegistry(token)
	mcp := httptest.NewServer(registry)
	t.Cleanup(mcp.Close)
	draftJSON := `{"title":"分页导出","body":"旧的验收正文"}`
	model := []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_draft","arguments":'"$1"'}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 草稿已交给你确认。`, "draft", draftJSON}
	discuss := httptest.NewServer(intake.Handler(intake.Config{DataDir: t.TempDir(), Server: mcp.URL, Model: model, ModelTimeout: 10}, token))
	t.Cleanup(discuss.Close)
	ui, err := connector.New(desk, connector.Config{DataDir: dataDir, Intake: connector.Endpoint{URL: discuss.URL, Timeout: 20}, Token: token, Registry: registry, WebDiscussion: webDiscussion})
	if err != nil {
		t.Fatal(err)
	}
	return desk.Handler("exec", "admin", "pw", ui)
}

// seedArchivedConversation writes one 91-day-old unbound web conversation
// (with its opening user message, so the list shows a searchable title)
// straight into the connector store file; the store path for a configured
// DataDir is <DataDir>/connector-state.json.
func seedArchivedConversation(t *testing.T, path string) {
	t.Helper()
	old := time.Now().AddDate(0, 0, -91).UTC().Format(time.RFC3339Nano)
	state := map[string]any{
		"convs": map[string]any{
			"arch-legacy": map[string]any{
				"id": "arch-legacy", "kind": "web", "user": "web:basic:admin", "project": "example",
				"updated_at": old,
				"messages": []map[string]any{
					{"at": old, "role": "user", "text": "旧需求：登录页记住我（归档找回验收）"},
				},
				"drafts": []any{}, "confirms": map[string]any{}, "delivery": map[string]bool{},
				"next_version": 1, "reused": false, "confirmable": 0,
			},
		},
	}
	b, err := json.MarshalIndent(state, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}
