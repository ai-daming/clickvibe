package github

import (
	"context"
	"encoding/json"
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
		Name: "demo",
		Kind: "github",
		Path: t.TempDir(),
		Repo: "acme/demo",
		Base: "main",
	}
}

func testHost(t *testing.T) *Host {
	t.Helper()
	return &Host{project: testProject(t), login: "octocat"}
}

func TestOpenVerifiesIdentity(t *testing.T) {
	fakeBin(t, authRules()...)
	h, err := Open(testProject(t))
	if err != nil || h.(*Host).login != "octocat" || !hasCall(t, "auth status") {
		t.Fatalf("open identity: %v %v", h, err)
	}
}

func TestOpenRejectsInvalidProject(t *testing.T) {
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
	p2.Repo = "acme/demo"
	p2.Path = filepath.Join(os.TempDir(), "clickvibe-github-nonexistent-zzz")
	if _, err := Open(p2); err == nil {
		t.Fatal("expected error for missing project path")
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
	fakeBin(t, []fakeRule{
		{"@2:api graphql *label=clickvibe*", "1", "", "gh: Not Found (HTTP 404)"},
		{"@1:api graphql *label=clickvibe*", "0", graphPage("", ""), ""},
		{"api graphql *", "0", graphPage(graphIssue, ""), ""},
		{"issue view 12 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":12,"title":"PR-ish","body":"","url":"https://github.com/acme/demo/pull/12","state":"OPEN","labels":[]}` + "\\n", ""},
		{"issue view 7 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":7,"title":"Add fizz","createdAt":"2026-01-02T00:00:00Z","body":"do it","url":"https://github.com/acme/demo/issues/7","state":"CLOSED","labels":[{"name":"clickvibe"}]}` + "\\n", ""},
	}...)
	h := testHost(t)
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
	if !gh.Closed || gh.URL == "" || !gh.CreatedAt.Equal(issues[0].CreatedAt) || gh.OpenBlockers != nil {
		t.Fatalf("unexpected issue: %+v", gh)
	}
	_, err = h.Get(context.Background(), "12")
	if err == nil || !strings.Contains(err.Error(), "pull request") {
		t.Fatalf("expected PR rejection, got %v", err)
	}

	if _, err := h.Get(context.Background(), "HEAD; rm -rf /"); err == nil {
		t.Fatal("expected error for non-numeric id")
	}

	h.project.RequiredLabel = "clickvibe"
	issues, err = h.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("unexpected issues: %+v", issues)
	}
	if !graphCall(t, "label=clickvibe") || !graphCall(t, "labels: [$label]") {
		t.Fatal("list must filter by the required label")
	}

	if _, err := h.List(context.Background()); err == nil {
		t.Fatal("expected failure")
	} else if !strings.Contains(err.Error(), "list issues") {
		t.Fatalf("error must name phase: %v", err)
	}
}

func TestCreateIsIdempotentByRequestID(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0",
			`[{"number":7,"title":"Add fizz","body":"x <!-- clickvibe:request:r1 -->","url":"https://github.com/acme/demo/issues/7","state":"OPEN","labels":[]}]` + "\\n", ""},
		{"issue view 7 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":7,"title":"Add fizz","body":"x <!-- clickvibe:request:r1 -->","url":"https://github.com/acme/demo/issues/7","state":"OPEN","labels":[]}` + "\\n", ""},
	}...)
	h := testHost(t)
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
	fakeBin(t, []fakeRule{
		{"@1:issue list --repo acme/demo --state all --search *", "0", "[]\\n", ""},
		{"issue create --repo acme/demo*", "0", "", ""},
		{"@2:issue list --repo acme/demo --state all --search *", "0", "[" + issueJSON + "]\\n", ""},
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0", issueJSON + "\\n", ""},
	}...)
	h := testHost(t)
	issue, err := h.Create(context.Background(), "t", "b", "r1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if issue.ID != "9" {
		t.Fatalf("expected recovered issue 9, got %q", issue.ID)
	}
}

func TestCreateSearchFailureMustNotBlindWrite(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "gh: not json at all\\n", ""},
	}...)
	h := testHost(t)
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
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"issue create --repo acme/demo --title Add fizz*", "0", "https://github.com/acme/demo/issues/9\\n", ""},
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":9,"title":"Add fizz","body":"do it <!-- clickvibe:request:r2 -->","url":"https://github.com/acme/demo/issues/9","state":"OPEN","labels":[{"name":"clickvibe"}]}` + "\\n", ""},
	}...)
	p := testProject(t)
	p.RequiredLabel = "clickvibe"
	h := &Host{project: p, login: "octocat"}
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
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"issue create --repo acme/demo --title t*", "0", "https://github.com/acme/demo/issues/9\\n", ""},
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			`{"number":9,"title":"t","body":"no marker here","url":"https://github.com/acme/demo/issues/9","state":"OPEN","labels":[]}` + "\\n", ""},
	}...)
	h := testHost(t)
	if _, err := h.Create(context.Background(), "t", "b", "r2"); err == nil || !strings.Contains(err.Error(), "marker") {
		t.Fatalf("expected marker read-back failure, got %v", err)
	}
}

