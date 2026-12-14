// Transport stall tests: the shared Git HTTP transport aborts a transfer
// that receives no data (sustained lack of progress) instead of a fixed
// cutoff cutting a progressing transfer at the same point of every retry.
// The fixture serves one bare repository over dumb HTTP with a controllable
// object stream, so the records and attempt counts below come from real Git
// and curl, not from a shim.

package mergequeue

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// stallGitServer serves one bare repository over dumb HTTP. Object requests
// either stall forever (no byte is ever written), trickle at a steady
// pace that keeps the transfer moving, or serve statically. The stall
// handler stays parked until the server stops, so test teardown never
// waits on an aborted curl longer than the transport stall itself.
type stallGitServer struct {
	URL string

	mu           sync.Mutex
	stop         chan struct{}
	stopOnce     sync.Once
	server       *httptest.Server
	stallFirst   int  // object requests to park forever before serving
	trickle      bool // stream objects in small, steady chunks
	serviceStall bool // park the smart-protocol service request forever
	infoRefsHits int
	objectHits   int
	serviceHits  int
}

func newStallGitServer(t *testing.T, repoDir string, mutate func(*stallGitServer)) *stallGitServer {
	t.Helper()
	s := &stallGitServer{stop: make(chan struct{})}
	if mutate != nil {
		mutate(s)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasSuffix(path, "/info/refs") {
			s.mu.Lock()
			s.infoRefsHits++
			park := s.serviceStall && r.URL.RawQuery != ""
			s.mu.Unlock()
			if park {
				// A smart-protocol request was seen; no byte ever leaves.
				select {
				case <-s.stop:
				case <-time.After(10 * time.Minute):
				}
				return
			}
			s.serveFile(t, w, filepath.Join(repoDir, "info", "refs"), 0)
			return
		}
		if strings.Contains(path, "/objects/") {
			s.mu.Lock()
			s.objectHits++
			park := s.stallFirst > 0
			if park {
				s.stallFirst--
			}
			trickle := s.trickle
			s.mu.Unlock()
			rel, err := filepath.Rel("/"+filepath.Base(repoDir), path)
			if err != nil || strings.HasPrefix(rel, "..") {
				http.NotFound(w, r)
				return
			}
			full := filepath.Join(repoDir, filepath.FromSlash(rel))
			if park {
				select {
				case <-s.stop:
				case <-time.After(10 * time.Minute):
				}
				return
			}
			pace := 0 * time.Millisecond
			if trickle {
				pace = 50 * time.Millisecond
			}
			s.serveFile(t, w, full, pace)
			return
		}
		http.NotFound(w, r)
	})
	s.server = httptest.NewServer(mux)
	s.URL = s.server.URL + "/" + filepath.Base(repoDir)
	t.Cleanup(func() {
		s.stopOnce.Do(func() { close(s.stop) })
		s.server.Close()
	})
	return s
}

// serveFile writes one repository file, optionally in paced chunks so the
// transfer keeps making steady progress.
func (s *stallGitServer) serveFile(t *testing.T, w http.ResponseWriter, path string, pace time.Duration) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain") // non-smart: dumb protocol
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if pace == 0 {
		_, _ = w.Write(data)
		return
	}
	flusher, _ := w.(http.Flusher)
	for len(data) > 0 {
		select {
		case <-s.stop:
			return
		default:
		}
		chunk := min(64, len(data))
		if _, err := w.Write(data[:chunk]); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush() // the paced bytes must reach curl, not a buffer
		}
		data = data[chunk:]
		time.Sleep(pace)
	}
}

func (s *stallGitServer) infoRefsRequests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoRefsHits
}

func (s *stallGitServer) objectRequests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objectHits
}

