package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Partial-evidence boundary: the fake gh CLI answers every call the real
// GitHub host makes, but no real GitHub repository is involved and no
// production write happens. The run proves only that the actual Server
// claim entry and the actual GitHub host interact correctly over the gh
// command surface.

// ghRule drives the fake gh executable: a glob matched against the joined
// argv, an exit code, and stdout/stderr with \n escapes.
type ghRule [4]string

const ghDispatcher = `#!/bin/bash
if [ -n "$FAKE_LOG" ]; then
  printf '%s\t' "$@" >> "$FAKE_LOG"
  echo >> "$FAKE_LOG"
fi
while IFS= read -r pat && IFS= read -r ex && IFS= read -r out && IFS= read -r errout; do
  [ -z "$pat" ] && continue
  if [[ "$*" == $pat ]]; then
    [ -n "$out" ] && printf '%b' "$out"
    [ -n "$errout" ] && printf '%b' "$errout" >&2
    exit "$ex"
  fi
done < "$FAKE_RULES"
echo "fake gh: unmatched call: $*" >&2
exit 64
`

const gitPassthrough = `#!/bin/bash
if [ -n "$FAKE_LOG" ]; then
  printf 'git\t' >> "$FAKE_LOG"
  printf '%s\t' "$@" >> "$FAKE_LOG"
  echo >> "$FAKE_LOG"
fi
exec /usr/bin/git "$@"
`

// ghNow stamps fixture issues at the current minute, so a claim's
// historical-issue window never skips them.
func ghNow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:00Z")
}

// ghFixture installs the fake gh and a pass-through git onto PATH, with a
// rules file the test can rewrite between phases.
type ghFixture struct {
	rulesPath string
	logPath   string
}

func newGhFixture(t *testing.T) *ghFixture {
	t.Helper()
	dir := t.TempDir()
	writeScript(t, filepath.Join(dir, "gh"), ghDispatcher)
	writeScript(t, filepath.Join(dir, "git"), gitPassthrough)
	f := &ghFixture{
		rulesPath: filepath.Join(dir, "rules"),
		logPath:   filepath.Join(t.TempDir(), "calls.log"),
	}
	f.setRules(t)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_RULES", f.rulesPath)
	t.Setenv("FAKE_LOG", f.logPath)
	return f
}

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (f *ghFixture) setRules(t *testing.T, rules ...ghRule) {
	t.Helper()
	var b strings.Builder
	for _, r := range rules {
		for i, field := range r {
			if strings.Contains(field, "\n") {
				t.Fatalf("rule field %d contains a raw newline: %q", i, field)
			}
			b.WriteString(field + "\n")
		}
	}
	if err := os.WriteFile(f.rulesPath, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *ghFixture) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.logPath)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if l != "" {
			lines = append(lines, strings.ReplaceAll(strings.TrimSuffix(l, "\t"), "\t", " "))
		}
	}
	return lines
}

func ghIssueJSON(number int, state, body string, labels ...string) string {
	labelNodes := make([]string, 0, len(labels))
	for _, l := range labels {
		labelNodes = append(labelNodes, `{"name":"`+l+`"}`)
	}
	return `{"number":` + strconv.Itoa(number) + `,"title":"t","body":"` + body +
		`","url":"https://github.com/acme/demo/issues/` + strconv.Itoa(number) +
		`","state":"` + state + `","createdAt":"` + ghNow() + `","labels":[` + strings.Join(labelNodes, ",") + `]}`
}

func ghLabel(name string) string {
	return `{"name":"` + name + `"}`
}

// ghGraphIssue renders one graphql list node for the open-issues page.
func ghGraphIssue(number int, state, body string, labels ...string) string {
	nodes := make([]string, 0, len(labels))
	for _, l := range labels {
		nodes = append(nodes, `{"name":"`+l+`"}`)
	}
	return `{"number":` + strconv.Itoa(number) + `,"title":"t","createdAt":"` + ghNow() + `","body":"` + body +
		`","state":"` + state + `","url":"https://github.com/acme/demo/issues/` + strconv.Itoa(number) +
		`","labels":{"nodes":[` + strings.Join(nodes, ",") + `],"pageInfo":{"hasNextPage":false}},` +
		`"blockedBy":{"nodes":[],"pageInfo":{"hasNextPage":false}}}`
}

func ghGraphPage(nodes string) string {
	return `{"data":{"repository":{"issues":{"nodes":[` + nodes +
		`],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`
}