func TestBaseFetchesLatestBaseline(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"@1:fetch origin +refs/heads/main:refs/remotes/origin/main*", "128", "", "fatal: could not read from remote repository"},
		{"fetch origin +refs/heads/main:refs/remotes/origin/main*", "0", "", ""},
		{"rev-parse refs/remotes/origin/main*", "0", "bbb000\\n", ""},
	}...)
	h := testHost(t)
	_, err := h.Base(context.Background())
	if err == nil || !strings.Contains(err.Error(), "fetch base") {
		t.Fatalf("expected fetch base failure, got %v", err)
	}
	if strings.Contains(err.Error(), "exit status") {
		t.Fatalf("error must carry the stderr cause: %v", err)
	}
	if hasCall(t, "rev-parse") {
		t.Fatal("used stale baseline after fetch failure")
	}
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

const prJSON = `{"number":12,"url":"https://github.com/acme/demo/pull/12","headRefName":"fix-1","baseRefName":"main","headRefOid":"aaa111","baseRefOid":"bbb000","body":"Refs #7 summary here","state":"OPEN","isCrossRepository":false}`

func TestLookupCandidate(t *testing.T) {
	// The head filter alone doesn't establish the PR's identity.
	for _, tc := range []struct{ rows, state string }{
		{"[]", ""},
		{"[" + strings.Join([]string{
			strings.Replace(prJSON, "false", "true", 1),
			strings.Replace(prJSON, "fix-1", "other", 1),
			strings.Replace(prJSON, "main", "develop", 1),
			strings.Replace(prJSON, "#7", "#70", 1),
		}, ",") + "]", ""},
		{"[" + prJSON + "]", "OPEN"},
		{"[" + strings.Replace(prJSON, "OPEN", "MERGED", 1) + "]", "MERGED"},
		{"[" + strings.Replace(prJSON, "OPEN", "CLOSED", 1) + "]", "CLOSED"},
	} {
		fakeBin(t, fakeRule{"pr list --repo acme/demo --state all --head fix-1*", "0", tc.rows, ""})
		pr, err := testHost(t).Lookup(t.Context(), "7", "fix-1")
		if err != nil {
			t.Fatal(err)
		}
		if tc.state == "" {
			if pr.ID != "" || pr.Branch != "" {
				t.Fatalf("unrelated PR returned: %+v", pr)
			}
			continue
		}
		if pr.ID != "12" || pr.Branch != "fix-1" || pr.Head != "aaa111" || pr.Base != "bbb000" || pr.Merged != (tc.state == "MERGED") || pr.Closed != (tc.state == "CLOSED") {
			t.Fatalf("%s: %+v", tc.state, pr)
		}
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
	fakeBin(t, publishCreateRules()...)
	h := testHost(t)
	issue := protocol.Issue{ID: "7", Title: "t"}
	for _, branch := range []string{"", "main"} {
		if _, err := h.Publish(context.Background(), issue, branch, "aaa111", "bbb000", "s"); err == nil {
			t.Fatalf("expected rejection for branch %q", branch)
		}
	}
	if hasCall(t, "push origin") || hasCall(t, "pr create") {
		t.Fatal("must not touch the remote for a reserved branch")
	}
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

func TestPublishReadBackRequiresExactCandidate(t *testing.T) {
	for _, bad := range []string{
		strings.Replace(prJSON, "false", "true", 1),
		strings.Replace(prJSON, "fix-1", "unrelated", 1),
		strings.Replace(prJSON, "main", "develop", 1),
		strings.Replace(prJSON, "aaa111", "zzz", 1),
		strings.NewReplacer("OPEN", "MERGED", "bbb000", "old").Replace(prJSON),
	} {
		rules := publishCreateRules()
		rules[len(rules)-1][2] = bad
		fakeBin(t, rules...)
		if _, err := testHost(t).Publish(t.Context(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s"); err == nil || !strings.Contains(err.Error(), "read back pr") || strings.Contains(err.Error(), "unmatched call") {
			t.Fatalf("accepted mismatched PR %s: %v", bad, err)
		}
	}
}

func TestPublishExistingPRWithStaleBaseOID(t *testing.T) {
	stale := strings.Replace(prJSON, "bbb000", "old", 1)
	rules := publishCreateRules()
	rules[3][2] = "[" + stale + "]"
	rules[5][2] = stale
	fakeBin(t, rules...)
	pr, err := testHost(t).Publish(t.Context(), protocol.Issue{ID: "7"}, "fix-1", "aaa111", "bbb000", "s")
	if err != nil || pr.ID != "12" || pr.Head != "aaa111" || pr.Base != "bbb000" || !hasCall(t, "push origin") || hasCall(t, "pr create") {
		t.Fatalf("expected the existing PR on the verified target: %+v %v", pr, err)
	}
}

func TestPublishBaseMismatchAfterPush(t *testing.T) {
	for _, tc := range []struct{ name, exit, out, stderr, cause string }{
		{"moved", "0", "newer0\\trefs/heads/main\\n", "", "newer0"},
		{"unavailable", "1", "", "fatal: remote unavailable", "remote unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := publishCreateRules()
			rules[5][2] = strings.Replace(prJSON, "bbb000", "old", 1)
			second := fakeRule{"@2:" + rules[0][0], tc.exit, tc.out, tc.stderr}
			fakeBin(t, append([]fakeRule{second}, rules...)...)
			_, err := testHost(t).Publish(t.Context(), protocol.Issue{ID: "7"}, "fix-1", "aaa111", "bbb000", "s")
			if !protocol.WriteWasAttempted(err) || errors.Is(err, protocol.ErrBaseChanged) || !strings.Contains(err.Error(), tc.cause) {
				t.Fatalf("expected a post-write confirmation failure: %v", err)
			}
		})
	}
}

func TestPublishReusesRemoteBranchAndExistingPR(t *testing.T) {
	rules := publishCreateRules()
	rules[1][2] = "aaa111\\trefs/heads/fix-1\\n"
	initial := rules[3]
	initial[0] = "@1:" + initial[0]
	rules[3][2] = "[" + prJSON + "]"
	fakeBin(t, append([]fakeRule{initial}, rules...)...)
	h := testHost(t)
	for attempt := 1; attempt <= 2; attempt++ {
		pr, err := h.Publish(t.Context(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s")
		if err != nil || pr.ID != "12" || pr.Head != "aaa111" {
			t.Fatalf("attempt %d: %+v %v", attempt, pr, err)
		}
		if hasCall(t, "push origin") || strings.Count(strings.Join(logLines(t), "\n"), "pr create") != 1 {
			t.Fatalf("attempt %d: expected one creation and no push", attempt)
		}
	}
}

func TestPublishNeverForcePushes(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "bbb000\\trefs/heads/main\\n", ""},
		{"ls-remote origin refs/heads/fix-1*", "0", "old999\\trefs/heads/fix-1\\n", ""},
		{"push origin aaa111:refs/heads/fix-1*", "1", "", "error: failed to push some refs (non-fast-forward)"},
	}...)
	h := testHost(t)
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
	fakeBin(t, []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "newer0\\trefs/heads/main\\n", ""},
	}...)
	h := testHost(t)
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

