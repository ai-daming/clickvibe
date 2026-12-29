package integration

// Issue #1025 acceptance, default configuration, end to end over a real
// Local Server, real Smart-HTTP Git transport and the real no-model queue
// re-verification (team.Dispatch): a managed Go toolchain whose sibling
// gofmt is deterministically absent at the synthesized commit keeps the
// queue head, the sequence and the failure/drift counts while a proved,
// typed EnvMissing wait receipt travels to the Server; the same Runner
// (same RunnerID) is not re-dispatched the same incompatible job; once the
// actual condition is repaired on that same runner, the full formal checks
// re-run through a real team.Dispatch on the exact newly synthesized commit
// and the carried approval completes the delivery with the parents,
// outcomes and observed commits pinned exactly.
//
// Fixture disclosure (the only replaced pieces):
//   - a controlled PATH directory placed first holds a fake `go` that
//     answers the shared probe with a fixed compatible version line and
//     otherwise passes every argument through to the real installed go
//     binary of the running toolchain. gofmt is absent there at first, so
//     the real preparation produces the typed host-entry MissingError; the
//     repair installs the real gofmt of the same toolchain into that
//     directory. Nothing else is stubbed: no model CLI exists (the runner
//     models point at nonexistent binaries), the checks are the project's
//     configured formal checks, and every job runs through the real
//     dispatch entry.
//
// Every layer is real and integrated: the Runner-side EnvMissing
// receipt and claim-poll observation (ClaimPoll.EnvObservation), the
// Server-side settlement (queue-head retention, suppression and
// repair-observation), and the formal checks' start-failed record,
// which reads `check 0 (gofmt -l .) at <sha> in <label> failed: ...` —
// matchers below never expect adjacency between the check name and the
// outcome.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

const env1025ResultPath = execAPI + "result"

// envDecision mirrors the decision-record fields this acceptance asserts:
// the queue position (seq, hold, lane slot), the consecutive failure and
// drift counters, and the delivery with its approval credentials and queue
// derivation.
type envDecision struct {
	Hold      string `json:"hold"`
	Detail    string `json:"detail"`
	Seq       int64  `json:"seq"`
	Drifts    int    `json:"drifts"`
	DriftBase string `json:"drift_base"`
	CIFixes   int    `json:"ci_fixes"`
	Lane      *struct {
		Stage string `json:"stage"`
		Claim string `json:"claim,omitempty"`
		Head  string `json:"head,omitempty"`
		Base  string `json:"base,omitempty"`
	} `json:"lane,omitempty"`
	Delivery *struct {
		Review     p.Review
		PR         p.PR
		Authorized bool
		Approval   *struct {
			Head      string
			Base      string
			Source    string `json:",omitempty"`
			Actor     string `json:",omitempty"`
			RequestID string `json:",omitempty"`
		} `json:",omitempty"`
		Queue *struct {
			Origin       string
			OriginBase   string
			Synth        string
			ApprovalHead string `json:",omitempty"`
			ApprovalBase string `json:",omitempty"`
		} `json:",omitempty"`
	} `json:",omitempty"`
}

// envDecisionRead reads the decision record bound to the given origin
// candidate: either its queue derivation or its parked lane slot.
func envDecisionRead(t *testing.T, pr p.Project, origin string) (envDecision, bool) {
	t.Helper()
	refs, e := gitE(t, pr.Path, "for-each-ref", "--format=%(objectname)", "refs/clickvibe/decisions/")
	if e != nil {
		t.Fatal(e)
	}
	for _, ref := range strings.Split(refs, "\n") {
		if strings.TrimSpace(ref) == "" {
			continue
		}
		blob, e := gitE(t, pr.Path, "cat-file", "blob", strings.TrimSpace(ref))
		if e != nil {
			t.Fatal(e)
		}
		var d envDecision
		if json.Unmarshal([]byte(blob), &d) != nil {
			continue
		}
		hit := d.Lane != nil && d.Lane.Head == origin
		if d.Delivery != nil && d.Delivery.Queue != nil && d.Delivery.Queue.Origin == origin {
			hit = true
		}
		if hit {
			return d, true
		}
	}
	return envDecision{}, false
}

// envReceipt is one observed formal-check log line for the issue.
func envCheckLines(t *testing.T, f *remoteFixture, issue string) []string {
	t.Helper()
	es, e := f.desk.LogsQuery(f.ctx, p.LogQuery{Project: f.project.Name, Issue: issue, Kind: "check"})
	if e != nil {
		t.Fatal(e)
	}
	out := make([]string, 0, len(es))
	for _, ev := range es {
		out = append(out, ev.Text)
	}
	return out
}

