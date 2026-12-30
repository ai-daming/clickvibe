package node

// Issue #1132 transport tests: the runtime-missing degradation and the
// heartbeat-paths support negotiation, run against httptest Servers
// standing in for old and new Servers. Mock boundary: the wire behavior
// goes through the real Client.send path; Server answers are hand-written,
// not the Server binary.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// runtimeMissingSnapshot is a heartbeat snapshot whose capability block
// and remote path report carry runtime-missing where the probe would.
func runtimeMissingSnapshot() p.RunnerSnapshot {
	snap := capabilitySnapshot()
	snap.Capabilities.CLITools = []p.CLIToolObservation{
		{Name: p.CLIToolPi, State: p.ObservationUnavailable, Reason: p.CLIReasonRuntimeMissing,
			Sandbox: &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonRuntimeMissing}},
	}
	snap.Capabilities.CustomPaths = []p.PathObservation{
		{Kind: p.PathKindCLI, Index: 0, State: p.ObservationUnavailable, Reason: p.CLIReasonRuntimeMissing},
	}
	snap.PathsSupport = p.PathPushSupportV1
	snap.RemotePaths = &p.RemotePathReport{Revision: 7, Results: []p.PathObservation{
		{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationUnavailable, Reason: p.CLIReasonRuntimeMissing},
	}}
	return snap
}

// heartbeatTestServer scripts the heartbeat-paths and fallback routes,
// recording the reason tokens each received body carries.
type reasonRecordingServer struct {
	pathsStatus   int          // heartbeat-paths answer status
	pathsMarker   string       // cli_reason_support in the answer
	pathsBeats    atomic.Int64 // definitive answers given
	capsReasons   atomic.Value // []string reasons seen on heartbeat-capabilities
	legacyReasons atomic.Value // []string reasons seen on the legacy heartbeat
	legacyBeats   atomic.Int64
	capsResponse  func(w http.ResponseWriter) // optional scripted answer for the caps route
}

