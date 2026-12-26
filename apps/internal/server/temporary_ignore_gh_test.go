package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
# A pattern may carry an "@N:" prefix: it matches only the Nth gh call
# whose argv fits the rest of the pattern (previous matches counted from
# the call log). This lets one argv shape answer differently per call,
# e.g. an issue view before and after a label removal.
while IFS= read -r pat && IFS= read -r ex && IFS= read -r out && IFS= read -r errout; do
  [ -z "$pat" ] && continue
  nth=
  if [[ "$pat" == @*:* ]]; then
    nth="${pat%%:*}"; nth="${nth#@}"
    pat="${pat#*:}"
  fi
  if [[ "$*" == $pat ]]; then
    if [ -n "$nth" ]; then
      prev=0
      if [ -f "$FAKE_LOG" ]; then
        while IFS= read -r line; do
          args="${line%$'\t'}"; args="${args//$'\t'/ }"
          [[ "$args" == $pat ]] && prev=$((prev+1))
        done < "$FAKE_LOG"
      fi
      [ "$prev" -eq "$nth" ] || continue
    fi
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
	// Start a fresh call log per phase: the @N: pattern prefix counts
	// matches within the current phase only.
	if err := os.Truncate(f.logPath, 0); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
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
// entry and the actual GitHub host's proof-carrying temporary-ignore path
// over a fake gh CLI: the issue is created in ONE write carrying the two
// labels and the request marker, the claim entry never hands it out while
// clickvibe:ignore is present, the Server then removes the label
// automatically — strictly matching the create preflight, the -F number
// history reads, one delete by label id and the fresh read-back — and the
// same entry hands the issue out once the blocker closes, with every other
// label preserved. A human change in the label history (an extra event for
// this label id) preserves the label with zero writes. Partial evidence:
// no real GitHub repository, no credentials, no production write.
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

	// Node ids mirroring the live probe record (the create response, the
	// current labels and the history events all carry the same immutable
	// label node id) and the glob patterns for the proof path's gh calls.
	const (
		issueNodeID  = "I_kwDOdemo000010"
		ignNodeID    = "LA_kwDOdemoign0001"
		readyNodeID  = "LA_kwDOdemoready01"
		projNodeID   = "LA_kwDOdemoproj001"
		ghView10     = "issue view 10 --repo acme/demo*"
		ghLabelsPage = "api graphql *labels(first:100*"
		ghTimeline   = "api graphql *timelineItems(first:100*"
		ghRemove     = "api graphql *removeLabelsFromLabelable*"
	)

	// Phase A rules: the two creates. The blocker is the ordinary REST
	// create; the protected issue goes through the proof path — one
	// capability preflight (viewerPermission + label node ids), then ONE
	// createIssue mutation carrying both label node ids and the
	// marker-bearing body. The open identity check runs against them too.
	f.setRules(t,
		ghRule{"auth status", "0", "", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{"issue list --repo acme/demo --state all --search *", "0", "[]", ""},
		ghRule{"issue create --repo acme/demo --title blocker*", "0", "https://github.com/acme/demo/issues/9\\n", ""},
		ghRule{"issue view 9 --repo acme/demo*", "0", ghIssueJSON(9, "OPEN", ghBody("goal", "b-req"), "ready"), ""},
		ghRule{"api graphql *viewerPermission*", "0", `{"data":{"repository":{"id":"R_kwDOdemorepo01","viewerPermission":"WRITE","req":{"id":"` + readyNodeID + `"},"ign":{"id":"` + ignNodeID + `","name":"clickvibe:ignore"}}}}`, ""},
		ghRule{"api graphql *createIssue(input:*", "0", `{"data":{"createIssue":{"issue":{"id":"` + issueNodeID + `","number":10,"labels":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"` + ignNodeID + `","name":"clickvibe:ignore"},{"id":"` + readyNodeID + `","name":"ready"}]}}}}}`, ""},
		ghRule{ghView10, "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r"), "ready", "clickvibe", "clickvibe:ignore"), ""},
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
	// Strict create contract: exactly ONE createIssue mutation carrying
	// both resolved label node ids and the marker body; the capability
	// preflight ran before the mutation; no second label write.
	var preflightAt, mutationAt = -1, -1
	mutations := 0
	for i, call := range f.calls(t) {
		if strings.Contains(call, preflightQuery) {
			preflightAt = i
		}
		if strings.Contains(call, "createIssue(input:") {
			mutations++
			mutationAt = i
			if !strings.Contains(call, `labelIds:["`+ignNodeID+`","`+readyNodeID+`"]`) {
				t.Fatalf("create mutation must carry both label node ids in one write: %s", call)
			}
			if !strings.Contains(call, "-f body=") || !strings.Contains(call, "protected work") {
				t.Fatalf("create mutation must carry the title and the marker body: %s", call)
			}
		}
		if strings.Contains(call, "issue edit") || strings.Contains(call, "issues/10/labels") {
			t.Fatalf("labels must not be attached in a second write: %s", call)
		}
	}
	if mutations != 1 {
		t.Fatalf("protected create must issue exactly one createIssue mutation, got %d", mutations)
	}
	if preflightAt < 0 || mutationAt < 0 || preflightAt > mutationAt {
		t.Fatalf("capability preflight must run before the create mutation (preflight at %d, mutation at %d)", preflightAt, mutationAt)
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

	// Phase B2: a human change in the label history — an UnlabeledEvent
	// for the proof's exact label id after the create attach — breaks the
	// ownership proof. The removal must preserve the label with ZERO
	// writes, name the reason, and leave every other label untouched.
	f.setRules(t,
		ghRule{"auth status", "0", "", ""},
		ghRule{"issue list --repo acme/demo --state all --search *", "0", "[" + ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe", "clickvibe:ignore") + "]", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{ghView10, "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{ghLabelsPage, "0", ghLabelsJSON(issueNodeID, ignNodeID, readyNodeID, projNodeID), ""},
		ghRule{ghTimeline, "0", ghTimelineJSON(issueNodeID,
			`{"__typename":"LabeledEvent","label":{"id":"`+ignNodeID+`","name":"clickvibe:ignore"}}`,
			`{"__typename":"UnlabeledEvent","label":{"id":"`+ignNodeID+`","name":"clickvibe:ignore"}}`), ""},
	)
	preserved, perr := s.RemoveTemporaryIgnore(ctx, project.Name, issue.ID, "r")
	if perr == nil {
		t.Fatal("a human removal in the history must preserve the label, got success")
	}
	if !hasTemporaryIgnore(preserved) {
		t.Fatalf("the preserved issue must still carry the ignore label, got %v", preserved.Labels)
	}
	if !strings.Contains(perr.Error(), "preserved") {
		t.Fatalf("the refusal must name the preserved label and the reason: %v", perr)
	}
	assertHistoryReadRequestsIssueID(t, f.calls(t))
	for _, call := range f.calls(t) {
		if strings.Contains(call, "removeLabelsFromLabelable") {
			t.Fatalf("a preserved label must never be written: %s", call)
		}
	}

	// Phase C: the Server removes the label automatically. The stored
	// proof credential minted from the create response proves ownership
	// over the repository facts — the current label with that exact node
	// id and a complete one-page history with exactly one attach and zero
	// removals of it. One removal write by label id, then a fresh
	// read-back; every other label survives.
	f.setRules(t,
		ghRule{"auth status", "0", "", ""},
		ghRule{"issue list --repo acme/demo --state all --search *", "0", "[" + ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe", "clickvibe:ignore") + "]", ""},
		ghRule{"api user --jq *", "0", "octocat", ""},
		ghRule{"@1:" + ghView10, "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"@2:" + ghView10, "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{ghLabelsPage, "0", ghLabelsJSON(issueNodeID, ignNodeID, readyNodeID, projNodeID), ""},
		ghRule{ghTimeline, "0", ghTimelineJSON(issueNodeID,
			`{"__typename":"LabeledEvent","label":{"id":"` + ignNodeID + `","name":"clickvibe:ignore"}}`), ""},
		ghRule{ghRemove, "0", `{"data":{"removeLabelsFromLabelable":{"clientMutationId":"clickvibe-remove-ti-10"}}}`, ""},
		ghRule{"@3:" + ghView10, "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{"@4:" + ghView10, "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe", "clickvibe:ignore"), ""},
		ghRule{ghRemove, "0", `{"data":{"removeLabelsFromLabelable":{"clientMutationId":"clickvibe-remove-ti-10"}}}`, ""},
		ghRule{"@5:" + ghView10, "0", ghIssueJSON(10, "OPEN", ghBody("do it", "r")+"\\\\n\\\\nDepends-on: demo#9", "ready", "clickvibe"), ""},
	)
	current, err := s.RemoveTemporaryIgnore(ctx, project.Name, issue.ID, "r")
	if err != nil {
		t.Fatalf("automatic removal: %v", err)
	}
	if hasTemporaryIgnore(current) {
		t.Fatalf("readback still shows the ignore label: %v", current.Labels)
	}
	// Every other label survives the removal.
	for _, want := range []string{"ready", "clickvibe"} {
		if !slices.ContainsFunc(current.Labels, func(v string) bool { return strings.EqualFold(v, want) }) {
			t.Fatalf("removal must keep the other label %q, got %v", want, current.Labels)
		}
	}
	// Strict removal contract: the history read passed the number via -F
	// (gh sends Int! variables as JSON numbers) and requested the issue
	// node id — the very id the removal write binds as labelableId —
	removals, historyReads := 0, 0
	for _, call := range f.calls(t) {
		if strings.Contains(call, "removeLabelsFromLabelable") {
			removals++
			if !strings.Contains(call, `labelableId:"`+issueNodeID+`"`) ||
				!strings.Contains(call, `labelIds:["`+ignNodeID+`"]`) {
				t.Fatalf("the removal must target exactly the issue node and the proof's label id: %s", call)
			}
			if strings.Contains(call, readyNodeID) || strings.Contains(call, projNodeID) {
				t.Fatalf("the removal must not touch other labels: %s", call)
			}
		}
		if strings.Contains(call, "timelineItems(first:100") {
			historyReads++
			if !strings.Contains(call, "-F number=10") {
				t.Fatalf("the label history read must pass the number via -F: %s", call)
			}
		}
		if strings.Contains(call, "label delete") || strings.Contains(call, "labels --remove") {
			t.Fatalf("a name-based label deletion ran: %s", call)
		}
	}
	if removals != 1 {
		t.Fatalf("exactly one removal write expected, got %d", removals)
	}
	if historyReads != 1 {
		t.Fatalf("exactly one paginated history read expected, got %d", historyReads)
	}
	assertHistoryReadRequestsIssueID(t, f.calls(t))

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

// assertHistoryReadRequestsIssueID pins the strict contract that the
// label-history read requests the issue's node id in the same query, so
// the fixture's timeline answer can only verify history when it also
// carries the same original issue node id the removal binds.
func assertHistoryReadRequestsIssueID(t *testing.T, calls []string) {
	t.Helper()
	for _, call := range calls {
		if strings.Contains(call, "timelineItems(first:100") {
			if !strings.Contains(call, `issue(number:$number){id timelineItems`) {
				t.Fatalf("the history read must request the issue node id it binds the removal to: %s", call)
			}
			return
		}
	}
	t.Fatal("no label-history read ran")
}

// preflightQuery is a stable fragment of the proof path's create
// capability preflight query.
const preflightQuery = `query($owner:String!,$name:String!,$req:String!,$ign:String!){repository`

// ghLabelsJSON renders the paginated current-labels page: the issue node
// id plus the project, required and temporary-ignore labels with their
// immutable node ids.
func ghLabelsJSON(issueNodeID, ignNodeID, readyNodeID, projNodeID string) string {
	return `{"data":{"repository":{"issue":{"id":"` + issueNodeID + `","labels":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[` +
		`{"id":"` + projNodeID + `","name":"clickvibe"},` +
		`{"id":"` + readyNodeID + `","name":"ready"},` +
		`{"id":"` + ignNodeID + `","name":"clickvibe:ignore"}]}}}}}`
}

// ghTimelineJSON renders one complete timeline page for the issue node:
// the response carries the same immutable issue node id the host binds to
// the removal write, followed by the given event nodes
// (LabeledEvent/UnlabeledEvent with immutable label ids).
func ghTimelineJSON(issueNodeID string, events ...string) string {
	return `{"data":{"repository":{"issue":{"id":"` + issueNodeID + `","timelineItems":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[` +
		strings.Join(events, ",") + "]}}}}}"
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
