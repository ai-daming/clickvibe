// Acceptance for Issue #1165 at the persisted-project boundary: the base
// written by the real import entry is loaded back from server.json and fed
// into the actual github Host.Base and the actual Server HTTP claim route.
// The real clone's GitHub origin is redirected to a local bare remote after
// registration (and a fake gh supplies only the identity/issue surface), so
// no network or credentials are involved.
package bootstrap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	githubhost "github.com/ai-daming/clickvibe/apps/internal/host/github"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// advanceGithubRemote pushes one new commit to the bare remote's main branch
// and returns its SHA, so the next fetch has to reach the remote instead of
// reusing the clone's stale tracking ref.
func advanceGithubRemote(t *testing.T, git, remote, message string) string {
	t.Helper()
	parent := t.TempDir()
	seed := filepath.Join(parent, "seed")
	testGit(t, git, parent, "clone", "--quiet", remote, seed)
	testGit(t, git, seed, "commit", "--quiet", "--allow-empty", "-m", message)
	testGit(t, git, seed, "push", "--quiet", "origin", "main")
	return testGit(t, git, seed, "rev-parse", "HEAD")
}

// fakeGithubCLI installs a minimal gh executable covering gh identity and the
// read surface one ordinary claim uses. Every other gh call fails loudly.
func fakeGithubCLI(t *testing.T) {
	t.Helper()
	ghDir := t.TempDir()
	createdAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	graph := `{"data":{"repository":{"issues":{"nodes":[{"number":7,"title":"work","body":"goal","createdAt":"` + createdAt +
		`","state":"OPEN","url":"https://github.com/acme/demo/issues/7","labels":{"nodes":[{"name":"clickvibe"}],"pageInfo":{"hasNextPage":false}},"blockedBy":{"nodes":[],"pageInfo":{"hasNextPage":false}}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`
	issue := `{"number":7,"title":"work","body":"goal","url":"https://github.com/acme/demo/issues/7","state":"OPEN","createdAt":"` + createdAt +
		`","labels":[{"name":"clickvibe"}]}`
	script := `#!/bin/sh
case "$*" in
  "auth status") exit 0 ;;
  "api user --jq .login") printf 'octocat\n' ;;
  "api graphql "*) printf '%s\n' '` + graph + `' ;;
  "issue view 7 --repo acme/demo --json "*) printf '%s\n' '` + issue + `' ;;
  "api --paginate repos/acme/demo/issues/7/dependencies/blocked_by") printf '[]\n' ;;
  "pr list --repo acme/demo --state all --head "*) printf '[]\n' ;;
  "api --paginate repos/acme/demo/issues/7/comments?per_page=100") printf '[]\n' ;;
  *) echo "unexpected fake gh: $*" >&2; exit 64 ;;
esac
`
	if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestImportEntryGithubPersistedBaseRunsHostBaseAndClaim(t *testing.T) {
	git := gitResults(t)[0].Resolved
	clone := githubRemoteFixture(t, "main")
	localRemote := testGit(t, git, clone, "remote", "get-url", "origin")
	// A GitHub origin URL makes the import classify the checkout as github;
	// the clone's refs/remotes/origin/HEAD already mirrors the remote default.
	testGit(t, git, clone, "remote", "set-url", "origin", "https://github.com/acme/demo.git")

	f := newImportFixture(t)
	res, out := runImport(t, f, clone, "\ny\n")
	if res.Status != StatusReady {
		t.Fatalf("want ready import, got %+v\n%s", res, out)
	}
	cfg := mustLoadConfig(t, f.serverPath)
	persisted := cfg.Projects[0]
	if persisted.Kind != "github" || persisted.Base != "main" {
		t.Fatalf("want persisted github project with short base main, got %+v", persisted)
	}

	// Restore the fixture origin to the real local bare remote after
	// registration: the persisted project itself is what runs Host.Base.
	testGit(t, git, clone, "remote", "set-url", "origin", localRemote)
	fakeGithubCLI(t)

	hostSHA := advanceGithubRemote(t, git, localRemote, "advance for Host.Base")
	h, err := githubhost.Open(persisted)
	if err != nil {
		t.Fatalf("open the persisted project on github host: %v", err)
	}
	baseSHA, err := h.Base(context.Background())
	if err != nil {
		t.Fatalf("Host.Base failed for the persisted project base %q: %v", persisted.Base, err)
	}
	if strings.TrimSpace(baseSHA) != hostSHA {
		t.Fatalf("Host.Base = %q, want the advanced remote main %q", baseSHA, hostSHA)
	}

	// Advance the remote again and drive the real authenticated Server claim
	// route: the claim itself must fetch the persisted base and report it.
	claimSHA := advanceGithubRemote(t, git, localRemote, "advance for Server claim")
	s, err := server.New(cfg.DataDir, []protocol.Project{persisted}, map[string]protocol.Host{persisted.Name: h}, true)
	if err != nil {
		t.Fatalf("new server with persisted project: %v", err)
	}
	handler := s.Handler("exec-secret", "admin", "pw", http.NotFoundHandler())
	req := httptest.NewRequest(http.MethodPost, "/api/v1/exec/claim", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer exec-secret")
	req.Header.Set("X-ClickVibe-Runner-ID", "1111111111111111")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("claim route over persisted project = %d %s", w.Code, w.Body.String())
	}
	var job protocol.Job
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode claim job: %v (body %s)", err, w.Body.String())
	}
	if job.Claim == "" || job.Issue.ID != "7" {
		t.Fatalf("claim did not dispatch issue 7: %+v", job)
	}
	if job.Project.Base != "main" || job.Base != claimSHA {
		t.Fatalf("claim base = %q / project base %q, want remote main %q", job.Base, job.Project.Base, claimSHA)
	}
}