// envShim is the controlled tool directory: first on PATH during the queue
// jobs, it holds a pass-through `go` probe shim and, after the repair, the
// real gofmt of the running toolchain.
type envShim struct {
	dir string
}

func newEnvShim(t *testing.T) *envShim {
	t.Helper()
	dir := t.TempDir()
	realGo := filepath.Join(runtime.GOROOT(), "bin", "go")
	shim := "#!/bin/sh\n" +
		"if [ \"$1\" = version ]; then\n" +
		"  echo \"go version go1.27.5 " + runtime.GOOS + "/" + runtime.GOARCH + "\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exec " + realGo + " \"$@\"\n"
	if e := os.WriteFile(filepath.Join(dir, "go"), []byte(shim), 0o755); e != nil {
		t.Fatal(e)
	}
	return &envShim{dir: dir}
}

func (s *envShim) repairGofmt(t *testing.T) {
	t.Helper()
	real := filepath.Join(runtime.GOROOT(), "bin", "gofmt")
	data, e := os.ReadFile(real)
	if e != nil {
		t.Fatalf("the running toolchain ships no gofmt to install: %v", e)
	}
	if e := os.WriteFile(filepath.Join(s.dir, "gofmt"), data, 0o755); e != nil {
		t.Fatal(e)
	}
}

// envPoll is one observed authenticated claim poll: the lease's
// authenticated Runner ID and the raw optional poll body.
type envPoll struct {
	runner string
	body   string
}

// envToolVersion returns the probed version of one managed family in an
// observation (empty when the family is absent or unproved).
func envToolVersion(o *p.EnvObservation, tool string) string {
	for _, f := range o.Tools {
		if f.Tool == tool {
			return f.Version
		}
	}
	return ""
}

// envToolSibling returns one family's sibling digest token in an
// observation (empty when the family is absent or no sibling set was
// proved).
func envToolSibling(o *p.EnvObservation, tool string) string {
	for _, f := range o.Tools {
		if f.Tool == tool {
			return f.Sibling
		}
	}
	return ""
}

// envPollObservations decodes the claim-poll bodies of one Runner ID from
// a snapshot of the observed polls.
func envPollObservations(t *testing.T, snapshot []envPoll, runner string) []*p.EnvObservation {
	t.Helper()
	var out []*p.EnvObservation
	for _, pl := range snapshot {
		if pl.runner != runner {
			continue
		}
		var cp p.ClaimPoll
		if json.Unmarshal([]byte(pl.body), &cp) != nil || cp.EnvObservation == nil {
			continue
		}
		if !cp.EnvObservation.Valid() {
			t.Fatalf("the runner sent a malformed environment observation: %+v", cp.EnvObservation)
		}
		out = append(out, cp.EnvObservation)
	}
	return out
}

// receiptRecorder captures the Server's acceptance of one result receipt.
type receiptRecorder struct {
	http.ResponseWriter
	code int
}

