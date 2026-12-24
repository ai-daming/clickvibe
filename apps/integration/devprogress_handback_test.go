package integration

// Cross-Runner regression for #805/#825: two Workers each hand back
// (cv_done) and the Server confirms the saved progress while the Lead has
// not integrated anything. The Lead's real model process — a Codex CLI
// fixture that discovers the MCP endpoint from its own
// `-c mcp_servers.clickvibe.url=…` launch config exactly like production —
// then exits after the nonfatal codex_skills_extension permission warning
// with "workspace routing discovery timed out". The run must end as a
// persisted automatic wait (no human answer, no re-dispatch), and a second,
// isolated Runner must pick the issue up again purely through the ordinary
// claim once the recorded retry comes due (the existing persisted-wait
// mechanism from the resilience suite), integrate both handed-back slices
// exactly once each — never re-dispatching them — and deliver through real
// review and checks.
//
// Both Runs drive the real Server, Runner and Team entry points
// (node.Serve with team.Run) over a real local Git repository; the
// old Runner runtime is deleted before the recovery so it can never depend
// on the original machine's local files.
//
// The rejection half (#806) is kept here against the real Server: the same
// nonfatal warning in front of a real "permission denied" must fail the
// run without ever arming an automatic wait. Unconfirmed uploads are not
// re-proved here from summary wording: the negative is already covered by
// the measured cases in TestDevProgressUploadFailureKeepsOriginalFailure
// (refused save, original failure surfaces, next Runner takes the original
// start path) and TestDevProgressWithoutIntegrationKeepsOriginalPath.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// handbackNotes captures the Workers', the Reviewer's and the checks'
// committed heads over HTTP: the model sandbox cannot write outside the
// claim workspace, and the runner reclaims that workspace when the run
// ends, so the heads travel through this test-owned server instead. The
// /confirm endpoint is the synchronous handback gate for the Lead fixture:
// it holds the request until the Server's own upload history shows a
// confirmed save of both original heads as handed-back, unadopted workers
// with no candidate, so the Lead's terminal exit can never race ahead of
// the durable save. It answers 503 with the concrete gap when the bounded
// deadline passes, which fails the fixture turn and with it the test —
// without ever calling t.Fatal from the HTTP goroutine.
type handbackNotes struct {
	mu      sync.Mutex
	heads   map[string]string
	project p.Project
	uploads func() []progressUploadRecord
	srv     *httptest.Server
}

