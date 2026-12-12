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

// TestHungTransferWithoutTransportStallFailsWaitable pins the remaining
// hang class: a transport the stall mechanism cannot observe (a local
// file remote, an agent shim) parks the attempt, the phase budget ends it,
// and the failure carries the waitable class with exactly one attempt —
// the bounded retry happens only on a later attempt with a fresh budget,
// never against the budget that just ran out.
func TestHungTransferWithoutTransportStallFailsWaitable(t *testing.T) {
	for _, phase := range []string{"candidate", "persistent inspection cache", "temporary inspection cache"} {
		t.Run(phase, func(t *testing.T) {
			mq, remote, seed, _ := newCacheFixture(t)
			head, tip := publishAndAdvance(t, mq, remote, seed)
			change := pushChange(t, seed, "task-b", "b.txt")
			shim := t.TempDir()
			marker := writeFetchShim(t, shim)
			t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CV_TEST_HANG_FIRST_TRANSFER", "1")

			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			var err error
			if phase == "candidate" {
				_, err = mq.Prepare(ctx, remote, "dev", tip, []GitChange{{Ref: "refs/heads/task-b", Head: change}})
			} else {
				var opts InspectOptions
				if phase == "persistent inspection cache" {
					opts.Repo = inspectTestRepo
				}
				_, _, err = mq.Inspect(ctx, remote, "dev", head, opts)
			}
			cancel()
			if err == nil {
				t.Fatalf("hung %s transfer must fail once the phase budget runs out", phase)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline identity lost: %v", err)
			}
			if got := fetchCount(t, marker); got != 1 {
				t.Fatalf("fetch attempts = %d, want exactly one against the exhausted budget", got)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Fatalf("diagnostic must stay single-line, got %q", err.Error())
			}
			if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
				t.Fatalf("phase-budget hang class = (%s, %v), want waitable", class, ok)
			}
		})
	}
}
