package server

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Exercise the actual lease, member registration, MCP calls, HTTP board,
// archived reviews and final delivery together. Only the models are scripted.
func TestBoardPostsAfterHandoffReachServer(t *testing.T) {
	s, f, _, _ := setup(t, false)
	httpd := httptest.NewServer(acc639Handler(t, s))
	defer httpd.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	const token = "exec-secret"
	cache := t.TempDir()
	t.Setenv("GOCACHE", cache)
	bin := filepath.Join(cache, "bin")
	client := node.NewClient(httpd.URL, token, "", t.TempDir())
	job, err := client.Claim(ctx, p.ClaimWork, true)
	if err != nil || job.Claim == "" || !job.Board {
		t.Fatalf("claim failed: %v, board enabled: %t", err, job.Board)
	}
	lead := writeProgressTeamModel(t, bin, "lead", `
case "$n" in
1) call '{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add file"}]}}' ;;
2) call '{"name":"cv_review","arguments":{}}' ;;
*) exit 30 ;;
esac`)
	worker := writeProgressTeamModel(t, bin, "worker", `
echo hello > hello.txt
call '{"name":"cv_done","arguments":{"summary":"added hello.txt"}}'
cids=1
call '{"name":"cv_board_post","arguments":{"message":"time for tea"}}'`)
	review := writeProgressTeamModel(t, bin, "reviewer", `
call '{"name":"cv_approve","arguments":{"summary":"verified hello.txt"}}'
cids=1
call '{"name":"cv_board_read","arguments":{"query":"time for tea"}}'
cids=2
call '{"name":"cv_board_post","arguments":{"message":"count me in"}}'`)
	cfg := node.Config{Server: httpd.URL, Runtime: t.TempDir(), Models: p.Models{Lead: []string{lead}, Worker: []string{worker}, Reviewer: []string{review}, TimeoutSeconds: 20}}
	if err := node.Execute(ctx, cfg, token, job, team.Dispatch); err != nil {
		events, _ := s.Logs(ctx, job.Project.Name, job.Issue.ID)
		t.Fatalf("execute: %v, %s", err, progressEventTail(events, 16))
	}
	posts, err := s.Posts(ctx, "")
	if err != nil || len(posts) != 2 || posts[0].Role != "reviewer" || posts[0].Text != "count me in" || posts[1].Agent != "dev" || posts[1].Text != "time for tea" {
		t.Fatalf("public posts: %+v, %v", posts, err)
	}
	reads := archivedBoardReads(t, s.root)
	if len(reads) != 1 || len(reads[0].PostIDs) != 1 || reads[0].PostIDs[0] != posts[1].ID || f.merges != 1 {
		t.Fatalf("reads: %+v, merges: %d", reads, f.merges)
	}
}
