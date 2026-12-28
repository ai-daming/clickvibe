package server

// Issue #955 GitHub simulated end-to-end acceptance.
//
// The fake gh CLI below is STATEFUL: the simulated repository (issue
// numbers, labels, state, bodies, label history) lives on disk and is
// changed ONLY by real write commands — the createIssue mutation, the
// removeLabelsFromLabelable mutation and `gh issue close`. Every read
// (issue view, the marker search, the open-issues page, the label and
// history pages, the blocked_by page) answers from that state and never
// substitutes for a change. A read-only query can never create a number,
// drop a label or resolve a dependency; the Depends-on edges exist only
// because a create write landed a body carrying them.
//
// Partial-evidence boundary: the fake gh answers every call the real
// GitHub host makes, but no real GitHub repository is involved and no
// production write happens. The run drives the actual Server entries —
// DeskSubmit (authorization), DeskPrepare (creation), DeskRelease
// (ignore-label removal) and Claim (ordinary admission) — against the
// real GitHub host over the gh command surface.
//
// The desk execution implementation (DeskSubmit prepare/release wave) is
// the execution draft; until it lands, the desk entries answer "capability
// not enabled" and the desk scenarios below fail on that error. That is
// the recorded gap, not a fixture failure.

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ghSimDispatcher is the stateful fake gh. State layout under
// $DESK_GH_STATE: a `counter` file holds the next issue number; issue N
// lives in N.title, N.state, N.labels (comma-separated), N.node,
// N.body and N.events (one label-history JSON event per line). Only the
// write branches below touch these files.
const ghSimDispatcher = `#!/bin/bash
ST="$DESK_GH_STATE"
REPO="acme/demo"
IGN_ID="LA_kwDOdemoign0001"; IGN_NAME="clickvibe:ignore"
REQ_ID="LA_kwDOdemoready01"; REQ_NAME="ready"
REPO_ID="R_kwDOdemorepo01"

if [ -n "$FAKE_LOG" ]; then
  printf '%s\t' "$@" >> "$FAKE_LOG"
  echo >> "$FAKE_LOG"
fi

# The simulated repository is shared state; concurrent gh processes
# (independent creates run in parallel) must not race on it.
exec 9>"$ST/.lock"
flock 9

json_str() {
  local s=$1
  s=${s//\\/\\\\}
  s=${s//\"/\\\"}
  s=${s//$'\t'/\\t}
  s=${s//$'\r'/}
  s=${s//$'\n'/\\n}
  printf '"%s"' "$s"
}

now() { date -u +%Y-%m-%dT%H:%M:00Z; }

issue_json() {
  local n=$1
  local t st ls body node lb="" f
  t=$(cat "$ST/$n.title"); st=$(cat "$ST/$n.state")
  ls=$(cat "$ST/$n.labels"); body=$(cat "$ST/$n.body"); node=$(cat "$ST/$n.node")
  if [ -n "$ls" ]; then
    for f in ${ls//,/ }; do lb+="{\"name\":\"$f\"},"; done
    lb=${lb%,}
  fi
  printf '{"number":%s,"title":%s,"body":%s,"url":"https://github.com/%s/issues/%s","state":"%s","createdAt":"%s","labels":[%s]}' \
    "$n" "$(json_str "$t")" "$(json_str "$body")" "$REPO" "$n" "$st" "$(now)" "$lb"
}

deps_of() {
  local n=$1 line refs r
  line=$(grep -i '^Depends-on:' "$ST/$n.body" 2>/dev/null | tail -1)
  [ -z "$line" ] && return 0
  refs=${line#*:}
  for r in $refs; do
    r=${r#\#}
    [[ "$r" =~ ^[0-9]+$ ]] && echo "$r"
  done
  return 0
}

blocked_json() {
  local n=$1 d out="" st
  while read -r d; do
    [ -z "$d" ] && continue
    st=$(cat "$ST/$d.state" 2>/dev/null) || continue
    out+="{\"number\":$d,\"state\":\"$st\",\"repository\":{\"nameWithOwner\":\"$REPO\"}},"
  done < <(deps_of "$n")
  out=${out%,}
  printf '%s' "$out"
}

graph_node() {
  local n=$1 t st ls body node lb="" bb f
  t=$(cat "$ST/$n.title"); st=$(cat "$ST/$n.state")
  ls=$(cat "$ST/$n.labels"); body=$(cat "$ST/$n.body"); node=$(cat "$ST/$n.node")
  if [ -n "$ls" ]; then
    for f in ${ls//,/ }; do lb+="{\"name\":\"$f\"},"; done
    lb=${lb%,}
  fi
  bb=$(blocked_json "$n")
  printf '{"number":%s,"title":%s,"body":%s,"state":"%s","url":"https://github.com/%s/issues/%s","createdAt":"%s","labels":{"nodes":[%s],"pageInfo":{"hasNextPage":false}},"blockedBy":{"nodes":[%s],"pageInfo":{"hasNextPage":false}}}' \
    "$n" "$(json_str "$t")" "$(json_str "$body")" "$st" "$REPO" "$n" "$(now)" "$lb" "$bb"
}

list_page() {
  # $1: required label filter ("" = none). OPEN issues only.
  local want=$1 n out="" first=1 st ls
  for f in "$ST"/*.state; do
    n=$(basename "$f" .state)
    st=$(cat "$f")
    [ "$st" = "OPEN" ] || continue
    if [ -n "$want" ]; then
      ls=$(cat "$ST/$n.labels")
      [[ ",$ls," == *",$want,"* ]] || continue
    fi
    [ $first -eq 1 ] || out+=","
    out+="$(graph_node "$n")"
    first=0
  done
  printf '{"data":{"repository":{"issues":{"nodes":[%s],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}' "$out"
}

labels_page() {
  local n=$1 node ls lb="" f
  node=$(cat "$ST/$n.node"); ls=$(cat "$ST/$n.labels")
  if [ -n "$ls" ]; then
    local ids="" i=0
    for f in ${ls//,/ }; do
      local id="LA_kwDOdemolab$(printf '%02d' "$i")"
      if [ "$f" = "$IGN_NAME" ]; then id=$IGN_ID; fi
      if [ "$f" = "$REQ_NAME" ]; then id=$REQ_ID; fi
      lb+="{\"id\":\"$id\",\"name\":\"$f\"},"
      i=$((i+1))
    done
    lb=${lb%,}
  fi
  printf '{"data":{"repository":{"issue":{"id":"%s","labels":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[%s]}}}}}' "$node" "$lb"
}

timeline_page() {
  local n=$1 node ev
  node=$(cat "$ST/$n.node")
  if [ -f "$ST/$n.events" ]; then ev=$(paste -sd, "$ST/$n.events"); fi
  printf '{"data":{"repository":{"issue":{"id":"%s","timelineItems":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[%s]}}}}}' "$node" "$ev"
}

# parse -f/-F key=value arguments into q/title/body/number/label
q=""; ftitle=""; fbody=""; fnumber=""; flabel=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-f" ] || [ "$prev" = "-F" ]; then
    case "$a" in
      query=*) q="${a#query=}";;
      title=*) ftitle="${a#title=}";;
      body=*) fbody="${a#body=}";;
      number=*) fnumber="${a#number=}";;
      label=*) flabel="${a#label=}";;
    esac
  fi
  prev=$a
done

case "$1" in
  auth)
    exit 0
    ;;
  api)
    case "$2" in
      user)
        echo "octocat"
        exit 0
        ;;
      graphql)
        case "$q" in
          *viewerPermission*)
            printf '{"data":{"repository":{"id":"%s","viewerPermission":"WRITE","req":{"id":"%s"},"ign":{"id":"%s","name":"%s"}}}}' "$REPO_ID" "$REQ_ID" "$IGN_ID" "$IGN_NAME"
            exit 0
            ;;
        esac
        if [[ "$q" == *"createIssue(input:"* ]]; then
          # WRITE: one createIssue mutation. A label id that cannot be
          # applied rejects the whole mutation without any write.
          if [ -n "$DESK_GH_REFUSE_TITLE" ] && [[ "$ftitle" == *"$DESK_GH_REFUSE_TITLE"* ]]; then
            echo "gh: GraphQL: Could not resolve to a label for the refused create" >&2
            exit 65
          fi
          ids=$(sed -n 's/.*labelIds:\[\([^]]*\)\].*/\1/p' <<<"$q")
          labels=""
          IFS=, read -ra parts <<<"$ids"
          for pval in "${parts[@]}"; do
            pval=${pval//\"/}; pval=${pval// /}
            case "$pval" in
              "$IGN_ID") labels+="$IGN_NAME,";;
              "$REQ_ID") labels+="$REQ_NAME,";;
              *) echo "gh: unknown label node $pval" >&2; exit 65;;
            esac
          done
          labels=${labels%,}
          n=$(cat "$ST/counter")
          echo $((n + 1)) > "$ST/counter"
          node="I_kwDOdemo$(printf '%06d' "$n")"
          printf '%s' "$ftitle" > "$ST/$n.title"
          printf '%s' "$fbody" > "$ST/$n.body"
          printf 'OPEN' > "$ST/$n.state"
          printf '%s' "$node" > "$ST/$n.node"
          printf '%s' "$labels" > "$ST/$n.labels"
          : > "$ST/$n.events"
          for pval in "${parts[@]}"; do
            pval=${pval//\"/}; pval=${pval// /}
            name="?"
            [ "$pval" = "$IGN_ID" ] && name=$IGN_NAME
            [ "$pval" = "$REQ_ID" ] && name=$REQ_NAME
            echo "{\"__typename\":\"LabeledEvent\",\"label\":{\"id\":\"$pval\",\"name\":\"$name\"}}" >> "$ST/$n.events"
          done
          if [ -n "$DESK_GH_LOSE_TITLE" ] && [[ "$ftitle" == *"$DESK_GH_LOSE_TITLE"* ]]; then
            # The write landed above; the response is lost.
            echo "gh: HTTP 502: Bad Gateway" >&2
            exit 1
          fi
          lb=""
          for f in ${labels//,/ }; do
            lid="LA_kwDOdemolabx"
            [ "$f" = "$IGN_NAME" ] && lid=$IGN_ID
            [ "$f" = "$REQ_NAME" ] && lid=$REQ_ID
            lb+="{\"id\":\"$lid\",\"name\":\"$f\"},"
          done
          lb=${lb%,}
          printf '{"data":{"createIssue":{"issue":{"id":"%s","number":%s,"labels":{"pageInfo":{"hasNextPage":false},"nodes":[%s]}}}}}' "$node" "$n" "$lb"
          exit 0
        fi
        if [[ "$q" == *"removeLabelsFromLabelable"* ]]; then
          # WRITE: the guarded removal, by label node id.
          target=$(sed -n 's/.*labelableId:"\([^"]*\)".*/\1/p' <<<"$q")
          rids=$(sed -n 's/.*labelIds:\[\([^]]*\)\].*/\1/p' <<<"$q")
          n=""
          for f in "$ST"/*.node; do
            if [ "$(cat "$f")" = "$target" ]; then n=$(basename "$f" .node); fi
          done
          if [ -z "$n" ]; then echo "gh: unknown labelable $target" >&2; exit 65; fi
          IFS=, read -ra rparts <<<"$rids"
          for r in "${rparts[@]}"; do
            r=${r//\"/}; r=${r// /}
            cur=$(cat "$ST/$n.labels")
            new=""
            for f in ${cur//,/ }; do
              [ "$f" = "?" ] && continue
              skip=0
              { [ "$r" = "$IGN_ID" ] && [ "$f" = "$IGN_NAME" ]; } && skip=1
              { [ "$r" = "$REQ_ID" ] && [ "$f" = "$REQ_NAME" ]; } && skip=1
              if [ $skip -eq 0 ]; then
                if [ -z "$new" ]; then new=$f; else new="$new,$f"; fi
              fi
            done
            printf '%s' "$new" > "$ST/$n.labels"
            echo "{\"__typename\":\"UnlabeledEvent\",\"label\":{\"id\":\"$r\",\"name\":\"removed\"}}" >> "$ST/$n.events"
          done
          printf '{"data":{"removeLabelsFromLabelable":{"clientMutationId":"clickvibe-remove-ti-%s"}}}' "$n"
          exit 0
        fi
        if [[ "$q" == *"issue(number:\$number)"* && "$q" == *"labels(first:100)"* ]]; then
          labels_page "$fnumber"
          exit 0
        fi
        if [[ "$q" == *"timelineItems(first:100"* ]]; then
          timeline_page "$fnumber"
          exit 0
        fi
        if [[ "$q" == *"issues(first: 50"* ]]; then
          list_page "$flabel"
          exit 0
        fi
        if [[ "$q" == *": issue(number: "* ]]; then
          # priorPage: a map of explicitly named issue nodes.
          out="{"
          first=1
          while read -r n; do
            [ -z "$n" ] && continue
            [ $first -eq 1 ] || out+=","
            out+="\"i$n\":$(graph_node "$n")"
            first=0
          done < <(grep -oE 'i[0-9]+: issue\(number: [0-9]+' <<<"$q" | grep -oE '[0-9]+' | sort -u)
          out+="}"
          printf '%s' "$out"
          exit 0
        fi
        echo "fake gh: unmatched graphql query: ${q:0:120}" >&2
        exit 64
        ;;
      --paginate)
        ep="$3"
        case "$ep" in
          *dependencies/blocked_by)
            n=${ep%/dependencies*}; n=${n##*issues/}
            if [ ! -f "$ST/$n.state" ]; then echo "gh: not found" >&2; exit 1; fi
            printf '[%s]' "$(blocked_json "$n")"
            exit 0
            ;;
          *comments*)
            echo "[]"
            exit 0
            ;;
          *)
            echo "fake gh: unmatched api endpoint: $ep" >&2
            exit 64
            ;;
        esac
        ;;
      *)
        echo "fake gh: unmatched api call: $*" >&2
        exit 64
        ;;
    esac
    ;;
  issue)
    case "$2" in
      view)
        n=$3
        if [ ! -f "$ST/$n.state" ]; then echo "gh: issue $n not found" >&2; exit 1; fi
        issue_json "$n"
        exit 0
        ;;
      list)
        # --search "<needle> in:body": exact marker-targeted search over
        # every issue state. A READ: it never creates anything.
        search=""
        prev=""
        for a in "$@"; do
          [ "$prev" = "--search" ] && search=$a
          prev=$a
        done
        needle=${search%" in:body"}
        out=""
        first=1
        for f in "$ST"/*.body; do
          n=$(basename "$f" .body)
          if grep -qF -- "$needle" "$f" 2>/dev/null; then
            [ $first -eq 1 ] || out+=","
            out+="$(issue_json "$n")"
            first=0
          fi
        done
        printf '[%s]' "$out"
        exit 0
        ;;
      close)
        # WRITE: close issue $3.
        n=$3
        if [ ! -f "$ST/$n.state" ]; then echo "gh: issue $n not found" >&2; exit 1; fi
        printf 'CLOSED' > "$ST/$n.state"
        exit 0
        ;;
      *)
        echo "fake gh: unmatched issue call: $*" >&2
        exit 64
        ;;
    esac
    ;;
  pr)
    echo "[]"
    exit 0
    ;;
  *)
    echo "fake gh: unmatched call: $*" >&2
    exit 64
    ;;
esac
`