func (r *receiptRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

// TestRemoteQueueEnvMissingRetainsHeadThenRecovers runs the whole #1025
// scenario on the default configuration.
func TestRemoteQueueEnvMissingRetainsHeadThenRecovers(t *testing.T) {
	pr := queueRepo(t, [][]string{{"gofmt", "-l", "."}, {"sh", "-c", "test -f docs.txt"}}, false)
	pr.ProtectedPaths = []string{"docs.txt", "first.txt"}

	// Observed transport facts: every result receipt (code + body), every
	// bundle upload, and every queue dispatch the third Runner receives.
	var mu sync.Mutex
	var receipts []struct {
		code int
		body string
	}
	var bundles []string
	var polls []envPoll
	var fetched atomic.Bool
	f := newRemoteFixture(t, pr, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == execAPI + p.ExecGitPath + "git-upload-pack":
				fetched.Store(true)
			case r.URL.Path == execAPI + p.ExecBundlePath:
				data, err := io.ReadAll(r.Body)
				if err != nil {
					w.WriteHeader(400)
					return
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(strings.NewReader(string(data)))
				mu.Lock()
				bundles = append(bundles, string(data))
				mu.Unlock()
			case strings.HasPrefix(r.URL.Path, execAPI+"claim"):
				// The authenticated claim poll and its optional environment
				// observation, exactly as the wire carried it.
				data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
				if err != nil {
					w.WriteHeader(400)
					return
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(strings.NewReader(string(data)))
				mu.Lock()
				polls = append(polls, envPoll{
					runner: r.Header.Get("X-ClickVibe-Runner-ID"),
					body:   string(data),
				})
				mu.Unlock()
			case r.URL.Path == env1025ResultPath:
				data, err := io.ReadAll(r.Body)
				if err != nil {
					w.WriteHeader(400)
					return
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(strings.NewReader(string(data)))
				rec := &receiptRecorder{ResponseWriter: w, code: http.StatusOK}
				next.ServeHTTP(rec, r)
				mu.Lock()
				receipts = append(receipts, struct {
					code int
					body string
				}{rec.code, string(data)})
				mu.Unlock()
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	a, b := f.runner("mac"), f.runner("ubuntu")
	first := f.issue("env queue head", "add the first file")
	headWake, tailWake := make(chan struct{}), make(chan struct{})
	head, headDone := startRemoteCandidate(f, a, "first.txt", "first", func(ctx context.Context, _ p.Sink) error {
		return waitRemoteResume(ctx, headWake)
	})
	second := f.issue("env queue follower", "add the second file")
	tail, tailDone := startRemoteCandidate(f, b, "docs.txt", "second", func(ctx context.Context, _ p.Sink) error {
		return waitRemoteResume(ctx, tailWake)
	})
	close(headWake)
	if err := f.finished(headDone); err != nil {
		t.Fatal(err)
	}
	close(tailWake)
	if err := f.finished(tailDone); err != nil {
		t.Fatal(err)
	}
	// The protected head merges; the follower's authenticated approval of
	// its own unchanged baseline parks it as the queue head carrying the
	// approval trace.
	if e := f.desk.Act(f.ctx, p.Action{Action: "approve", Project: f.project.Name, Issue: first.ID, Head: head.result.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "human-env-head"}); e != nil {
		t.Fatal(e)
	}
	f.merged(head, first)
	if e := f.desk.Act(f.ctx, p.Action{Action: "approve", Project: f.project.Name, Issue: second.ID, Head: tail.result.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "human-env"}); e != nil {
		t.Fatal(e)
	}
	it, e := f.desk.Item(f.ctx, f.project.Name, second.ID)
	if e != nil || it.Status != "queue" || it.PR.Head != tail.result.Head {
		t.Fatalf("the approved follower must park as the queue head: %+v %v", it, e)
	}
	tip := git(t, f.project.Path, "rev-parse", "main")
	before, ok := envDecisionRead(t, f.project, tail.result.Head)
	if !ok || before.Lane == nil || before.Drifts != 0 || before.Seq <= 0 {
		t.Fatalf("the parked queue head must hold its sequence with no failures: %+v", before)
	}
	es, e := f.desk.LogsQuery(f.ctx, p.LogQuery{Project: f.project.Name, Issue: second.ID, Kind: "approve"})
	if e != nil || len(es) != 1 || es[0].Candidate != tail.result.Head {
		t.Fatalf("exactly the follower's own approval must exist before the verify: %+v %v", es, e)
	}

	// Third Runner: empty cache, no model CLI, isolated staged queueverify
	// job, real team.Dispatch. The controlled shim directory leads the PATH
	// for the duration of each complete node.Serve call — the claim poll
	// derives the environment observation before any dispatch — and is
	// restored afterwards. No t.Parallel: the process PATH is replaced.
	shim := newEnvShim(t)
	c := f.runner("third")
	c.Server = f.url
	c.GoBuildCache = filepath.Join(t.TempDir(), "go-cache")
	var dispatches atomic.Int32
	dispatch := func(ctx context.Context, j p.Job, models p.Models, dir string, sink p.Sink, opts ...team.RunOption) (p.Result, error) {
		dispatches.Add(1)
		if j.Queue == nil || j.Issue.ID != second.ID || j.Project.Path != "" || j.LocalRepo != filepath.Join(dir, "repo.git") {
			return p.Result{}, errors.New("the runner did not receive an isolated queue verify job for the parked head")
		}
		if j.Base != tip || j.Head != tail.result.Head || j.Queue.CandidateBase != tail.job.Base || j.Queue.Review.Head != tail.result.Head {
			return p.Result{}, errors.New("the queue verify lease is not bound to the parked candidate and baseline")
		}
		return team.Dispatch(ctx, j, models, dir, sink, opts...)
	}
	serve := func(serveCtx context.Context) error {
		oldPath := os.Getenv("PATH")
		os.Setenv("PATH", shim.dir+string(os.PathListSeparator)+oldPath)
		defer os.Setenv("PATH", oldPath)
		return node.Serve(serveCtx, c, "secret", "", true, dispatch)
	}

	// Phase A — the managed Go toolchain lacks gofmt beside the probed go at
	// the synthesized commit: a proved, typed pre-start gap.
	mu.Lock()
	pollsBeforeA := len(polls)
	mu.Unlock()
	if err := serve(f.ctx); err != nil {
		t.Fatalf("the queue verify must settle the proved environment gap, not fail: %v", err)
	}
	if dispatches.Load() != 1 {
		t.Fatalf("exactly one queue verify dispatch expected, got %d", dispatches.Load())
	}
	if !fetched.Load() {
		t.Fatal("the idle runner did not fetch Git objects over Smart HTTP")
	}

	// The wait receipt: a JSON result with no ready head and no success
	// stub, carrying the full typed EnvMissing evidence.
	mu.Lock()
	wantReceipts := len(receipts)
	var waitBody string
	for _, rc := range receipts {
		var res p.Result
		if json.Unmarshal([]byte(rc.body), &res) == nil && res.Status == "wait" && res.EnvMissing != nil {
			if rc.code != http.StatusOK {
				t.Fatalf("the Server must accept the wait receipt: HTTP %d, body %.400s", rc.code, rc.body)
			}
			waitBody = rc.body
		}
	}
	receiptSnapshot := receipts
	mu.Unlock()
	if wantReceipts == 0 || waitBody == "" {
		t.Fatalf("no wait receipt with EnvMissing observed: %+v", receiptSnapshot)
	}
	var waitRes p.Result
	if json.Unmarshal([]byte(waitBody), &waitRes) != nil {
		t.Fatal("wait receipt is not valid JSON")
	}
	m := waitRes.EnvMissing
	if !m.Valid() || waitRes.Head != "" {
		t.Fatalf("a proved gap must ride a valid wait receipt with no ready head: %+v", waitRes)
	}
	if m.Base != tip || m.Head != tail.result.Head || m.CandidateBase != tail.job.Base {
		t.Fatalf("the receipt is not bound to the lease's candidate and baseline: %+v", m)
	}
	if m.CheckIndex != 0 || m.ArgvDigest != p.EnvMissingArgvDigest([]string{"gofmt", "-l", "."}) {
		t.Fatalf("the receipt does not name the exact configured check: %+v", m)
	}
	if m.Tool != "go" || m.Stage != p.EnvStageHostEntry || m.Cause == "" || strings.ContainsAny(m.Cause, "\n\r") || !strings.Contains(m.Cause, "gofmt") {
		t.Fatalf("the typed gap facts are lost on the wire: %+v", m)
	}
	if m.Synth == "" || m.Synth == tail.result.Head || m.Synth == tip || !p.GitOID(m.Synth) || !p.GitOID(m.SynthTree) {
		t.Fatalf("the receipt must name this run's own synthesized commit and tree: %+v", m)
	}
	if m.Platform.GOOS != runtime.GOOS || m.Platform.GOARCH != runtime.GOARCH {
		t.Fatalf("the receipt must carry the runner's own platform: %+v", m)
	}
	if waitRes.Review.Head != tail.result.Head || waitRes.Review.Base != tail.job.Base {
		t.Fatalf("the echoed review must stay the recorded original: %+v", waitRes.Review)
	}

	// The claim polls the third Runner actually sent carry its environment
	// observation: the go family's probed version is the shim's, the gofmt
	// side entry is still missing, and the Runner ID is the lease identity.
	mu.Lock()
	pollsA := append([]envPoll(nil), polls[pollsBeforeA:]...)
	mu.Unlock()
	runnerIDs := map[string]bool{}
	for _, pl := range pollsA {
		if pl.runner != "" {
			runnerIDs[pl.runner] = true
		}
	}
	if len(runnerIDs) != 1 {
		t.Fatalf("the phase-A polls must come from one stable Runner identity: %v", runnerIDs)
	}
	runnerID := ""
	for id := range runnerIDs {
		runnerID = id
	}
	obsA := envPollObservations(t, pollsA, runnerID)
	if len(obsA) == 0 {
		t.Fatalf("the polling runner sent no environment observation: %+v", pollsA)
	}
	lastA := obsA[len(obsA)-1]
	if lastA.Platform.GOOS != runtime.GOOS || lastA.Platform.GOARCH != runtime.GOARCH {
		t.Fatalf("the observation must carry the runner's own platform: %+v", lastA)
	}
	if envToolVersion(lastA, "go") == "" || envToolVersion(lastA, "gofmt") != "" {
		t.Fatalf("the phase-A observation must prove go without gofmt: %+v", lastA)
	}

	// Nothing was delivered from the verification stage: no delivery bundle
	// naming the candidate as a prerequisite was uploaded, no merge happened,
	// the reviewed candidate untouched on its branch. (The journal's own
	// evidence archives also travel over the bundle route; only a bundle
	// carrying the queue's synthesis would be a delivery.)
	mu.Lock()
	for _, b := range bundles {
		if strings.Contains(b, "\n-"+tail.result.Head+" ") || strings.Contains(b, "\n-"+tip+" ") {
			mu.Unlock()
			t.Fatal("a wait result must not carry a delivery bundle naming the synthesis prerequisites")
		}
	}
	mu.Unlock()
	if got := git(t, f.project.Path, "rev-parse", "refs/heads/"+tail.job.Branch); got != tail.result.Head {
		t.Fatalf("the reviewed candidate must stay parked on its branch: %s", got)
	}
	if got := git(t, f.project.Path, "rev-parse", "main"); got != tip {
		t.Fatalf("the target must not move past a proved environment gap: %s", got)
	}

	// Settlement: the queue head and sequence are preserved, the counters do
	// not record a code failure, and the lease is released.
	it, e = f.desk.Item(f.ctx, f.project.Name, second.ID)
	if e != nil || it.Status != "queue" {
		t.Fatalf("the proved environment gap must keep the queue head waiting: %+v %v", it, e)
	}
	after, ok := envDecisionRead(t, f.project, tail.result.Head)
	if !ok {
		t.Fatal("the parked head's decision record vanished")
	}
	if after.Seq != before.Seq || after.Drifts != before.Drifts || after.DriftBase != before.DriftBase || after.CIFixes != before.CIFixes || after.Hold != "queue" {
		t.Fatalf("an environment gap is not a code failure and keeps the parked queue hold: %+v -> %+v", before, after)
	}
	if after.Lane == nil || after.Lane.Claim != "" {
		t.Fatalf("the gap must release the verify lease without touching the position: %+v", after.Lane)
	}
	// The failed check's record names the gap and the exact observed commit.
	lines := envCheckLines(t, f, second.ID)
	var failedLine string
	for _, l := range lines {
		// The production record is `check 0 (gofmt -l .) at <sha> in <label>
		// failed: <typed cause>` — the location sits between the check name
		// and the outcome, so the matcher never expects adjacency.
		if strings.Contains(l, "check 0 (gofmt -l .)") && strings.Contains(l, " failed:") {
			failedLine = l
		}
		if strings.Contains(l, "check 1") {
			t.Fatalf("check 1 must not run past the start-failed check 0: %q", l)
		}
	}
	if failedLine == "" || !strings.Contains(failedLine, "host-entry") ||
		!strings.Contains(failedLine, " at "+m.Synth+" in ") ||
		!strings.Contains(failedLine, "failed: ") {
		t.Fatalf("the start-failed record must name the exact check, its observed synthesized commit, the typed host-entry stage and the failure outcome: %q", failedLine)
	}

	// Suppression: the same RunnerID polling again must not be re-dispatched
	// the same incompatible job while the proved gap stands. A fresh Serve
	// gives a fresh observation window on the same authenticated identity.
	suppressCtx, stopSuppress := context.WithTimeout(f.ctx, 6*time.Second)
	_ = serve(suppressCtx)
	stopSuppress()
	if dispatches.Load() != 1 {
		t.Fatalf("the unchanged incompatible runner was re-dispatched the queue job: %d dispatches", dispatches.Load())
	}

	// Phase B — repair the actual condition on the same runner: the real
	// gofmt of the same toolchain appears beside the same go.
	shim.repairGofmt(t)
	mu.Lock()
	pollsBeforeB := len(polls)
	mu.Unlock()
	if err := serve(f.ctx); err != nil {
		t.Fatalf("the repaired runner must finish the full formal re-verification: %v", err)
	}
	if dispatches.Load() != 2 {
		t.Fatalf("exactly one recovery dispatch expected, got %d total", dispatches.Load())
	}
	mu.Lock()
	if len(bundles) == 0 {
		mu.Unlock()
		t.Fatal("the recovery run did not deliver the synthesized objects")
	}
	pollsB := append([]envPoll(nil), polls[pollsBeforeB:]...)
	mu.Unlock()
	// The repaired runner's fresh polls observe the same go version under
	// the same stable Runner identity, now with the gofmt side entry proved.
	obsB := envPollObservations(t, pollsB, runnerID)
	if len(obsB) == 0 {
		t.Fatalf("the repaired runner sent no fresh environment observation: %+v", pollsB)
	}
	lastB := obsB[len(obsB)-1]
	if lastB.Platform.GOOS != runtime.GOOS || lastB.Platform.GOARCH != runtime.GOARCH {
		t.Fatalf("the recovery observation must carry the runner's own platform: %+v", lastB)
	}
	if envToolVersion(lastB, "go") != envToolVersion(lastA, "go") {
		t.Fatalf("the repaired runner must keep the same probed go version: %+v -> %+v", lastA, lastB)
	}
	// The wire never carries raw sibling names: the gofmt proof is the go
	// family's sibling digest token changing now that gofmt stands beside
	// the unchanged probed go (env_observe.go siblingToken).
	if envToolSibling(lastB, "go") == "" || envToolSibling(lastB, "go") == envToolSibling(lastA, "go") {
		t.Fatalf("the repaired environment observation must prove the changed go sibling set: %+v -> %+v", lastA, lastB)
	}

	// The recovered synthesis merged with the carried approval, on the exact
	// parents: the queue head and the follower's reviewed candidate.
	if got := git(t, f.project.Path, "log", "-1", "--format=%P", "main"); got != head.result.Head+" "+tail.result.Head {
		t.Fatalf("recovery synthesis parents: %s", got)
	}
	if got := git(t, f.project.Path, "show", "main:docs.txt"); got != "second" {
		t.Fatalf("the recovered synthesis did not merge: %q", got)
	}
	if got := git(t, f.project.Path, "show", "main:first.txt"); got != "first" {
		t.Fatalf("the queue head's delivered content must survive: %q", got)
	}
	if !hHas(t, f.host, second.ID) {
		t.Fatal("the recovered queue candidate did not close")
	}
	synth := git(t, f.project.Path, "rev-parse", "main")
	if got := git(t, f.project.Path, "rev-parse", "refs/heads/"+tail.job.Branch); got != synth {
		t.Fatalf("the synthesized commit must stand on the task branch: %s", got)
	}
	final, ok := envDecisionRead(t, f.project, tail.result.Head)
	if !ok || final.Delivery == nil || !final.Delivery.Authorized {
		t.Fatalf("the recovered delivery must be authorized: %+v", final)
	}
	if final.Delivery.PR.Head != synth || final.Delivery.Queue == nil ||
		final.Delivery.Queue.Origin != tail.result.Head || final.Delivery.Queue.Synth != synth ||
		final.Delivery.Queue.ApprovalHead != tail.result.Head {
		t.Fatalf("the derivation must name the origin, the new synthesis and the approval: %+v", final.Delivery.Queue)
	}
	if ap := final.Delivery.Approval; ap == nil || ap.Head != tail.result.Head || ap.RequestID != "human-env" ||
		ap.Source != "web" || ap.Actor != "web:basic:alice" {
		t.Fatalf("the approval head and credentials must be the original human decision: %+v", final.Delivery.Approval)
	}
	if final.Delivery.Review.Head != tail.result.Head || final.Delivery.Review.Base != tail.job.Base {
		t.Fatalf("the recorded review keeps its original binding: %+v", final.Delivery.Review)
	}
	// Still exactly the one human approval — the recovery never minted one.
	es, e = f.desk.LogsQuery(f.ctx, p.LogQuery{Project: f.project.Name, Issue: second.ID, Kind: "approve"})
	if e != nil || len(es) != 1 || es[0].Candidate != tail.result.Head {
		t.Fatalf("the recovery must not add a human approval: %+v %v", es, e)
	}
	// Every configured check re-ran on the exact recovered synthesis.
	lines = envCheckLines(t, f, second.ID)
	passed := map[string]bool{}
	for _, l := range lines {
		for _, want := range []string{"check 0 (gofmt -l .)", "check 1 (sh -c test -f docs.txt)"} {
			if strings.Contains(l, want) && strings.Contains(l, " passed at "+synth+" ") {
				passed[want] = true
			}
		}
	}
	if len(passed) != 2 {
		t.Fatalf("both formal checks must pass on the exact synthesized commit: %q", lines)
	}
}
