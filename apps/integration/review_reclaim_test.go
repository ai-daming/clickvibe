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
)

// Lose the bundle request after the first Runner has archived its ready
// result. The candidate ref already exists, as it does on a resumed PR.
func TestReclaimArchivedApproval(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pr, archive := repo(t), t.TempDir()
	desk, _ := open(t, pr, archive)
	issue, err := desk.Create(ctx, pr.Name, "restore delivery", "feature.txt", "review-reclaim")
	if err != nil {
		t.Fatal(err)
	}
	seed, err := desk.Claim(ctx)
	if err != nil || seed.Claim == "" {
		t.Fatal("seed claim", err)
	}
	head := featureResult(t, seed).Head
	expireLeaseFile(t, archive, seed.Claim)
	desk, _ = open(t, pr, archive)
	handler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())
	var interrupted atomic.Bool
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/"+p.ExecBundlePath {
			interrupted.Store(true)
			http.Error(w, "lost before submission", 422)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer first.Close()
	bin := t.TempDir()
	models := reviewRunnerModels(t, bin, "touch \"$TMPDIR/assigned\"", "exit 21", "verified feature")
	models.Reviewer = fake(t, bin, "approve", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"verified feature","evidence":"feature.txt exists and contains complete"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	cfg := node.Config{Server: first.URL, Runtime: t.TempDir(), Capacity: 1, PollSeconds: 1, Models: models}
	cap := &reviewJobCapture{}
	err = node.Serve(ctx, cfg, "secret", "", true, cap.run)
	if err == nil || !interrupted.Load() {
		t.Fatalf("expected interrupted bundle: %v", err)
	}
	before := reviewHistory(t, first.URL, pr.Name, issue.ID)
	if len(before) != 1 || before[0].Head != head || before[0].Decision != "approve" {
		t.Fatalf("initial approval: %+v", before)
	}
	first.Close()
	expireLeaseFile(t, archive, cap.last(t).Claim)

	desk, h := open(t, pr, archive)
	second := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer second.Close()
	cfg.Runtime, cfg.Server = t.TempDir(), second.URL
	cfg.Models.Reviewer = fake(t, bin, "unexpected-review", "exit 42")
	if err := node.Serve(ctx, cfg, "secret", "", true, cap.run); err != nil {
		t.Fatalf("resume without another review: %v", err)
	}
	if got, err := h.Get(ctx, issue.ID); err != nil || !got.Closed || git(t, pr.Path, "rev-parse", "main") != head {
		t.Fatalf("did not deliver approved head: %+v %v", got, err)
	}
	if after := reviewHistory(t, second.URL, pr.Name, issue.ID); len(after) != 1 || !sameReviewTest(after[0], before[0]) {
		t.Fatalf("review history changed: %+v", after)
	}
}