// desk955SimGh is the installed stateful fake gh fixture.
type desk955SimGh struct {
	stateDir string
	logPath  string
}

func newDesk955SimGh(t *testing.T) *desk955SimGh {
	t.Helper()
	bin := t.TempDir()
	writeScript(t, filepath.Join(bin, "gh"), ghSimDispatcher)
	g := &desk955SimGh{
		stateDir: filepath.Join(t.TempDir(), "repo"),
		logPath:  filepath.Join(t.TempDir(), "calls.log"),
	}
	if err := os.MkdirAll(g.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Issue numbers start at 6 so the fixture seed below is 7.
	if err := os.WriteFile(filepath.Join(g.stateDir, "counter"), []byte("6"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DESK_GH_STATE", g.stateDir)
	t.Setenv("FAKE_LOG", g.logPath)
	return g
}

// seedIssue installs a pre-existing issue directly as fixture setup; it
// has never been written through the gh surface in this test.
func (g *desk955SimGh) seedIssue(t *testing.T, seed int, n int, title, body string, labels ...string) {
	t.Helper()
	base := strconv.Itoa(n)
	put := func(name, val string) {
		if err := os.WriteFile(filepath.Join(g.stateDir, base+"."+name), []byte(val), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("title", title)
	put("state", "OPEN")
	put("labels", strings.Join(labels, ","))
	put("node", "I_kwDOdemo"+base)
	put("body", body)
	if err := os.WriteFile(filepath.Join(g.stateDir, base+".events"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if cur, err := strconv.Atoi(strings.TrimSpace(readFile(t, filepath.Join(g.stateDir, "counter")))); err != nil || cur < seed+1 {
		_ = os.WriteFile(filepath.Join(g.stateDir, "counter"), []byte(strconv.Itoa(seed+1)), 0o600)
	}
}

// nextCounter returns the next issue number the fake would hand out.
func (g *desk955SimGh) nextCounter(t *testing.T) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimSpace(readFile(t, filepath.Join(g.stateDir, "counter"))))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// writeCount counts the logged calls whose argv contains needle: the only
// way a write shows up, so write counts never come from reads.
func (g *desk955SimGh) writeCount(t *testing.T, needle string) int {
	t.Helper()
	n := 0
	for _, c := range readCalls(t, g.logPath) {
		if strings.Contains(c, needle) {
			n++
		}
	}
	return n
}

// setEnv flips one of the fake's failure-injection flags between phases.
func setDesk955SimEnv(t *testing.T, key, val string) {
	t.Helper()
	if val == "" {
		_ = os.Unsetenv(key)
		return
	}
	t.Setenv(key, val)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func readCalls(t *testing.T, logPath string) []string {
	t.Helper()
	var out []string
	for _, l := range strings.Split(readFile(t, logPath), "\n") {
		if l != "" {
			out = append(out, strings.ReplaceAll(strings.TrimSuffix(l, "\t"), "\t", " "))
		}
	}
	return out
}

// desk955SimProject installs a real origin/clone pair and a github-kind
// project; the host runs against the stateful fake gh on PATH.
func desk955SimProject(t *testing.T) (p.Project, string) {
	t.Helper()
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
	return p.Project{Name: "demo", Kind: "github", Path: repo, Repo: "acme/demo", Base: "main", RequiredLabel: "ready"}, repo
}

func desk955SimServer(t *testing.T, project p.Project, root string) *Server {
	t.Helper()
	h, err := host.Open(project, t.TempDir())
	if err != nil {
		t.Fatalf("host open over the stateful fake gh: %v", err)
	}
	s, err := New(root, []p.Project{project}, map[string]p.Host{project.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func desk955SimScope(closure string) p.DeskScope {
	return p.DeskScope{Project: "demo", SeriesKey: "sim-series", Closure: closure}
}

func desk955SimItem(key, title, body, requestID string, deps ...string) p.DeskItemIntent {
	return p.DeskItemIntent{Key: key, Kind: p.DeskItemNew, Title: title, Body: body, DependsOn: deps, RequestID: requestID}
}

func desk955SimResult(items []p.DeskItemResult, key string) p.DeskItemResult {
	for _, it := range items {
		if it.Key == key {
			return it
		}
	}
	return p.DeskItemResult{}
}

// desk955SimDepRefs returns the numeric issue refs in the issue's
// Depends-on line(s).
func desk955SimDepRefs(body string) []string {
	var out []string
	re := regexp.MustCompile(`#[0-9]+`)
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "depends-on:") {
			out = append(out, re.FindAllString(line, -1)...)
		}
	}
	return out
}

var desk955SimUnwanted = regexp.MustCompile(`(?i)capability|not enabled|desk submit rejected`)

// desk955SimNeedExec fails the test with the recorded gap when the desk
// execution implementation is not present yet: the entry answers
// "capability not enabled" and the scenario cannot run.
func desk955SimNeedExec(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		return
	}
	if desk955SimUnwanted.MatchString(err.Error()) {
		t.Fatalf("NOT RUN (execution implementation still missing): %s answered %v", what, err)
	}
}

// TestDesk955GitHubSimEndToEnd drives one authorization end to end over
// the stateful fake gh: a cycle is visible at submit before any write;
// the accepted revision creates A (new), B (new, depends on A) and R
// (reuse of an existing issue) with B's Depends-on line naming the real
// numbers; every created ticket is ignored so claim hands out only the
// reused issue under ordinary rules; the full release removes exactly the
// created items' ignore labels; the released A is claimable at once while
// B waits for the closed prerequisite; after A closes, B is handed out.
func TestDesk955GitHubSimEndToEnd(t *testing.T) {
	g := newDesk955SimGh(t)
	g.seedIssue(t, 7, 7, "existing work", "adopt me", "ready")
	project, _ := desk955SimProject(t)
	root := t.TempDir()
	s := desk955SimServer(t, project, root)
	ctx := t.Context()
	scope := desk955SimScope("cl-e2e")

	// A dependency cycle must be visible at submit, before any write.
	_, err := s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 1, Items: []p.DeskItemIntent{
		desk955SimItem("A", "first", "do A", "rA", "B"),
		desk955SimItem("B", "second", "do B", "rB", "A"),
	}})
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("a dependency cycle must be rejected at submit: %v", err)
	}
	if g.writeCount(t, "createIssue(input:") != 0 {
		t.Fatal("a rejected submit must not write")
	}

	items := []p.DeskItemIntent{
		desk955SimItem("A", "first", "do A", "rA"),
		desk955SimItem("B", "second", "do B", "rB", "A"),
		{Key: "R", Kind: p.DeskItemReuse, ReuseIssueID: "7", RequestID: "rR"},
	}
	sub, err := s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 1, CAS: 0, Items: items})
	desk955SimNeedExec(t, "DeskSubmit", err)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if sub.Revision != 1 {
		t.Fatalf("accepted revision = %d, want 1", sub.Revision)
	}

	prep, err := s.DeskPrepare(ctx, scope, 1)
	desk955SimNeedExec(t, "DeskPrepare", err)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if len(prep.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts: %+v", prep.Conflicts)
	}
	a := desk955SimResult(prep.Items, "A")
	b := desk955SimResult(prep.Items, "B")
	r := desk955SimResult(prep.Items, "R")
	if a.State != p.DeskItemCreated || a.IssueID == "" || b.State != p.DeskItemCreated || b.IssueID == "" {
		t.Fatalf("A=%+v B=%+v, want both created with exact IDs", a, b)
	}
	if r.State != p.DeskItemReused || r.IssueID != "7" {
		t.Fatalf("R=%+v, want reused as 7", r)
	}
	// Stateful simulation: exactly one create write per new item, and the
	// numbers are the fake repository's own monotonic ones.
	if g.writeCount(t, "createIssue(input:") != 2 {
		t.Fatalf("create writes = %d, want 2", g.writeCount(t, "createIssue(input:"))
	}
	if a.IssueID != strconv.Itoa(g.nextCounter(t)-2) || b.IssueID != strconv.Itoa(g.nextCounter(t)-1) {
		t.Fatalf("created numbers %s/%s do not match the simulated repository counters", a.IssueID, b.IssueID)
	}

	// The dependent's body names the prerequisite's real numbers.
	h := s.hosts[project.Name]
	bIssue, err := h.Get(ctx, b.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	refs := desk955SimDepRefs(bIssue.Body)
	if len(refs) != 1 || refs[0] != "#"+a.IssueID {
		t.Fatalf("B body %q must reference #%s, got %v", bIssue.Body, a.IssueID, refs)
	}

	// While ignored: claim hands out only the reused issue (reuse never
	// changes labels or execution state); the created items never.
	j, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if j.Claim == "" || j.Issue.ID != "7" {
		t.Fatalf("claim must hand out only the reused issue before release, got %q (%v)", j.Issue.ID, j.Claim)
	}
	if j2, err := s.Claim(ctx); err != nil || j2.Claim != "" {
		t.Fatalf("created items must stay unclaimable while ignored, got %q err %v", j2.Claim, err)
	}
	reused, err := h.Get(ctx, "7")
	if err != nil {
		t.Fatal(err)
	}
	if !slicesContains(reused.Labels, "ready") {
		t.Fatalf("reuse changed the adopted issue's labels: %v", reused.Labels)
	}

	// Full release: the durable associations cover every confirmed item of
	// the current revision, including the reused one.
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{
		Scope: scope, Revision: 1, Keys: []string{"A", "B"},
		Associations: map[string]string{"A": a.IssueID, "B": b.IssueID, "R": "7"},
	})
	desk955SimNeedExec(t, "DeskRelease", err)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := desk955SimResult(res.Items, "A"); got.State != p.DeskItemReleased {
		t.Fatalf("A = %+v, want released", got)
	}
	if got := desk955SimResult(res.Items, "B"); got.State != p.DeskItemReleased {
		t.Fatalf("B = %+v, want released", got)
	}
	// Backend facts: both labels gone, the adopted issue untouched.
	aNow, err := h.Get(ctx, a.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if slicesContains(aNow.Labels, "clickvibe:ignore") || !slicesContains(aNow.Labels, "ready") {
		t.Fatalf("A labels after release: %v", aNow.Labels)
	}
	bNow, err := h.Get(ctx, b.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if slicesContains(bNow.Labels, "clickvibe:ignore") {
		t.Fatalf("B still carries the ignore label: %v", bNow.Labels)
	}
	if g.writeCount(t, "removeLabelsFromLabelable") != 2 {
		t.Fatalf("removal writes = %d, want exactly one per released item", g.writeCount(t, "removeLabelsFromLabelable"))
	}

	// Ordinary admission after release: A has no dependency and is handed
	// out; B waits for the open prerequisite A.
	j, err = s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if j.Claim == "" || j.Issue.ID != a.IssueID {
		t.Fatalf("released A must be claimable, got %q", j.Issue.ID)
	}
	if j2, err := s.Claim(ctx); err != nil || j2.Claim != "" {
		t.Fatalf("B must wait for its prerequisite, got %q err %v", j2.Claim, err)
	}
	// Resolve the prerequisite with the real close write; B is handed out.
	if err := h.Close(ctx, a.IssueID); err != nil {
		t.Fatal(err)
	}
	if g.writeCount(t, "issue close") != 1 {
		t.Fatal("closing the prerequisite must be a real write")
	}
	j, err = s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if j.Claim == "" || j.Issue.ID != b.IssueID {
		t.Fatalf("after the prerequisite closed, B must be claimable, got %q", j.Issue.ID)
	}
}

func slicesContains(labels []string, want string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, want) {
			return true
		}
	}
	return false
}

// TestDesk955GitHubSimSubsetReleaseGap records the known gap F1 with a
// failing expectation: when the second item cannot be established, the
// first created item must stay ignored — releasing a subset of one group
// whose other member was never created must refuse before touching any
// label. The old execution draft releases the subset anyway; this test
// documents that shortfall against the issue's contract ("the second item
// failing still leaves the first unclaimable") and must pass once the
// release admission covers the whole authorized group.
func TestDesk955GitHubSimSubsetReleaseGap(t *testing.T) {
	g := newDesk955SimGh(t)
	project, _ := desk955SimProject(t)
	s := desk955SimServer(t, project, t.TempDir())
	ctx := t.Context()
	scope := desk955SimScope("cl-gap")

	setDesk955SimEnv(t, "DESK_GH_REFUSE_TITLE", "second")
	_, err := s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 1, Items: []p.DeskItemIntent{
		desk955SimItem("A", "first", "do A", "rA"),
		desk955SimItem("B", "second", "do B", "rB", "A"),
	}})
	desk955SimNeedExec(t, "DeskSubmit", err)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	prep, err := s.DeskPrepare(ctx, scope, 1)
	desk955SimNeedExec(t, "DeskPrepare", err)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	a := desk955SimResult(prep.Items, "A")
	b := desk955SimResult(prep.Items, "B")
	if a.State != p.DeskItemCreated || a.IssueID == "" {
		t.Fatalf("A = %+v, want created", a)
	}
	if b.State == p.DeskItemCreated || b.IssueID != "" {
		t.Fatalf("B = %+v, want not established (the fake refused the create write)", b)
	}
	setDesk955SimEnv(t, "DESK_GH_REFUSE_TITLE", "")

	// The gap: releasing the subset {A} while B of the same authorization
	// group was never established must keep A ignored.
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{
		Scope: scope, Revision: 1, Keys: []string{"A"},
		Associations: map[string]string{"A": a.IssueID},
	})
	desk955SimNeedExec(t, "DeskRelease", err)
	if err != nil {
		t.Fatalf("release reports outcomes in the payload: %v", err)
	}
	got := desk955SimResult(res.Items, "A")
	if got.State == p.DeskItemReleased {
		t.Fatalf("GAP: A was released while its group's second item was never established; want a whole-group refusal, got %+v", res.Items)
	}
	h := s.hosts[project.Name]
	aNow, err := h.Get(ctx, a.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if !slicesContains(aNow.Labels, "clickvibe:ignore") {
		t.Fatalf("A must keep its ignore label, got %v", aNow.Labels)
	}
	if g.writeCount(t, "removeLabelsFromLabelable") != 0 {
		t.Fatal("a refused release must not write any removal")
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("the first item must stay unclaimable while the second is not established, got %q err %v", j.Claim, err)
	}
}

