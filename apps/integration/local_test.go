// Package integration exercises the application boundaries using a real
// local Git repository without a remote and deterministic model CLIs.
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func repo(t *testing.T) p.Project {
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "ClickVibe Fixture")
	git(t, dir, "config", "user.email", "fixture@example.org")
	git(t, dir, "config", "commit.gpgsign", "false")
	git(t, dir, "commit", "--allow-empty", "-m", "base")
	return p.Project{Name: "example", Path: dir, Base: "main", Kind: "local", Checks: [][]string{{"test", "-f", "feature.txt"}}}
}
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, e := c.Output()
	if e != nil {
		if ee, ok := e.(*exec.ExitError); ok {
			t.Fatal(args, e, string(ee.Stderr))
		}
		t.Fatal(args, e)
	}
	return strings.TrimSpace(string(out))
}

// assertBranchRemoved asserts that a terminal delivery's close-time cleanup
// reclaimed the local task branch instead of leaving it for maintenance.
func assertBranchRemoved(t *testing.T, dir, branch string) {
	t.Helper()
	if oid := git(t, dir, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch); oid != "" {
		t.Fatalf("terminal delivery left local task branch %s at %s", branch, oid)
	}
}

func open(t *testing.T, pr p.Project, archive string) (*server.Server, p.Host) {
	t.Helper()
	h, e := host.Open(pr, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	s, e := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if e != nil {
		t.Fatal(e)
	}
	return s, h
}
func TestLocalProjectDelivery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	i, err := desk.Create(ctx, project.Name, "分页导出", "导出所有符合条件的订单", "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	i2, e := desk.Create(ctx, project.Name, i.Title, "导出所有符合条件的订单", "intake-1")
	if e != nil || i.ID == "" || i2.ID != i.ID {
		t.Fatal(i, i2, e)
	}
	j, e := desk.Claim(ctx)
	if e != nil || j.Claim == "" {
		t.Fatal(j, e)
	}
	if err := desk.Finish(ctx, j.Claim, featureResult(t, j)); err != nil {
		t.Fatal(err)
	}
	verifyClosed(t, project, i.ID, archive, j.Branch)
}

func featureResult(t *testing.T, j p.Job) p.Result {
	t.Helper()
	project := j.Project
	wt := t.TempDir()
	git(t, project.Path, "worktree", "add", "-b", j.Branch, wt, j.Base)
	if e := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("complete"), 0600); e != nil {
		t.Fatal(e)
	}
	git(t, wt, "add", "feature.txt")
	git(t, wt, "commit", "-m", "feature")
	head := git(t, wt, "rev-parse", "HEAD")
	git(t, project.Path, "worktree", "remove", wt)
	return p.Result{Head: head, Status: "ready", Summary: "feature works", Evidence: "verified", Review: p.Review{Head: head, Base: j.Base, Digest: j.Digest, Message: "feature verified", Decision: "approve"}}
}
func verifyClosed(t *testing.T, pr p.Project, issue, archive, branch string) {
	t.Helper()
	if got := git(t, pr.Path, "status", "--porcelain"); got != "" {
		t.Fatalf("dirty checkout %s", got)
	}
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != "complete" {
		t.Fatal(got)
	}
	desk, h := open(t, pr, archive)
	i, e := h.Get(t.Context(), issue)
	if e != nil || !i.Closed {
		t.Fatalf("issue after cold cache: %+v %v", i, e)
	}
	ps, e := desk.Items(t.Context(), pr.Name)
	if e != nil || len(ps) != 1 || !ps[0].PR.Merged {
		t.Fatal(ps, e)
	}
	if branch == "" {
		branch = ps[0].PR.Branch
	}
	merged, e := h.Lookup(t.Context(), issue, branch)
	if e != nil || !merged.Merged || merged.Head != git(t, pr.Path, "rev-parse", "main") {
		t.Fatal(merged, e)
	}
	if j, e := desk.Claim(t.Context()); e != nil || j.Claim != "" {
		t.Fatal(j, e)
	}
}
func fake(t *testing.T, dir, name, script string) []string {
	t.Helper()
	file := filepath.Join(dir, name)
	if e := os.WriteFile(file, []byte("#!/bin/sh\nset -eu\n"+script), 0700); e != nil {
		t.Fatal(e)
	}
	return []string{file}
}
func TestPullToMerge(t *testing.T) {
	pr := repo(t)
	// Advance main after the two worktrees were assigned. Neither worker
	// should chase it, but checks and review must include it in this run.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := os.WriteFile(filepath.Join(pr.Path, "upstream.txt"), []byte("upstream\n"), 0600); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if out, err := exec.Command("git", "-C", pr.Path, "add", "upstream.txt").CombinedOutput(); err != nil {
			http.Error(w, string(out), http.StatusInternalServerError)
			return
		}
		if out, err := exec.Command("git", "-C", pr.Path, "commit", "-qm", "upstream").CombinedOutput(); err != nil {
			http.Error(w, string(out), http.StatusInternalServerError)
		}
	}))
	defer upstream.Close()
	// The managed model-launch environment is an explicit allowlist (#1015):
	// the fixture script bakes the upstream URL in as a literal instead of
	// relying on an ambient host variable reaching the model process.
	workerScript := strings.Replace(`input=$(cat)
# Even if a project path is known to the model, its sandbox cannot write
# in either Server-owned directory.
for server_path do
 if ( : > "$server_path" ) 2>/dev/null; then
   echo "model could write to a Server directory" >&2
   exit 29
 fi
done
case "$input" in
 *'Agent: one'*)
   curl -fsS --noproxy '*' -X POST "@UPSTREAM@"
   echo complete > feature.txt
   printf "worker evidence" > "$CV_ARTIFACT_DIR/report.txt" ;;
 *'Agent: two'*) echo docs > docs.txt ;;
 *) exit 21 ;;
esac
test ! -f upstream.txt || exit 24
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"wrote file"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`, "@UPSTREAM@", upstream.URL, 1)
	pr.Checks = append(pr.Checks, []string{"test", "-f", "upstream.txt"})
	archive := t.TempDir()
	desk, _ := open(t, pr, archive)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	i, e := desk.Create(ctx, pr.Name, "fixture", "create feature.txt", "request")
	if e != nil {
		t.Fatal(e)
	}
	httpd := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()
	bin := t.TempDir()
	models := p.Models{
		Lead: fake(t, bin, "lead", `cat >/dev/null
if test -f "$TMPDIR/assigned"; then
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"integrate"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
else
 test -z "$(git branch --show-current)" || exit 27
 branch=$(git for-each-ref --format='%(refname:short)' refs/heads/clickvibe)
 case "$branch" in clickvibe/*) ;; *) echo "no independent task branch" >&2; exit 25 ;; esac
 test "$(git rev-parse HEAD)" = "$(git rev-parse main)" || exit 26
 test "$(git rev-parse "$branch")" = "$(git rev-parse main)" || exit 28
 touch "$TMPDIR/assigned"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"one","task":"create feature.txt"},{"id":"two","task":"create docs.txt"}],"spec":"file pair"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
fi
`),
		Worker: append(fake(t, bin, "worker", workerScript), filepath.Join(pr.Path, "runner-write-probe"), filepath.Join(archive, "runner-write-probe")),
		Reviewer: fake(t, bin, "reviewer", `cat >/dev/null
test -f feature.txt && test -f docs.txt && test -f upstream.txt || exit 22
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"verified both"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`), MaxWorkers: 2, TimeoutSeconds: 10}
	cfg := node.Config{Name: "remote-fixture", Server: httpd.URL, Runtime: t.TempDir(), Models: models}
	if err := node.Serve(ctx, cfg, "secret", "", true, team.Run); err != nil {
		logs, _ := desk.Logs(ctx, pr.Name, i.ID)
		dump, _ := json.Marshal(logs)
		if len(dump) > 2000 {
			dump = dump[len(dump)-2000:]
		}
		t.Fatal(err, string(dump))
	}
	logs, e := desk.Logs(ctx, pr.Name, i.ID)
	if e != nil {
		t.Fatal(e)
	}
	actors := map[string]bool{}
	kinds := map[string]bool{}
	var report string
	for _, v := range logs {
		actors[v.Role] = true
		kinds[v.Kind] = true
		if v.Kind == "artifact" && v.Text == "report.txt" {
			report = v.To
		}
	}
	if report == "" || !kinds[p.OriginalKind] || !kinds[p.TeamDiagnosticKind] {
		t.Fatalf("HTTP archive missing worker report, original or exit diagnostic: %v", kinds)
	}
	q := url.Values{"project": {pr.Name}, "issue": {i.ID}, "digest": {report}}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, httpd.URL+"/api/logs/artifact?"+q.Encode(), nil)
	if e != nil {
		t.Fatal(e)
	}
	req.SetBasicAuth("admin", "test")
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	content, e := io.ReadAll(resp.Body)
	if e != nil || resp.StatusCode != http.StatusOK || string(content) != "worker evidence" {
		t.Fatalf("console artifact: HTTP %d, %q, %v", resp.StatusCode, content, e)
	}
	for _, role := range []string{"lead", "worker", "reviewer"} {
		if !actors[role] {
			t.Fatal(fmt.Sprintf("no %s archive", role))
		}
	}
	if got := git(t, pr.Path, "show", "main:docs.txt"); got != "docs" {
		t.Fatal(got)
	}
	if got := git(t, pr.Path, "show", "main:upstream.txt"); got != "upstream" {
		t.Fatal(got)
	}
	verifyClosed(t, pr, i.ID, archive, "")
}
