package integration

// Two user-visible resilience chains on a real Server + real Runner entry
// (node.Serve with team.Dispatch) over a real local Git repository:
//
//  1. A Lead model CLI whose stderr names a 429 rate limit must end the run
//     at once, release the Runner slot, and surface as a persisted automatic
//     wait — never a human to-do. A cold restart keeps the reason, count and
//     next retry; a second issue is claimed and delivered while the first
//     still waits; when the recorded retry comes due the issue re-claims and
//     closes with no manual resume. The private server clock is never
//     touched: only the test repository's persisted decision record shifts
//     wait.next into the past, everything else byte-identical.
//
//  2. One precise hosted-CI failure injected through a p.Host wrapper (the
//     real local host underneath), with a CIDiagnoser bound to the exact
//     failed candidate head, must return the round to the Lead with the
//     diagnosis — nothing merges — and the next real team round (Lead sees
//     the failure and its root-cause tail, a real worker writes the fix, the
//     reviewer re-judges, the checks re-run) merges the new head and closes.
//
//  3. A transient failure of the project's external comment read, injected
//     only on the real /api/v1/exec/comments path, ends the run before any
//     model is woken and surfaces as a persisted automatic wait — never a
//     human to-do, never a merge.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// The persisted decision-record shape the tests assert on.
type resWait struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Count  int    `json:"count"`
	First  string `json:"first"`
	Next   string `json:"next"`
}

type resDecision struct {
	Hold    string     `json:"hold"`
	CIFixes int        `json:"ci_fixes"`
	Wait    *resWait   `json:"wait"`
	Handoff *p.Handoff `json:"handoff"`
}

// resDecisionRefs lists the persisted decision refs of the fixture repo.
func resDecisionRefs(t *testing.T, pr p.Project) []string {
	t.Helper()
	out := git(t, pr.Path, "for-each-ref", "--format=%(refname)", "refs/clickvibe/decisions/")
	var refs []string
	for _, ref := range strings.Split(out, "\n") {
		if ref = strings.TrimSpace(ref); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}

// resReadDecision reads one decision record straight from its git ref.
func resReadDecision(t *testing.T, pr p.Project, ref string) resDecision {
	t.Helper()
	blob := git(t, pr.Path, "cat-file", "blob", ref)
	var d resDecision
	if err := json.Unmarshal([]byte(blob), &d); err != nil {
		t.Fatal(err, blob)
	}
	return d
}

// resFindDecision returns the decision record whose JSON satisfies want.
func resFindDecision(t *testing.T, pr p.Project, want func(string, resDecision) bool) (string, resDecision) {
	t.Helper()
	for _, ref := range resDecisionRefs(t, pr) {
		d := resReadDecision(t, pr, ref)
		if want(ref, d) {
			return ref, d
		}
	}
	t.Fatal("no matching decision record")
	return "", resDecision{}
}

// resAssertNextOnce asserts the automatic wait carries a structured next
// check time and that its absolute moment renders exactly once in the
// user-facing reply — the schedule is stated once, never duplicated.
func resAssertNextOnce(t *testing.T, it p.Item) {
	t.Helper()
	if it.WaitNext == nil || it.WaitNext.IsZero() {
		t.Fatalf("the automatic wait must carry a structured next check time: %+v", it)
	}
	rendered := it.WaitNext.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")
	if n := strings.Count(it.Reply(), rendered); n != 1 {
		t.Fatalf("the next check time must appear exactly once, got %d: %s", n, it.Reply())
	}
}

// resShiftWaitNext moves only wait.next of one persisted decision record
// into the past, in the test repository alone. The original JSON is spliced
// at exactly the next value — no re-marshal, so every other field of the
// record keeps its exact persisted bytes. This simulates the clock the
// private server.now holds, never a state or gate jump.
func resShiftWaitNext(t *testing.T, pr p.Project, ref string) {
	t.Helper()
	blob := git(t, pr.Path, "cat-file", "blob", ref)
	const key = `"next":"`
	i := strings.Index(blob, key)
	if i < 0 {
		t.Fatal("decision carries no persisted wait", blob)
	}
	i += len(key)
	j := strings.IndexByte(blob[i:], '"')
	if j < 0 {
		t.Fatal("unterminated persisted next value", blob)
	}
	updated := blob[:i] + time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano) + blob[i+j:]
	c := exec.Command("git", "-C", pr.Path, "hash-object", "-w", "--stdin")
	c.Stdin = strings.NewReader(string(updated))
	out, e := c.CombinedOutput()
	if e != nil {
		t.Fatal(e, string(out))
	}
	git(t, pr.Path, "update-ref", ref, strings.TrimSpace(string(out)))
}