// ---- review recording ----

const recordedComment = "octocat\tReview **approve** by @octocat for #12 (head aaa111, base bbb000) looks good Digest: d4ig3st"

func TestReviewRecordedCandidateBinding(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"@1:api --paginate repos/acme/demo/issues/12/comments*", "0", strings.Join([]string{
			strings.Replace(recordedComment, "octocat", "someoneelse", 1),
			strings.Replace(recordedComment, "aaa111", "zzz", 1),
			strings.Replace(recordedComment, "bbb000", "yyy", 1),
			strings.Replace(recordedComment, "d4ig3st", "other", 1),
		}, "\\n"), ""},
		{"api --paginate repos/acme/demo/issues/12/comments*", "0", recordedComment, ""},
	}...)
	h := testHost(t)
	v := protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"}
	pr := protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"}
	if ok, err := h.ReviewRecorded(t.Context(), pr, v); err != nil || ok {
		t.Fatalf("accepted a mismatched author, head, base or digest: %v", err)
	}
	if ok, err := h.ReviewRecorded(t.Context(), pr, v); err != nil || !ok {
		t.Fatalf("record missing: %v", err)
	}
	if err := h.RecordReview(t.Context(), pr, v); err != nil || hasCall(t, "pr comment") {
		t.Fatalf("duplicate review: %v", err)
	}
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

