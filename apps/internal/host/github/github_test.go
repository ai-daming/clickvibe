package github

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func testProject(t *testing.T) protocol.Project {
	t.Helper()
	return protocol.Project{
		Name:       "demo",
		Kind:       "github",
		Path:       t.TempDir(),
		Repo:       "acme/demo",
		Base:       "main",
		RequiredCI: []string{"ci/go"},
	}
}

func mustOpen(t *testing.T, p protocol.Project) *Host {
	t.Helper()
	h, err := Open(p)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	impl, ok := h.(*Host)
	if !ok {
		t.Fatalf("Open returned %T", h)
	}
	return impl
}

func TestOpenVerifiesIdentity(t *testing.T) {
	fakeBin(t, authRules()...)
	p := testProject(t)
	h := mustOpen(t, p)
	_ = h
}

func TestOpenRejectsNonGithubProject(t *testing.T) {
	fakeBin(t, authRules()...)
	p := testProject(t)
	p.Kind = "local"
	if _, err := Open(p); err == nil {
		t.Fatal("expected error for kind=local")
	}
	p2 := testProject(t)
	p2.Repo = ""
	if _, err := Open(p2); err == nil {
		t.Fatal("expected error for empty repo")
	}
}

func TestOpenFailsWhenUnauthenticated(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"auth status*", "1", "", "gh: Token ghp_ABCDEF0123456789ABCDEFGHIJKLMNOP expired\\ntry re-auth\\nsomewhere /Users/secret/x\\nexit status 1"},
	}...)
	_, err := Open(testProject(t))
	if err == nil {
		t.Fatal("expected auth failure")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("error must be single line, got: %q", msg)
	}
	if strings.Contains(msg, "ghp_") {
		t.Fatalf("error leaks token: %q", msg)
	}
	if strings.Contains(msg, "exit status") {
		t.Fatalf("error must carry the stderr cause, not the exit status: %q", msg)
	}
	if !strings.Contains(msg, "auth") {
		t.Fatalf("error must name the phase: %q", msg)
	}
}

func TestNewFailureRedaction(t *testing.T) {
	err := newFailure("merge pr", fmt.Errorf("exit status 1"),
		"gh: remote error\naccess denied for ghp_ABCDEF0123456789ABCDEFGHIJKLMNOP at https://bot:s3cret@github.com/acme/demo\n-----BEGIN RSA PRIVATE KEY----- AAABBBCCC -----END RSA PRIVATE KEY-----")
	msg := err.Error()
	for _, leak := range []string{"AAABBBCCC", "BEGIN", "s3cret", "ghp_", "exit status"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("message leaks %q: %s", leak, msg)
		}
	}
	if !strings.Contains(msg, "[redacted") {
		t.Fatalf("unexpected message: %s", msg)
	}
	if _, ok := err.(*failure); !ok {
		t.Fatalf("expected *failure, got %T", err)
	}
}

func TestListAndGet(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue list --repo acme/demo --state open*", "0",
			`[{"number":7,"title":"Add fizz","body":"do it <!-- clickvibe:request:r1 -->","url":"https://github.com/acme/demo/issues/7","state":"OPEN","labels":[{"name":"clickvibe"}]}]` + "\\n", ""},
		{"issue view 7 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":7,"title":"Add fizz","body":"do it","url":"https://github.com/acme/demo/issues/7","state":"CLOSED","labels":[{"name":"clickvibe"}]}` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	ctx := context.Background()

	issues, err := h.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(issues) != 1 || issues[0].ID != "7" || issues[0].Title != "Add fizz" || issues[0].Closed {
		t.Fatalf("unexpected issues: %+v", issues)
	}

	gh, err := h.Get(ctx, "7")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !gh.Closed || gh.URL == "" {
		t.Fatalf("unexpected issue: %+v", gh)
	}
}

func TestListFiltersByRequiredLabel(t *testing.T) {
	p := testProject(t)
	p.RequiredLabel = "clickvibe"
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue list --repo acme/demo --state open --label clickvibe*", "0", `[]` + "\\n", ""},
	}...)...)
	h := mustOpen(t, p)
	issues, err := h.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("unexpected issues: %+v", issues)
	}
	if !hasCall(t, "issue list --repo acme/demo --state open --label clickvibe") {
		t.Fatal("list must filter by the required label")
	}
}

func TestGetRejectsPullRequest(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue view 12 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":12,"title":"PR-ish","body":"","url":"https://github.com/acme/demo/pull/12","state":"OPEN","labels":[]}` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	_, err := h.Get(context.Background(), "12")
	if err == nil || !strings.Contains(err.Error(), "pull request") {
		t.Fatalf("expected PR rejection, got %v", err)
	}
}

func TestListIgnoresErrorsAsFailure(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue list --repo acme/demo*", "1", "", "gh: Not Found (HTTP 404)"},
	}...)...)
	h := mustOpen(t, testProject(t))
	if _, err := h.List(context.Background()); err == nil {
		t.Fatal("expected failure")
	} else if !strings.Contains(err.Error(), "list issues") {
		t.Fatalf("error must name phase: %v", err)
	}
}

func TestGetRejectsNonNumericID(t *testing.T) {
	fakeBin(t, authRules()...)
	h := mustOpen(t, testProject(t))
	if _, err := h.Get(context.Background(), "HEAD; rm -rf /"); err == nil {
		t.Fatal("expected error for non-numeric id")
	}
}

