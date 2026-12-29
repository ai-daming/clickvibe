package server

// Issue #1022 HTTP matrix acceptance: the Linux x64 hard-condition
// exclusion is driven through the real Server HTTP claim entries with the
// default configuration — authorized Linux, unauthorized, an older Runner
// missing the declaration, and many platform declarations on ordinary,
// queue and concurrent requests. Blocked entry, condition and cause stay
// readable as page data on the original issue and clear once a changed
// request re-judges. The declared test platforms simulate machines at the
// protocol level; nothing here executes on real macOS hardware.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// matrixSetup builds two projects over real Git repositories: demo carries
// a proved os=linux hard condition in its baseline, plain carries none —
// a blocked machine must still be able to take plain's ordinary work. The
// returned handler is the real Server HTTP entry.
func matrixSetup(t *testing.T) (*Server, *fixture, *fixture, p.Project, p.Project, http.Handler) {
	t.Helper()
	prDemo := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main",
		Checks: [][]string{{"npm", "ci"}}}
	prPlain := p.Project{Name: "plain", Kind: "local", Path: testRepo(t), Base: "main",
		Checks: [][]string{{"npm", "ci"}}}
	fDemo := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	fPlain := &fixture{issues: []p.Issue{{ID: "simple", Title: "plain work", Body: "goal"}}, base: seed.base}
	root := t.TempDir()
	// Same seeded log index as setup(): keep the suite's per-server cost
	// at the cheap already-initialized schema path.
	if err := os.MkdirAll(filepath.Join(root, logIndexDirName), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, logIndexDirName, logIndexDBName), seed.indexInit, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := New(root, []p.Project{prDemo, prPlain},
		map[string]p.Host{"demo": fDemo, "plain": fPlain}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	// Register the proved condition exactly as checkenv would surface it,
	// then move the fixture's target onto the commit that carries it. The
	// project's Base stays the branch name.
	write(t, prDemo.Path, "package.json", `{"engines":{"os":["linux"]}}`)
	fDemo.base = commitAll(t, prDemo)
	h := s.Handler("private", "admin", "pass",
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	return s, fDemo, fPlain, prDemo, prPlain, h
}

// httpClaim posts one real claim poll to the Server's HTTP entry as a
// Runner with the given claim key, declared platform and bearer secret.
func httpClaim(t *testing.T, h http.Handler, op, key, platform, auth string) (int, p.Job) {
	t.Helper()
	r := httptest.NewRequest("POST", "/api/v1/exec/"+op, strings.NewReader("{}"))
	r.Header.Set("X-ClickVibe-Claim", key)
	if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
	}
	if platform != "" {
		r.Header.Set(p.ClaimPlatformHeader, platform)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var j p.Job
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil {
			t.Errorf("claim response: %v %s", err, w.Body.String())
		}
	}
	return w.Code, j
}

// An authorized Linux machine claims through the real HTTP entry; an
// unauthorized request is refused with 401 before any lease; a single
// mismatched machine, an older Runner without a declaration and then a
// compatible machine re-judge the same issue, with the blocked entry,
// condition and cause visible as page data and cleared by the changed
// request that dispatches.
func TestHTTPClaimPlatformOrdinaryMatrix(t *testing.T) {
	t.Parallel()
	s, fD, _, pr, prPlain, h := matrixSetup(t)
	ctx := t.Context()

	// One mismatched machine: the conditioned issue is refused silently —
	// entry, condition and cause land on the original issue as page data —
	// and the same request picks up the condition-free project's ordinary
	// work instead of idling.
	code, j := httpClaim(t, h, p.ClaimAny, "mac-1", "darwin/arm64", "private")
	if code != http.StatusOK || j.Claim == "" || j.Issue.ID != "simple" || j.Project.Name != prPlain.Name {
		t.Fatalf("mismatched machine must skip the conditioned issue: %d %+v", code, j)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "blocked" ||
		!strings.Contains(it.Detail, "darwin/arm64 不满足") ||
		!strings.Contains(it.Detail, "os=linux file=package.json entry=0") {
		t.Fatalf("blocked page data: %+v %v", it, err)
	}

	// An unauthorized request is refused at the entry, touches nothing.
	code, _ = httpClaim(t, h, p.ClaimAny, "intruder", "linux/amd64", "wrong")
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthorized request: %d", code)
	}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "blocked" {
		t.Fatalf("unauthorized request must not change the page: %+v %v", it, err)
	}

	// An older Runner without the declaration is blocked too — the plain
	// project is already held, so nothing anywhere answers it — with the
	// 机器未声明 wording, not the mismatch wording.
	code, j = httpClaim(t, h, p.ClaimAny, "old-runner", "", "private")
	if code != http.StatusNoContent || j.Claim != "" {
		t.Fatalf("undeclared machine must get no lease: %d %+v", code, j)
	}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil || !strings.Contains(it.Detail, "未声明平台") {
		t.Fatalf("undeclared page data: %+v %v", it, err)
	}

	// A compatible machine gets exactly this issue through the same HTTP
	// entry, and the block note is cleared from the page.
	code, j = httpClaim(t, h, p.ClaimAny, "linux-1", "linux/amd64", "private")
	if code != http.StatusOK || j.Claim == "" || j.Issue.ID != "opaque" {
		t.Fatalf("authorized Linux must dispatch over HTTP: %d %+v", code, j)
	}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status == "blocked" || strings.Contains(it.Detail, "环境条件") {
		t.Fatalf("dispatch must clear the blocked page data: %+v %v", it, err)
	}

	// A changed request — the baseline drops the condition — re-judges on
	// the next poll and the previously blocked machine now dispatches.
	write(t, pr.Path, "package.json", `{}`)
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.release(ctx, j.Claim, j.Issue, &d); err != nil {
		t.Fatal(err)
	}
	base := commitAll(t, pr)
	fD.base = base
	// mac-1 still holds the plain lease, so a fresh darwin machine asks.
	code, j = httpClaim(t, h, p.ClaimAny, "mac-2", "darwin/arm64", "private")
	if code != http.StatusOK || j.Claim == "" || j.Base != base {
		t.Fatalf("changed request must re-judge: %d %+v", code, j)
	}
}