// stallFixture builds a bare repository with one base commit on dev and one
// task change, and serves it over dumb HTTP.
func stallFixture(t *testing.T, mutate func(*stallGitServer), body string) (*Git, *stallGitServer, string, string) {
	t.Helper()
	base := t.TempDir()
	bare := filepath.Join(base, "srv.git")
	sh(t, base, "init", "--bare", "-b", "dev", "srv.git")
	seed := filepath.Join(base, "seed")
	sh(t, base, "clone", "-q", bare, "seed")
	os.WriteFile(filepath.Join(seed, "base.txt"), []byte("base\n"), 0o644)
	sh(t, seed, "add", ".")
	sh(t, seed, "commit", "-qm", "base")
	sh(t, seed, "push", "-q", "origin", "dev")
	head := pushChange(t, seed, "task-a", "a.txt")
	if body != "" {
		os.WriteFile(filepath.Join(seed, "a.txt"), []byte(strings.Repeat(body, 512)), 0o644) // ~4 KiB
		sh(t, seed, "add", ".")
		sh(t, seed, "commit", "-qm", "plump")
		sh(t, seed, "push", "-q", "origin", "HEAD:refs/heads/task-a")
		head = sh(t, seed, "rev-parse", "refs/heads/task-a")
	}
	sh(t, bare, "update-server-info")
	srv := newStallGitServer(t, bare, mutate)
	mq := &Git{Root: filepath.Join(base, "mqroot")}
	if err := os.MkdirAll(mq.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	return mq, srv, head, seed
}

// TestStalledFetchAbortsByLackOfProgressAndRetries proves the transfer
// stall on a real HTTP fetch: the first attempt parks on an object that
// never arrives, Git's transport aborts it with the low-speed record, and
// the bounded read ladder retries on a fresh connection to completion —
// without any fixed per-attempt cutoff.
func TestStalledFetchAbortsByLackOfProgressAndRetries(t *testing.T) {
	mq, srv, head, _ := stallFixture(t, func(s *stallGitServer) { s.stallFirst = 1 }, "")
	mq.transportStall = 2 * time.Second

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cand, err := mq.Prepare(ctx, srv.URL, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: head}})
	if err != nil {
		t.Fatalf("prepare after one stalled transfer: %v", err)
	}
	defer cand.Close()
	if n := srv.infoRefsRequests(); n != 2 {
		t.Fatalf("fetch attempts = %d, want 2 (one stalled attempt, one clean)", n)
	}
}

// TestPersistentFetchStallIsBoundedAndWaitable proves a route that never
// delivers data stays bounded by the stall ladder, not by the phase
// budget: three attempts each end at the stall bound with the concrete
// waitable record, the diagnostic stays single-line, and the whole ladder
// finishes long before the much longer caller budget.
func TestPersistentFetchStallIsBoundedAndWaitable(t *testing.T) {
	mq, srv, head, _ := stallFixture(t, func(s *stallGitServer) { s.stallFirst = 1 << 30 }, "")
	mq.transportStall = 2 * time.Second

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	start := time.Now()
	_, err := mq.Prepare(ctx, srv.URL, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: head}})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a persistently stalled fetch must fail")
	}
	if n := srv.infoRefsRequests(); n != 3 {
		t.Fatalf("bounded attempts = %d, want 3", n)
	}
	// Each attempt ends at the transport stall, several times faster than
	// the ten-minute caller budget; the loose ceiling keeps the bound
	// robust on slower machines while still proving the budget was not
	// what ended the ladder.
	if elapsed >= 2*time.Minute {
		t.Fatalf("stall ladder ran %s, want it bounded by the stall bound, not the 10m budget", elapsed)
	}
	if elapsed < 3*time.Second {
		t.Fatalf("ladder finished in %s, faster than three stall bounds allow", elapsed)
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("diagnostic must stay single-line, got %q", msg)
	}
	if !strings.Contains(msg, "fetch base and changes") || !strings.Contains(msg, "too slow") {
		t.Fatalf("diagnostic lost its phase or the stall record: %q", msg)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("stall class = (%s, %v), want waitable", class, ok)
	}
}

// TestLsRemoteStallAbortsByLackOfProgress proves the read ladder benefits
// from the same mechanism: a smart-HTTP service request that never answers
// aborts at the stall bound with the waitable record instead of waiting
// out the two-minute attempt deadline.
func TestLsRemoteStallAbortsByLackOfProgress(t *testing.T) {
	mq, srv, _, _ := stallFixture(t, func(s *stallGitServer) { s.serviceStall = true }, "")
	mq.transportStall = 2 * time.Second

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	start := time.Now()
	_, err := mq.remoteTip(ctx, srv.URL, "refs/heads/dev")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a stalled ls-remote must fail")
	}
	if elapsed >= time.Minute {
		t.Fatalf("stalled read ran %s, want it bounded by the stall ladder, not the attempt deadline", elapsed)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("diagnostic must stay single-line, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "too slow") {
		t.Fatalf("diagnostic lost the stall record: %q", err.Error())
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("stall class = (%s, %v), want waitable", class, ok)
	}
}