func TestCreateIsIdempotentByRequestID(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0",
			`[{"number":7,"title":"Add fizz","body":"x <!-- clickvibe:request:r1 -->","url":"https://github.com/acme/demo/issues/7","state":"OPEN","labels":[]}]` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	issue, err := h.Create(context.Background(), "Add fizz", "do it", "r1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if issue.ID != "7" {
		t.Fatalf("expected existing issue 7, got %+v", issue)
	}
	for _, l := range logLines(t) {
		if strings.Contains(l, "issue create") {
			t.Fatalf("duplicate create happened: %s", l)
		}
	}
}

func TestCreateRecoversLostReceipt(t *testing.T) {
	issueJSON := `{"number":9,"title":"t","body":"b\\n\\n<!-- clickvibe:request:r1 -->","url":"https://github.com/acme/demo/issues/9","state":"OPEN","labels":[]}`
	fakeBin(t, append(authRules(), []fakeRule{
		{"@1:issue list --repo acme/demo --state all --search *", "0", "[]\\n", ""},
		{"issue create --repo acme/demo*", "0", "", ""},
		{"@2:issue list --repo acme/demo --state all --search *", "0", "[" + issueJSON + "]\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	issue, err := h.Create(context.Background(), "t", "b", "r1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if issue.ID != "9" {
		t.Fatalf("expected recovered issue 9, got %q", issue.ID)
	}
}

func TestCreateSearchFailureMustNotBlindWrite(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "gh: not json at all\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	if _, err := h.Create(context.Background(), "t", "b", "r1"); err == nil {
		t.Fatal("expected failure on unparsable idempotency search")
	}
	for _, l := range logLines(t) {
		if strings.Contains(l, "issue create") {
			t.Fatalf("blind write after unparsable search: %s", l)
		}
	}
}

func TestCreateAddsLabelMarkerAndReadsBack(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"issue create --repo acme/demo --title Add fizz*", "0", "https://github.com/acme/demo/issues/9\\n", ""},
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":9,"title":"Add fizz","body":"do it <!-- clickvibe:request:r2 -->","url":"https://github.com/acme/demo/issues/9","state":"OPEN","labels":[{"name":"clickvibe"}]}` + "\\n", ""},
	}...)...)
	p := testProject(t)
	p.RequiredLabel = "clickvibe"
	h := mustOpen(t, p)
	issue, err := h.Create(context.Background(), "Add fizz", "do it", "r2")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if issue.ID != "9" || len(issue.Labels) != 1 || issue.Labels[0] != "clickvibe" {
		t.Fatalf("unexpected issue: %+v", issue)
	}
	full := strings.Join(logLines(t), "\n")
	if !strings.Contains(full, "issue create") {
		t.Fatal("create never ran")
	}
	if !strings.Contains(full, "--label clickvibe") {
		t.Fatalf("required label missing: %s", full)
	}
	if !strings.Contains(full, "clickvibe:request:r2") {
		t.Fatalf("idempotency marker missing: %s", full)
	}
}

func TestCreateReadBackMissingMarkerFails(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"issue create --repo acme/demo --title t*", "0", "https://github.com/acme/demo/issues/9\\n", ""},
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":9,"title":"t","body":"no marker here","url":"https://github.com/acme/demo/issues/9","state":"OPEN","labels":[]}` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	if _, err := h.Create(context.Background(), "t", "b", "r2"); err == nil || !strings.Contains(err.Error(), "marker") {
		t.Fatalf("expected marker read-back failure, got %v", err)
	}
}

func TestBaseFetchesLatestBaseline(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"fetch origin +refs/heads/main:refs/remotes/origin/main*", "0", "", ""},
		{"rev-parse refs/remotes/origin/main*", "0", "bbb000\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	sha, err := h.Base(context.Background())
	if err != nil {
		t.Fatalf("Base: %v", err)
	}
	if sha != "bbb000" {
		t.Fatalf("unexpected sha: %q", sha)
	}
	if !hasCall(t, "fetch origin +refs/heads/main:refs/remotes/origin/main") {
		t.Fatal("fetch to project path missing")
	}
	if !hasCall(t, "env GIT_TERMINAL_PROMPT=0") {
		t.Fatal("git must run with GIT_TERMINAL_PROMPT disabled")
	}
}

func TestBaseFetchFailureIsPhaseNamed(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"fetch origin +refs/heads/main:refs/remotes/origin/main*", "128", "", "fatal: could not read from remote repository"},
	}...)...)
	h := mustOpen(t, testProject(t))
	_, err := h.Base(context.Background())
	if err == nil || !strings.Contains(err.Error(), "fetch base") {
		t.Fatalf("expected fetch base failure, got %v", err)
	}
	if strings.Contains(err.Error(), "exit status") {
		t.Fatalf("error must carry the stderr cause: %v", err)
	}
}

const prJSON = `{"number":12,"url":"https://github.com/acme/demo/pull/12","headRefName":"fix-1","baseRefName":"main","headRefOid":"aaa111","baseRefOid":"bbb000","body":"Refs #7 summary here","state":"OPEN","isCrossRepository":false}`

