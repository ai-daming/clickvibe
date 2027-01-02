package node

// Issue #1193: the Runner's credential-identification reporting, driven
// through the real reporting-loop entry over a real local HTTP server
// speaking the operations-channel contract. Covered here: the device-scope
// role candidate order (command plus fallbacks, every slot recognized or
// unknown), project/identity projections through the Team's launch argv
// builder, the derived-ID correspondence, key-missing, read-failure,
// unconfigured, old-Server projections without tier evidence, the fixed
// node attribution headers, and the failure isolation of the loop.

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

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const runnerCredentialToken = "runner-token-e2e"

// runnerCredentialServer is a real local HTTP server speaking the Runner
// operations-channel contract: GET bootstrap and POST report behind Bearer
// CV_SERVER_TOKEN plus the Runner identity headers, exactly the routes the
// Server worker wires.
type runnerCredentialServer struct {
	gotReports  atomic.Int32
	mu          sync.Mutex
	lastReport  protocol.CredentialReport
	lastRunner  string
	lastName    string
	bootstrap   protocol.CredentialBootstrap
	reportCode  int
	serveEvents []func(w http.ResponseWriter, r *http.Request) bool
}

func newRunnerCredentialServer(t *testing.T, token string) (*runnerCredentialServer, *httptest.Server) {
	t.Helper()
	s := &runnerCredentialServer{reportCode: http.StatusOK}
	s.bootstrap.Key = []byte(strings.Repeat("K", 32))
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+protocol.CredentialBootstrapPath, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		bootstrap := s.bootstrap
		events := s.serveEvents
		s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		for _, ev := range events {
			if ev(w, r) {
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(bootstrap)
	})
	mux.HandleFunc("POST "+protocol.CredentialReportPath, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		code := s.reportCode
		s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var report protocol.CredentialReport
		if uerr := json.Unmarshal(body, &report); uerr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.lastReport = report
		s.lastRunner = r.Header.Get("X-ClickVibe-Runner-ID")
		s.lastName = r.Header.Get("X-ClickVibe-Runner-Name")
		s.mu.Unlock()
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

func (s *runnerCredentialServer) setBootstrap(b protocol.CredentialBootstrap) {
	s.mu.Lock()
	s.bootstrap = b
	s.mu.Unlock()
}

func (s *runnerCredentialServer) setReportCode(code int) {
	s.mu.Lock()
	s.reportCode = code
	s.mu.Unlock()
}

func (s *runnerCredentialServer) report() protocol.CredentialReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastReport
}

func (s *runnerCredentialServer) runnerHeaders() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastRunner, s.lastName
}