func (s *reasonRecordingServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/heartbeat-paths":
			b, _ := io.ReadAll(r.Body)
			var snap p.RunnerSnapshot
			if json.Unmarshal(b, &snap) == nil {
				s.capsReasons.Store(collectReasonTokens(snap))
			}
			s.pathsBeats.Add(1)
			if s.pathsStatus == 0 {
				s.pathsStatus = http.StatusOK
			}
			w.WriteHeader(s.pathsStatus)
			if s.pathsStatus == http.StatusOK {
				down := p.HeartbeatPathsResponse{CLIReasonSupport: s.pathsMarker}
				if s.pathsMarker == "" {
					down.CLIReasonSupport = ""
				}
				_, _ = w.Write([]byte(`{"cli_reason_support":"` + s.pathsMarker + `"}`))
			}
		case "/api/v1/exec/heartbeat-capabilities":
			b, _ := io.ReadAll(r.Body)
			var snap p.RunnerSnapshot
			if json.Unmarshal(b, &snap) == nil {
				s.capsReasons.Store(collectReasonTokens(snap))
			}
			if s.capsResponse != nil {
				s.capsResponse(w)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/api/v1/exec/heartbeat":
			s.legacyBeats.Add(1)
			b, _ := io.ReadAll(r.Body)
			var snap p.RunnerSnapshot
			if json.Unmarshal(b, &snap) == nil {
				s.legacyReasons.Store(collectReasonTokens(snap))
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// collectReasonTokens gathers every state/reason token a snapshot body
// carries, so a test can assert exactly which vocabulary went on the wire.
func collectReasonTokens(snap p.RunnerSnapshot) []string {
	var out []string
	add := func(reason string) {
		if reason != "" {
			out = append(out, reason)
		}
	}
	if snap.Capabilities != nil {
		for _, o := range snap.Capabilities.CLITools {
			add(o.Reason)
			if o.Sandbox != nil {
				add(o.Sandbox.Reason)
			}
		}
		for _, o := range snap.Capabilities.CustomPaths {
			add(o.Reason)
		}
	}
	if snap.RemotePaths != nil {
		for _, o := range snap.RemotePaths.Results {
			add(o.Reason)
		}
	}
	return out
}

func containsReason(tokens []string, want string) bool {
	for _, tok := range tokens {
		if tok == want {
			return true
		}
	}
	return false
}

func TestRuntimeMissingDegradesUntilServerProvesSupport(t *testing.T) {
	s := &reasonRecordingServer{}
	srv := s.start(t)
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})

	// First beat: support unproven — everything degrades to
	// sandbox-refused on the wire, while the Runner's own snapshot keeps
	// its original values.
	snap := runtimeMissingSnapshot()
	if err := c.sendHeartbeat(t.Context(), snap); err != nil {
		t.Fatalf("first beat: %v", err)
	}
	tokens, _ := s.capsReasons.Load().([]string)
	if !containsReason(tokens, p.CLIReasonSandboxRefused) || containsReason(tokens, p.CLIReasonRuntimeMissing) {
		t.Fatalf("unproven first beat must degrade runtime-missing on the wire, got %v", tokens)
	}
	if snap.Capabilities.CLITools[0].Reason != p.CLIReasonRuntimeMissing ||
		snap.RemotePaths.Results[0].Reason != p.CLIReasonRuntimeMissing {
		t.Fatal("the caller's snapshot must keep its original values after a degraded beat")
	}
	if c.cliReasonSupport.Load() {
		t.Fatal("a marker-less answer must not prove support")
	}

	// Second beat, still unproven: degraded again, no state leaks.
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("second beat: %v", err)
	}
	tokens, _ = s.capsReasons.Load().([]string)
	if containsReason(tokens, p.CLIReasonRuntimeMissing) {
		t.Fatalf("still-unproven beats must keep degrading, got %v", tokens)
	}

	// The Server declares support: the answer of the third beat proves it
	// (that beat was already sent degraded — one bounded rewrite per beat,
	// no re-send), so the fourth beat reports the real reason.
	s.pathsMarker = p.CLIREasonsSupportRuntimeMissing
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("third beat: %v", err)
	}
	if !c.cliReasonSupport.Load() {
		t.Fatal("the declared marker must prove support")
	}
	tokens, _ = s.capsReasons.Load().([]string)
	if containsReason(tokens, p.CLIReasonRuntimeMissing) {
		t.Fatalf("the proving beat itself was already sent degraded, got %v", tokens)
	}
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("fourth beat: %v", err)
	}
	tokens, _ = s.capsReasons.Load().([]string)
	if !containsReason(tokens, p.CLIReasonRuntimeMissing) || containsReason(tokens, p.CLIReasonSandboxRefused) {
		t.Fatalf("proven beats must report runtime-missing verbatim, got %v", tokens)
	}

	// A later definitive answer without the marker — a downgraded Server —
	// withdraws the proof and the degradation resumes from the next beat.
	s.pathsMarker = ""
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("fifth beat: %v", err)
	}
	if c.cliReasonSupport.Load() {
		t.Fatal("a marker-less answer must withdraw a proven support")
	}
	tokens, _ = s.capsReasons.Load().([]string)
	if !containsReason(tokens, p.CLIReasonRuntimeMissing) {
		t.Fatalf("the withdrawal beat was still proven at compose time, got %v", tokens)
	}
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("sixth beat: %v", err)
	}
	tokens, _ = s.capsReasons.Load().([]string)
	if containsReason(tokens, p.CLIReasonRuntimeMissing) {
		t.Fatalf("after a downgrade the beat must degrade again, got %v", tokens)
	}
}

func TestRuntimeMissingOldServer404FallsBackDegraded(t *testing.T) {
	// Old Server: no heartbeat-paths route (definitive 404, nothing
	// stored), capabilities route alive.
	s := &reasonRecordingServer{capsResponse: func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }}
	srv := s.start(t)
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("beat: %v", err)
	}
	if c.cliReasonSupport.Load() {
		t.Fatal("an old Server can never prove runtime-missing support")
	}
	tokens, _ := s.capsReasons.Load().([]string)
	// The fallback capabilities beat carries the degraded vocabulary.
	if containsReason(tokens, p.CLIReasonRuntimeMissing) || !containsReason(tokens, p.CLIReasonSandboxRefused) {
		t.Fatalf("fallback beat must carry the degraded reason, got %v", tokens)
	}
	if s.legacyBeats.Load() != 0 {
		t.Fatalf("a live capabilities route must not fall through to the legacy heartbeat, legacy=%d", s.legacyBeats.Load())
	}
}