// Queue matrix over the real HTTP entry: a mismatched machine is refused
// the head's re-verification without moving the head or charging a
// failure, can still claim another project's ordinary work, an undeclared
// Runner cannot bypass the head, a compatible machine dispatches the same
// head and its merge receipt still lands after the refused requests.
func TestHTTPClaimPlatformQueueMatrix(t *testing.T) {
	t.Parallel()
	s, fD, _, prD, _, h := matrixSetup(t)
	ctx := t.Context()

	// Park a reviewed candidate behind an advanced target, claimed over
	// HTTP by a machine the baseline admits.
	code, j := httpClaim(t, h, p.ClaimAny, "linux-1", "linux/amd64", "private")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("park claim: %d %+v", code, j)
	}
	gitTest(t, prD.Path, "add", "-A")
	tree := gitTest(t, prD.Path, "write-tree")
	head := gitTest(t, prD.Path, "commit-tree", tree, "-p", j.Base, "-m", "candidate")
	gitTest(t, prD.Path, "update-ref", "refs/heads/"+j.Branch, head)
	resetIndex(t, prD.Path)
	r := p.Result{Status: "ready", Summary: "done", Head: head, Evidence: "checks passed",
		Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: j.Base, Digest: j.Digest}}
	advance(t, fD, prD, "base0", "0")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}

	// A mismatched machine gets no verify job for the head: the head keeps
	// its position, no failure is charged, the reason rides on the page,
	// and the same request still takes the plain project's ordinary work —
	// the refusal never stops other eligible work, and it did not skip the
	// queue head to get it.
	code, vj := httpClaim(t, h, p.ClaimAny, "mac-1", "darwin/arm64", "private")
	if code != http.StatusOK || vj.Claim == "" || vj.Issue.ID != "simple" || vj.Queue != nil {
		t.Fatalf("blocked machine must take other ordinary work: %d %+v", code, vj)
	}
	it, err := s.Item(ctx, prD.Name, "opaque")
	if err != nil || it.Status != "queue" ||
		!strings.Contains(it.Detail, "darwin/arm64 不满足") ||
		!strings.Contains(it.Detail, "os=linux") {
		t.Fatalf("blocked queue page data: %+v %v", it, err)
	}
	if d, err := readDecision(ctx, prD, "opaque"); err != nil || d.Lane == nil ||
		d.Lane.Stage != laneWait || d.Lane.Claim != "" || d.Drifts != 0 {
		t.Fatalf("head untouched, no failure: %+v %v", d.Lane, err)
	}

	// An older Runner without a declaration cannot bypass either, and now
	// finds nothing anywhere (the plain project is held by mac-1).
	code, vj = httpClaim(t, h, p.ClaimAny, "old-runner", "", "private")
	if code != http.StatusNoContent || vj.Claim != "" {
		t.Fatalf("undeclared queue claim must not bypass: %d %+v", code, vj)
	}

	// A compatible machine dispatches the same head over HTTP, the stale
	// note is cleared, and its merge receipt still lands — the refused
	// requests never disturbed receipt processing.
	code, vj = httpClaim(t, h, p.ClaimAny, "linux-2", "linux/amd64", "private")
	if code != http.StatusOK || vj.Claim == "" || vj.Queue == nil || vj.Issue.ID != "opaque" || vj.Head != head {
		t.Fatalf("compatible machine must dispatch the head: %d %+v", code, vj)
	}
	it, err = s.Item(ctx, prD.Name, "opaque")
	if err != nil || strings.Contains(it.Detail, "环境条件") {
		t.Fatalf("dispatch clears the blocked page data: %+v %v", it, err)
	}
	syn := synth(t, prD, vj.Base, r.Head, vj.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if fD.merges != 1 || fD.closes != 1 {
		t.Fatalf("the merge receipt must land after blocked requests: %+v", fD)
	}
}