// TestDesk955GitHubSimReceiptLostReadback pins the lost-receipt contract:
// the create write lands in the simulated repository but its response is
// lost, so the item is unknown; the next prepare reconciles the facts
// read-only from the request marker (no second create, same number); and
// the later release fails closed — a recovered issue carries no
// create-response credential, so the ignore label is preserved with a
// bounded warning instead of being removed on unverifiable ownership.
func TestDesk955GitHubSimReceiptLostReadback(t *testing.T) {
	g := newDesk955SimGh(t)
	project, _ := desk955SimProject(t)
	s := desk955SimServer(t, project, t.TempDir())
	ctx := t.Context()
	scope := desk955SimScope("cl-lost")

	setDesk955SimEnv(t, "DESK_GH_LOSE_TITLE", "ghost")
	_, err := s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 1, Items: []p.DeskItemIntent{
		desk955SimItem("A", "ghost one", "do A", "rA"),
		desk955SimItem("B", "plain two", "do B", "rB", "A"),
	}})
	desk955SimNeedExec(t, "DeskSubmit", err)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	prep, err := s.DeskPrepare(ctx, scope, 1)
	desk955SimNeedExec(t, "DeskPrepare", err)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	a := desk955SimResult(prep.Items, "A")
	// The response was lost, but the write landed; the host reconciles the
	// same request from the marker search and answers with the real
	// number. The Server never re-writes and never mints a proof: the
	// issue's identity is confirmed, its ownership credential is not.
	if a.State != p.DeskItemCreated || a.IssueID == "" {
		t.Fatalf("A = %+v, want created with the landed number kept", a)
	}
	// The write really landed in the simulated repository: exactly one
	if g.writeCount(t, "createIssue(input:") != 2 {
		t.Fatalf("create writes = %d, want 2 (A's lost-response write plus B)", g.writeCount(t, "createIssue(input:"))
	}
	h := s.hosts[project.Name]
	landed, err := h.Get(ctx, a.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if !slicesContains(landed.Labels, "clickvibe:ignore") {
		t.Fatalf("the landed issue lacks the ignore label: %v", landed.Labels)
	}
	setDesk955SimEnv(t, "DESK_GH_LOSE_TITLE", "")

	// Read-back: the next prepare reconciles from the marker search and
	// never writes again.
	prep2, err := s.DeskPrepare(ctx, scope, 1)
	desk955SimNeedExec(t, "DeskPrepare(reconcile)", err)
	if err != nil {
		t.Fatalf("reconciling prepare: %v", err)
	}
	a2 := desk955SimResult(prep2.Items, "A")
	if a2.State != p.DeskItemCreated || a2.IssueID != a.IssueID {
		t.Fatalf("reconciled A = %+v, want the same number %s kept", a2, a.IssueID)
	}
	if got := g.writeCount(t, "createIssue(input:"); got != 2 {
		t.Fatalf("reconciliation re-created (writes = %d); a read-back must never write", got)
	}

	// Release fails closed: a recovered issue carries no create-response
	// credential, so the ownership of the ignore label cannot be verified
	// and the label is preserved with a bounded warning.
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{
		Scope: scope, Revision: 1, Keys: []string{"A"},
		Associations: map[string]string{"A": a.IssueID},
	})
	desk955SimNeedExec(t, "DeskRelease(recovered)", err)
	if err != nil {
		t.Fatalf("release reports outcomes in the payload: %v", err)
	}
	got := desk955SimResult(res.Items, "A")
	if got.State == p.DeskItemReleased || len(got.Warnings) == 0 {
		t.Fatalf("A = %+v, want a preserved label with a bounded warning", got)
	}
	if g.writeCount(t, "removeLabelsFromLabelable") != 0 {
		t.Fatal("an unverifiable removal must not write")
	}
	aNow, err := h.Get(ctx, a.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if !slicesContains(aNow.Labels, "clickvibe:ignore") {
		t.Fatalf("the recovered issue must keep its ignore label, got %v", aNow.Labels)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("a preserved ignored issue must stay unclaimable, got %q err %v", j.Claim, err)
	}
}

