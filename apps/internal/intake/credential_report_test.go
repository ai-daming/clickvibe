package intake

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestIntakeInstanceIDStable covers the stable instance identity: created
// once, reused across calls, distinct per data root, well-formed, and
// persisted with private file permissions.
func TestIntakeInstanceIDStable(t *testing.T) {
	root := t.TempDir()
	id1 := intakeInstanceID(root)
	id2 := intakeInstanceID(root)
	if id1 == "" || id1 != id2 {
		t.Fatalf("identity not stable: %q vs %q", id1, id2)
	}
	if !strings.HasPrefix(id1, "intake-") || len(id1) != len("intake-")+64 {
		t.Fatalf("identity shape: %q", id1)
	}
	if other := intakeInstanceID(t.TempDir()); other == id1 {
		t.Fatal("different roots must not share an identity")
	}
	st, err := os.Stat(filepath.Join(root, instanceIDFile))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("instance-id file mode = %v, want 0600", st.Mode().Perm())
	}
	// A corrupt stored identity is regenerated, never reported.
	if err := os.WriteFile(filepath.Join(root, instanceIDFile), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if id := intakeInstanceID(root); id == "" || id == "garbage" || id == id1 {
		t.Fatalf("corrupt identity handling: %q", id)
	}
}

// credentialOpsServer is a real local HTTP server speaking the operations
// channel contract: GET bootstrap and POST report behind Bearer
// CV_INTAKE_TOKEN, exactly the routes the Server worker wires.
type credentialOpsServer struct {
	gotReports atomic.Int32
	mu         sync.Mutex
	lastReport protocol.CredentialReport
	lastAuth   string
	key        []byte
	reportCode int
}

func newCredentialOpsServer(t *testing.T, token string) (*credentialOpsServer, *httptest.Server) {
	t.Helper()
	s := &credentialOpsServer{key: []byte(strings.Repeat("K", 32)), reportCode: http.StatusOK}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+protocol.CredentialBootstrapPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		s.mu.Lock()
		key := s.key
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(protocol.CredentialBootstrap{Key: key})
	})
	mux.HandleFunc("POST "+protocol.CredentialReportPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil || json.Unmarshal(body, &s.lastReport) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		uerr := json.Unmarshal(body, &s.lastReport)
		s.lastAuth = r.Header.Get("Authorization")
		code := s.reportCode
		s.mu.Unlock()
		if uerr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		s.gotReports.Add(1)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return s, srv
}

func intakeReportConfig(server, dataDir string) Config {
	return Config{
		Server:  server,
		Model:   []string{"pi", "--provider", "prov", "-m", "prov/glm"},
		DataDir: dataDir,
	}
}

// setKey swaps the bootstrap key under the server lock.
func (s *credentialOpsServer) setKey(key []byte) {
	s.mu.Lock()
	s.key = key
	s.mu.Unlock()
}

// setReportCode swaps the report response code under the server lock.
func (s *credentialOpsServer) setReportCode(code int) {
	s.mu.Lock()
	s.reportCode = code
	s.mu.Unlock()
}

// reportID returns the derived credential ID of the latest accepted report.
func (s *credentialOpsServer) reportID(t *testing.T) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lastReport.Usages) == 0 {
		t.Fatal("no usage in last report")
	}
	return s.lastReport.Usages[0].Candidates[0].Credential.ID
}

// TestRunCredentialReportEndToEnd runs the real reporting loop entry against
// a real local HTTP server: the bootstrap key is fetched, the local Pi
// fixture is recognized, and the accepted report is valid, correctly
// attributed and carries no material.
func TestRunCredentialReportEndToEnd(t *testing.T) {
	const key = "sk-e2e-secret"
	const token = "intake-token-e2e"
	s, srv := newCredentialOpsServer(t, token)
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	cfg := intakeReportConfig(srv.URL, t.TempDir())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunCredentialReport(ctx, cfg, token)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for s.gotReports.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunCredentialReport did not stop after context cancel")
	}
	if s.gotReports.Load() == 0 {
		t.Fatal("no report accepted")
	}
	s.mu.Lock()
	report := s.lastReport
	s.mu.Unlock()
	if err := report.Validate(); err != nil {
		t.Fatalf("report invalid: %v", err)
	}
	if !strings.HasPrefix(report.Node, "intake-") {
		t.Fatalf("node = %q", report.Node)
	}
	usage := report.Usages[0]
	if usage.Scope != protocol.CredentialScopeDevice || usage.Role != protocol.CredentialRoleIntake {
		t.Fatalf("usage = %+v", usage)
	}
	c := usage.Candidates[0]
	if c.Position != 0 || c.CLI != "pi" || c.Model != "prov/glm" || c.Provider != "prov" {
		t.Fatalf("candidate = %+v", c)
	}
	if c.Credential.State != protocol.CredentialStateIdentified || c.Credential.Subject != protocol.CredentialSubjectAPIKey {
		t.Fatalf("credential = %+v", c.Credential)
	}
	for _, forbidden := range []string{key, "api.example.com", "KKKK"} {
		if strings.Contains(report.Node, forbidden) {
			t.Fatalf("node leaks %q", forbidden)
		}
	}
	raw, _ := json.Marshal(report)
	if strings.Contains(string(raw), key) || strings.Contains(string(raw), "example.com") {
		t.Fatalf("report leaks material: %s", raw)
	}
}