func TestRuntimeMissingProvenThen404FallbackRegeneratesDegraded(t *testing.T) {
	// A proven Runner meets a Server that was replaced with an old one at
	// the same path: heartbeat-paths answers the definitive 404, both the
	// capabilities route and the legacy heartbeat still answer. The proof
	// is withdrawn inside the beat, and the fallback routes below it must
	// travel on the freshly unproven state — never on the snapshot that
	// was composed while the support was still proven.
	caps404 := atomic.Bool{}
	capsStatus := func() int {
		if caps404.Load() {
			return http.StatusNotFound
		}
		return http.StatusOK
	}
	s := &reasonRecordingServer{capsResponse: func(w http.ResponseWriter) { w.WriteHeader(capsStatus()) }}
	srv := s.start(t)
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})

	// Beat 1: the Server proves support and the next beats report the real
	// reason.
	s.pathsMarker = p.CLIREasonsSupportRuntimeMissing
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("proving beat: %v", err)
	}
	if !c.cliReasonSupport.Load() {
		t.Fatal("setup: the marker must prove support")
	}
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("proven beat: %v", err)
	}
	tokens, _ := s.capsReasons.Load().([]string)
	if !containsReason(tokens, p.CLIReasonRuntimeMissing) {
		t.Fatalf("setup: the proven beat must report runtime-missing, got %v", tokens)
	}

	// Beat 3: the same Server now answers heartbeat-paths with the old
	// Server's definitive 404 while still proving at compose time. Its
	// capabilities fallback must already be degraded — the withdrawal
	// applies to this same beat's fallback routes.
	caps404.Store(false)
	s.pathsStatus = http.StatusNotFound
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("404 beat: %v", err)
	}
	if c.cliReasonSupport.Load() {
		t.Fatal("the definitive 404 must withdraw the proof")
	}
	tokens, _ = s.capsReasons.Load().([]string)
	if containsReason(tokens, p.CLIReasonRuntimeMissing) || !containsReason(tokens, p.CLIReasonSandboxRefused) {
		t.Fatalf("the same beat's capabilities fallback must be regenerated degraded, got %v", tokens)
	}

	// Beat 4: the capabilities route is old too (definitive 404) and the
	// beat lands on the legacy heartbeat — the legacy strict decoder must
	// never see runtime-missing on this beat either.
	caps404.Store(true)
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("legacy beat: %v", err)
	}
	tokens, _ = s.legacyReasons.Load().([]string)
	if containsReason(tokens, p.CLIReasonRuntimeMissing) || len(tokens) != 0 {
		t.Fatalf("the legacy fallback strips the capability block entirely, got %v", tokens)
	}
	if s.legacyBeats.Load() != 1 {
		t.Fatalf("legacy beats = %d, want 1", s.legacyBeats.Load())
	}
}

func TestRuntimeMissingExplicit4xxThenNextBeatRecovers(t *testing.T) {
	// A Server replaced by an older one that answers heartbeat-paths with
	// an explicit non-404 4xx refusal: the proof is withdrawn, the beat's
	// error surfaces (no blind in-place retry), the paths route is not
	// marked unsupported, and the next beat retries it and re-proves
	// support from the upgraded Server's marker.
	s := &reasonRecordingServer{}
	srv := s.start(t)
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})

	// Proven first.
	s.pathsMarker = p.CLIREasonsSupportRuntimeMissing
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("proving beat: %v", err)
	}
	if !c.cliReasonSupport.Load() {
		t.Fatal("setup: the marker must prove support")
	}

	// An explicit typed refusal: nothing was stored, nothing is retried
	// inside the beat.
	s.pathsStatus = http.StatusGone
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err == nil {
		t.Fatal("an explicit 4xx refusal must surface as an error")
	}
	if c.cliReasonSupport.Load() {
		t.Fatal("the explicit refusal must withdraw the proof")
	}
	if c.pathsRouteUnsupported.Load() {
		t.Fatal("an explicit non-404 4xx must not mark the paths route unsupported")
	}

	// The next beat retries the same paths route, answers with the marker,
	// and re-proves support — recovery without any Runner restart.
	s.pathsStatus = http.StatusOK
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("re-proving beat: %v", err)
	}
	if !c.cliReasonSupport.Load() {
		t.Fatal("the marker-bearing answer must re-prove support")
	}
	tokens, _ := s.capsReasons.Load().([]string)
	if containsReason(tokens, p.CLIReasonRuntimeMissing) {
		t.Fatalf("the re-proving beat itself was still unproven at compose time, got %v", tokens)
	}
	if err := c.sendHeartbeat(t.Context(), runtimeMissingSnapshot()); err != nil {
		t.Fatalf("recovered beat: %v", err)
	}
	tokens, _ = s.capsReasons.Load().([]string)
	if !containsReason(tokens, p.CLIReasonRuntimeMissing) {
		t.Fatalf("the recovered beat must report runtime-missing verbatim, got %v", tokens)
	}
	if s.legacyBeats.Load() != 0 {
		t.Fatalf("a live paths route must never reach the legacy heartbeat, legacy=%d", s.legacyBeats.Load())
	}
}