// TestDesk955GitHubSimReleaseRestartResumes proves: after releasing one
// item, a Server restart over the same durable root resumes only the
// remaining items — the released item is never rebuilt, keeps its number,
// and is handed out by claim under ordinary rules, while the remaining
// item is only released by an explicit new call.
func TestDesk955GitHubSimReleaseRestartResumes(t *testing.T) {
	g := newDesk955SimGh(t)
	project, _ := desk955SimProject(t)
	root := t.TempDir()
	s := desk955SimServer(t, project, root)
	ctx := t.Context()
	scope := desk955SimScope("cl-restart")

	_, err := s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 1, Items: []p.DeskItemIntent{
		desk955SimItem("A", "first", "do A", "rA"),
		desk955SimItem("B", "second", "do B", "rB"),
	}})
	desk955SimNeedExec(t, "DeskSubmit", err)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	prep, err := s.DeskPrepare(ctx, scope, 1)
	desk955SimNeedExec(t, "DeskPrepare", err)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	a := desk955SimResult(prep.Items, "A")
	b := desk955SimResult(prep.Items, "B")
	creates := g.writeCount(t, "createIssue(input:")

	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{
		Scope: scope, Revision: 1, Keys: []string{"A"},
		Associations: map[string]string{"A": a.IssueID, "B": b.IssueID},
	})
	desk955SimNeedExec(t, "DeskRelease(A)", err)
	if err != nil {
		t.Fatalf("release A: %v", err)
	}
	if got := desk955SimResult(res.Items, "A"); got.State != p.DeskItemReleased {
		t.Fatalf("A = %+v, want released", got)
	}

	// Restart: a fresh Server over the same durable root and the same
	// simulated repository.
	s2 := desk955SimServer(t, project, root)
	prep2, err := s2.DeskPrepare(ctx, scope, 0)
	desk955SimNeedExec(t, "DeskPrepare(recover-current)", err)
	if err != nil {
		t.Fatalf("recover-current prepare: %v", err)
	}
	if got := desk955SimResult(prep2.Items, "A"); got.State != p.DeskItemReleased || got.IssueID != a.IssueID {
		t.Fatalf("after restart A = %+v, want released with the same number %s", got, a.IssueID)
	}
	if got := desk955SimResult(prep2.Items, "B"); got.State != p.DeskItemCreated || got.IssueID != b.IssueID {
		t.Fatalf("after restart B = %+v, want still created with the same number %s", got, b.IssueID)
	}
	if g.writeCount(t, "createIssue(input:") != creates {
		t.Fatalf("restart rebuilt items: create writes = %d, want %d", g.writeCount(t, "createIssue(input:"), creates)
	}

	// The released item is claimable; the remaining one is still ignored.
	j, err := s2.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if j.Claim == "" || j.Issue.ID != a.IssueID {
		t.Fatalf("the released item must be claimable after restart, got %q", j.Issue.ID)
	}
	if j2, err := s2.Claim(ctx); err != nil || j2.Claim != "" {
		t.Fatalf("the remaining item must stay ignored until released, got %q err %v", j2.Claim, err)
	}

	// Only the remaining item is released now.
	res2, err := s2.DeskRelease(ctx, p.DeskReleaseRequest{
		Scope: scope, Revision: 1, Keys: []string{"B"},
		Associations: map[string]string{"A": a.IssueID, "B": b.IssueID},
	})
	desk955SimNeedExec(t, "DeskRelease(B)", err)
	if err != nil {
		t.Fatalf("release B: %v", err)
	}
	if got := desk955SimResult(res2.Items, "B"); got.State != p.DeskItemReleased {
		t.Fatalf("B = %+v, want released", got)
	}
	// The durable receipt log holds 2 creates + 2 releases.
	countReceipts(t, s2, scope, 4)
}