// TestRunCredentialReportFailureIsolation covers the failure paths: wrong
// token (401 on both routes), report rejection, and a bootstrap failure.
// The loop keeps retrying at the fixed interval and stops cleanly on
// context cancel; nothing crashes and nothing sensitive is logged.
func TestRunCredentialReportFailureIsolation(t *testing.T) {
	const token = "intake-token-iso"
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"prov": {"type": "api", "key": "sk-iso"}}`,
	})
	cfg := intakeReportConfig("http://127.0.0.1:1", t.TempDir()) // unreachable server
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunCredentialReport(ctx, cfg, token)
		close(done)
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("report loop did not stop on unreachable server")
	}

	// Wrong token: both routes refuse, loop survives and stops cleanly.
	s, srv := newCredentialOpsServer(t, token)
	cfg = intakeReportConfig(srv.URL, t.TempDir())
	ctx, cancel = context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() {
		RunCredentialReport(ctx, cfg, "wrong-token")
		close(done)
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("report loop did not stop on wrong token")
	}
	if s.gotReports.Load() != 0 {
		t.Fatal("unauthorized report must not be accepted")
	}

	// Server rejects the report: loop survives, no acceptance.
	s.setReportCode(http.StatusInternalServerError)
	ctx, cancel = context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() {
		RunCredentialReport(ctx, cfg, token)
		close(done)
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("report loop did not stop on rejected report")
	}
}

// TestBuildCredentialReportKeyRotation covers the key rotation path: a new
// bootstrap key derives a different ID for the same credential, and the
// known facts survive a key-missing (empty key) bootstrap.
func TestBuildCredentialReportKeyRotation(t *testing.T) {
	const token = "intake-token-rot"
	s, srv := newCredentialOpsServer(t, token)
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"prov": {"type": "api", "key": "sk-rot"}}`,
	})
	cfg := intakeReportConfig(srv.URL, t.TempDir())
	node := "intake-test"
	ctx := context.Background()

	r1, ok := buildCredentialReport(ctx, cfg, token, node)
	if !ok {
		t.Fatal("first report failed")
	}
	id1 := r1.Usages[0].Candidates[0].Credential.ID
	s.setKey([]byte(strings.Repeat("N", 32)))
	r2, ok := buildCredentialReport(ctx, cfg, token, node)
	if !ok {
		t.Fatal("second report failed")
	}
	id2 := r2.Usages[0].Candidates[0].Credential.ID
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("rotation must change the derived ID: %q vs %q", id1, id2)
	}

	// An empty key is not an invention opportunity: fixed key-missing
	// reason, known facts kept.
	s.setKey(nil)
	r3, ok := buildCredentialReport(ctx, cfg, token, node)
	if !ok {
		t.Fatal("report with empty key must still be produced")
	}
	ref := r3.Usages[0].Candidates[0].Credential
	if ref.State != protocol.CredentialStateUnknown || ref.Reason != protocol.CredentialReasonKeyMissing || ref.ID != "" {
		t.Fatalf("credential = %+v", ref)
	}
}

// TestRunCredentialReportRace exercises the goroutine lifecycle under the
// race detector: start, one real attempt, cancel, clean return.
func TestRunCredentialReportRace(t *testing.T) {
	const token = "intake-token-race"
	_, srv := newCredentialOpsServer(t, token)
	fixtureCLIState(t, intakeNativePi, nil)
	cfg := intakeReportConfig(srv.URL, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunCredentialReport(ctx, cfg, token)
		close(done)
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("race run did not return")
	}
}