func TestRuntimeMissingUnknownOutcomeKeepsProofAndNeverRetries(t *testing.T) {
	// First: prove support with a good answer.
	var prove atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/heartbeat-paths" && prove.CompareAndSwap(false, true) {
			_, _ = w.Write([]byte(`{"cli_reason_support":"` + p.CLIREasonsSupportRuntimeMissing + `"}`))
			return
		}
		// Result unknown: the connection drops before an answer.
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
		t.Fatalf("proving beat: %v", err)
	}
	if !c.cliReasonSupport.Load() {
		t.Fatal("setup: the marker must prove support")
	}
	// An unknown outcome neither withdraws the proof nor retries in place.
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err == nil {
		t.Fatal("unknown outcome must surface as an error")
	}
	if !c.cliReasonSupport.Load() {
		t.Fatal("an unknown outcome must not withdraw the support proof")
	}
}

func TestCliReasonsSnapshotDegradesWithoutMutatingPublishedState(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	snap := runtimeMissingSnapshot()

	got := c.cliReasonsSnapshot(snap)
	if got == snap {
		t.Fatal("an unproven degrade must return the snapshot copy path")
	}
	if got.Capabilities.CLITools[0].Reason != p.CLIReasonSandboxRefused ||
		got.Capabilities.CLITools[0].Sandbox.Reason != p.CLIReasonSandboxRefused ||
		got.Capabilities.CustomPaths[0].Reason != p.CLIReasonSandboxRefused ||
		got.RemotePaths.Results[0].Reason != p.CLIReasonSandboxRefused {
		t.Fatalf("degraded snapshot carries wrong reasons: %+v %+v", got.Capabilities, got.RemotePaths)
	}
	// The published pass and the caller's snapshot stay byte-for-byte.
	if snap.Capabilities.CLITools[0].Reason != p.CLIReasonRuntimeMissing ||
		snap.RemotePaths.Results[0].Reason != p.CLIReasonRuntimeMissing {
		t.Fatalf("input mutated: %+v", snap)
	}
	// Proven support: the snapshot travels as-is, no copy, no rewrite.
	c.cliReasonSupport.Store(true)
	got = c.cliReasonsSnapshot(snap)
	if got.Capabilities.CLITools[0].Reason != p.CLIReasonRuntimeMissing {
		t.Fatal("proven support must report the real reason")
	}
	if got.Capabilities != snap.Capabilities || got.RemotePaths != snap.RemotePaths {
		t.Fatal("proven support must not copy the blocks")
	}
}

func TestCliReasonsProofValidation(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	// An unknown marker is a Server-side defect: support stays unproven.
	c.cliReasonsProof(&p.HeartbeatPathsResponse{CLIReasonSupport: "future"}, true)
	if c.cliReasonSupport.Load() {
		t.Fatal("an unknown marker must read as support not proven")
	}
	// An unknown outcome never moves the proof.
	c.cliReasonsProof(nil, false)
	if c.cliReasonSupport.Load() {
		t.Fatal("an unknown outcome must not move the proof")
	}
	// A definitive answer without a downlink withdraws the proof.
	c.cliReasonSupport.Store(true)
	c.cliReasonsProof(nil, true)
	if c.cliReasonSupport.Load() {
		t.Fatal("a definitive marker-less answer must withdraw the proof")
	}
}

// compile-time sanity: the fixture stays representative.
var _ = time.Now