func newHandbackNotes(t *testing.T, project p.Project, uploads func() []progressUploadRecord) *handbackNotes {
	t.Helper()
	n := &handbackNotes{heads: map[string]string{}, project: project, uploads: uploads}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/confirm" {
			deadline := time.Now().Add(30 * time.Second)
			for {
				n.mu.Lock()
				heads := map[string]string{}
				for k, v := range n.heads {
					heads[k] = v
				}
				n.mu.Unlock()
				reason, ok := handbackSaved(n.project, n.uploads(), heads)
				if ok {
					_, _ = w.Write([]byte("confirmed\n"))
					return
				}
				if !time.Now().Before(deadline) {
					http.Error(w, "handback confirmation not reached: "+reason, http.StatusServiceUnavailable)
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		if r.URL.Path != "/head" {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(io.LimitReader(r.Body, 512))
		fields := strings.Fields(string(b))
		if len(fields) != 2 || !p.GitOID(fields[0]) {
			http.Error(w, "bad head note", http.StatusBadRequest)
			return
		}
		n.mu.Lock()
		n.heads[fields[1]] = fields[0]
		n.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(n.srv.Close)
	return n
}

func (n *handbackNotes) head(t *testing.T, member string) string {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	head, ok := n.heads[member]
	if !ok {
		t.Fatalf("worker %s never reported its committed head: %v", member, n.heads)
	}
	return head
}

// handbackSaved reports whether the Server's upload history already holds
// a confirmed (status 200) save whose metadata records both original heads
// as handed-back, unadopted workers with no integrated candidate. It runs
// on the fixture HTTP goroutine, so it never touches testing state; ok is
// false with the concrete missing fact while the boundary is not yet
// durable.
func handbackSaved(project p.Project, uploads []progressUploadRecord, heads map[string]string) (reason string, ok bool) {
	original := map[string]string{"a": heads["a"], "b": heads["b"]}
	for member, head := range original {
		if head == "" {
			return "worker " + member + " has not handed back yet", false
		}
	}
	// Any confirmed snapshot may already carry the durable boundary, and
	// the reasons of the newest snapshots win: earlier pending saves are
	// superseded, not failures.
	reason = "the Server has not confirmed a progress save yet"
	for _, rec := range uploads {
		if rec.status != http.StatusOK {
			continue
		}
		out, err := exec.Command("git", "-C", project.Path, "show", "-s", "--format=%B",
			rec.upload.Progress.Version).Output()
		if err != nil {
			reason = "progress commit " + rec.upload.Progress.Version + " unreadable: " + err.Error()
			continue
		}
		meta, ok := p.ParseProgressCommitMessage(string(out))
		if !ok {
			reason = "progress commit " + rec.upload.Progress.Version + " carries unparsable metadata"
			continue
		}
		if meta.Candidate != "" {
			reason = "the Lead already integrated candidate " + meta.Candidate
			continue
		}
		saved := map[string]p.ProgressWorker{}
		for _, w := range meta.Workers {
			saved[w.Member] = w
		}
		satisfies := true
		for member, head := range original {
			w, savedOk := saved[member]
			if !savedOk {
				reason = "worker " + member + " is not in the saved snapshot yet"
				satisfies = false
				break
			}
			if w.Head != head || !w.HandedBack || w.AdoptedBy != "" {
				reason = fmt.Sprintf("worker %s saved as head=%s handed_back=%t adopted_by=%s", member, w.Head, w.HandedBack, w.AdoptedBy)
				satisfies = false
				break
			}
		}
		if satisfies {
			return "", true
		}
	}
	return reason, false
}

// handbackModels builds the fixture models for one scenario run. The Lead
// is a Codex CLI fixture whose turn 1 assigns both slices, whose turn 2
// waits for both Workers to hand back (cv_done, observed idle) and for the
// Server to confirm the progress upload (the confirm gate), and whose turn
// 3 is the model process's terminal exit: the nonfatal system-skill
// permission warning, then the given error line, then a nonzero exit. The
// Lead never calls cv_integrate — the failure happens strictly before
// integration.
func handbackModels(t *testing.T, bin, noteURL, confirm, terminalError string) p.Models {
	t.Helper()
	lead := fake(t, bin, "codex", fmt.Sprintf(`cat >/dev/null
url=
prev=
for a in "$@"; do
  if [ "$prev" = "-c" ]; then
    case "$a" in mcp_servers.clickvibe.url=*) url=$(printf %%s "${a#mcp_servers.clickvibe.url=}" | tr -d '"');; esac
  fi
  prev=$a
done
[ -n "$url" ] || { echo "no mcp url in launch config" >&2; exit 22; }
if [ -n "$CODEX_HOME" ]; then
  mkdir -p "$CODEX_HOME/sessions/2026"
  printf '%%s\n' '{"type":"session_meta","id":"handback-lead-rollout","model":"fixture","cli":"codex"}' > "$CODEX_HOME/sessions/2026/rollout-handback.jsonl"
fi
d="$TMPDIR/handback-lead.n"
n=$(cat "$d" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d"
q=$n
call() { q=$((q+1)); curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$q,\"method\":\"tools/call\",\"params\":$1}" "$url" > "$TMPDIR/handback-lead-out-$n.json" || exit 23; grep -q '"isError":true' "$TMPDIR/handback-lead-out-$n.json" && { echo "tool error: $1" >&2; cat "$TMPDIR/handback-lead-out-$n.json" >&2; exit 26; }; return 0; }
wait_idle() { i=0; while [ $i -lt 2400 ]; do call "{\"name\":\"cv_team\",\"arguments\":{\"member\":\"$1\"}}" || return 1; grep -q ', returned, awaiting integration)' "$TMPDIR/handback-lead-out-$n.json" && return 0; i=$((i+1)); sleep 0.25; done; exit 28; }
case "$n" in
1) call '{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"Implement slice A"},{"id":"b","task":"Implement slice B"}]}}' ;;
2) wait_idle a; wait_idle b
   # Synchronous durable-boundary gate: the run may not end as a wait or a
   # failure until the Server itself has saved both original heads as
   # handed-back, unadopted workers with no candidate. A 503 after the
   # bounded deadline fails this turn, and with it the whole test.
   curl -fsS --noproxy '*' --max-time 40 %[2]s/confirm || exit 27 ;;
3) echo 'WARN codex_skills_extension: Operation not permitted' >&2
   echo 'ERROR: %[3]s' >&2
   exit 12 ;;
*) echo "scripted actions exhausted" >&2; exit 20 ;;
esac
`, noteURL, confirm, terminalError))
	worker := fake(t, bin, "worker", fmt.Sprintf(`input=$(cat)
id=other
case "$input" in
  *"slice A"*)
    id=a
    echo from-A > a.txt
    git -c user.name=w -c user.email=w@fixture add a.txt && git -c user.name=w -c user.email=w@fixture commit -qm 'slice a: first' || exit 25
    printf 'more\n' >> a.txt
    git -c user.name=w -c user.email=w@fixture commit -qam 'slice a: more' || exit 25 ;;
  *"slice B"*)
    id=b
    echo from-B > b.txt
    git -c user.name=w -c user.email=w@fixture add b.txt && git -c user.name=w -c user.email=w@fixture commit -qm 'slice b' || exit 25 ;;
  *) exit 21 ;;
esac
git rev-parse HEAD > "$TMPDIR/$id.head" || exit 25
curl -fsS --noproxy '*' -X POST --data-binary "$(cat "$TMPDIR/$id.head") $id" %[1]s >/dev/null 2>&1 || true
q=1
call() { q=$((q+1)); curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$q,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$TMPDIR/worker-out.json" || exit 23; grep -q '"isError":true' "$TMPDIR/worker-out.json" && { echo "tool error: $1" >&2; cat "$TMPDIR/worker-out.json" >&2; exit 26; }; return 0; }
# the tool return is what triggers the incremental sync observation: the
# committed head becomes observable and the snapshot gets queued
call '{"name":"cv_exec","arguments":{"command":"git rev-parse HEAD"}}'
call '{"name":"cv_done","arguments":{"summary":"slice handed back"}}'
`, noteURL))
	unexpected := fake(t, bin, "unexpected", "echo 'a handed-back slice must never be re-dispatched' >&2\nexit 28\n")
	return p.Models{Lead: lead, Worker: worker, Reviewer: unexpected, MaxWorkers: 2, TimeoutSeconds: 90,
		// workers may only use cv_exec when their command opts into the shell
		ShellFallback: worker}
}

// handbackProgress reads the Server-side progress ref state for the issue
// and parses its metadata; ok is false while no progress commit exists.
func handbackProgress(t *testing.T, pr p.Project, issueID string) (ref, version string, meta p.ProgressCommitMeta, ok bool) {
	t.Helper()
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := gitE(t, pr.Path, "rev-parse", "--verify", ref)
	if err != nil {
		return ref, "", p.ProgressCommitMeta{}, false
	}
	version = strings.TrimSpace(out)
	meta = devProgressMeta(t, pr, version)
	return ref, version, meta, true
}

// handbackWorker returns the saved Worker entry of one member.
func handbackWorker(t *testing.T, meta p.ProgressCommitMeta, member string) p.ProgressWorker {
	t.Helper()
	for _, w := range meta.Workers {
		if w.Member == member {
			return w
		}
	}
	t.Fatalf("progress metadata carries no worker %q: %+v", member, meta.Workers)
	return p.ProgressWorker{}
}

func TestDevProgressTwoHandbacksAutoWaitAcrossRunners(t *testing.T) {
	useDevProgressSandboxStandin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	httpd, uploads := serveCaptureProgress(t, desk, false)
	defer httpd.Close()
	notes := newHandbackNotes(t, project, uploads)
	// The project checks record the HEAD they actually ran on through the
	// same notes endpoint, so the executed checks can be tied to the exact
	// delivered commit instead of only proving file existence.
	project.Checks = [][]string{{"sh", "-ec", "test -f a.txt && test -f b.txt\ncurl -fsS --noproxy '*' -X POST --data-binary \"$(git rev-parse HEAD) checks\" " + notes.srv.URL + "/head >/dev/null"}}
	issue, err := desk.Create(ctx, project.Name, "two handbacks then lead timeout", "implement both slices", "devprogress-handback")
	if err != nil {
		t.Fatal(err)
	}

	// ---- machine A: dispatch, both cv_done handbacks, Server-confirmed
	// progress, then the Lead's Codex process exits with the routing
	// timeout. The Lead never integrates anything. ----
	bin := t.TempDir()
	models := handbackModels(t, bin, notes.srv.URL+"/head", notes.srv.URL, "workspace routing discovery timed out")
	oldRuntime := t.TempDir()
	cfg := node.Config{Server: httpd.URL, Runtime: oldRuntime, Capacity: 1, PollSeconds: 1, Models: models}
	oldCap := &progressTeamCapture{}
	if err := node.Serve(ctx, cfg, "secret", "", true, oldCap.run); err != nil {
		t.Fatalf("the routing timeout must end as an automatic wait, got error: %v", err)
	}
	oldJob := oldCap.last(t)
	uploadsA := uploads()

	// The persisted wait: an automatic retry with a real reason and no
	// human to-do, driven entirely by the Server — no Act call anywhere.
	it, e := desk.Item(ctx, project.Name, issue.ID)
	if e != nil || it.Status != "blocked" {
		t.Fatalf("the routing timeout must read as an automatic wait: %+v %v", it, e)
	}
	for _, want := range []string{"正在自动退避重试", "第 1 次", "无需人工介入"} {
		if !strings.Contains(it.Detail, want) {
			t.Fatalf("the wait line must carry %q: %s", want, it.Detail)
		}
	}
	waitRef, _ := resFindDecision(t, project, func(_ string, d resDecision) bool { return d.Wait != nil })
	d := resReadDecision(t, project, waitRef)
	if d.Wait.Kind != "model" || d.Wait.Count != 1 {
		t.Fatalf("persisted wait kind and count: %+v", d.Wait)
	}
	if !strings.Contains(d.Wait.Reason, "workspace routing discovery timed out") {
		t.Fatalf("persisted wait reason must keep the concrete cause: %+v", d.Wait.Reason)
	}
	next, e := time.Parse(time.RFC3339Nano, d.Wait.Next)
	if e != nil || !next.After(time.Now()) {
		t.Fatalf("persisted next retry must lie in the future: %v %v", d.Wait.Next, e)
	}

	// The durable boundary before the failure: both original heads saved
	// with confirmed handbacks, nothing adopted, no integrated candidate.
	ref, tip, metaA, ok := handbackProgress(t, project, issue.ID)
	if !ok {
		t.Fatal("the Server never saved the confirmed handback progress")
	}
	original := map[string]string{"a": notes.head(t, "a"), "b": notes.head(t, "b")}
	if metaA.Candidate != "" {
		t.Fatalf("the Lead integrated before the failure: candidate %s", metaA.Candidate)
	}
	for member, head := range original {
		w := handbackWorker(t, metaA, member)
		if w.Head != head {
			t.Fatalf("saved head of %s = %s, want the original %s", member, w.Head, head)
		}
		if !w.HandedBack {
			t.Fatalf("worker %s must be recorded as handed back: %+v", member, w)
		}
		if w.AdoptedBy != "" {
			t.Fatalf("worker %s must not be adopted before the failure: %+v", member, w)
		}
	}
	assertFormalUntouched(t, project, oldJob.Branch, "")
	for _, rec := range uploadsA {
		if rec.status != http.StatusOK {
			t.Fatalf("progress upload answered %d: %+v", rec.status, rec.upload.Progress)
		}
	}

	// ---- the Server advances its own wait: only the persisted retry time
	// moves into the past, byte-identical otherwise — no manual resume, no
	// re-dispatch, and the recovery claims through the ordinary endpoint. ----
	resShiftWaitNext(t, project, waitRef)
	d = resReadDecision(t, project, waitRef)
	if d.Wait == nil || d.Wait.Count != 1 || !strings.Contains(d.Wait.Reason, "workspace routing discovery timed out") {
		t.Fatalf("the shift must preserve every other persisted field: %+v", d.Wait)
	}
	desk, _ = open(t, project, archive)
	httpdB, uploadsB := serveCaptureProgress(t, desk, false)
	defer httpdB.Close()
	if err := os.RemoveAll(oldRuntime); err != nil {
		t.Fatal(err)
	}

	// ---- machine B: an isolated Runner resumes through the normal claim.
	// Its Worker model must never run: both slices are handed back and only
	// wait to be integrated. ----
	binB := t.TempDir()
	leadB := fake(t, binB, "lead", fmt.Sprintf(`cat > "$TMPDIR/lead-in-$$"
n=1
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$n,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP" > "$TMPDIR/out.json" || exit 23; n=$((n+1)); grep -q '"isError":true' "$TMPDIR/out.json" && { echo "tool error: $1" >&2; cat "$TMPDIR/out.json" >&2; exit 26; }; return 0; }
if [ ! -f "$TMPDIR/inspected" ]; then
  touch "$TMPDIR/inspected"
  call '{"name":"cv_team","arguments":{"member":"a"}}'
  cp "$TMPDIR/out.json" "$TMPDIR/out.a"
  grep -qF '(recovered Worker, ready to integrate)' "$TMPDIR/out.a" || exit 25
  grep -qF 'head: %[1]s' "$TMPDIR/out.a" || exit 25
  call '{"name":"cv_team","arguments":{"member":"b"}}'
  cp "$TMPDIR/out.json" "$TMPDIR/out.b"
  grep -qF '(recovered Worker, ready to integrate)' "$TMPDIR/out.b" || exit 25
  grep -qF 'head: %[2]s' "$TMPDIR/out.b" || exit 25
  echo 'I finished this turn.'
  exit 0
fi
if [ ! -f "$TMPDIR/integrated" ]; then
  touch "$TMPDIR/integrated"
  call '{"name":"cv_integrate","arguments":{}}'
  echo 'I finished this turn.'
  exit 0
fi
call '{"name":"cv_review","arguments":{"summary":"review both handed-back slices"}}'
echo 'I finished this turn.'
`, original["a"], original["b"]))
	reviewerB := fake(t, binB, "reviewer", fmt.Sprintf(`cat >/dev/null
test -f a.txt && test -f b.txt || exit 22
grep -qx from-A a.txt && grep -qx more a.txt && grep -qx from-B b.txt || exit 22
# The approving reviewer records its own HEAD, so the test can bind the
# approval to the exact commit that is later merged — no unread scratch
# files.
curl -fsS --noproxy '*' -X POST --data-binary "$(git rev-parse HEAD) reviewer" %s/head >/dev/null || exit 24
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"both slices verified"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`, notes.srv.URL))
	modelsB := p.Models{Lead: leadB, Worker: fake(t, binB, "worker", "echo 'no slice may be re-dispatched on recovery' >&2\nexit 28\n"), Reviewer: reviewerB, TimeoutSeconds: 90}
	newCap := &reviewJobCapture{}
	cfg.Server, cfg.Runtime, cfg.Models = httpdB.URL, t.TempDir(), modelsB
	if err := node.Serve(ctx, cfg, "secret", "", true, newCap.run); err != nil {
		t.Fatalf("machine B recovery run must review and deliver: %v", err)
	}
	job := newCap.last(t)
	if job.Claim == oldJob.Claim || job.Base != oldJob.Base || job.Digest != oldJob.Digest {
		t.Fatalf("resumed claim = Claim %q Base %s Digest %s, want a new claim at Base=%s Digest=%s", job.Claim, job.Base, job.Digest, oldJob.Base, oldJob.Digest)
	}
	assertJobProgress(t, job, ref, tip, metaA)

	// ---- formal delivery facts on the real Server ----
	delivered := reviewHistory(t, httpdB.URL, project.Name, issue.ID)
	if len(delivered) != 1 || delivered[0].Decision != "approve" {
		t.Fatalf("exactly one approving review expected: %+v", delivered)
	}
	deliveryHead := delivered[0].Head
	if delivered[0].Base != job.Base || delivered[0].Digest != job.Digest {
		t.Fatalf("the review judged the wrong base or digest: %+v (claim base %s digest %s)", delivered[0], job.Base, job.Digest)
	}
	deskCold, h := open(t, project, archive)
	i, e := h.Get(ctx, issue.ID)
	if e != nil || !i.Closed {
		t.Fatalf("issue after cold reload: %+v %v", i, e)
	}
	ps, e := deskCold.Items(ctx, project.Name)
	if e != nil || len(ps) != 1 || !ps[0].PR.Merged || ps[0].PR.Head != git(t, project.Path, "rev-parse", "main") {
		t.Fatalf("formal delivery facts: %+v %v", ps, e)
	}
	// The review record, the PR, the formal main branch, the reviewer's own
	// HEAD and the HEAD the project checks executed on all name the same
	// delivered commit.
	if deliveryHead != ps[0].PR.Head {
		t.Fatalf("review record head %s differs from the merged PR head %s", deliveryHead, ps[0].PR.Head)
	}
	for _, who := range []string{"reviewer", "checks"} {
		if got := notes.head(t, who); got != deliveryHead {
			t.Fatalf("%s ran on %s, want the delivered head %s", who, got, deliveryHead)
		}
	}
	for _, ancestor := range []string{oldJob.Base, original["a"], original["b"]} {
		if _, err := gitE(t, project.Path, "merge-base", "--is-ancestor", ancestor, deliveryHead); err != nil {
			t.Fatalf("%s is not an ancestor of the delivered head %s: %v", ancestor, deliveryHead, err)
		}
	}
	if got := git(t, project.Path, "show", "main:a.txt"); got != "from-A\nmore" {
		t.Fatalf("delivered a.txt = %q", got)
	}
	if got := git(t, project.Path, "show", "main:b.txt"); got != "from-B" {
		t.Fatalf("delivered b.txt = %q", got)
	}
	for path, wantCount := range map[string]int{"a.txt": 2, "b.txt": 1} {
		out, err := gitE(t, project.Path, "rev-list", "--count", oldJob.Base+".."+deliveryHead, "--", path)
		if err != nil || strings.TrimSpace(out) != strconv.Itoa(wantCount) {
			t.Fatalf("%s was committed %q times on the delivery (want exactly %d): %v", path, strings.TrimSpace(out), wantCount, err)
		}
	}

	// ---- adoption facts: each slice adopted exactly once, first
	// integration on machine B, no re-dispatch and no new delegation. ----
	metasOf := func(records []progressUploadRecord) []p.ProgressCommitMeta {
		out := make([]p.ProgressCommitMeta, 0, len(records))
		for _, rec := range records {
			out = append(out, devProgressMeta(t, project, rec.upload.Progress.Version))
		}
		return out
	}
	historyA, historyB := uploadsA, uploadsB()
	progressHistory := append(metasOf(historyA), metasOf(historyB)...)
	for i, meta := range progressHistory[:len(uploadsA)] {
		if meta.Candidate != "" {
			t.Fatalf("machine A upload %d already recorded a candidate %s (workers %+v)", i, meta.Candidate, meta.Workers)
		}
	}
	adopted := map[string]int{}
	var session string
	for i, meta := range progressHistory {
		if i == 0 {
			if len(meta.Workers) == 0 {
				t.Fatal("the first progress commit carries no worker entries")
			}
			session = meta.Workers[0].Session
		}
		for _, w := range meta.Workers {
			if w.Session != session || (w.Member != "a" && w.Member != "b") || w.Delegation != 1 {
				t.Fatalf("unexpected worker entry %+v in progress commit %d (session %s)", w, i, session)
			}
			if w.AdoptedBy != "" {
				adopted[w.Member]++
				if w.AdoptedBy != deliveryHead {
					t.Fatalf("adoption of %s bound to %s, want the delivered candidate %s", w.Member, w.AdoptedBy, deliveryHead)
				}
			}
		}
	}
	for member := range original {
		if adopted[member] != 1 {
			t.Fatalf("worker %s was adopted %d times across the recovery (want exactly once): %v", member, adopted[member], adopted)
		}
	}
	// Formal acceptance with no pending work cleans the progress up.
	devProgressAbsent(t, project, issue.ID)
}

func TestDevProgressLeadPermissionDenialFailsInsteadOfWait(t *testing.T) {
	useDevProgressSandboxStandin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, project, archive)
	issue, err := desk.Create(ctx, project.Name, "lead permission denial", "implement both slices", "devprogress-denial")
	if err != nil {
		t.Fatal(err)
	}
	httpd, uploads := serveCaptureProgress(t, desk, false)
	defer httpd.Close()

	bin := t.TempDir()
	notes := newHandbackNotes(t, project, uploads)
	models := handbackModels(t, bin, notes.srv.URL+"/head", notes.srv.URL, "permission denied")
	oldRuntime := t.TempDir()
	cfg := node.Config{Server: httpd.URL, Runtime: oldRuntime, Capacity: 1, PollSeconds: 1, Models: models}
	oldCap := &progressTeamCapture{}
	runErr := node.Serve(ctx, cfg, "secret", "", true, oldCap.run)
	if runErr == nil {
		t.Fatal("a real permission denial must fail the run, not end as an automatic wait")
	}
	if !strings.Contains(runErr.Error(), "permission denied") {
		t.Fatalf("the failure must keep the real refusal: %v", runErr)
	}

	// No automatic wait anywhere: the refusal is deterministic and must
	// never arm a retry, even with the same nonfatal skill warning in front
	// of it.
	it, e := desk.Item(ctx, project.Name, issue.ID)
	if e != nil {
		t.Fatal(e)
	}
	if it.Status == "blocked" || strings.Contains(it.Detail, "无需人工介入") {
		t.Fatalf("a permission refusal must never become an automatic wait: %+v %+v", it.Status, it.Detail)
	}
	for _, r := range resDecisionRefs(t, project) {
		if dd := resReadDecision(t, project, r); dd.Wait != nil {
			t.Fatalf("a permission refusal armed a persisted wait: %+v", dd.Wait)
		}
	}
	// The confirmed handback progress is still the truth: nothing is
	// falsely claimed as recovered, nothing was integrated, nothing
	// delivered.
	_, _, meta, ok := handbackProgress(t, project, issue.ID)
	if !ok || meta.Candidate != "" {
		t.Fatalf("handback progress after the refusal: ok=%v meta=%+v", ok, meta)
	}
	for _, member := range []string{"a", "b"} {
		if w := handbackWorker(t, meta, member); !w.HandedBack || w.AdoptedBy != "" {
			t.Fatalf("worker %s entry after the refusal: %+v", member, w)
		}
	}
	assertFormalUntouched(t, project, oldCap.last(t).Branch, "")
	history := reviewHistory(t, httpd.URL, project.Name, issue.ID)
	if len(history) != 0 {
		t.Fatalf("a refused run must leave no review record: %+v", history)
	}
	if got := uploads(); len(got) == 0 {
		t.Fatal("the handback uploads are missing")
	}
}