// runnerCredentialFixture writes a controlled Pi configuration source and
// points its env override at it: the same read-only boundary recognition
// uses in production, never a production login.
func runnerCredentialFixture(t *testing.T, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// clearRunnerCredentialEnv empties every documented provider API-key
// variable so ambient developer credentials cannot influence recognition.
func clearRunnerCredentialEnv(t *testing.T) {
	t.Helper()
	for _, name := range procenv.CredentialEnvNames() {
		t.Setenv(name, "")
	}
}

// runRunnerCredentialReportOnce runs the real loop entry until one report
// is accepted (or the deadline passes), then stops it.
func runRunnerCredentialReportOnce(t *testing.T, cfg Config, client *Client, s *runnerCredentialServer) protocol.CredentialReport {
	return runRunnerCredentialReportOnceQuota(t, cfg, client, s, nil)
}

// runRunnerCredentialReportOnceQuota runs the same real reporting loop
// with the quota collector injected: nil builds the production collector,
// a transport builds one whose provider calls ride the given transport.
func runRunnerCredentialReportOnceQuota(t *testing.T, cfg Config, client *Client, s *runnerCredentialServer, rt http.RoundTripper) protocol.CredentialReport {
	t.Helper()
	var qc *credrecog.QuotaCollector
	if rt != nil {
		qc = credrecog.NewQuotaCollectorWithTransport(rt)
	} else {
		qc = credrecog.NewQuotaCollector()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runCredentialReportLoop(ctx, cfg, client, qc)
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
		t.Fatal("runCredentialReportLoop did not stop after context cancel")
	}
	return s.report()
}

func runnerCredentialConfig(server string) Config {
	return Config{
		Server:  server,
		Runtime: "",
		Models:  pModelsFixture(),
	}
}

func pModelsFixture() protocol.Models {
	return protocol.Models{
		Lead:          []string{"pi", "--provider", "prov", "-m", "prov/glm"},
		Worker:        []string{"pi", "-m", "prov/glm"},
		Reviewer:      []string{"mywrapper", "-p"},
		LeadFallbacks: [][]string{{"pi", "--provider", "backup", "-m", "backup/glm"}},
		// The first entry repeats the primary command and the second entry
		// is listed twice: every device-scope and projected usage must fold
		// these into one deduplicated ordered sequence.
		WorkerFallbacks: [][]string{{"pi", "-m", "prov/glm"}, {"pi", "-m", "backup/glm"}, {"pi", "-m", "backup/glm"}},
	}
}

func TestRunnerCredentialReportEndToEnd(t *testing.T) {
	const apiKey = "sk-runner-e2e-secret"
	clearRunnerCredentialEnv(t)
	runnerCredentialFixture(t, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + apiKey + `"}, "backup": {"type": "api", "key": "sk-backup-key"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}, "backup": {"baseUrl": "https://backup.example.com/v1"}}}`,
	})
	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{
		Key: []byte(strings.Repeat("K", 32)),
		Projects: []protocol.CredentialProjectModels{{
			Project: "demo",
			Models: []protocol.CredentialIdentityModel{{
				Identity: "worker-1",
				Role:     protocol.CredentialRoleWorker,
				Scope:    protocol.CredentialScopeIdentity,
				Model:    &protocol.IdentityModel{CLI: "pi", Model: "prov/glm"},
			}},
		}},
	})
	cfg := runnerCredentialConfig(srv.URL)
	cfg.Runtime = t.TempDir()
	cfg.Name = "runner-a"
	client := NewClient(srv.URL, runnerCredentialToken, "", cfg.Runtime)
	client.setRunner(cfg)

	report := runRunnerCredentialReportOnce(t, cfg, client, s)
	if err := report.Validate(); err != nil {
		t.Fatalf("report invalid: %v", err)
	}
	want := RunnerID(cfg.Runtime)
	if report.Node != want {
		t.Fatalf("node = %q, want the stable runner id %q", report.Node, want)
	}
	if id, name := s.runnerHeaders(); id != want || name == "" {
		t.Fatalf("runner headers = %q/%q, want id %q and a name", id, name, want)
	}

	// Device scope: lead primary + fallback, in configured order. The
	// worker's fallback list repeats the primary and itself; the dedup that
	// the launch path applies must collapse it to two real slots.
	var lead *protocol.CredentialUsage
	for i := range report.Usages {
		u := report.Usages[i]
		if u.Scope == protocol.CredentialScopeDevice && u.Role == protocol.CredentialRoleLead {
			lead = &report.Usages[i]
		}
	}
	if lead == nil {
		t.Fatalf("no device lead usage: %s", mustJSON(t, report))
	}
	if len(lead.Candidates) != 2 {
		t.Fatalf("lead candidates = %d, want the command plus the fallback", len(lead.Candidates))
	}
	key := s.bootstrap.Key
	service := protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "prov", BaseURL: "https://api.example.com/v1"}
	wantID, err := protocol.DeriveCredentialID(key, service, protocol.CredentialSubjectAPIKey, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	primary := lead.Candidates[0]
	if primary.Position != 0 || primary.Model != "prov/glm" || primary.CLI != "pi" || primary.Provider != "prov" {
		t.Fatalf("primary candidate = %s", mustJSON(t, primary))
	}
	if primary.Credential.State != protocol.CredentialStateIdentified || primary.Credential.ID != wantID {
		t.Fatalf("primary credential = %s, want identified with the derived ID", mustJSON(t, primary.Credential))
	}
	// A different key in the same role stays a distinct credential.
	backup := lead.Candidates[1]
	if backup.Position != 1 || backup.Credential.State != protocol.CredentialStateIdentified {
		t.Fatalf("backup candidate = %s, want an identified second slot", mustJSON(t, backup))
	}
	if backup.Credential.ID == wantID {
		t.Fatal("a different key derived the same credential ID")
	}
	worker := deviceUsage(t, report, protocol.CredentialRoleWorker)
	if len(worker.Candidates) != 2 {
		t.Fatalf("worker device candidates = %d, want the primary plus one fallback after dedup: %s",
			len(worker.Candidates), mustJSON(t, worker.Candidates))
	}
	if worker.Candidates[1].Model != "backup/glm" || worker.Candidates[1].Position != 1 {
		t.Fatalf("worker fallback candidate = %s, want the deduplicated backup at position 1", mustJSON(t, worker.Candidates[1]))
	}

	// Project/identity scope: the projection's winning tier and pairing.
	var projected *protocol.CredentialUsage
	for i := range report.Usages {
		u := report.Usages[i]
		if u.Project == "demo" && u.Identity == "worker-1" {
			projected = &report.Usages[i]
		}
	}
	if projected == nil {
		t.Fatalf("no projected usage: %s", mustJSON(t, report))
	}
	if projected.Scope != protocol.CredentialScopeIdentity {
		t.Fatalf("projected scope = %q, want identity", projected.Scope)
	}
	if len(projected.Candidates) != 3 || projected.Candidates[0].Credential.State != protocol.CredentialStateIdentified {
		t.Fatalf("projected candidate = %s, want the primary plus its role fallbacks after dedup", mustJSON(t, projected))
	}
	if projected.Candidates[0].Credential.ID != wantID {
		t.Fatal("the same key under another role derived a different ID")
	}
	for i, wantModel := range []string{"prov/glm", "backup/glm"} {
		c := projected.Candidates[i+1]
		if c.Position != i+1 || c.Model != wantModel || c.CLI != "pi" {
			t.Fatalf("projected fallback slot %d = %s, want the configured fallback in order", i+1, mustJSON(t, c))
		}
	}
}