// Concurrent claim polls over the real HTTP entry — a mixed fleet of
// compatible, mismatched and undeclared machines racing for one issue —
// produce exactly one valid holder: a single 200 handout, every other
// compatible poller a 204, no lease for the losers, and no second lease
// while the winner holds.
func TestHTTPClaimPlatformRaceSingleHolder(t *testing.T) {
	t.Parallel()
	s, _, _, pr, _, h := matrixSetup(t)

	// Warm-up: one mismatched machine takes the condition-free project,
	// leaving exactly one conditioned issue for the fleet below.
	if code, wj := httpClaim(t, h, p.ClaimAny, "warm-mac", "darwin/arm64", "private"); code != http.StatusOK || wj.Issue.ID != "simple" {
		t.Fatalf("warm-up claim: %d %+v", code, wj)
	}

	const racers = 12
	type reply struct {
		code int
		job  p.Job
	}
	replies := make([]reply, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var platform, key string
			switch i % 3 {
			case 0:
				platform, key = "linux/amd64", "linux-"+string(rune('a'+i))
			case 1:
				platform, key = "darwin/arm64", "mac-"+string(rune('a'+i))
			default:
				platform, key = "", "old-"+string(rune('a'+i))
			}
			code, j := httpClaim(t, h, p.ClaimAny, key, platform, "private")
			replies[i] = reply{code, j}
		}(i)
	}
	wg.Wait()

	winners := 0
	var holder p.Job
	count := func(rep reply) {
		if rep.code != http.StatusOK && rep.code != http.StatusNoContent {
			t.Fatalf("unexpected claim status %d", rep.code)
		}
		if rep.code == http.StatusOK {
			winners++
			if rep.job.Claim == "" || rep.job.Issue.ID != "opaque" {
				t.Fatalf("winner must hold this issue: %+v", rep.job)
			}
			holder = rep.job
		} else if rep.job.Claim != "" {
			t.Fatalf("a 204 reply must carry no lease: %+v", rep.job)
		}
	}
	for _, rep := range replies {
		count(rep)
	}
	// The concurrent burst may legitimately produce zero handouts: a
	// racer the issue lock skips whole (and a blocked machine can hold
	// that lock), so the next request re-judges — poll sequentially until
	// the single valid holder appears. Two leases can never appear.
	for i := 0; winners == 0 && i < 50; i++ {
		code, j := httpClaim(t, h, p.ClaimAny, "linux-followup", "linux/amd64", "private")
		count(reply{code, j})
	}
	if winners != 1 {
		t.Fatalf("exactly one valid holder required, got %d", winners)
	}

	// The winner's lease is the only live one: it ticks, another poller
	// gets nothing, and no failure was charged to the issue.
	code, _ := httpClaim(t, h, "tick", holder.Claim, "linux/amd64", "private")
	if code != http.StatusOK {
		t.Fatalf("winner must hold a live lease: %d", code)
	}
	code, j := httpClaim(t, h, p.ClaimAny, "linux-z", "linux/amd64", "private")
	if code != http.StatusNoContent || j.Claim != "" {
		t.Fatalf("no second lease while held: %d %+v", code, j)
	}
	if d, err := readDecision(t.Context(), pr, "opaque"); err != nil || d.Drifts != 0 {
		t.Fatalf("race charged no failure: %+v %v", d, err)
	}
	// Hand the lease back so the workspace state stays inspectable.
	d, err := readDecision(t.Context(), pr, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.release(t.Context(), holder.Claim, holder.Issue, &d); err != nil {
		t.Fatal(err)
	}
}
