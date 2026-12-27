package integration

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// Issue #973 end to end through the real Server management authentication
// route: a Feishu-created issue with no original Web session, a certified
// Web Console admin adopting and rejecting the open proposal, forged or
// missing management credentials refused, stale and duplicate decisions
// inert, and the live body reread from the host after every decision.

// feishuProposal973 creates an issue the way the Feishu channel does — no
// Web conversation, no original Web session — and has the Lead propose a
// body correction on its claim. It returns the issue id and the open
// proposal token the channels displayed.
func feishuProposal973(t *testing.T, desk *server.Server, base, srvURL string) (string, string) {
	t.Helper()
	ctx := t.Context()
	i, err := desk.Create(ctx, "example", base, base+"正文", "feishu-973-"+base)
	if err != nil {
		t.Fatal(err)
	}
	j, err := desk.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != i.ID {
		t.Fatal(err, j)
	}
	newBody := base + "正文\n修正后的验收"
	cli := node.NewClient(srvURL, "exec", j.Claim, t.TempDir())
	if err := cli.Propose(ctx, p.Proposal{Title: base + "（修正）", Body: newBody, Reason: "验收标准需要修正", Digest: j.Digest}); err != nil {
		t.Fatal(err)
	}
	it := pollItem(t, desk, "example", i.ID, func(it p.Item) bool { return it.Proposal != nil })
	if it.Proposal.ID == "" {
		t.Fatalf("open proposal must carry a token: %+v", it.Proposal)
	}
	return i.ID, it.Proposal.ID
}

func TestAdminBodyDecisionAcrossChannels973(t *testing.T) {
	pr := repo(t)
	desk, h := open(t, pr, t.TempDir())
	ui, err := connector.New(desk, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	desk.EnableConsoleLogin()
	srv := httptest.NewServer(desk.Handler("exec", "admin", "pw", ui))
	t.Cleanup(srv.Close)
	console := func(method, path, payload, user, pw string) (*http.Response, []byte) {
		t.Helper()
		req, e := http.NewRequest(method, srv.URL+path, strings.NewReader(payload))
		if e != nil {
			t.Fatal(e)
		}
		req.SetBasicAuth(user, pw)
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
	ctx := t.Context()

	// Adopt: the admin accepts the open proposal of a Feishu-created issue.
	id, token := feishuProposal973(t, desk, "分页导出", srv.URL)
	// Forged or missing management credentials never reach the decision.
	if res, _ := console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id+`","accept":true,"digest":"`+token+`"}`, "admin", "wrong"); res.StatusCode != 401 {
		t.Fatalf("wrong management password must 401, got %d", res.StatusCode)
	}
	if res, _ := console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id+`","accept":true,"digest":"stale-token"}`, "admin", "pw"); res.StatusCode != 409 {
		t.Fatalf("stale proposal token must 409, got %d", res.StatusCode)
	}
	if got, e := h.Get(ctx, id); e != nil || got.Body != "分页导出正文" {
		t.Fatalf("refused entries must not touch the body: %+v %v", got, e)
	}
	res, raw := console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id+`","accept":true,"digest":"`+token+`"}`, "admin", "pw")
	if res.StatusCode != 200 {
		t.Fatalf("admin adopt: %d %s", res.StatusCode, raw)
	}
	got, e := h.Get(ctx, id)
	if e != nil || got.Title != "分页导出（修正）" || got.Body != "分页导出正文\n修正后的验收" {
		t.Fatalf("the adopted correction must be the live body exactly: %+v %v", got, e)
	}
	it := pollItem(t, desk, "example", id, func(it p.Item) bool { return it.Proposal == nil })
	if it.Issue.Body != got.Body {
		t.Fatalf("the console must show the adopted body: %+v", it.Issue)
	}
	// A duplicate submission finds no open proposal and writes nothing.
	if res, _ := console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id+`","accept":true,"digest":"`+token+`"}`, "admin", "pw"); res.StatusCode != 409 {
		t.Fatalf("duplicate adopt must 409, got %d", res.StatusCode)
	}

	// Reject: the body stays as it is, the proposal is cleared.
	id2, token2 := feishuProposal973(t, desk, "暗色模式", srv.URL)
	res, raw = console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id2+`","accept":false,"digest":"`+token2+`","text":"按当前正文继续"}`, "admin", "pw")
	if res.StatusCode != 200 {
		t.Fatalf("admin reject: %d %s", res.StatusCode, raw)
	}
	if got, e := h.Get(ctx, id2); e != nil || got.Title != "暗色模式" || got.Body != "暗色模式正文" {
		t.Fatalf("a rejection must keep the original body: %+v %v", got, e)
	}
	it2 := pollItem(t, desk, "example", id2, func(it p.Item) bool { return it.Proposal == nil })
	cs, e := h.Comments(ctx, id2)
	if e != nil || len(cs) == 0 || !strings.Contains(cs[len(cs)-1].Text, "按当前正文继续") {
		t.Fatalf("the rejection must be recorded on the thread: %+v %v %s", cs, e, it2.Issue.Body)
	}
}