// TestClaimGitHubCLIFixtureTemporaryIgnore drives the actual Server claim
// entry and the actual GitHub host over a fake gh CLI: the protected issue
// is never handed out while clickvibe:ignore is present, and after the
// label is removed by hand (the only removal GitHub admits) the same entry
// hands the issue out. Partial evidence: no real GitHub repository, no
// credentials, no production write; the manual removal stands in for the
// blocked automatic removal and never satisfies it.
func TestClaimGitHubCLIFixtureTemporaryIgnore(t *testing.T) {
	f := newGhFixture(t)
	defer func() {
		if t.Failed() {
			for _, c := range f.calls(t) {
				t.Logf("gh call: %s", c)
			}
			if data, err := os.ReadFile(f.rulesPath); err == nil {
				t.Logf("rules:\n%s", data)
			}
		}
	}()

	// A real origin so the host's base fetch runs against actual git.
	origin := t.TempDir()
	runGhGit(t, origin, "init", "--bare", "-b", "main")
	seed := t.TempDir()
	runGhGit(t, seed, "init", "-b", "main")
	runGhGit(t, seed, "config", "user.email", "server@clickvibe.test")
	runGhGit(t, seed, "config", "user.name", "ClickVibe Server")
	runGhGit(t, seed, "commit", "--allow-empty", "-m", "init")
	runGhGit(t, seed, "remote", "add", "origin", origin)
	runGhGit(t, seed, "push", "-q", "origin", "main")
	repo := filepath.Join(t.TempDir(), "work")
	runGhGit(t, t.TempDir(), "clone", "-q", origin, repo)

	project := p.Project{Name: "demo", Kind: "github", Path: repo, Repo: "acme/demo", Base: "main", RequiredLabel: "ready"}
	ghMarker := func(requestID string) string {
		return "<!-- clickvibe:request:" + hash(project.Name, requestID) + " -->"
	}
	ghBody := func(payload, requestID string) string {
		// Rule outputs pass through printf %b: the JSON \n escapes need a
		// literal backslash-n after the shell expansion.
		return payload + "\\\\n\\\\n" + ghMarker(requestID)
	}

	// Phase A rules: the two creates. The ignored issue carries the
	// marker, the required label and clickvibe:ignore from birth; the
	// blocker is plain. The open identity check runs against them too.
	f.setRules(t,
		ghRule{"auth status", "0", "", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{"issue list --repo acme/demo --state all --search *", "0", "[]", ""},
		ghRule{"issue create --repo acme/demo --title blocker*", "0", "https://github.com/acme/demo/issues/9\\n", ""},
		ghRule{"issue create --repo acme/demo --title protected work*", "0", "https://github.com/acme/demo/issues/10\\n", ""},
		ghRule{"issue view 9 --repo acme/demo*", "0", ghIssueJSON(9, "OPEN", ghBody("goal", "b-req"), "ready"), ""},
		ghRule{"issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r"), "ready", "clickvibe", "clickvibe:ignore"), ""},
	)
	h, err := host.Open(project, t.TempDir())
	if err != nil {
		t.Fatalf("host open over fake gh: %v", err)
	}

	s, err := New(t.TempDir(), []p.Project{project}, map[string]p.Host{project.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	blocker, err := s.Create(ctx, project.Name, "blocker", "", "b-req")
	if err != nil {
		t.Fatalf("blocker create: %v", err)
	}
	if blocker.ID != "9" {
		t.Fatalf("blocker id = %q, want 9", blocker.ID)
	}
	issue, err := s.CreateWithTemporaryIgnore(ctx, project.Name, "protected work", "Depends-on: "+project.Name+"#"+blocker.ID, "r")
	if err != nil {
		t.Fatalf("protected create over fake gh: %v", err)
	}
	if issue.ID != "10" {
		t.Fatalf("protected issue id = %q, want 10", issue.ID)
	}

	// Phase B: before the removal, the claim entry hands out only the
	// ordinary blocker — never the protected issue.
	f.setRules(t,
		ghRule{"auth status", "0", "", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{"api graphql *", "0", ghGraphPage(ghGraphIssue(9, "OPEN", "goal", "ready") + "," + ghGraphIssue(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe", "clickvibe:ignore")), ""},
		ghRule{"issue view 9 --repo acme/demo*", "0", ghIssueJSON(9, "OPEN", "goal", "ready"), ""},
		ghRule{"issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"api --paginate repos/acme/demo/issues/10/dependencies/blocked_by", "0", `[{"state":"open","number":9,"repository_url":"https://api.github.com/repos/acme/demo"}]`, ""},
		ghRule{"api --paginate repos/acme/demo/issues/9/dependencies/blocked_by", "0", `[]`, ""},
		ghRule{"pr list --repo acme/demo --state all --head *", "0", "[]", ""},
		ghRule{"api --paginate repos/acme/demo/issues/*/comments?per_page=100", "0", "[]", ""},
	)
	j, err := s.Claim(ctx)
	if err != nil {
		t.Fatalf("claim before removal: %v", err)
	}
	if j.Claim == "" || j.Issue.ID != blocker.ID {
		t.Fatalf("claim must hand out only the blocker, got issue %q job %q", j.Issue.ID, j.Claim)
	}
	// The blocked issue stays unclaimed while the blocker is leased.
	if j2, err := s.Claim(ctx); err != nil || j2.Claim != "" {
		t.Fatalf("protected issue must stay unclaimed, got job %q err %v", j2.Claim, err)
	}

	// Phase C: a human removes the label by hand — the only removal the
	// GitHub backend admits. The Server removal then reconciles read-only.
	f.setRules(t,
		ghRule{"auth status", "0", "", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{"issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe"), ""},
		ghRule{"api --paginate repos/acme/demo/issues/10/dependencies/blocked_by", "0", `[{"state":"open","number":9,"repository_url":"https://api.github.com/repos/acme/demo"}]`, ""},
		ghRule{"api --paginate repos/acme/demo/issues/9/dependencies/blocked_by", "0", `[]`, ""},
		ghRule{"pr list --repo acme/demo --state all --head *", "0", "[]", ""},
		ghRule{"api --paginate repos/acme/demo/issues/*/comments?per_page=100", "0", "[]", ""},
	)
	current, err := s.RemoveTemporaryIgnore(ctx, project.Name, issue.ID, "r")
	if err != nil {
		t.Fatalf("removal after the manual edit: %v", err)
	}
	if hasTemporaryIgnore(current) {
		t.Fatalf("readback still shows the ignore label: %v", current.Labels)
	}
	for _, call := range f.calls(t) {
		if strings.Contains(call, "label delete") || strings.Contains(call, "labels --remove") {
			t.Fatalf("the backend issued a label deletion: %s", call)
		}
	}

	// Phase D: with the blocker leased, the released issue still waits for
	// the dependency.
	f.setRules(t,
		ghRule{"auth status", "0", "", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{"api graphql *", "0", ghGraphPage(ghGraphIssue(9, "OPEN", "goal", "ready") + "," + ghGraphIssue(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe")), ""},
		ghRule{"issue view 9 --repo acme/demo*", "0", ghIssueJSON(9, "OPEN", "goal", "ready"), ""},
		ghRule{"issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe"), ""},
		ghRule{"api --paginate repos/acme/demo/issues/10/dependencies/blocked_by", "0", `[{"state":"open","number":9,"repository_url":"https://api.github.com/repos/acme/demo"}]`, ""},
		ghRule{"api --paginate repos/acme/demo/issues/9/dependencies/blocked_by", "0", `[]`, ""},
		ghRule{"pr list --repo acme/demo --state all --head *", "0", "[]", ""},
		ghRule{"api --paginate repos/acme/demo/issues/*/comments?per_page=100", "0", "[]", ""},
	)
	if j3, err := s.Claim(ctx); err != nil || j3.Claim != "" {
		t.Fatalf("released issue must wait for its dependency, got job %q err %v", j3.Claim, err)
	}

	// Phase E: resolve the real dependency; the same claim entry now hands
	// out the released issue.
	f.setRules(t,
		ghRule{"auth status", "0", "", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{"api graphql *", "0", ghGraphPage(ghGraphIssue(9, "CLOSED", "goal", "ready") + "," + ghGraphIssue(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe")), ""},
		ghRule{"issue view 9 --repo acme/demo*", "0", ghIssueJSON(9, "CLOSED", "goal", "ready"), ""},
		ghRule{"issue view 10 --repo acme/demo*", "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe"), ""},
		ghRule{"api --paginate repos/acme/demo/issues/10/dependencies/blocked_by", "0", `[{"state":"closed","number":9,"repository_url":"https://api.github.com/repos/acme/demo"}]`, ""},
		ghRule{"api --paginate repos/acme/demo/issues/9/dependencies/blocked_by", "0", `[]`, ""},
		ghRule{"pr list --repo acme/demo --state all --head *", "0", "[]", ""},
		ghRule{"api --paginate repos/acme/demo/issues/*/comments?per_page=100", "0", "[]", ""},
		ghRule{"issue close 9 --repo acme/demo", "0", "", ""},
	)
	if err := h.Close(ctx, blocker.ID); err != nil {
		t.Fatalf("closing the blocker: %v", err)
	}
	j4, err := s.Claim(ctx)
	if err != nil {
		t.Fatalf("claim after the dependency resolved: %v", err)
	}
	if j4.Claim == "" || j4.Issue.ID != issue.ID {
		t.Fatalf("claim after removal must hand out the released issue %s, got %q (job %q)", issue.ID, j4.Issue.ID, j4.Claim)
	}
}

func runGhGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=ClickVibe Server", "GIT_AUTHOR_EMAIL=server@clickvibe.test",
		"GIT_COMMITTER_NAME=ClickVibe Server", "GIT_COMMITTER_EMAIL=server@clickvibe.test")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
