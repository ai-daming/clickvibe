package connector

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fixtureSink is the test-only localhost transport for fake-CLI fixture
// data that must cross the model sandbox boundary (#1017). The production
// Intake model entry launches every scripted CLI under the shared Linux
// filesystem isolation, so a host t.TempDir() path is neither readable nor
// writable from inside the sandbox; per-call scratch therefore stays in the
// sandbox's own managed TMPDIR, and every artifact the fixture exchanges
// with the CLI (prompt captures, fake logs, response payloads, invocation
// counters) moves over this loopback endpoint. Its URL is baked into the
// generated script as a literal — the managed model environment never
// inherits arbitrary test variables — exactly like the CLICKVIBE_MCP tool
// endpoint the same fixtures already use.
type fixtureSink struct {
	url    string
	mu     sync.Mutex
	files  map[string][]byte
	counts map[string]int
}

func newFixtureSink(t *testing.T) *fixtureSink {
	t.Helper()
	s := &fixtureSink{files: map[string][]byte{}, counts: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /invoke/", func(w http.ResponseWriter, r *http.Request) {
		name, ok := sinkName(w, r, "/invoke/")
		if !ok {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		// One captured prompt per model invoke, separated exactly like the
		// on-disk dumps the fixtures kept before the sandbox boundary.
		if len(s.files[name]) > 0 {
			body = append([]byte("\n===INVOKE===\n"), body...)
		}
		s.files[name] = append(s.files[name], body...)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /append/", func(w http.ResponseWriter, r *http.Request) {
		name, ok := sinkName(w, r, "/append/")
		if !ok {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.files[name] = append(s.files[name], body...)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /file/", func(w http.ResponseWriter, r *http.Request) {
		name, ok := sinkName(w, r, "/file/")
		if !ok {
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.files[name] = body
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /file/", func(w http.ResponseWriter, r *http.Request) {
		name, ok := sinkName(w, r, "/file/")
		if !ok {
			return
		}
		s.mu.Lock()
		body := s.files[name]
		s.mu.Unlock()
		if body == nil {
			http.Error(w, "no such sink file", http.StatusNotFound)
			return
		}
		w.Write(body)
	})
	mux.HandleFunc("POST /count/", func(w http.ResponseWriter, r *http.Request) {
		name, ok := sinkName(w, r, "/count/")
		if !ok {
			return
		}
		s.mu.Lock()
		s.counts[name]++
		n := s.counts[name]
		s.mu.Unlock()
		fmt.Fprint(w, strconv.Itoa(n))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func sinkName(w http.ResponseWriter, r *http.Request, prefix string) (string, bool) {
	name := strings.TrimPrefix(r.URL.Path, prefix)
	if name == "" || strings.Contains(name, "/") {
		http.Error(w, "bad sink name", http.StatusBadRequest)
		return "", false
	}
	return name, true
}

// captureURL returns the loopback invoke-capture URL for one slot, baked
// into a generated fixture script as argv.
func (s *fixtureSink) captureURL(slot string) string {
	return s.url + "/invoke/" + slot
}

// set stores one fixture payload the sandboxed CLI reads back over GET.
func (s *fixtureSink) set(t *testing.T, name, value string) {
	t.Helper()
	s.mu.Lock()
	s.files[name] = []byte(value)
	s.mu.Unlock()
}

// get returns one fixture payload the CLI captured; a missing slot is a
// fixture failure, not an empty assertion input.
func (s *fixtureSink) get(t *testing.T, name string) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.files[name]
	if !ok {
		t.Fatalf("fixture sink slot %q was never captured", name)
	}
	return string(raw)
}

// count returns one fixture invocation counter.
func (s *fixtureSink) count(t *testing.T, name string) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[name]
}