func TestRecordReviewConfirmsExactlyOneWrite(t *testing.T) {
	const list = "api --paginate repos/acme/demo/issues/12/comments*"
	for _, tc := range []struct{ exit, receipt, wantError string }{
		{"0", recordedComment, ""}, {"1", recordedComment, ""},
		{"0", "", "not found after write"}, {"1", "", "record review"},
	} {
		fakeBin(t, fakeRule{"@1:" + list, "0", "", ""}, fakeRule{"@2:" + list, "0", tc.receipt, ""}, fakeRule{"pr comment 12 --repo acme/demo*", tc.exit, "", "gh: HTTP 502"})
		err := testHost(t).RecordReview(t.Context(), protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
			protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
		if (err == nil) != (tc.wantError == "") || err != nil && !strings.Contains(err.Error(), tc.wantError) {
			t.Fatalf("%+v: %v", tc, err)
		}
		full := strings.Join(logLines(t), "\n")
		if strings.Count(full, "pr comment") != 1 || strings.Count(full, "api --paginate") != 2 {
			t.Fatalf("expected read, one write, confirmation: %s", full)
		}
		for _, want := range []string{"approve", "looks good", "d4ig3st", "aaa111", "bbb000", "octocat"} {
			if !strings.Contains(full, want) {
				t.Fatalf("comment missing %q: %s", want, full)
			}
		}
	}
}

// ---- merge ----

func mergeRules(state, mergeState, mergeable string, draft bool, rollup string) []fakeRule {
	return mergeRulesFull(state, mergeState, mergeable, draft, rollup, "bbb000", false)
}

func mergeRulesFull(state, mergeState, mergeable string, draft bool, rollup, baseOid string, cross bool) []fakeRule {
	rules := []fakeRule{
		{"ls-remote origin refs/heads/main*", "0", "bbb000\\trefs/heads/main\\n", ""},
		{"ls-remote origin refs/heads/fix-1*", "0", "aaa111\\trefs/heads/fix-1\\n", ""},
		{"pr view 12 --repo acme/demo --json number,headRefName,baseRefName,headRefOid,state,mergeStateStatus,mergeable,isDraft,statusCheckRollup,baseRefOid,isCrossRepository*", "0",
			fmt.Sprintf(`{"number":12,"headRefName":"fix-1","baseRefName":"main","headRefOid":"aaa111","state":"%s","mergeStateStatus":"%s","mergeable":"%s","isDraft":%t,"statusCheckRollup":%s,"baseRefOid":"%s","isCrossRepository":%t}`, state, mergeState, mergeable, draft, rollup, baseOid, cross) + "\\n", ""},
		{"pr merge 12 --repo acme/demo --merge --match-head-commit aaa111*", "0", "", ""},
		{"pr view 12 --repo acme/demo --json state*", "0", `{"state":"MERGED"}` + "\\n", ""},
		{"api repos/acme/demo/branches/main", "0", `{"protected":false}`, ""},
		{"api repos/acme/demo/rules/branches/main?per_page=100&page=1", "0", `[]`, ""},
	}
	if mergeState == "BLOCKED" {
		nodes := strings.ReplaceAll(strings.Trim(rollup, "[]"), "}", `,"isRequired":false}`)
		rules = append(rules, civGraphQLRule(nodes)...)
	}
	return rules
}

func okRollup() string {
	return `[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"SUCCESS"}]`
}

func TestMergeVerifiesHeadBaseCIAndBlocking(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	first := rules[2]
	first[0] = "@1:" + first[0]
	rules[2] = mergeRules("MERGED", "CLEAN", "MERGEABLE", false, okRollup())[2]
	fakeBin(t, append([]fakeRule{first}, rules...)...)
	h := testHost(t)
	pr := protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}
	if err := h.Merge(t.Context(), pr); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !hasCall(t, "pr merge 12 --repo acme/demo --merge --match-head-commit aaa111") {
		t.Fatal("merge must pin the head commit")
	}
	if err := h.Merge(t.Context(), pr); err != nil || strings.Count(strings.Join(logLines(t), "\n"), "pr merge") != 1 {
		t.Fatalf("merge replay: %v", err)
	}
}