func TestLookupFindsMatchingPR(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"pr list --repo acme/demo --state all --head fix-1*", "0", "[" + prJSON + "]\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	pr, err := h.Lookup(context.Background(), "7", "fix-1")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if pr.ID != "12" || pr.Branch != "fix-1" || pr.Head != "aaa111" || pr.Base != "bbb000" || pr.Merged || pr.Closed {
		t.Fatalf("unexpected PR: %+v", pr)
	}
}

func TestLookupReturnsEmptyPRWhenAbsent(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"pr list --repo acme/demo --state all --head fix-1*", "0", "[]\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	pr, err := h.Lookup(context.Background(), "7", "fix-1")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if pr.ID != "" || pr.Branch != "" {
		t.Fatalf("expected empty PR, got %+v", pr)
	}
}

func TestLookupSkipsMismatchedPR(t *testing.T) {
	// same branch but base branch and linked issue do not match the project
	fakeBin(t, append(authRules(), []fakeRule{
		{"pr list --repo acme/demo --state all --head fix-1*", "0",
			`[{"number":13,"url":"https://github.com/acme/demo/pull/13","headRefName":"fix-1","baseRefName":"develop","headRefOid":"aaa111","baseRefOid":"ccc","body":"no issue ref","state":"OPEN","isCrossRepository":false}]` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	pr, err := h.Lookup(context.Background(), "7", "fix-1")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if pr.ID != "" {
		t.Fatalf("expected empty PR for mismatched target, got %+v", pr)
	}
}

func TestLookupSkipsCrossRepoAndWrongBranchPR(t *testing.T) {
	fixture := func(number int, cross bool, headBranch string) string {
		return fmt.Sprintf(`[{"number":%d,"url":"https://github.com/acme/demo/pull/%d","headRefName":%q,"baseRefName":"main","headRefOid":"aaa111","baseRefOid":"bbb000","body":"Refs #7","state":"OPEN","isCrossRepository":%t}]`, number, number, headBranch, cross)
	}
	cases := []struct {
		name    string
		fixture string
	}{
		{"cross-repository", fixture(14, true, "fork:fix-1")},
		{"other head branch", fixture(15, false, "unrelated")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeBin(t, append(authRules(), []fakeRule{
				{"pr list --repo acme/demo --state all --head fix-1*", "0", c.fixture + "\\n", ""},
			}...)...)
			h := mustOpen(t, testProject(t))
			pr, err := h.Lookup(context.Background(), "7", "fix-1")
			if err != nil {
				t.Fatalf("Lookup: %v", err)
			}
			if pr.ID != "" {
				t.Fatalf("expected unrelated PR to be skipped, got %+v", pr)
			}
		})
	}
}

func TestLookupDistinguishesMergedAndClosed(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"pr list --repo acme/demo --state all --head fix-1*", "0",
			`[{"number":12,"url":"https://github.com/acme/demo/pull/12","headRefName":"fix-1","baseRefName":"main","headRefOid":"aaa111","baseRefOid":"bbb000","body":"Refs #7","state":"MERGED","isCrossRepository":false}]` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	pr, err := h.Lookup(context.Background(), "7", "fix-1")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if !pr.Merged {
		t.Fatalf("expected merged PR, got %+v", pr)
	}
}

func publishCreateRules() []fakeRule {
	return []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "bbb000\\trefs/heads/main\\n", ""},
		{"ls-remote origin refs/heads/fix-1*", "0", "", ""},
		{"push origin aaa111:refs/heads/fix-1*", "0", "", ""},
		{"pr list --repo acme/demo --state all --head fix-1*", "0", "[]\\n", ""},
		{"pr create --repo acme/demo --head fix-1 --base main*", "0", "https://github.com/acme/demo/pull/12\\n", ""},
		{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository*", "0",
			`{"number":12,"url":"https://github.com/acme/demo/pull/12","headRefOid":"aaa111","baseRefOid":"bbb000","state":"OPEN","body":"Refs #7","headRefName":"fix-1","baseRefName":"main","isCrossRepository":false}` + "\\n", ""},
	}
}

func TestPublishCreatesPRWithSpecifiedHeadBase(t *testing.T) {
	fakeBin(t, append(authRules(), publishCreateRules()...)...)
	h := mustOpen(t, testProject(t))
	// The summary carries an auto-close keyword; it must never reach the PR.
	pr, err := h.Publish(context.Background(), protocol.Issue{ID: "7", Title: "Add fizz"}, "fix-1", "aaa111", "bbb000", "summary Closes #7")
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if pr.ID != "12" || pr.Head != "aaa111" || pr.Base != "bbb000" || pr.Branch != "fix-1" {
		t.Fatalf("unexpected PR: %+v", pr)
	}
	if !hasCall(t, "push origin aaa111:refs/heads/fix-1") {
		t.Fatal("expected push of the exact head object into the branch ref")
	}
	full := strings.Join(logLines(t), "\n")
	if !strings.Contains(full, "Refs #7") {
		t.Fatal("PR body must reference the issue")
	}
	for _, banned := range []string{"Closes #", "Fixes #", "Resolves #", "close #", "fixes:", "closes:"} {
		if strings.Contains(full, banned) {
			t.Fatalf("PR body must not auto-close the issue (%s): %s", banned, full)
		}
	}
}

func TestPublishRejectsEmptyBranchAndBranchEqualToBase(t *testing.T) {
	fakeBin(t, authRules()...)
	h := mustOpen(t, testProject(t))
	issue := protocol.Issue{ID: "7", Title: "t"}
	for _, branch := range []string{"", "main"} {
		if _, err := h.Publish(context.Background(), issue, branch, "aaa111", "bbb000", "s"); err == nil {
			t.Fatalf("expected rejection for branch %q", branch)
		}
	}
	if hasCall(t, "push origin") || hasCall(t, "pr create") {
		t.Fatal("must not touch the remote for a reserved branch")
	}
}

func TestPublishReadBackRejectsCrossRepoAndBranchMismatch(t *testing.T) {
	view := func(fields string) string {
		return fmt.Sprintf(`{"number":12,"url":"https://github.com/acme/demo/pull/12","headRefOid":"aaa111","baseRefOid":"bbb000","state":"OPEN",%s}`, fields)
	}
	cases := []struct {
		name   string
		fields string
	}{
		{"cross-repository", `"headRefName":"fix-1","baseRefName":"main","isCrossRepository":true`},
		{"other head branch", `"headRefName":"unrelated","baseRefName":"main","isCrossRepository":false`},
		{"other base branch", `"headRefName":"fix-1","baseRefName":"develop","isCrossRepository":false`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeBin(t, append(authRules(), []fakeRule{
				{"ls-remote origin refs/heads/main*", "0", "bbb000\\trefs/heads/main\\n", ""},
				{"ls-remote origin refs/heads/fix-1*", "0", "", ""},
				{"push origin aaa111:refs/heads/fix-1*", "0", "", ""},
				{"pr list --repo acme/demo --state all --head fix-1*", "0", "[]\\n", ""},
				{"pr create --repo acme/demo --head fix-1 --base main*", "0", "https://github.com/acme/demo/pull/12\\n", ""},
				{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository*", "0", view(c.fields) + "\\n", ""},
			}...)...)
			h := mustOpen(t, testProject(t))
			if _, err := h.Publish(context.Background(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s"); err == nil || !strings.Contains(err.Error(), "read back pr") {
				t.Fatalf("expected read back pr failure, got %v", err)
			}
		})
	}
}

func TestPublishReusesExistingPRLifecycle(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "bbb000\\trefs/heads/main\\n", ""},
		{"ls-remote origin refs/heads/fix-1*", "0", "aaa111\\trefs/heads/fix-1\\n", ""},
		{"pr list --repo acme/demo --state all --head fix-1*", "0", "[" + prJSON + "]\\n", ""},
		{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository*", "0",
			`{"number":12,"url":"https://github.com/acme/demo/pull/12","headRefOid":"aaa111","baseRefOid":"bbb000","state":"OPEN","body":"Refs #7","headRefName":"fix-1","baseRefName":"main","isCrossRepository":false}` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	pr, err := h.Publish(context.Background(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s")
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if pr.ID != "12" || pr.Head != "aaa111" {
		t.Fatalf("unexpected PR: %+v", pr)
	}
	if hasCall(t, "pr create") || hasCall(t, "push origin") {
		t.Fatal("existing PR at head must be reused without push or create")
	}
}

func TestPublishSkipsPushWhenBranchAlreadyAtHead(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "bbb000\\trefs/heads/main\\n", ""},
		{"ls-remote origin refs/heads/fix-1*", "0", "aaa111\\trefs/heads/fix-1\\n", ""},
		{"pr list --repo acme/demo --state all --head fix-1*", "0", "[]\\n", ""},
		{"pr create --repo acme/demo --head fix-1 --base main*", "0", "https://github.com/acme/demo/pull/12\\n", ""},
		{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository*", "0",
			`{"number":12,"url":"https://github.com/acme/demo/pull/12","headRefOid":"aaa111","baseRefOid":"bbb000","state":"OPEN","body":"Refs #7","headRefName":"fix-1","baseRefName":"main","isCrossRepository":false}` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	if _, err := h.Publish(context.Background(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if hasCall(t, "push origin") {
		t.Fatal("must not push when remote already at head")
	}
}

func TestPublishNeverForcePushes(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "bbb000\\trefs/heads/main\\n", ""},
		{"ls-remote origin refs/heads/fix-1*", "0", "old999\\trefs/heads/fix-1\\n", ""},
		{"push origin aaa111:refs/heads/fix-1*", "1", "", "error: failed to push some refs (non-fast-forward)"},
	}...)...)
	h := mustOpen(t, testProject(t))
	_, err := h.Publish(context.Background(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s")
	if err == nil {
		t.Fatal("expected publish failure on rejected push of moved branch")
	}
	if !hasCall(t, "push origin aaa111:refs/heads/fix-1") {
		t.Fatal("push must source the exact head object, not the branch name")
	}
	for _, l := range logLines(t) {
		if strings.Contains(l, " -f") || strings.Contains(l, "--force") {
			t.Fatalf("force push attempted: %s", l)
		}
	}
}

func TestPublishRejectsStaleBase(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "newer0\\trefs/heads/main\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	_, err := h.Publish(context.Background(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s")
	if err == nil || !strings.Contains(err.Error(), "base") {
		t.Fatalf("expected stale base failure, got %v", err)
	}
	if !errors.Is(err, protocol.ErrBaseChanged) {
		t.Fatalf("not identified as target advance: %v", err)
	}
	if hasCall(t, "pr create") || hasCall(t, "push origin") {
		t.Fatal("must not write against stale base")
	}
}

func TestPublishReadBackHeadMismatchFails(t *testing.T) {
	fakeBin(t, append(authRules(), publishCreateRules()...)...)
	// override the read back so the PR is seen at a different head
	fakeBin(t, append(authRules(), []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "bbb000\\trefs/heads/main\\n", ""},
		{"ls-remote origin refs/heads/fix-1*", "0", "", ""},
		{"push origin aaa111:refs/heads/fix-1*", "0", "", ""},
		{"pr list --repo acme/demo --state all --head fix-1*", "0", "[]\\n", ""},
		{"pr create --repo acme/demo --head fix-1 --base main*", "0", "https://github.com/acme/demo/pull/12\\n", ""},
		{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository*", "0",
			`{"number":12,"url":"https://github.com/acme/demo/pull/12","headRefOid":"zzz","baseRefOid":"bbb000","state":"OPEN","body":"Refs #7","headRefName":"fix-1","baseRefName":"main","isCrossRepository":false}` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	if _, err := h.Publish(context.Background(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s"); err == nil || !strings.Contains(err.Error(), "read back pr") {
		t.Fatalf("expected read back head mismatch failure, got %v", err)
	}
}

// ---- review recording ----

const recordedComment = "octocat\tReview **approve** by @octocat for #12 (head aaa111, base bbb000) looks good Digest: d4ig3st"

func TestReviewRecordedTrue(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"api --paginate repos/acme/demo/issues/12/comments*", "0", recordedComment, ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	ok, err := h.ReviewRecorded(context.Background(),
		protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
		protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
	if err != nil {
		t.Fatalf("ReviewRecorded: %v", err)
	}
	if !ok {
		t.Fatal("expected recorded review to be found")
	}
}

func TestReviewRecordedFalseWhenReviewBindingMismatchesPR(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"api --paginate repos/acme/demo/issues/12/comments*", "0", recordedComment, ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	v := protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"}
	pr := protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"}
	cases := []struct {
		name   string
		mutate func() (protocol.PR, protocol.Review)
	}{
		{"review head differs", func() (protocol.PR, protocol.Review) { vv := v; vv.Head = "zzz"; return pr, vv }},
		{"review base differs", func() (protocol.PR, protocol.Review) { vv := v; vv.Base = "yyy"; return pr, vv }},
		{"pr head differs", func() (protocol.PR, protocol.Review) { pp := pr; pp.Head = "zzz"; return pp, v }},
		{"pr base differs", func() (protocol.PR, protocol.Review) { pp := pr; pp.Base = "yyy"; return pp, v }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pp, vv := c.mutate()
			ok, err := h.ReviewRecorded(context.Background(), pp, vv)
			if err != nil {
				t.Fatalf("ReviewRecorded: %v", err)
			}
			if ok {
				t.Fatal("mismatched head/base must never count as recorded")
			}
		})
	}
}

func TestReviewRecordedFalseForOtherAuthorOrBinding(t *testing.T) {
	cases := []struct{ name, out string }{
		{"other author", `someoneelse\tReview **approve** by @someoneelse for #12 (head aaa111, base bbb000) Digest: d4ig3st\\n`},
		{"other head", `octocat\tReview **approve** by @octocat for #12 (head zzz, base bbb000) Digest: d4ig3st\\n`},
		{"other base", `octocat\tReview **approve** by @octocat for #12 (head aaa111, base yyy) Digest: d4ig3st\\n`},
		{"other digest", `octocat\tReview **approve** by @octocat for #12 (head aaa111, base bbb000) Digest: other\\n`},
		{"empty", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeBin(t, append(authRules(), []fakeRule{
				{"api --paginate repos/acme/demo/issues/12/comments*", "0", c.out, ""},
			}...)...)
			h := mustOpen(t, testProject(t))
			ok, err := h.ReviewRecorded(context.Background(),
				protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
				protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
			if err != nil {
				t.Fatalf("ReviewRecorded: %v", err)
			}
			if ok {
				t.Fatal("expected review not to be found")
			}
		})
	}
}

func TestRecordReviewSkipsWhenAlreadyRecorded(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"api --paginate repos/acme/demo/issues/12/comments*", "0", recordedComment, ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	err := h.RecordReview(context.Background(),
		protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
		protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
	if err != nil {
		t.Fatalf("RecordReview: %v", err)
	}
	if hasCall(t, "pr comment") {
		t.Fatal("must not re-comment an already recorded review")
	}
}

func TestRecordReviewWriteErrorStillReadsBack(t *testing.T) {
	// The comment write fails, but the comment actually exists: the
	// uncertain write must be confirmed by reading back, not retried.
	fakeBin(t, append(authRules(), []fakeRule{
		{"@1:api --paginate repos/acme/demo/issues/12/comments*", "0", "", ""},
		{"@2:api --paginate repos/acme/demo/issues/12/comments*", "0", recordedComment, ""},
		{"pr comment 12 --repo acme/demo*", "1", "", "gh: HTTP 502"},
	}...)...)
	h := mustOpen(t, testProject(t))
	err := h.RecordReview(context.Background(),
		protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
		protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
	if err != nil {
		t.Fatalf("write error with confirmed comment must succeed, got %v", err)
	}
	calls := strings.Count(strings.Join(logLines(t), "\n"), "pr comment")
	if calls != 1 {
		t.Fatalf("expected exactly one write attempt, got %d", calls)
	}
}

func TestRecordReviewWriteErrorWithoutConfirmationFails(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"api --paginate repos/acme/demo/issues/12/comments*", "0", "", ""},
		{"pr comment 12 --repo acme/demo*", "1", "", "gh: HTTP 502"},
	}...)...)
	h := mustOpen(t, testProject(t))
	err := h.RecordReview(context.Background(),
		protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
		protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
	if err == nil || !strings.Contains(err.Error(), "record review") {
		t.Fatalf("expected unconfirmed write failure, got %v", err)
	}
}

func TestRecordReviewWritesThenConfirms(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"@1:api --paginate repos/acme/demo/issues/12/comments*", "0", "", ""},
		{"@2:api --paginate repos/acme/demo/issues/12/comments*", "0", recordedComment, ""},
		{"pr comment 12 --repo acme/demo*", "0", "https://github.com/acme/demo/pull/12#issuecomment-1\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	err := h.RecordReview(context.Background(),
		protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
		protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
	if err != nil {
		t.Fatalf("RecordReview: %v", err)
	}
	full := strings.Join(logLines(t), "\n")
	for _, want := range []string{"approve", "looks good", "d4ig3st", "aaa111", "bbb000", "octocat"} {
		if !strings.Contains(full, want) {
			t.Fatalf("comment missing %q: %s", want, full)
		}
	}
}

func TestRecordReviewFailsWhenNotConfirmed(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"api --paginate repos/acme/demo/issues/12/comments*", "0", "", ""},
		{"pr comment 12 --repo acme/demo*", "0", "https://github.com/acme/demo/pull/12#issuecomment-1\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	err := h.RecordReview(context.Background(),
		protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
		protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
	if err == nil || !strings.Contains(err.Error(), "not found after write") {
		t.Fatalf("expected unconfirmed write failure, got %v", err)
	}
}

// ---- merge ----

func mergeRules(state, mergeState, mergeable string, draft bool, rollup string) []fakeRule {
	return mergeRulesFull(state, mergeState, mergeable, draft, rollup, "bbb000", false)
}

func mergeRulesFull(state, mergeState, mergeable string, draft bool, rollup, baseOid string, cross bool) []fakeRule {
	return []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "bbb000\\trefs/heads/main\\n", ""},
		{"ls-remote origin refs/heads/fix-1*", "0", "aaa111\\trefs/heads/fix-1\\n", ""},
		{"pr view 12 --repo acme/demo --json number,headRefName,baseRefName,headRefOid,state,mergeStateStatus,mergeable,isDraft,statusCheckRollup,baseRefOid,isCrossRepository*", "0",
			fmt.Sprintf(`{"number":12,"headRefName":"fix-1","baseRefName":"main","headRefOid":"aaa111","state":"%s","mergeStateStatus":"%s","mergeable":"%s","isDraft":%t,"statusCheckRollup":%s,"baseRefOid":"%s","isCrossRepository":%t}`, state, mergeState, mergeable, draft, rollup, baseOid, cross) + "\\n", ""},
		{"pr merge 12 --repo acme/demo --merge --match-head-commit aaa111*", "0", "", ""},
		{"pr view 12 --repo acme/demo --json state*", "0", `{"state":"MERGED"}` + "\\n", ""},
	}
}

func okRollup() string {
	return `[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"SUCCESS"}]`
}

func TestMergeVerifiesHeadBaseCIAndBlocking(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	if err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !hasCall(t, "pr merge 12 --repo acme/demo --merge --match-head-commit aaa111") {
		t.Fatal("merge must pin the head commit")
	}
}

func TestMergeRejectsChangedHead(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[1][2] = "changed\\trefs/heads/fix-1\\n"
	fakeBin(t, append(authRules(), rules...)...)
	h := mustOpen(t, testProject(t))
	err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	if err == nil || !strings.Contains(err.Error(), "head") {
		t.Fatalf("expected stale head failure, got %v", err)
	}
	if hasCall(t, "pr merge") {
		t.Fatal("must not merge with changed head")
	}
	if !hasCall(t, "ls-remote origin refs/heads/fix-1") {
		t.Fatal("did not check the remote branch")
	}
}

func TestMergeRejectsDraft(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("OPEN", "CLEAN", "MERGEABLE", true, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	var ci interface{ CIState() string }
	if !errors.As(err, &ci) || ci.CIState() != "failed" {
		t.Fatalf("expected failed ci state error, got %v", err)
	}
	if !strings.Contains(err.Error(), "draft") {
		t.Fatalf("expected draft failure, got %v", err)
	}
	if hasCall(t, "pr merge") {
		t.Fatal("must not merge a draft PR")
	}
}

func TestMergeRejectsConflict(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("OPEN", "DIRTY", "CONFLICTING", false, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	var ci interface{ CIState() string }
	if !errors.As(err, &ci) || ci.CIState() != "failed" {
		t.Fatalf("expected failed ci state error, got %v", err)
	}
	if !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict failure, got %v", err)
	}
	if hasCall(t, "pr merge") {
		t.Fatal("must not merge a conflicting PR")
	}
}

func TestMergeRejectsBranchMismatch(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "other-branch", Head: "aaa111", Base: "bbb000"})
	if err == nil || !strings.Contains(err.Error(), "head branch") {
		t.Fatalf("expected branch mismatch failure, got %v", err)
	}
}

func TestMergeRejectsClosedPR(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("CLOSED", "CLEAN", "MERGEABLE", false, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	if err == nil || !strings.Contains(err.Error(), "not open") {
		t.Fatalf("expected closed PR failure, got %v", err)
	}
}

func TestMergeRequiredCIStates(t *testing.T) {
	cases := []struct {
		name       string
		rollup     string
		wantState  string
		wantSubstr string
	}{
		{
			name:       "missing job is pending",
			rollup:     `[{"name":"other","status":"COMPLETED","conclusion":"SUCCESS"}]`,
			wantState:  "pending",
			wantSubstr: "not reported",
		},
		{
			name:       "running checkrun is pending",
			rollup:     `[{"name":"ci/go","status":"IN_PROGRESS","conclusion":""},{"name":"ci/go","status":"COMPLETED","conclusion":"SUCCESS"}]`,
			wantState:  "pending",
			wantSubstr: "running",
		},
		{
			name:       "failed job is failed even with a sibling success",
			rollup:     `[{"name":"ci/go","status":"COMPLETED","conclusion":"SUCCESS"},{"name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]`,
			wantState:  "failed",
			wantSubstr: "unsuccessfully",
		},
		{
			name:       "status context pending",
			rollup:     `[{"__typename":"StatusContext","context":"ci/go","state":"PENDING"}]`,
			wantState:  "pending",
			wantSubstr: "running",
		},
		{
			name:       "status context failed",
			rollup:     `[{"__typename":"StatusContext","context":"ci/go","state":"FAILURE"}]`,
			wantState:  "failed",
			wantSubstr: "unsuccessfully",
		},
		{
			name:       "status context success passes",
			rollup:     `[{"__typename":"StatusContext","context":"ci/go","state":"SUCCESS"}]`,
			wantState:  "",
			wantSubstr: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeBin(t, append(authRules(), mergeRules("OPEN", "CLEAN", "MERGEABLE", false, c.rollup)...)...)
			h := mustOpen(t, testProject(t))
			err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
			if c.wantState == "" {
				if err != nil {
					t.Fatalf("expected success, got %v", err)
				}
				return
			}
			var ci interface{ CIState() string }
			if !errors.As(err, &ci) {
				t.Fatalf("expected CI error with CIState, got %T: %v", err, err)
			}
			if ci.CIState() != c.wantState {
				t.Fatalf("CIState = %q, want %q", ci.CIState(), c.wantState)
			}
			if !strings.Contains(err.Error(), c.wantSubstr) {
				t.Fatalf("error missing %q: %v", c.wantSubstr, err)
			}
			if hasCall(t, "pr merge") {
				t.Fatal("must not merge while required CI blocks")
			}
		})
	}
}

func TestMergeRejectsBlockedPR(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("OPEN", "BLOCKED", "MERGEABLE", false, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	var ci interface{ CIState() string }
	if err == nil || !errors.As(err, &ci) || ci.CIState() != "pending" {
		t.Fatalf("expected pending ci state error, got %v", err)
	}
	if !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected blocked merge failure, got %v", err)
	}
}

func TestMergeUnknownStateIsPending(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("OPEN", "UNKNOWN", "UNKNOWN", false, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	var ci interface{ CIState() string }
	if !errors.As(err, &ci) || ci.CIState() != "pending" {
		t.Fatalf("expected pending ci state error, got %v", err)
	}
	if hasCall(t, "pr merge") {
		t.Fatal("must not merge while GitHub has not written a state")
	}
}

func TestMergeAcceptsMergedAfterIdentityVerified(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("MERGED", "CLEAN", "MERGEABLE", false, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	if err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}); err != nil {
		t.Fatalf("expected merged success, got %v", err)
	}
	if hasCall(t, "pr merge") {
		t.Fatal("must not re-merge an already merged PR")
	}
}

func TestMergeRejectsCrossRepoAndBaseShaMismatch(t *testing.T) {
	cases := []struct {
		name            string
		baseOid         string
		cross           bool
		wantSubstrError string
	}{
		{"cross-repository", "bbb000", true, "cross-repository"},
		{"base sha mismatch", "older0", false, "base is"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeBin(t, append(authRules(), mergeRulesFull("OPEN", "CLEAN", "MERGEABLE", false, okRollup(), c.baseOid, c.cross)...)...)
			h := mustOpen(t, testProject(t))
			err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
			if err == nil || !strings.Contains(err.Error(), c.wantSubstrError) {
				t.Fatalf("expected %s failure, got %v", c.name, err)
			}
			if hasCall(t, "pr merge") {
				t.Fatal("must not merge a PR whose identity no longer matches")
			}
		})
	}
}

func TestMergeChecksRequiredCIBeforeBlockedState(t *testing.T) {
	// A blocked PR whose required check is missing must surface as a CI
	// state error, not the generic blocked failure.
	fakeBin(t, append(authRules(), mergeRules("OPEN", "BLOCKED", "MERGEABLE", false, `[{"name":"other","status":"COMPLETED","conclusion":"SUCCESS"}]`)...)...)
	h := mustOpen(t, testProject(t))
	err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	var ci interface{ CIState() string }
	if !errors.As(err, &ci) {
		t.Fatalf("expected CI state error before blocked check, got %T: %v", err, err)
	}
	if ci.CIState() != "pending" {
		t.Fatalf("CIState = %q, want pending", ci.CIState())
	}
	if hasCall(t, "pr merge") {
		t.Fatal("must not merge while required CI blocks")
	}
}

func TestMergeIsIdempotentWhenAlreadyMerged(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("MERGED", "CLEAN", "MERGEABLE", false, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	if err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if hasCall(t, "pr merge 12") {
		t.Fatal("must not re-merge")
	}
}

func TestMergeFailureOnUncertainOutcome(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[4][2] = `{"state":"OPEN"}`
	fakeBin(t, append(authRules(), rules...)...)
	h := mustOpen(t, testProject(t))
	if err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}); err == nil {
		t.Fatal("expected failure when read back shows not merged")
	}
	if !hasCall(t, "pr merge 12") || !hasCall(t, "pr view 12 --repo acme/demo --json state") {
		t.Fatal("did not attempt and verify merge")
	}
}