// resServe runs the real Runner entry once over exactly one claimed job.
func resServe(t *testing.T, url, runtime string, models p.Models, patterns ...string) map[string][]string {
	t.Helper()
	cfg := node.Config{Server: url, Runtime: runtime, Models: models}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	run, captured := captureTeamFiles(t, team.Dispatch, patterns...)
	if err := node.Serve(ctx, cfg, "secret", "", true, run); err != nil {
		t.Fatal(err)
	}
	return captured
}

// resilienceFlags is a localhost fixture endpoint for pass arming and the
// injected failure state. The managed model-launch environment is an explicit
// allowlist (#1015): host temp files are outside the sandbox grants, so the
// fixture scripts read these values through a URL baked into the script as a
// literal instead of an ambient host path.
type resilienceFlags struct {
	server    *httptest.Server
	limit     atomic.Bool
	secondary atomic.Bool
	head      atomic.Value // string
}

func newResilienceFlags(t *testing.T) *resilienceFlags {
	t.Helper()
	f := &resilienceFlags{}
	f.head.Store("")
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/limit":
			if f.limit.Load() {
				_, _ = w.Write([]byte("1"))
			} else {
				_, _ = w.Write([]byte("0"))
			}
		case "/secondary":
			if f.secondary.Load() {
				_, _ = w.Write([]byte("1"))
			} else {
				_, _ = w.Write([]byte("0"))
			}
		case "/head":
			h, _ := f.head.Load().(string)
			_, _ = w.Write([]byte(h))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func TestResilienceRateLimitAutoWaitRecovery(t *testing.T) {
	ctx := t.Context()
	pr := repo(t) // checks: test -f feature.txt
	archive := t.TempDir()
	desk, _ := open(t, pr, archive)
	httpd := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()

	bin := t.TempDir()
	// The pass arming flags travel to the fixture scripts through the
	// localhost fixture endpoint baked into the scripts, set and cleared as
	// each pass arms and disarms them. The first pass arms /limit: the Lead
	// model CLI then fails with a typed 429 rate limit on its stderr. Later
	// passes run the real delivery. The second pass arms /secondary: that
	// unit's worker writes a distinct file so the first unit's recovery
	// produces a real change against the updated base instead of a no-op
	// re-merge. Each Lead distinguishes its own new assignment from a
	// follow-up review by its member TMPDIR flag file — never by prompt
	// history.
	flags := newResilienceFlags(t)
	flagRef := strings.NewReplacer("@FLAGS@", flags.server.URL)
	lead := fake(t, bin, "lead", flagRef.Replace(`in=$(mktemp "$TMPDIR/lead-in-XXXXXXXX")
cat > "$in" || exit 22
if [ "$(curl -fsS --noproxy '*' @FLAGS@/limit)" = 1 ]; then
  echo 'API Error: 429 rate limit exceeded' >&2
  exit 1
fi
if test -f "$TMPDIR/assigned"; then
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"integrate"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
else
 touch "$TMPDIR/assigned"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"produce feature.txt now"}],"spec":"one file"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
fi
`))
	worker := fake(t, bin, "worker", flagRef.Replace(`input=$(cat)
case "$input" in
 *'produce feature.txt now'*)
   if [ "$(curl -fsS --noproxy '*' @FLAGS@/secondary)" = 1 ]; then echo secondary > feature.txt
   else echo complete > feature.txt; fi ;;
 *) exit 21 ;;
esac
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"wrote file"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`))
	reviewer := fake(t, bin, "reviewer", `cat >/dev/null
test -f feature.txt || exit 22
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"verified"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`)
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 1, TimeoutSeconds: 20}
	runtime := t.TempDir()

	// Pass 1 with the injected rate limit: the first unit fails and arms
	// its persisted wait.
	a, e := desk.Create(ctx, pr.Name, "ratewait-a", "produce feature.txt", "req-a")
	if e != nil {
		t.Fatal(e)
	}
	flags.limit.Store(true)
	resServe(t, httpd.URL, runtime, models)
	flags.limit.Store(false)

	// The failed unit reads as an automatic wait — reason, attempt count,
	// absolute next retry, no human to-do, slot released.
	it, e := desk.Item(ctx, pr.Name, a.ID)
	if e != nil || it.Status != "blocked" {
		t.Fatalf("the rate-limited issue must read as an automatic wait: %+v %v", it, e)
	}
	// The wait line states the scheduling promise (automatic backoff, first
	// attempt, no human needed) plus the real facts: the interrupted stage
	// and the raw provider cause — never the retired Runner-side Chinese
	// classification, which the Server alone owns now (#870).
	for _, want := range []string{"正在自动退避重试", "第 1 次", "无需人工介入", "模型调用阶段", "429 rate limit exceeded"} {
		if !strings.Contains(it.Detail, want) {
			t.Fatalf("the wait line must carry %q: %s", want, it.Detail)
		}
	}
	for _, gone := range []string{"速率限制"} {
		if strings.Contains(it.Detail, gone) {
			t.Fatalf("the wait line must not resurrect the retired Runner classification %q: %s", gone, it.Detail)
		}
	}
	resAssertNextOnce(t, it)
	if it.Status == "paused" || it.Status == "approval" || it.Status == "needs_input" {
		t.Fatalf("a rate limit must never manufacture a human to-do: %+v", it)
	}

	// The failed first unit wrote nothing: the main fixture repository has
	// no feature.txt anywhere.
	if _, e := gitE(t, pr.Path, "show", "main:feature.txt"); e == nil {
		t.Fatal("the waiting unit must not have merged anything")
	}
	if _, e := os.Stat(filepath.Join(pr.Path, "feature.txt")); e == nil {
		t.Fatal("the waiting unit must leave no feature.txt in the repository")
	}

	// Validate the persisted wait before any further work: first round
	// count, first-failure time, and a next retry that still lies ahead.
	ref, d := resFindDecision(t, pr, func(_ string, d resDecision) bool { return d.Wait != nil })
	if d.Wait.Kind != "model" || d.Wait.Count != 1 {
		t.Fatalf("persisted wait kind and count: %+v", d.Wait)
	}
	if !strings.Contains(d.Wait.Reason, "rate limit") {
		t.Fatalf("persisted wait reason: %+v", d.Wait.Reason)
	}
	next, e := time.Parse(time.RFC3339Nano, d.Wait.Next)
	if e != nil || !next.After(time.Now()) {
		t.Fatalf("persisted next retry must lie in the future: %v %v", d.Wait.Next, e)
	}
	if _, e := time.Parse(time.RFC3339Nano, d.Wait.First); e != nil {
		t.Fatalf("persisted first-failure time: %v %v", d.Wait.First, e)
	}

	// The second unit is created now and is claimed and delivered by the
	// same Runner while the first still waits, unexpired. If the wait did
	// not gate the claim, the older first issue would be handed out
	// instead of this one.
	b, e := desk.Create(ctx, pr.Name, "ratewait-b", "produce feature.txt", "req-b")
	if e != nil {
		t.Fatal(e)
	}
	flags.secondary.Store(true)
	resServe(t, httpd.URL, runtime, models)
	flags.secondary.Store(false)
	if closed, e := desk.Item(ctx, pr.Name, b.ID); e != nil || closed.Status != "closed" {
		t.Fatalf("the second unit must complete serially while the first waits: %+v %v", closed, e)
	}
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != "secondary" {
		t.Fatalf("the second unit must deliver its own content: %q", got)
	}
	it, e = desk.Item(ctx, pr.Name, a.ID)
	if e != nil || it.Status != "blocked" || !strings.Contains(it.Detail, "第 1 次") {
		t.Fatalf("the waiting unit must be untouched by the second delivery: %+v %v", it, e)
	}

	// Cold restart: the persisted record rebuilds the identical wait.
	httpd.Close()
	desk2, _ := open(t, pr, archive)
	httpd2 := httptest.NewServer(desk2.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd2.Close()
	it, e = desk2.Item(ctx, pr.Name, a.ID)
	if e != nil || it.Status != "blocked" || !strings.Contains(it.Detail, "第 1 次") || !strings.Contains(it.Detail, "无需人工介入") {
		t.Fatalf("the automatic wait must survive a cold restart: %+v %v", it, e)
	}
	if after := resReadDecision(t, pr, ref).Wait; after == nil || *after != *d.Wait {
		t.Fatalf("the cold restart must persist the identical wait: %+v != %+v", after, d.Wait)
	}

	// Simulate only the clock: shift the persisted wait.next into the past,
	// every other field of the record byte-identical.
	resShiftWaitNext(t, pr, ref)
	d = resReadDecision(t, pr, ref)
	if d.Wait == nil || d.Wait.Count != 1 || d.Wait.Kind != "model" || !strings.Contains(d.Wait.Reason, "rate limit") {
		t.Fatalf("the shift must preserve every other persisted field: %+v", d.Wait)
	}
	if next, e := time.Parse(time.RFC3339Nano, d.Wait.Next); e != nil || next.After(time.Now()) {
		t.Fatalf("the shifted next retry must be due: %v %v", d.Wait.Next, e)
	}

	// The due retry re-claims and closes the issue with no manual resume:
	// no Act call, no approval, no pause handling anywhere in this test.
	resServe(t, httpd2.URL, runtime, models)
	it, e = desk2.Item(ctx, pr.Name, a.ID)
	if e != nil || it.Status != "closed" {
		t.Fatalf("the due automatic retry must close the issue: %+v %v", it, e)
	}
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != "complete" {
		t.Fatalf("the retried unit must merge its candidate: %q", got)
	}
	if d := resReadDecision(t, pr, ref); d.Hold != "closed" || d.Wait != nil {
		t.Fatalf("the closed record must clear the wait chain: %+v", d)
	}
}

// The hosted-CI failure surface: one injected merge-gate failure naming the
// failed job, with a diagnosis bound to the exact candidate head.
type ciFailError struct{ job, cause string }

func (e ciFailError) Error() string   { return e.job + ": " + e.cause }
func (e ciFailError) CIState() string { return "failed" }
func (e ciFailError) CIJob() string   { return e.job }

type ciHost struct {
	p.Host
	fail    atomic.Bool
	head    atomic.Value // string: the failed candidate head
	merged  atomic.Value // string: the head the real merge accepted
	rootLog string
}

func (h *ciHost) Merge(ctx context.Context, pr p.PR) error {
	if !h.fail.Swap(true) {
		h.head.Store(pr.Head)
		return ciFailError{job: "ci/go", cause: "completed unsuccessfully"}
	}
	h.merged.Store(pr.Head)
	return h.Host.Merge(ctx, pr)
}

func (h *ciHost) CIDiag(ctx context.Context, pr p.PR) (p.CIDiagnosis, error) {
	head, _ := h.head.Load().(string)
	if pr.Head != head || head == "" {
		return p.CIDiagnosis{Head: pr.Head, Note: "诊断指向其他候选，已丢弃"}, nil
	}
	return p.CIDiagnosis{Head: head, Failed: []p.CIFailure{{
		Job:   "ci/go",
		Cause: "completed unsuccessfully",
		Log:   "exit code 1\n" + h.rootLog,
	}}}, nil
}

func TestResilienceHostedCIFailureFixAndMerge(t *testing.T) {
	ctx := t.Context()
	pr := repo(t)
	archive := t.TempDir()
	base, e := host.Open(pr, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	wrapped := &ciHost{Host: base, rootLog: "cannot find package fmt"}
	h, e := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: wrapped}, true)
	if e != nil {
		t.Fatal(e)
	}
	httpd := httptest.NewServer(h.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()

	bin := t.TempDir()
	// The failed head travels to the fixture scripts through the localhost
	// fixture endpoint baked into the scripts, written once the failure is
	// observed.
	flags := newResilienceFlags(t)
	flagRef := strings.NewReplacer("@FLAGS@", flags.server.URL)
	// The Lead distinguishes its own new assignment from a follow-up review
	// by its member TMPDIR flag files — never by prompt history — and the
	// fix round refuses to dispatch until the diagnosis with the failed
	// job, its root-cause tail and the bound head is really in its input.
	lead := fake(t, bin, "lead", flagRef.Replace(`in=$(mktemp "$TMPDIR/lead-in-XXXXXXXX")
cat > "$in" || exit 22
failed_head=$(curl -fsS --noproxy '*' @FLAGS@/head || true)
marker="$TMPDIR/assigned-$failed_head"
if test -f "$marker"; then
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"integrate the fix"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  echo 'I finished this turn.'
elif test -n "$failed_head"; then
  grep -q 'Hosted CI failed' "$in" || exit 25
  grep -q 'ci/go' "$in" || exit 26
  grep -q 'cannot find package fmt' "$in" || exit 27
  grep -q "$failed_head" "$in" || exit 27
  touch "$marker"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"apply the CI fix"}],"spec":"fix per diagnosis"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  echo 'I finished this turn.'
else
  touch "$marker"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"create feature.txt"}],"spec":"one file"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  echo 'I finished this turn.'
fi
`))
	worker := fake(t, bin, "worker", `input=$(cat)
case "$input" in
 *'apply the CI fix'*) echo fix >> feature.txt ;;
 *'create feature.txt'*) echo complete > feature.txt ;;
 *) exit 21 ;;
esac
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"wrote file"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`)
	// The reviewer approves the first real candidate once; on every later
	// review of the same issue it confirms the real fix content before
	// approving — never a stale candidate.
	reviewer := fake(t, bin, "reviewer", flagRef.Replace(`in=$(mktemp "$TMPDIR/reviewer-in-XXXXXXXX")
cat > "$in" || exit 22
failed_head=$(curl -fsS --noproxy '*' @FLAGS@/head || true)
test -f feature.txt || exit 22
if test -n "$failed_head"; then
  grep -q fix feature.txt || exit 25
  grep -q "ci/go" "$in" || exit 25
  grep -q "$failed_head" "$in" || exit 25
fi
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"verified"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`))
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 1, TimeoutSeconds: 20}
	runtime := t.TempDir()

	issue, e := h.Create(ctx, pr.Name, "ci-resilience", "produce feature.txt", "req-ci")
	if e != nil {
		t.Fatal(e)
	}
	// Round 1: the hosted gate fails exactly once on the published candidate.
	resServe(t, httpd.URL, runtime, models)
	failedHead, _ := wrapped.head.Load().(string)
	if failedHead == "" {
		t.Fatal("the injected failure never saw a candidate head")
	}
	flags.head.Store(failedHead)
	if _, e := gitE(t, pr.Path, "show", "main:feature.txt"); e == nil {
		t.Fatal("a failed hosted CI must never merge")
	}
	it, e := h.Item(ctx, pr.Name, issue.ID)
	if e != nil || it.Status != "available" {
		t.Fatalf("the failed candidate must return to the Lead, claimable again: %+v %v", it, e)
	}
	if !strings.Contains(it.Detail, "hosted checks") || !strings.Contains(it.Detail, "CI 修复第 1/3") {
		t.Fatalf("the user line must name the hosted failure and the fix round: %s", it.Detail)
	}
	_, d := resFindDecision(t, pr, func(_ string, d resDecision) bool { return d.Handoff != nil && d.Handoff.CI != nil })
	if d.CIFixes != 1 {
		t.Fatalf("one hosted-CI failure must count exactly one fix round: %d", d.CIFixes)
	}
	if d.Handoff.CI.Head != failedHead {
		t.Fatalf("the diagnosis must bind the exact failed candidate: %+v want %s", d.Handoff.CI, failedHead)
	}
	if len(d.Handoff.CI.Failed) == 0 || d.Handoff.CI.Failed[0].Job != "ci/go" || !strings.Contains(d.Handoff.CI.Failed[0].Log, "cannot find package fmt") {
		t.Fatalf("the diagnosis must keep the failed job and its root-cause tail: %+v", d.Handoff.CI.Failed)
	}

	// Round 2: real model scripts — a real worker writes the fix, the
	// reviewer re-judges with the diagnosis in its prompt, the checks re-run
	// on the new head, and only then does the merge go through.
	const reviewerPromptFiles = "*/reviewer-in-*"
	captured := resServe(t, httpd.URL, runtime, models, leadPromptFiles, reviewerPromptFiles)

	// The Lead of the next real round saw the failure bound to its head and
	// the root-cause tail of the log.
	if len(captured[leadPromptFiles]) == 0 {
		t.Fatal("no saved lead prompts from the fix round")
	}
	var sawHead, sawTail bool
	for _, b := range captured[leadPromptFiles] {
		if strings.Contains(b, "Hosted CI failed") {
			if strings.Contains(b, failedHead) {
				sawHead = true
			}
			if strings.Contains(b, "cannot find package fmt") {
				sawTail = true
			}
		}
	}
	if !sawHead || !sawTail {
		t.Fatalf("the Lead must see the exact head (%v) and the log tail (%v)", sawHead, sawTail)
	}
	it, e = h.Item(ctx, pr.Name, issue.ID)
	if e != nil || it.Status != "closed" || !it.PR.Merged {
		t.Fatalf("the fixed candidate must merge and close: %+v %v", it, e)
	}
	mergedHead, _ := wrapped.merged.Load().(string)
	if mergedHead == "" || mergedHead == failedHead {
		t.Fatalf("the second gate must pass on a different head: merged %q failed %q", mergedHead, failedHead)
	}
	main := git(t, pr.Path, "rev-parse", "main")
	if it.PR.Head != main || it.PR.Head != mergedHead {
		t.Fatalf("main must sit on the exact merged head: %s != %s (gate %s)", it.PR.Head, main, mergedHead)
	}
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != "complete\nfix" {
		t.Fatalf("the merged head must carry the real fix: %q", got)
	}
	reviewedIn := ""
	for _, b := range captured[reviewerPromptFiles] {
		if strings.Contains(b, "ci/go") {
			reviewedIn = b
			break
		}
	}
	if !strings.Contains(reviewedIn, "ci/go") {
		t.Fatalf("the reviewer must re-judge with the diagnosis in view: %s", reviewedIn)
	}
}

