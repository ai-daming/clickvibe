// Fault-injection tests for the official GET retry policy: a stub
// transport pinned through the newHTTPClient seam exercises transient
// retries, finite termination and the non-retried failure classes
// (source policy, cancellation, deterministic HTTP statuses, disk
// errors) without any real network.
package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// stubTransport serves a fixed body after failing the first N requests
// with a chosen failure mode, counting every attempt.
type stubTransport struct {
	failFirst   int64
	mode        string // "reset", "status:<code>", "ok"
	body        string
	redirectTo  string // if set, answers with a redirect to this URL
	attempts    atomic.Int64
	ctxDeadline atomic.Bool
}

func (s *stubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	n := s.attempts.Add(1)
	if s.ctxDeadline.Load() {
		return nil, fmt.Errorf("get %s: %w", req.URL, context.DeadlineExceeded)
	}
	if n <= s.failFirst {
		switch {
		case s.mode == "reset":
			return nil, errors.New("read: connection reset by peer")
		case strings.HasPrefix(s.mode, "status:"):
			var code int
			fmt.Sscanf(s.mode, "status:%d", &code)
			return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), Body: http.NoBody, Header: http.Header{}, Request: req}, nil
		}
	}
	if s.redirectTo != "" {
		return &http.Response{StatusCode: http.StatusFound, Status: "302 Found", Body: http.NoBody, Header: http.Header{"Location": {s.redirectTo}}, Request: req}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(s.body)), Header: http.Header{}, Request: req}, nil
}

// stubClient swaps the transport seam for the test's stub and restores it.
func stubClient(t *testing.T, tr *stubTransport) {
	t.Helper()
	old := newHTTPClient
	newHTTPClient = func(allowed map[string]bool) *http.Client {
		// Same redirect policy as the real client: a hop off the official
		// hosts is a policy refusal, not a transient failure.
		return &http.Client{Transport: tr, Timeout: 30 * time.Second, CheckRedirect: redirectChecker(allowed)}
	}
	t.Cleanup(func() { newHTTPClient = old })
}

func TestFetchRetriesTransientFailuresWithinSharedDeadline(t *testing.T) {
	tr := &stubTransport{failFirst: 2, mode: "reset", body: "official-bytes"}
	stubClient(t, tr)
	dest := filepath.Join(t.TempDir(), "artifact.tar.gz")
	err := retryClientFetch(t, dest)
	if err != nil {
		t.Fatalf("two transient failures then success must fetch: %v", err)
	}
	if got := tr.attempts.Load(); got != 3 {
		t.Fatalf("expected exactly 3 attempts, got %d", got)
	}
	b, err := os.ReadFile(dest)
	if err != nil || string(b) != "official-bytes" {
		t.Fatalf("staged file content wrong: %q %v", string(b), err)
	}
}

// retryClientFetch runs the artifact fetch path (distSource.fetchHTTP)
// against the nodejs.org pinned source with the stub client.
func retryClientFetch(t *testing.T, dest string) error {
	t.Helper()
	src, err := officialSource(mustSpec("node", "26.13.0"))
	if err != nil {
		t.Fatal(err)
	}
	return src.fetchHTTP(context.Background(), "https://nodejs.org/dist/v26.13.0/node-v26.13.0.tar.gz", dest, maxArtifactBytes)
}

func mustSpec(tool, version string) toolenv.Spec {
	return toolenv.Spec{Tool: toolenv.Tool(tool), Version: version}
}

func TestFetchStopsAfterFiniteAttempts(t *testing.T) {
	tr := &stubTransport{failFirst: 99, mode: "status:503"}
	stubClient(t, tr)
	dest := filepath.Join(t.TempDir(), "artifact.tar.gz")
	err := retryClientFetch(t, dest)
	if err == nil || !strings.Contains(err.Error(), "3 attempts all failed") {
		t.Fatalf("persistent 503 must stop after a finite 3 attempts, got %v", err)
	}
	if got := tr.attempts.Load(); got != 3 {
		t.Fatalf("expected exactly 3 attempts, got %d", got)
	}
	// No partial staging file is left behind.
	if _, serr := os.Stat(dest); !os.IsNotExist(serr) {
		t.Fatalf("failed fetch must not leave a staging file: %v", serr)
	}
}