func TestMergeReportsCommandTimeoutAsFailure(t *testing.T) {
	fakeBin(t, append(authRules(), mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())...)...)
	h := mustOpen(t, testProject(t))
	// Fake commands finish instantly; a negative timeout must still fail
	// the run before any merge is attempted.
	old := commandTimeout
	commandTimeout = -1 * time.Second
	defer func() { commandTimeout = old }()
	if err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}); err == nil {
		t.Fatal("expected timeout failure")
	}
}

// ---- close ----

func TestCloseClosesAndVerifies(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue close 9 --repo acme/demo*", "0", "", ""},
		{"issue view 9 --repo acme/demo --json state*", "0", `{"state":"CLOSED"}` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	if err := h.Close(context.Background(), "9"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestCloseFailsWhenReadBackOpen(t *testing.T) {
	fakeBin(t, append(authRules(), []fakeRule{
		{"issue close 9 --repo acme/demo*", "0", "", ""},
		{"issue view 9 --repo acme/demo --json state*", "0", `{"state":"OPEN"}` + "\\n", ""},
	}...)...)
	h := mustOpen(t, testProject(t))
	if err := h.Close(context.Background(), "9"); err == nil {
		t.Fatal("expected failure when issue still open")
	}
}

func TestProjectPathMustExist(t *testing.T) {
	fakeBin(t, authRules()...)
	p := testProject(t)
	p.Path = filepath.Join(os.TempDir(), "clickvibe-github-nonexistent-zzz")
	if _, err := Open(p); err == nil {
		t.Fatal("expected error for missing project path")
	}
}

func TestMergeAdvancedTargetBeforeWrite(t *testing.T) {
	for _, atView := range []bool{true, false} {
		t.Run(fmt.Sprint(atView), func(t *testing.T) {
			rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
			if atView {
				rules = mergeRulesFull("OPEN", "CLEAN", "MERGEABLE", false, okRollup(), "newer0", false)
			}
			rules[0][2] = "newer0\\trefs/heads/main\\n"
			fakeBin(t, append(authRules(), rules...)...)
			h := mustOpen(t, testProject(t))
			err := h.Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
			if !errors.Is(err, protocol.ErrBaseChanged) || hasCall(t, "pr merge") {
				t.Fatal(err)
			}
		})
	}
}

// UpdateBody writes the confirmed correction and treats its own read-back as
// the receipt: a lost CLI return after a visible write succeeds, and a write
// that never landed is an error — never a second write.
func TestUpdateBody(t *testing.T) {
	view := func(title, body string) fakeRule {
		return fakeRule{"issue view 7 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":7,"title":"` + title + `","body":"` + body + `","url":"https://github.com/acme/demo/issues/7","state":"OPEN","labels":[{"name":"clickvibe"}]}` + "\\n", ""}
	}
	newBody := "corrected goal"
	t.Run("write confirmed by read-back", func(t *testing.T) {
		fakeBin(t, append(authRules(),
			fakeRule{"issue edit 7 --repo acme/demo --title* --body*", "0", "", ""},
			view("corrected title", newBody),
		)...)
		h := mustOpen(t, testProject(t))
		got, err := h.UpdateBody(context.Background(), "7", "corrected title", newBody)
		if err != nil || got.Title != "corrected title" || got.Body != newBody {
			t.Fatalf("UpdateBody = %+v, %v", got, err)
		}
	})
	t.Run("lost receipt after a landed write", func(t *testing.T) {
		fakeBin(t, append(authRules(),
			fakeRule{"issue edit 7 --repo acme/demo --title* --body*", "1", "", "gh: connection reset"},
			view("corrected title", newBody),
		)...)
		h := mustOpen(t, testProject(t))
		got, err := h.UpdateBody(context.Background(), "7", "corrected title", newBody)
		if err != nil || got.Body != newBody {
			t.Fatalf("a landed write with a lost receipt must succeed: %+v, %v", got, err)
		}
	})
	t.Run("write never landed", func(t *testing.T) {
		fakeBin(t, append(authRules(),
			fakeRule{"issue edit 7 --repo acme/demo --title* --body*", "1", "", "gh: connection reset"},
			view("old title", "old body"),
		)...)
		h := mustOpen(t, testProject(t))
		if _, err := h.UpdateBody(context.Background(), "7", "corrected title", newBody); err == nil {
			t.Fatal("an unresolved edit must be an error for the caller to reconcile")
		}
	})
}