func TestMergeRejectsChangedHead(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[1][2] = "changed\\trefs/heads/fix-1\\n"
	fakeBin(t, rules...)
	h := testHost(t)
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

func TestMergeRefusesUnsafePR(t *testing.T) {
	for _, tc := range []struct {
		state, status, mergeable, branch, kind, cause string
		draft                                         bool
	}{
		{"OPEN", "CLEAN", "MERGEABLE", "fix-1", "failed", "draft", true},
		{"OPEN", "DIRTY", "CONFLICTING", "fix-1", "failed", "conflict", false},
		{"OPEN", "BLOCKED", "MERGEABLE", "fix-1", "pending", "blocked", false},
		{"OPEN", "UNKNOWN", "UNKNOWN", "fix-1", "pending", "", false},
		{"OPEN", "CLEAN", "MERGEABLE", "other-branch", "", "head branch", false},
		{"OPEN", "CLEAN", "MERGEABLE", "fix-1", "", "cross-repository", false},
		{"CLOSED", "CLEAN", "MERGEABLE", "fix-1", "", "not open", false},
	} {
		fakeBin(t, mergeRulesFull(tc.state, tc.status, tc.mergeable, tc.draft, okRollup(), "bbb000", tc.cause == "cross-repository")...)
		err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: tc.branch, Head: "aaa111", Base: "bbb000"})
		var ci interface{ CIState() string }
		if err == nil || !strings.Contains(err.Error(), tc.cause) || hasCall(t, "pr merge") || tc.kind != "" && (!errors.As(err, &ci) || ci.CIState() != tc.kind) {
			t.Fatalf("unsafe merge %+v: %v", tc, err)
		}
	}
}

func TestMergeReportedCIStates(t *testing.T) {
	cases := []struct {
		name       string
		rollup     string
		wantState  string
		wantSubstr string
	}{
		{
			name:      "other green check passes",
			rollup:    `[{"name":"other","status":"COMPLETED","conclusion":"SUCCESS"}]`,
			wantState: "",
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
			var checks []ghCheck
			if err := json.Unmarshal([]byte(c.rollup), &checks); err != nil {
				t.Fatal(err)
			}
			err := reportedChecks(checks)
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
		})
	}
}

