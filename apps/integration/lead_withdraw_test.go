package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Reproduce #951 through the Runner, MCP, execution API and local Git host.
// The only human input is an ordinary answer to the original question.
func TestLeadWithdrawProposalToMerge(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	pr := repo(t)
	archive := t.TempDir()
	desk, h := open(t, pr, archive)
	issue, err := desk.Create(ctx, pr.Name, "automatic", "implement feature.txt", "withdraw-951")
	if err != nil {
		t.Fatal(err)
	}
	handler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())
	var asks, withdrawals atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
		switch r.URL.Path {
		case "/api/v1/exec/comment":
			if r.URL.Query().Get("needs_input") != "1" {
				return
			}
			if asks.Add(1) != 1 {
				t.Error("asked for a second confirmation")
				cancel()
				return
			}
			it, err := desk.Item(ctx, pr.Name, issue.ID)
			if err != nil || it.Proposal == nil || it.QuestionID == "" {
				t.Errorf("missing proposal or ask: %+v %v", it, err)
				cancel()
				return
			}
			if err := desk.Act(ctx, p.Action{Project: pr.Name, Issue: issue.ID, Action: "reply", ExpectedWaitID: &it.QuestionID, Text: "keep automatic", RequestID: "reply-951"}); err != nil {
				t.Error(err)
				cancel()
			}
		case "/api/v1/exec/withdraw-proposal":
			withdrawals.Add(1)
		}
	}))
	defer srv.Close()
	models := reviewRunnerModels(t, t.TempDir(), `
if ! test -f "$TMPDIR/proposed"; then
 touch "$TMPDIR/proposed"
 curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"cv_needs_input","arguments":{"summary":"Switch to manual?","proposed_title":"manual","proposed_body":"manual handling"}}}' "$CLICKVIBE_MCP" >/dev/null
 exit 0
elif ! test -f "$TMPDIR/assigned"; then
 grep -q 'keep automatic' "$in"
 grep -q 'Pending body proposal' "$in"
 curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"cv_withdraw_proposal","arguments":{}}}' "$CLICKVIBE_MCP" | grep -q 'Proposal withdrawn'
fi`, "echo automatic > feature.txt", "verified")
	cfg := node.Config{Server: srv.URL, Runtime: t.TempDir(), Capacity: 1, Models: models}
	if err := node.Serve(ctx, cfg, "secret", "", true, team.Run); err != nil {
		t.Fatal(err)
	}
	it, err := desk.Item(ctx, pr.Name, issue.ID)
	if err != nil || it.Proposal != nil || asks.Load() != 1 || withdrawals.Load() != 1 || !it.PR.Merged {
		t.Fatalf("asks=%d withdrawals=%d item=%+v err=%v", asks.Load(), withdrawals.Load(), it, err)
	}
	got, err := h.Get(ctx, issue.ID)
	if err != nil || got.Title != issue.Title || got.Body != issue.Body || !got.Closed || git(t, pr.Path, "show", "main:feature.txt") != "automatic" {
		t.Fatalf("delivery: %+v %v", got, err)
	}
}