// TestRunnerCredentialReportProjectedFallbackAndDuplicates pins the real
// launch sequence for a projected identity: the identity override is the
// primary, the role's fallbacks follow it in configured order, and both
// a fallback repeating the primary and repeated fallback entries collapse
// to their first slot — the same fold the Team's launch path applies.
func TestRunnerCredentialReportProjectedFallbackAndDuplicates(t *testing.T) {
	clearRunnerCredentialEnv(t)
	runnerCredentialFixture(t, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "sk-proj-fb"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}, "backup": {"baseUrl": "https://backup.example.com/v1"}}}`,
	})
	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{
		Key: []byte(strings.Repeat("K", 32)),
		Projects: []protocol.CredentialProjectModels{{
			Project: "demo",
			Models: []protocol.CredentialIdentityModel{
				// Identity-level override: primary prov/glm, and the role's fallbacks
				// follow it in configured order. The short fallback repeating the
				// override's model is a different real command (a different argv, a
				// distinct launch), while the twice-listed backup entry collapses to
				// one slot.
				{Identity: "worker-1", Role: protocol.CredentialRoleWorker,
					Scope: protocol.CredentialScopeIdentity,
					Model: &protocol.IdentityModel{CLI: "pi", Model: "prov/glm"}},
				// Project-level override naming the fallback's model: the
				// override is the primary and the role fallbacks follow it;
				// the twice-listed backup entry collapses to one slot.
				{Identity: "worker-2", Role: protocol.CredentialRoleWorker,
					Scope: protocol.CredentialScopeProject,
					Model: &protocol.IdentityModel{CLI: "pi", Model: "backup/glm"}},
			},
		}},
	})
	cfg := runnerCredentialConfig(srv.URL)
	client := NewClient(srv.URL, runnerCredentialToken, "", "")
	report := runRunnerCredentialReportOnce(t, cfg, client, s)
	if err := report.Validate(); err != nil {
		t.Fatalf("report invalid: %v", err)
	}
	byIdentity := map[string]*protocol.CredentialUsage{}
	for i := range report.Usages {
		u := &report.Usages[i]
		if u.Project == "demo" {
			byIdentity[u.Identity] = u
		}
	}
	w1 := byIdentity["worker-1"]
	if w1 == nil || w1.Scope != protocol.CredentialScopeIdentity {
		t.Fatalf("worker-1 usage = %s, want the identity-scoped projection", mustJSON(t, w1))
	}
	if len(w1.Candidates) != 3 {
		t.Fatalf("worker-1 candidates = %d, want the override primary plus the ordered fallbacks after dedup: %s",
			len(w1.Candidates), mustJSON(t, w1.Candidates))
	}
	if w1.Candidates[0].Position != 0 || w1.Candidates[0].Model != "prov/glm" ||
		w1.Candidates[0].Credential.State != protocol.CredentialStateIdentified {
		t.Fatalf("worker-1 primary = %s, want the identified identity override", mustJSON(t, w1.Candidates[0]))
	}
	for i, want := range []struct{ model, provider string }{{"prov/glm", "prov"}, {"backup/glm", "backup"}} {
		c := w1.Candidates[i+1]
		if c.Position != i+1 || c.Model != want.model || c.Provider != want.provider || c.CLI != "pi" {
			t.Fatalf("worker-1 fallback %d = %s, want the configured fallback in order", i+1, mustJSON(t, c))
		}
	}
	if w1.Candidates[2].Credential.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("worker-1 backup credential = %s, want the real unconfigured backup slot", mustJSON(t, w1.Candidates[2].Credential))
	}
	// The twice-listed backup fallback collapses to one slot, so the
	// project override's primary stays the only candidate.
	w2 := byIdentity["worker-2"]
	if w2 == nil || w2.Scope != protocol.CredentialScopeProject {
		t.Fatalf("worker-2 usage = %s, want the project-scoped projection", mustJSON(t, w2))
	}
	if len(w2.Candidates) != 3 || w2.Candidates[0].Position != 0 || w2.Candidates[0].Model != "backup/glm" {
		t.Fatalf("worker-2 candidates = %s, want the override primary and the ordered fallbacks", mustJSON(t, w2.Candidates))
	}
	if w2.Candidates[1].Model != "prov/glm" || w2.Candidates[2].Model != "backup/glm" {
		t.Fatalf("worker-2 fallback order = %s, want prov then the single deduplicated backup", mustJSON(t, w2.Candidates[1:]))
	}
}

func TestRunnerCredentialReportKeyMissingKeepsFacts(t *testing.T) {
	clearRunnerCredentialEnv(t)
	runnerCredentialFixture(t, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "sk-x"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{Key: []byte("short")})
	cfg := runnerCredentialConfig(srv.URL)
	client := NewClient(srv.URL, runnerCredentialToken, "", "")
	report := runRunnerCredentialReportOnce(t, cfg, client, s)
	if err := report.Validate(); err != nil {
		t.Fatalf("report invalid: %v", err)
	}
	lead := deviceUsage(t, report, protocol.CredentialRoleLead)
	cand := lead.Candidates[0]
	if cand.Model != "prov/glm" || cand.CLI != "pi" || cand.Provider != "prov" {
		t.Fatalf("candidate lost its known facts: %s", mustJSON(t, cand))
	}
	if cand.Credential.State != protocol.CredentialStateUnknown || cand.Credential.Reason != protocol.CredentialReasonKeyMissing {
		t.Fatalf("credential = %s, want unknown/key-missing", mustJSON(t, cand.Credential))
	}
}

func TestRunnerCredentialReportReadFailedAndUnsupported(t *testing.T) {
	clearRunnerCredentialEnv(t)
	runnerCredentialFixture(t, map[string]string{
		"models.json": `{"providers":`, // unparseable
	})
	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	cfg := runnerCredentialConfig(srv.URL)
	client := NewClient(srv.URL, runnerCredentialToken, "", "")
	report := runRunnerCredentialReportOnce(t, cfg, client, s)
	lead := deviceUsage(t, report, protocol.CredentialRoleLead)
	if lead.Candidates[0].Credential.State != protocol.CredentialStateUnknown ||
		lead.Candidates[0].Credential.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("unreadable configuration = %s, want unknown/read-failed", mustJSON(t, lead.Candidates[0].Credential))
	}
	reviewer := deviceUsage(t, report, protocol.CredentialRoleReviewer)
	if reviewer.Candidates[0].Credential.Reason != protocol.CredentialReasonUnsupported {
		t.Fatalf("an unrecognized CLI = %s, want unknown/unsupported", mustJSON(t, reviewer.Candidates[0].Credential))
	}
}

func TestRunnerCredentialReportUnconfigured(t *testing.T) {
	clearRunnerCredentialEnv(t)
	runnerCredentialFixture(t, map[string]string{}) // nothing configured at all
	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	cfg := runnerCredentialConfig(srv.URL)
	client := NewClient(srv.URL, runnerCredentialToken, "", "")
	report := runRunnerCredentialReportOnce(t, cfg, client, s)
	worker := deviceUsage(t, report, protocol.CredentialRoleWorker)
	if worker.Candidates[0].Credential.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("empty configuration = %s, want unconfigured", mustJSON(t, worker.Candidates[0].Credential))
	}
}

func TestRunnerCredentialReportOldServerKeepsUnknownScope(t *testing.T) {
	clearRunnerCredentialEnv(t)
	runnerCredentialFixture(t, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "sk-old"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	// An older Server: the projection carries no scope and no solved model.
	s.setBootstrap(protocol.CredentialBootstrap{
		Key: []byte(strings.Repeat("K", 32)),
		Projects: []protocol.CredentialProjectModels{{
			Project: "demo",
			Models: []protocol.CredentialIdentityModel{
				{Identity: "w1", Role: protocol.CredentialRoleWorker},
				{Identity: "w2", Role: protocol.CredentialRoleWorker,
					Model: &protocol.IdentityModel{CLI: "pi", Model: "prov/glm"}},
			},
		}},
	})
	cfg := runnerCredentialConfig(srv.URL)
	client := NewClient(srv.URL, runnerCredentialToken, "", "")
	report := runRunnerCredentialReportOnce(t, cfg, client, s)
	found := 0
	for _, u := range report.Usages {
		if u.Project != "demo" {
			continue
		}
		found++
		if u.Scope != protocol.CredentialScopeUnknown {
			t.Fatalf("a projection without tier evidence = scope %q, want explicit unknown", u.Scope)
		}
		if u.Identity != "w1" && u.Identity != "w2" {
			t.Fatalf("projected pairing lost: %s", mustJSON(t, u))
		}
		if u.Identity == "w1" {
			if len(u.Candidates) != 1 || u.Candidates[0].Credential.State != protocol.CredentialStateUnknown ||
				u.Candidates[0].Credential.Reason != protocol.CredentialReasonUnrecognized {
				t.Fatalf("unsolved projection slot = %s, want one unknown slot", mustJSON(t, u.Candidates))
			}
		}
	}
	if found != 2 {
		t.Fatalf("projected usages = %d, want both ordered projections", found)
	}
}

func TestRunnerCredentialReportFailureIsolation(t *testing.T) {
	clearRunnerCredentialEnv(t)
	runnerCredentialFixture(t, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "sk-iso"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setReportCode(http.StatusInternalServerError)
	cfg := runnerCredentialConfig(srv.URL)
	client := NewClient(srv.URL, runnerCredentialToken, "", "")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunCredentialReport(ctx, cfg, client)
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for s.gotReports.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunCredentialReport did not stop after context cancel")
	}
	if s.gotReports.Load() != 0 {
		t.Fatal("a rejected report was counted as accepted")
	}

	// The next attempt after the failure succeeds: the loop keeps going.
	s.setReportCode(http.StatusOK)
	report := runRunnerCredentialReportOnce(t, cfg, client, s)
	if err := report.Validate(); err != nil {
		t.Fatalf("retry report invalid: %v", err)
	}
	lead := deviceUsage(t, report, protocol.CredentialRoleLead)
	if lead.Candidates[0].Credential.State != protocol.CredentialStateIdentified {
		t.Fatalf("retry lost the identification: %s", mustJSON(t, lead.Candidates[0].Credential))
	}
}

func TestRunnerCredentialReportCarriesNoMaterial(t *testing.T) {
	const apiKey = "sk-redaction-secret"
	clearRunnerCredentialEnv(t)
	runnerCredentialFixture(t, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + apiKey + `"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	cfg := runnerCredentialConfig(srv.URL)
	client := NewClient(srv.URL, runnerCredentialToken, "", "")
	report := runRunnerCredentialReportOnce(t, cfg, client, s)
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	key := s.bootstrap.Key
	for _, forbidden := range []string{apiKey, "api.example.com", "sk-", string(key)} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("report leaks %q: %s", forbidden, raw)
		}
	}
}

// deviceUsage finds the device-scope usage of one role.
func deviceUsage(t *testing.T, report protocol.CredentialReport, role string) *protocol.CredentialUsage {
	t.Helper()
	for i := range report.Usages {
		u := report.Usages[i]
		if u.Scope == protocol.CredentialScopeDevice && u.Role == role {
			return &report.Usages[i]
		}
	}
	t.Fatalf("no device usage for role %s: %s", role, mustJSON(t, report))
	return nil
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