// TestProgressingSlowTransferIsNotCutOff proves the other half of the
// contract: a transfer that keeps receiving data — slowly, at a steady
// pace — keeps running far past the stall bound and completes within the
// phase budget. Sustained lack of progress ends an attempt; progress does
// not.
func TestProgressingSlowTransferIsNotCutOff(t *testing.T) {
	mq, srv, head, _ := stallFixture(t, func(s *stallGitServer) { s.trickle = true }, strings.Repeat("pl", 2048))
	mq.transportStall = 2 * time.Second

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	start := time.Now()
	cand, err := mq.Prepare(ctx, srv.URL, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: head}})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("a steadily progressing transfer must complete: %v", err)
	}
	defer cand.Close()
	if elapsed < 4*time.Second {
		t.Fatalf("transfer finished in %s, never exercised a window past the %s stall bound", elapsed, 2*time.Second)
	}
	if srv.objectRequests() < 3 {
		t.Fatalf("object requests = %d, want a real multi-object transfer", srv.objectRequests())
	}
}

// hungTransferPhases are the phases that perform the transfer the scenarios
// below hang: preparing a candidate, and inspecting a target with each kind
// of cache.
var hungTransferPhases = []string{"candidate", "persistent inspection cache", "temporary inspection cache"}

// TestHungTransferWithoutTransportStallFailsWaitable pins the remaining
// hang class: a transport the stall mechanism cannot observe (a local
// file remote, an agent shim) parks the attempt, the phase budget ends it,
// and the failure carries the waitable class with exactly one attempt —
// the bounded retry happens only on a later attempt with a fresh budget,
// never against the budget that just ran out.
func TestHungTransferWithoutTransportStallFailsWaitable(t *testing.T) {
	for _, phase := range hungTransferPhases {
		t.Run(phase, func(t *testing.T) {
			err, marker := hungTransfer(t, phase, 3*time.Second, "")
			assertHungTransfer(t, phase, err, marker)
		})
	}
}

// TestHungTransferBudgetStartsAtTheFetch pins where that budget begins.
// The Git work before the fetch follows the machine's load, and on a loaded
// machine it has used up a budget that began with the phase before the fetch
// was attempted at all. Here every Git call before the fetch is delayed, so
// each phase reaches the fetch only after a budget begun with the phase
// would already be gone; the budget that ends the hang must still be the
// whole one, measured from the fetch.
func TestHungTransferBudgetStartsAtTheFetch(t *testing.T) {
	const budget = time.Second
	// Before the fetch a phase makes four Git calls that are not the fetch
	// (candidate, temporary cache) or ten (persistent cache); this delay
	// keeps the sum above the budget in every phase.
	const slowGit = "0.3"
	for _, phase := range []string{"candidate", "persistent inspection cache"} {
		t.Run(phase, func(t *testing.T) {
			err, marker := hungTransfer(t, phase, budget, slowGit)
			assertHungTransfer(t, phase, err, marker)
			if before := marker.budgetStartIntoPhase(); before < budget {
				t.Fatalf("the budget began %s into the phase: the work ahead of the fetch had not yet outlasted the %s budget", before, budget)
			}
		})
	}
}