func TestFetchDoesNotRetryDeterministicFailures(t *testing.T) {
	cases := []struct {
		name string
		tr   func() *stubTransport
		want string
	}{
		{"client status 403", func() *stubTransport { return &stubTransport{failFirst: 99, mode: "status:403"} }, "unexpected status 403"},
		{"redirect leaves official hosts", func() *stubTransport { return &stubTransport{redirectTo: "https://mirror.example.com/x"} }, "redirect leaves the official distribution hosts"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := tc.tr()
			stubClient(t, tr)
			err := retryClientFetch(t, filepath.Join(t.TempDir(), "artifact.tar.gz"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("deterministic failure must be final with %q, got %v", tc.want, err)
			}
			if got := tr.attempts.Load(); got != 1 {
				t.Fatalf("non-transient failure must not be retried, got %d attempts", got)
			}
		})
	}
}

func TestFetchDoesNotRetryAfterCancellation(t *testing.T) {
	tr := &stubTransport{failFirst: 99, mode: "reset"}
	stubClient(t, tr)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // caller cancellation ends everything, including retries
	src, err := officialSource(mustSpec("node", "26.13.0"))
	if err != nil {
		t.Fatal(err)
	}
	err = src.fetchHTTP(ctx, "https://nodejs.org/dist/v26.13.0/node-v26.13.0.tar.gz", filepath.Join(t.TempDir(), "a.tar.gz"), maxArtifactBytes)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled fetch must report context.Canceled, got %v", err)
	}
	if got := tr.attempts.Load(); got != 0 {
		t.Fatalf("cancelled caller must not attempt at all, got %d attempts", got)
	}
}

func TestFetchDoesNotRetryDiskErrors(t *testing.T) {
	tr := &stubTransport{mode: "reset", body: "bytes"}
	stubClient(t, tr)
	// dest is a directory: the staging file open fails for the whole
	// workflow and no attempt may be retried for it.
	dest := t.TempDir()
	src, err := officialSource(mustSpec("node", "26.13.0"))
	if err != nil {
		t.Fatal(err)
	}
	ferr := src.fetchHTTP(context.Background(), "https://nodejs.org/dist/v26.13.0/node-v26.13.0.tar.gz", dest, maxArtifactBytes)
	if ferr == nil || !strings.Contains(ferr.Error(), "stage downloaded archive") {
		t.Fatalf("disk staging failure must be named, got %v", ferr)
	}
	if got := tr.attempts.Load(); got != 1 {
		t.Fatalf("disk error must not be retried, got %d attempts", got)
	}
}

func TestFetchRejectsNonOfficialSourceBeforeAnyAttempt(t *testing.T) {
	tr := &stubTransport{mode: "ok", body: "x"}
	stubClient(t, tr)
	src, err := officialSource(mustSpec("node", "26.13.0"))
	if err != nil {
		t.Fatal(err)
	}
	err = src.fetchHTTP(context.Background(), "https://mirror.example.com/go.tar.gz", filepath.Join(t.TempDir(), "a"), maxArtifactBytes)
	if err == nil || !strings.Contains(err.Error(), "refusing non-official") {
		t.Fatalf("non-official source must be refused, got %v", err)
	}
	if got := tr.attempts.Load(); got != 0 {
		t.Fatalf("policy refusal happens before any network attempt, got %d", got)
	}
}

func TestFetchLimitedRetriesTransientChecksumListing(t *testing.T) {
	tr := &stubTransport{failFirst: 1, mode: "reset", body: "listing"}
	stubClient(t, tr)
	data, err := fetchLimited(context.Background(), "https://nodejs.org/dist/v22.14.0/SHASUMS256.txt", nodeHosts, maxChecksumBytes)
	if err != nil {
		t.Fatalf("checksum listing after one transient failure must fetch: %v", err)
	}
	if string(data) != "listing" {
		t.Fatalf("listing content %q", string(data))
	}
	if got := tr.attempts.Load(); got != 2 {
		t.Fatalf("expected 2 attempts, got %d", got)
	}
}
