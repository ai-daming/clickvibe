package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestIntegratedCheckpointResumesOnFreshRunner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "checkpoint recovery", "implement feature.txt", "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	httpd := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()

	oldRuntime := t.TempDir()
	oldModels := reviewRunnerModels(t, t.TempDir(), `
if [ -f feature.txt ]; then
  git rev-parse HEAD > "$TMPDIR/integrated" || exit 24
  echo 'fixture interrupted after integration' >&2
  exit 25
fi
if [ -f "$TMPDIR/assigned" ]; then
  if [ -f "$TMPDIR/waited" ]; then
    action=cv_integrate
  else
    touch "$TMPDIR/waited"
    action=cv_wait
  fi
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"'"$action"'","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null
  exit $?
fi
`, "printf integrated > feature.txt", "unexpected approval")
	oldCapture := &reviewJobCapture{}
	cfg := node.Config{Server: httpd.URL, Runtime: oldRuntime, Capacity: 1, PollSeconds: 1, Models: oldModels}
	if err := node.Serve(ctx, cfg, "secret", "", true, oldCapture.run); err == nil ||
		!strings.Contains(err.Error(), "fixture interrupted after integration") {
		t.Fatalf("original failure did not surface after integration: %v", err)
	}
	oldJob := oldCapture.last(t)
	rawHead, err := os.ReadFile(filepath.Join(oldRuntime, oldJob.Claim, "tmp", "lead", "integrated"))
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(string(rawHead))
	if !p.GitOID(head) || head == oldJob.Base {
		t.Fatalf("Lead did not integrate a candidate: head=%q base=%q", head, oldJob.Base)
	}
	if err := os.RemoveAll(oldRuntime); err != nil {
		t.Fatal(err)
	}
	if _, err := gitE(t, project.Path, "show", "main:feature.txt"); err == nil {
		t.Fatal("interrupted candidate was published")
	}

	// The next Runner must fetch both the saved candidate and the newly
	// advanced target from the Server with an empty local cache.
	if err := os.WriteFile(filepath.Join(project.Path, "upstream.txt"), []byte("new target"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, project.Path, "add", "upstream.txt")
	git(t, project.Path, "commit", "-m", "advance target")
	newBase := git(t, project.Path, "rev-parse", "main")
	if err := desk.Act(ctx, p.Action{Action: "resume", Project: project.Name, Issue: issue.ID}); err != nil {
		t.Fatal(err)
	}
	newLead := fake(t, t.TempDir(), "lead", `cat >/dev/null
test "$(cat feature.txt)" = integrated && test "$(cat upstream.txt)" = 'new target' || exit 26
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_needs_input","arguments":{"summary":"resumed with saved work and new target"}}}' "$CLICKVIBE_MCP" >/dev/null
`)
	newCapture := &reviewJobCapture{}
	cfg.Runtime, cfg.Models.Lead = t.TempDir(), newLead
	err = node.Serve(ctx, cfg, "secret", "", true, newCapture.run)
	job := newCapture.last(t)
	if job.Claim == oldJob.Claim || job.Head != head || job.Base != newBase {
		t.Fatalf("new claim did not carry checkpoint and current target: Head=%q Base=%q, want %q %q; Runner: %v", job.Head, job.Base, head, newBase, err)
	}
	if job.Handoff == nil || job.Handoff.Head != head || job.Handoff.Base != oldJob.Base ||
		job.Handoff.Decision != "" || job.Handoff.Evidence != "" || job.ResumeEvidence != "" || len(job.Rounds) != 0 {
		t.Fatalf("checkpoint did not retain its original base without approval: handoff=%+v rounds=%+v", job.Handoff, job.Rounds)
	}
	if err != nil {
		t.Fatalf("new Team did not start from saved code and current target: %v", err)
	}
	if got := git(t, project.Path, "rev-parse", "refs/heads/"+job.Branch); got != head {
		t.Fatalf("task ref = %q, want saved candidate %q", got, head)
	}
	if got := git(t, project.Path, "rev-parse", "main"); got != newBase {
		t.Fatalf("resumption advanced target to %q, want %q", got, newBase)
	}
}