// CIJobs lists every known failed job of the judged state, so a
// diagnosis built from the gate's error names all failing jobs even when
// only the first could be fetched. The draft and conflict merge-state
// errors keep their "merge state" semantics and list that pseudo-job.
func TestCIStateErrorListsAllKnownFailedJobs(t *testing.T) {
	var checks []ghCheck
	if err := json.Unmarshal([]byte(`[
		{"name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"},
		{"name":"ci/lint","status":"COMPLETED","conclusion":"FAILURE"},
		{"name":"ci/lint","status":"COMPLETED","conclusion":"SUCCESS"}
	]`), &checks); err != nil {
		t.Fatal(err)
	}
	err := reportedChecks(checks)
	var ci interface {
		CIState() string
		CIJob() string
		CIJobs() []string
	}
	if !errors.As(err, &ci) || ci.CIState() != "failed" {
		t.Fatalf("two failed jobs must fail the gate: %v", err)
	}
	if ci.CIJob() != "ci/go" {
		t.Fatalf("CIJob keeps naming the first judged job: %q", ci.CIJob())
	}
	jobs := ci.CIJobs()
	if len(jobs) != 2 || jobs[0] != "ci/go" || jobs[1] != "ci/lint" {
		t.Fatalf("CIJobs must list every known failed job in order: %v", jobs)
	}

	// A mixed pending gate lists every pending job: queued and running alike.
	var pending []ghCheck
	if err := json.Unmarshal([]byte(`[
		{"name":"ci/queued","status":"QUEUED","conclusion":""},
		{"name":"ci/go","status":"IN_PROGRESS","conclusion":""}
	]`), &pending); err != nil {
		t.Fatal(err)
	}
	err = reportedChecks(pending)
	ci = nil
	if !errors.As(err, &ci) || ci.CIState() != "pending" {
		t.Fatalf("a running and a queued job must both hold the gate: %v", err)
	}
	pjobs := ci.CIJobs()
	if len(pjobs) != 2 || pjobs[0] != "ci/queued" || pjobs[1] != "ci/go" {
		t.Fatalf("CIJobs must list every pending job: %v", pjobs)
	}

	// Draft and conflict errors keep naming the merge-state pseudo-job.
	state := &ciStateError{job: "merge state", state: "failed", cause: "PR has conflicts with the base branch"}
	if state.CIJob() != "merge state" || state.CIState() != "failed" {
		t.Fatalf("merge-state semantics must stay: %+v", state)
	}
	if mj := state.CIJobs(); len(mj) != 1 || mj[0] != "merge state" {
		t.Fatalf("the merge-state pseudo-job stays listed: %v", mj)
	}
}

func TestMergeChecksReportedCIBeforeBlockedState(t *testing.T) {
	// Reported jobs must stop an otherwise clean merge, and the job
	// diagnostic must take precedence over GitHub's generic blocked state.
	for _, tc := range []struct{ status, rollup, kind, cause string }{
		{"BLOCKED", "[]", "pending", "blocked"},
		{"CLEAN", `[{"name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]`, "failed", "unsuccessfully"},
	} {
		fakeBin(t, mergeRules("OPEN", tc.status, "MERGEABLE", false, tc.rollup)...)
		err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
		var ci interface{ CIState() string }
		if !errors.As(err, &ci) || ci.CIState() != tc.kind || !strings.Contains(err.Error(), tc.cause) || hasCall(t, "pr merge") {
			t.Fatalf("expected %s without merge for %s: %v", tc.kind, tc.status, err)
		}
	}
}