// The third chain: a transient failure of the project's external comment
// read, seen only on the real exec/comments path.
type readWaitKey struct{}

type commentReadOutage struct{}

func (commentReadOutage) Error() string {
	return "comments upstream temporarily unreachable: the remote comment store refused the read"
}
func (commentReadOutage) Transient() bool { return true }

// readWaitHost fails the comment read only when the request really came
// through the Server's exec/comments path (its context carries the private
// flag injected by the thin layer in front of the real handler).
type readWaitHost struct{ p.Host }

func (h *readWaitHost) Comments(ctx context.Context, issue string) ([]p.Comment, error) {
	if v, ok := ctx.Value(readWaitKey{}).(bool); ok && v {
		return nil, commentReadOutage{}
	}
	return h.Host.Comments(ctx, issue)
}

// execProbe records what the real handler answered on the observed path,
// without touching the response the client sees.
type execProbe struct {
	mu   sync.Mutex
	code int
	hdr  string
	seen bool
}

func (o *execProbe) Observe(code int, hdr string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.code, o.hdr, o.seen = code, hdr, true
}

func (o *execProbe) Last() (int, string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.code, o.hdr, o.seen
}

type probeRecorder struct {
	http.ResponseWriter
	code int
}

func (w *probeRecorder) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

func TestResilienceRemoteReadTransient(t *testing.T) {
	ctx := t.Context()
	pr := repo(t)
	archive := t.TempDir()
	base, e := host.Open(pr, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	wrapped := &readWaitHost{Host: base}
	h, e := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: wrapped}, true)
	if e != nil {
		t.Fatal(e)
	}
	probe := &execProbe{}
	inner := h.Handler("secret", "admin", "test", http.NotFoundHandler())
	// Thin layer: for the exec/comments path only, hand the real handler a
	// context flag and watch its response on the way out, untouched.
	httpd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/comments" {
			r = r.WithContext(context.WithValue(r.Context(), readWaitKey{}, true))
			rec := &probeRecorder{ResponseWriter: w}
			inner.ServeHTTP(rec, r)
			probe.Observe(rec.code, rec.Header().Get("X-ClickVibe-Transient"))
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer httpd.Close()

	a, e := h.Create(ctx, pr.Name, "readwait", "produce feature.txt", "req-rw")
	if e != nil {
		t.Fatal(e)
	}
	runtime := t.TempDir()
	models := p.Models{
		Lead:       fake(t, t.TempDir(), "lead", `echo called > "$TMPDIR/lead-called"; exit 23`),
		Worker:     fake(t, t.TempDir(), "worker", `exit 21`),
		Reviewer:   fake(t, t.TempDir(), "reviewer", `exit 21`),
		MaxWorkers: 1, TimeoutSeconds: 20,
	}

	// One dispatch: the comment read fails transiently before any model
	// turn, so the run ends at once as an automatic wait.
	const leadCalled = "lead/lead-called"
	captured := resServe(t, httpd.URL, runtime, models, leadCalled)

	if code, hdr, ok := probe.Last(); !ok || code != http.StatusServiceUnavailable || hdr != "1" {
		t.Fatalf("the real comments read must answer 503 with the transient marker: ok=%v code=%d hdr=%q", ok, code, hdr)
	}
	if len(captured[leadCalled]) != 0 {
		t.Fatal("a transient comment-read failure must never wake a model")
	}
	it, e := h.Item(ctx, pr.Name, a.ID)
	if e != nil || it.Status != "blocked" {
		t.Fatalf("the failed read must read as an automatic wait: %+v %v", it, e)
	}
	// Same semantics as the rate-limit wait above: scheduling promise plus
	// real facts — the read stage and the raw upstream cause — instead of
	// the retired Runner-side Chinese classification (#870).
	for _, want := range []string{"正在自动退避重试", "第 1 次", "无需人工介入", "项目状态读取阶段", "HTTP 503", "comments upstream temporarily unreachable"} {
		if !strings.Contains(it.Detail, want) {
			t.Fatalf("the wait line must carry %q: %s", want, it.Detail)
		}
	}
	for _, gone := range []string{"服务端故障"} {
		if strings.Contains(it.Detail, gone) {
			t.Fatalf("the wait line must not resurrect the retired Runner classification %q: %s", gone, it.Detail)
		}
	}
	resAssertNextOnce(t, it)
	// The persisted wait keeps the original redacted upstream reason while
	// the projected line above carries only the short Chinese summary.
	_, d := resFindDecision(t, pr, func(_ string, d resDecision) bool { return d.Wait != nil })
	if d.Wait.Kind != "model" || d.Wait.Count != 1 {
		t.Fatalf("persisted wait kind and count: %+v", d.Wait)
	}
	for _, want := range []string{"HTTP 503", "comments upstream temporarily unreachable"} {
		if !strings.Contains(d.Wait.Reason, want) {
			t.Fatalf("persisted wait reason must keep %q: %+v", want, d.Wait.Reason)
		}
	}
	if it.Status == "paused" || it.Status == "approval" || it.Status == "needs_input" {
		t.Fatalf("a transient read must never manufacture a human to-do: %+v", it)
	}
	if _, e := gitE(t, pr.Path, "show", "main:feature.txt"); e == nil {
		t.Fatal("nothing may merge while the external read waits")
	}
}