// countReceipts counts the entries of the series' append-only receipt log.
func countReceipts(t *testing.T, s *Server, scope p.DeskScope, want int) {
	t.Helper()
	seriesID := deskSeriesID(scope.Project, scope.SeriesKey)
	data, err := os.ReadFile(filepath.Join(s.root, "desk", seriesID, "receipts.json"))
	if err != nil {
		t.Fatalf("receipt log: %v", err)
	}
	got := strings.Count(string(data), "\"op\"")
	if got != want {
		t.Fatalf("receipt log holds %d entries, want %d:\n%s", got, want, data)
	}
}

// TestDesk955GitHubSimNarrowedAuthorizationReuse pins narrowed
// authorization: a later revision that withdraws an already created item
// reuses the surviving items' numbers without any new write, releases
// them, and the withdrawn item keeps its ignore label — reported, never
// released, never closed or deleted, and never handed out by claim. A
// surviving item that depended on a withdrawn prerequisite stops before
// any write with the dependency preserved.
func TestDesk955GitHubSimNarrowedAuthorizationReuse(t *testing.T) {
	g := newDesk955SimGh(t)
	project, _ := desk955SimProject(t)
	s := desk955SimServer(t, project, t.TempDir())
	ctx := t.Context()
	scope := desk955SimScope("cl-narrow")
	h := s.hosts[project.Name]

	_, err := s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 1, Items: []p.DeskItemIntent{
		desk955SimItem("A", "keep one", "do A", "rA"),
		desk955SimItem("B", "keep two", "do B", "rB"),
		desk955SimItem("C", "drop me", "do C", "rC"),
	}})
	desk955SimNeedExec(t, "DeskSubmit", err)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	prep, err := s.DeskPrepare(ctx, scope, 1)
	desk955SimNeedExec(t, "DeskPrepare", err)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	a := desk955SimResult(prep.Items, "A")
	b := desk955SimResult(prep.Items, "B")
	c := desk955SimResult(prep.Items, "C")
	if a.IssueID == "" || b.IssueID == "" || c.IssueID == "" {
		t.Fatalf("A/B/C = %+v/%+v/%+v, want all created", a, b, c)
	}
	cNow, err := h.Get(ctx, c.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if !slicesContains(cNow.Labels, "clickvibe:ignore") {
		t.Fatalf("C must carry its ignore label, got %v", cNow.Labels)
	}

	// Narrow: the new revision withdraws C and keeps A and B as the exact
	// same intents (revision 2, CAS 1).
	_, err = s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 2, CAS: 1, Items: []p.DeskItemIntent{
		desk955SimItem("A", "keep one", "do A", "rA"),
		desk955SimItem("B", "keep two", "do B", "rB"),
	}})
	desk955SimNeedExec(t, "DeskSubmit(rev2)", err)
	if err != nil {
		t.Fatalf("narrowed submit: %v", err)
	}
	prep2, err := s.DeskPrepare(ctx, scope, 2)
	desk955SimNeedExec(t, "DeskPrepare(rev2)", err)
	if err != nil {
		t.Fatalf("narrowed prepare: %v", err)
	}
	if got := desk955SimResult(prep2.Items, "A"); got.IssueID != a.IssueID {
		t.Fatalf("A number changed: %+v, want reuse of %s", got, a.IssueID)
	}
	if got := desk955SimResult(prep2.Items, "B"); got.IssueID != b.IssueID {
		t.Fatalf("B number changed: %+v, want reuse of %s", got, b.IssueID)
	}
	if g.writeCount(t, "createIssue(input:") != 3 {
		t.Fatalf("narrowed authorization re-created: writes = %d, want 3", g.writeCount(t, "createIssue(input:"))
	}
	c2 := desk955SimResult(prep2.Items, "C")
	if !c2.Withdrawn {
		t.Fatalf("C = %+v, want reported as withdrawn", c2)
	}

	// Release the narrowed set: the association map of the current
	// revision covers A and B only; C keeps its ignore label.
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{
		Scope: scope, Revision: 2, Keys: []string{"A", "B"},
		Associations: map[string]string{"A": a.IssueID, "B": b.IssueID},
	})
	desk955SimNeedExec(t, "DeskRelease(rev2)", err)
	if err != nil {
		t.Fatalf("narrowed release: %v", err)
	}
	if got := desk955SimResult(res.Items, "A"); got.State != p.DeskItemReleased {
		t.Fatalf("A = %+v, want released", got)
	}
	if got := desk955SimResult(res.Items, "B"); got.State != p.DeskItemReleased {
		t.Fatalf("B = %+v, want released", got)
	}
	cNow, err = h.Get(ctx, c.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if !slicesContains(cNow.Labels, "clickvibe:ignore") {
		t.Fatalf("the withdrawn item must keep its ignore label, got %v", cNow.Labels)
	}
	if cNow.Closed {
		t.Fatal("the withdrawn item must never be closed or deleted")
	}
	// Claim hands out the released A and B, never the withdrawn ignored C.
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		j, err := s.Claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if j.Claim == "" {
			t.Fatal("a released item was not handed out")
		}
		if j.Issue.ID == c.IssueID {
			t.Fatal("the withdrawn ignored item was handed out by claim")
		}
		seen[j.Issue.ID] = true
	}
	if !seen[a.IssueID] || !seen[b.IssueID] {
		t.Fatalf("claim handed out %v, want A and B", seen)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("nothing else may be claimable, got %q err %v", j.Claim, err)
	}

	// A withdrawn prerequisite: revision 3 adds a dependent on the
	// withdrawn C. The edge is preserved and the item stops before any
	// write.
	_, err = s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 3, CAS: 2, Items: []p.DeskItemIntent{
		desk955SimItem("D", "needs C", "do D", "rD", "C"),
	}})
	desk955SimNeedExec(t, "DeskSubmit(rev3)", err)
	if err != nil {
		t.Fatalf("rev3 submit: %v", err)
	}
	prep3, err := s.DeskPrepare(ctx, scope, 3)
	desk955SimNeedExec(t, "DeskPrepare(rev3)", err)
	if err != nil {
		t.Fatalf("rev3 prepare: %v", err)
	}
	found := false
	for _, cf := range prep3.Conflicts {
		if cf.Key == "D" && cf.Reason == p.DeskConflictPrerequisiteRemoved {
			found = true
		}
	}
	if !found {
		t.Fatalf("rev3 conflicts %+v, want prerequisite-removed on D", prep3.Conflicts)
	}
	if got := desk955SimResult(prep3.Items, "D"); got.State == p.DeskItemCreated || got.IssueID != "" {
		t.Fatalf("D = %+v, want stopped before any write", got)
	}
	if g.writeCount(t, "createIssue(input:") != 3 {
		t.Fatalf("a dependent of a withdrawn prerequisite wrote: writes = %d, want 3", g.writeCount(t, "createIssue(input:"))
	}
}
