package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// webDiscussion opts the Web channel into continued discussion (#952):
// the workbench fixture needs the bound conversation's composer to keep
// reaching the assistant after the issue binding; the plain proposal test
// passes false and keeps the legacy view. An optional seeded dataDir hands
// the connector a persisted data directory that was prepared before the
// handler assembly (the archive-recovery fixture); without it the connector
// runs in memory, as before.
func draftConsole(t *testing.T, desk *server.Server, webDiscussion bool, seededDataDir ...string) http.Handler {
	t.Helper()
	// A real requirement session backs the discussion: the model hands the
	// draft to the user, and only the user's explicit confirmation creates
	// the issue bound to that session.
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
	dataDir := t.TempDir()
	if len(seededDataDir) > 0 && seededDataDir[0] != "" {
		dataDir = seededDataDir[0]
	}
	ui, err := connector.New(desk, connector.Config{DataDir: dataDir, Intake: connector.Endpoint{URL: discuss.URL, Timeout: 20}, Token: token, Registry: registry, WebDiscussion: webDiscussion})
	if err != nil {
		t.Fatal(err)
	}
	return desk.Handler("exec", "admin", "pw", ui)
}

// The full proposer chain on a real local GitSocial service: the original
// proposer creates the issue through the Web console entry, the Lead proposes
// a body correction on its claim, and only the proposer's explicit Web
// confirmation changes the body in GitSocial. The generic action endpoint and
// requests without an explicit accept or proposal token are all refused.
func TestBodyProposalProposerChainOnLocal(t *testing.T) {
	ctx := t.Context()
	pr := repo(t)
	desk, h := open(t, pr, t.TempDir())
	srv := httptest.NewServer(draftConsole(t, desk, false))
	defer srv.Close()

	// The console identity is the deployment's single authenticated user; the
	// parent server validates it before the connector sees the request.
	console := func(method, path, payload string) (*http.Response, []byte) {
		t.Helper()
		req, e := http.NewRequest(method, srv.URL+path, bytes.NewBufferString(payload))
		if e != nil {
			t.Fatal(e)
		}
		req.SetBasicAuth("admin", "pw")
		req.Header.Set("Content-Type", "application/json")
		res, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		var buf bytes.Buffer
		if _, e := buf.ReadFrom(res.Body); e != nil {
			t.Fatal(e)
		}
		return res, buf.Bytes()
	}

	// The original proposer creates the issue through the requirement
	// session: discuss, then confirm the draft; the binding lives in the
	// connector session, not in the request body.
	res, body := console("POST", "/api/conversations/talk", `{"project":"example","text":"分页导出需要修复"}`)
	if res.StatusCode != 200 {
		t.Fatalf("talk: %d %s", res.StatusCode, body)
	}
	var turn struct {
		ConversationID string `json:"conversation_id"`
		Draft          *struct {
			Version int `json:"version"`
		} `json:"draft"`
	}
	if e := json.Unmarshal(body, &turn); e != nil || turn.ConversationID == "" || turn.Draft == nil || turn.Draft.Version != 1 {
		t.Fatalf("talk response: %s %v", body, e)
	}
	res, body = console("POST", "/api/conversations/confirm", `{"conversation_id":"`+turn.ConversationID+`","version":1}`)
	if res.StatusCode != 200 {
		t.Fatalf("confirm: %d %s", res.StatusCode, body)
	}
	var created struct {
		Issue struct {
			ID string `json:"id"`
		} `json:"issue"`
	}
	if e := json.Unmarshal(body, &created); e != nil || created.Issue.ID == "" {
		t.Fatalf("confirm response: %s %v", body, e)
	}

	// The Lead claims the issue and proposes the correction on its claim.
	j, e := desk.Claim(ctx)
	if e != nil || j.Claim == "" {
		t.Fatal(e, j)
	}
	if j.Issue.ID != created.Issue.ID {
		t.Fatalf("claimed the wrong issue: %+v", j)
	}
	cli := node.NewClient(srv.URL, "exec", j.Claim, t.TempDir())
	const newBody = "## Acceptance Criteria\n- [ ] 导出所有符合条件的订单"
	if e := cli.Propose(ctx, p.Proposal{Title: "分页导出（修正验收）", Body: newBody, Reason: "验收标准需要修正", Digest: j.Digest}); e != nil {
		t.Fatal(e)
	}

	// The item shows the proposal with before, after and a decision token.
	it := pollItem(t, desk, pr.Name, created.Issue.ID, func(it p.Item) bool { return it.Proposal != nil })
	if it.Proposal.ID == "" || it.Proposal.Body != newBody {
		t.Fatalf("proposal visible to the channels: %+v", it.Proposal)
	}
	if it.Issue.Body != "旧的验收正文" {
		t.Fatalf("the current body must stay readable: %+v", it.Issue)
	}

	decide := `{"project":"example","issue":"` + created.Issue.ID + `","accept":true,"digest":"` + it.Proposal.ID + `"}`
	// The generic action endpoint never decides body proposals.
	if res, _ = console("POST", "/api/actions", `{"project":"example","issue":"`+created.Issue.ID+`","action":"adopt_body"}`); res.StatusCode != 400 {
		t.Fatalf("generic adopt_body must be refused, got %d", res.StatusCode)
	}
	// A request without an explicit accept is never a rejection.
	if res, _ = console("POST", "/api/issues/body", `{"project":"example","issue":"`+created.Issue.ID+`","digest":"`+it.Proposal.ID+`"}`); res.StatusCode != 400 {
		t.Fatalf("missing accept must 400, got %d", res.StatusCode)
	}
	// A decision without the proposal token cannot act blind.
	if res, _ = console("POST", "/api/issues/body", `{"project":"example","issue":"`+created.Issue.ID+`","accept":true}`); res.StatusCode != 400 {
		t.Fatalf("missing digest must 400, got %d", res.StatusCode)
	}
	if got, e := h.Get(ctx, created.Issue.ID); e != nil || got.Body != "旧的验收正文" {
		t.Fatalf("refused entries must not touch GitSocial: %+v %v", got, e)
	}

	// The original proposer confirms: GitSocial actually changes.
	if res, body = console("POST", "/api/issues/body", decide); res.StatusCode != 200 {
		t.Fatalf("proposer confirm: %d %s", res.StatusCode, body)
	}
	got, e := h.Get(ctx, created.Issue.ID)
	if e != nil || got.Body != newBody || got.Title != "分页导出（修正验收）" {
		t.Fatalf("the confirmed correction must land in GitSocial: %+v %v", got, e)
	}
	cs, e := h.Comments(ctx, created.Issue.ID)
	if e != nil || len(cs) == 0 || cs[len(cs)-1].Role != "user" || !strings.Contains(cs[len(cs)-1].Text, "已确认采纳正文修改提案") {
		t.Fatalf("the adoption must be recorded on the thread: %+v %v", cs, e)
	}
	// The handed-over material carries the corrected body, no proposal left.
	it = pollItem(t, desk, pr.Name, created.Issue.ID, func(it p.Item) bool { return it.Proposal == nil })
	if it.Issue.Body != newBody {
		t.Fatalf("the takeover material must show the corrected body: %+v", it.Issue)
	}
}

// pollItem waits until the item matches or times out; channel notifications
// run asynchronously from the desk decision.
func pollItem(t *testing.T, desk *server.Server, project, issue string, ok func(p.Item) bool) p.Item {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		it, e := desk.Item(t.Context(), project, issue)
		if e != nil {
			t.Fatal(e)
		}
		if ok(it) {
			return it
		}
		if time.Now().After(deadline) {
			t.Fatalf("item never matched: %+v", it)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