// hungTransfer drives one phase against the hanging first fetch under a
// transferBudget of the given size. slowGit delays every Git call that is
// not the fetch by that many seconds (empty for none).
func hungTransfer(t *testing.T, phase string, budget time.Duration, slowGit string) (error, *hungTransferMarker) {
	t.Helper()
	mq, remote, seed, _ := newCacheFixture(t)
	head, tip := publishAndAdvance(t, mq, remote, seed)
	change := pushChange(t, seed, "task-b", "b.txt")
	shim := t.TempDir()
	marker := &hungTransferMarker{path: writeFetchShim(t, shim)}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CV_TEST_HANG_FIRST_TRANSFER", "1")
	t.Setenv("CV_TEST_SLOW_GIT_SECONDS", slowGit)

	// The guard only ends a phase that never reaches its fetch; the budget
	// that ends the hang is the one that starts at the fetch.
	guard, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	marker.budget = newTransferBudget(guard, marker.path, budget)
	marker.started = time.Now()
	if phase == "candidate" {
		_, err := mq.Prepare(marker.budget, remote, "dev", tip, []GitChange{{Ref: "refs/heads/task-b", Head: change}})
		return err, marker
	}
	var opts InspectOptions
	if phase == "persistent inspection cache" {
		opts.Repo = inspectTestRepo
	}
	_, _, err := mq.Inspect(marker.budget, remote, "dev", head, opts)
	return err, marker
}

// hungTransferMarker is the fetch counter of one hung-transfer phase and the
// budget that ended it.
type hungTransferMarker struct {
	path    string
	budget  *transferBudget
	started time.Time // when the phase began
}

func (m *hungTransferMarker) count(t *testing.T) int {
	t.Helper()
	return fetchCount(t, m.path)
}

// budgetStartIntoPhase reports how long after the phase began its budget
// did: the Git work ahead of the fetch, which the budget must not pay for.
func (m *hungTransferMarker) budgetStartIntoPhase() time.Duration {
	return m.budget.startedAfter(m.started)
}

// assertHungTransfer checks the contract of a phase whose transfer hung: the
// budget ended it, it stayed a deadline, nothing was retried against the
// exhausted budget, and the failure is a single-line waitable diagnostic.
func assertHungTransfer(t *testing.T, phase string, err error, marker *hungTransferMarker) {
	t.Helper()
	if err == nil {
		t.Fatalf("hung %s transfer must fail once the phase budget runs out", phase)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline identity lost: %v", err)
	}
	if got := marker.count(t); got != 1 {
		t.Fatalf("fetch attempts = %d, want exactly one against the exhausted budget", got)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("diagnostic must stay single-line, got %q", err.Error())
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("phase-budget hang class = (%s, %v), want waitable", class, ok)
	}
}

// transferBudget is the phase budget of the hung-transfer scenarios. The
// scenario is about a transfer that hangs, so the budget starts when the
// hung fetch is first attempted, not when the phase begins: the Git work
// ahead of the fetch follows the machine's load, and a budget begun with the
// phase can be gone before the fetch exists. Until the fetch is attempted
// the budget reports no deadline, as a context without one does; from then
// on Deadline is exactly the budget away, Done closes when it passes and Err
// reports context.DeadlineExceeded — what the phase sees with a real
// deadline that began at the fetch. The parent context still ends the phase
// whenever it ends.
type transferBudget struct {
	context.Context
	marker string
	budget time.Duration
	done   chan struct{}

	mu    sync.Mutex
	armed time.Time // zero until the first fetch attempt was seen
	cause error     // set before done closes
}

func newTransferBudget(ctx context.Context, marker string, budget time.Duration) *transferBudget {
	b := &transferBudget{Context: ctx, marker: marker, budget: budget, done: make(chan struct{})}
	go func() {
		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		for {
			if _, err := os.Stat(b.marker); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				b.end(ctx.Err())
				return
			case <-poll.C:
			}
		}
		b.mu.Lock()
		b.armed = time.Now()
		deadline := b.armed.Add(b.budget)
		b.mu.Unlock()
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			b.end(ctx.Err())
		case <-timer.C:
			b.end(context.DeadlineExceeded)
		}
	}()
	return b
}

func (b *transferBudget) end(cause error) {
	b.mu.Lock()
	b.cause = cause
	b.mu.Unlock()
	close(b.done)
}

// startedAfter reports how long after from the budget began; it is negative
// while the budget has not begun.
func (b *transferBudget) startedAfter(from time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.armed.IsZero() {
		return -1
	}
	return b.armed.Sub(from)
}

func (b *transferBudget) Deadline() (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.armed.IsZero() {
		return time.Time{}, false
	}
	return b.armed.Add(b.budget), true
}

func (b *transferBudget) Done() <-chan struct{} { return b.done }

func (b *transferBudget) Err() error {
	select {
	case <-b.done:
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.cause
	default:
		return nil
	}
}