func TestMergeFailureOnUncertainOutcome(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[4][2] = `{"state":"OPEN"}`
	fakeBin(t, rules...)
	h := testHost(t)
	if err := h.Merge(context.Background(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"}); err == nil {
		t.Fatal("expected failure when read back shows not merged")
	}
	if !hasCall(t, "pr merge 12") || !hasCall(t, "pr view 12 --repo acme/demo --json state") {
		t.Fatal("did not attempt and verify merge")
	}
}

func TestMergeReportsCommandTimeoutAsFailure(t *testing.T) {
	fakeBin(t, mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())...)
	h := testHost(t)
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
	fakeBin(t, []fakeRule{
		{"@1:issue view 9 --repo acme/demo --json state*", "0", "{\"state\":\"OPEN\"}", ""},
		{"issue close 9 --repo acme/demo*", "0", "", ""},
		{"@2:issue view 9 --repo acme/demo --json state*", "0", `{"state":"CLOSED"}` + "\\n", ""},
	}...)
	h := testHost(t)
	if err := h.Close(t.Context(), "9"); err == nil {
		t.Fatal("accepted open issue")
	}
	if err := h.Close(context.Background(), "9"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMergeStaleBaseOID(t *testing.T) {
	for _, tc := range []struct{ name, state, status, from, to, cause string }{
		{"open", "OPEN", "CLEAN", "", "", ""},
		{"CI pending", "OPEN", "BLOCKED", "", "", "blocked"},
		{"merged", "MERGED", "CLEAN", "", "", "PR base"},
		{"retargeted", "OPEN", "CLEAN", "main", "other", "PR targets"},
		{"changed head", "OPEN", "CLEAN", "aaa111", "other", "PR head"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := mergeRulesFull(tc.state, tc.status, "MERGEABLE", false, okRollup(), "old", false)
			if tc.from != "" {
				rules[2][2] = strings.Replace(rules[2][2], tc.from, tc.to, 1)
			}
			fakeBin(t, rules...)
			err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
			if tc.cause == "" {
				if err != nil || !hasCall(t, "ls-remote origin refs/heads/main") || !hasCall(t, "pr merge") {
					t.Fatalf("expected merge on verified target: %v", err)
				}
			} else if err == nil || errors.Is(err, protocol.ErrBaseChanged) || !strings.Contains(err.Error(), tc.cause) || hasCall(t, "pr merge") {
				t.Fatalf("expected %q without merge: %v", tc.cause, err)
			}
		})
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
			fakeBin(t, rules...)
			h := testHost(t)
			err := h.Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
			if !errors.Is(err, protocol.ErrBaseChanged) || !hasCall(t, "ls-remote origin refs/heads/main") || !strings.Contains(err.Error(), "newer0") || hasCall(t, "pr merge") {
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
		fakeBin(t,
			fakeRule{"issue edit 7 --repo acme/demo --title* --body*", "0", "", ""},
			view("corrected title", newBody),
		)
		h := testHost(t)
		got, err := h.UpdateBody(context.Background(), "7", "corrected title", newBody)
		if err != nil || got.Title != "corrected title" || got.Body != newBody {
			t.Fatalf("UpdateBody = %+v, %v", got, err)
		}
	})
	t.Run("lost receipt after a landed write", func(t *testing.T) {
		fakeBin(t,
			fakeRule{"issue edit 7 --repo acme/demo --title* --body*", "1", "", "gh: connection reset"},
			view("corrected title", newBody),
		)
		h := testHost(t)
		got, err := h.UpdateBody(context.Background(), "7", "corrected title", newBody)
		if err != nil || got.Body != newBody {
			t.Fatalf("a landed write with a lost receipt must succeed: %+v, %v", got, err)
		}
	})
	t.Run("write never landed", func(t *testing.T) {
		fakeBin(t,
			fakeRule{"issue edit 7 --repo acme/demo --title* --body*", "1", "", "gh: connection reset"},
			view("old title", "old body"),
		)
		h := testHost(t)
		if _, err := h.UpdateBody(context.Background(), "7", "corrected title", newBody); err == nil {
			t.Fatal("an unresolved edit must be an error for the caller to reconcile")
		}
	})
}

func TestCreatePRURLForCandidateBranch(t *testing.T) {
	h := &Host{project: protocol.Project{Repo: "ai-daming/clickvibe", Base: "dev"}}
	got := h.CreatePRURL("clickvibe/ab12")
	want := "https://github.com/ai-daming/clickvibe/compare/dev...clickvibe/ab12?expand=1"
	if got != want {
		t.Fatalf("CreatePRURL = %q, want %q", got, want)
	}
	if got := h.CreatePRURL(""); got != "" {
		t.Fatalf("empty branch must have no compare URL: %q", got)
	}
	for _, p := range []protocol.Project{{Base: "dev"}, {Repo: "ai-daming/clickvibe"}} {
		if got := (&Host{project: p}).CreatePRURL("clickvibe/ab12"); got != "" {
			t.Fatalf("incomplete project %+v must have no compare URL: %q", p, got)
		}
	}
	if got := (&Host{project: protocol.Project{Repo: "acme/demo", Base: "release/1.0"}}).CreatePRURL("fix/a#b"); got != "https://github.com/acme/demo/compare/release/1.0...fix/a%23b?expand=1" {
		t.Fatalf("segments must be escaped without hiding path separators: %q", got)
	}
}
