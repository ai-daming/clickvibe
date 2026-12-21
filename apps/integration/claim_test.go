package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Exercise the execution endpoint, real GitHub adapter and a local Git
// remote together. Only gh is scripted. The first page contains an old
// edited issue and a blocked row. Neither should trigger a detail read.
func TestGitHubClaimHandoff(t *testing.T) {
	pr := repo(t)
	pr.Kind, pr.Repo, pr.AllNewIssues = "github", "acme/demo", true
	git(t, pr.Path, "remote", "add", "origin", repo(t).Path)
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CLAIM_LOG", filepath.Join(bin, "calls"))
	const gh = `#!/bin/sh
echo "$*" >> "$CLAIM_LOG"
case "$*" in
 "auth status") exit 0 ;;
 "api user "*) echo bot ;;
 "api graphql "*"direction: DESC"*) echo '{"data":{"repository":{"issues":{"nodes":[{"createdAt":"2099-01-01T00:00:00Z"}]}}}}' ;;
 "api graphql "*"after=next"*) echo '{"data":{"repository":{"issues":{"nodes":[{"number":624,"state":"OPEN","createdAt":"2099-01-03T00:00:00Z","labels":{"nodes":[]},"blockedBy":{"nodes":[],"pageInfo":{"hasNextPage":false}}}],"pageInfo":{"hasNextPage":true,"endCursor":"unused"}}}}}' ;;
 "api graphql "*"since=2099-01-01T00:00:00Z"*) echo '{"data":{"repository":{"issues":{"nodes":[{"number":1,"state":"OPEN","createdAt":"2099-01-01T00:00:00Z","labels":{"nodes":[]},"blockedBy":{"nodes":[],"pageInfo":{"hasNextPage":false}}},{"number":621,"state":"OPEN","createdAt":"2099-01-02T00:00:00Z","labels":{"nodes":[]},"blockedBy":{"nodes":[{"number":624,"state":"OPEN","repository":{"nameWithOwner":"acme/demo"}}],"pageInfo":{"hasNextPage":false}}}],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}}}' ;;
 "issue view 624 "*) echo '{"number":624,"state":"OPEN","createdAt":"2099-01-03T00:00:00Z","title":"ready","body":"fresh"}' ;;
 "api --paginate repos/acme/demo/issues/624/"*|"pr list "*) echo '[]' ;;
 *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0755); err != nil {
		t.Fatal(err)
	}
	s, _ := open(t, pr, t.TempDir())
	if err := s.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/exec/claim", nil)
	r.Header.Set("Authorization", "Bearer exec")
	s.Handler("exec", "admin", "pw", nil).ServeHTTP(w, r)
	log, err := os.ReadFile(os.Getenv("CLAIM_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	var j p.Job
	if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil || w.Code != 200 || j.Claim == "" || j.Issue.ID != "624" || j.Issue.Body != "fresh" {
		t.Fatalf("claim: %v %d, calls %s", err, w.Code, log)
	}
	calls := string(log)
	if strings.Count(calls, "api graphql ") != 3 || strings.Count(calls, "issue view ") != 1 || strings.Count(calls, "dependencies/blocked_by") != 1 || strings.Contains(calls, "after=unused") {
		t.Fatal(calls)
	}
}
