package server

// Issue #1085: the /api/status Web projection of the shared runtime
// capability fact. A project that imposes a resolved model requirement
// carries the fact (healthy, blocked or recovered); a project without one
// keeps the exact old envelope, and a failed fact read degrades to a
// bounded redacted diagnostic instead of a fabricated verdict.

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func webStatusProjects(t *testing.T, h http.Handler) []projectView {
	t.Helper()
	w := statusGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatalf("GET /api/status: %d %s", w.Code, w.Body.String())
	}
	var view struct {
		Projects []projectView `json:"projects"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	return view.Projects
}

func webProject(t *testing.T, h http.Handler, name string) projectView {
	t.Helper()
	for _, pv := range webStatusProjects(t, h) {
		if pv.Name == name {
			return pv
		}
	}
	t.Fatalf("project %q not in /api/status", name)
	return projectView{}
}

// TestWebStatusCapabilityDefaultCompatibility1085: a project that imposes no
// resolved model requirement exposes no runtime_capability field at all, so
// existing consumers of the plain envelope see no change.
func TestWebStatusCapabilityDefaultCompatibility1085(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)
	_ = s
	pv := webProject(t, h, "demo")
	if pv.RuntimeCapability != nil {
		t.Fatalf("unexpected runtime_capability without requirements: %+v", pv.RuntimeCapability)
	}
	// The wire form must omit the key entirely, not emit a null/empty one.
	var raw struct {
		Projects []json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(statusGet(h, "admin", "pass").Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, pRaw := range raw.Projects {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(pRaw, &obj); err != nil {
			t.Fatal(err)
		}
		if string(obj["name"]) == `"demo"` {
			if _, ok := obj["runtime_capability"]; ok {
				t.Fatalf("runtime_capability present on wire without requirements: %s", pRaw)
			}
			return
		}
	}
	t.Fatal("demo project not on the wire")
}

// TestWebStatusCapabilityHealthyBlockedRecovered1085 walks the full Web
// projection lifecycle through the real HTTP endpoint: healthy with a
// satisfied requirement, blocked when no online Runner fits, and recovered
// when the Runner comes back — with stable requirements, per-Runner
// diagnostics and a signature that changes only with the facts.
func TestWebStatusCapabilityHealthyBlockedRecovered1085(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)
	const runnerID = "1111111111111111"
	addCapableRunner(t, s, runnerID, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}

	// Healthy: requirement present, satisfied, never blocked.
	pv := webProject(t, h, "demo")
	rc := pv.RuntimeCapability
	if rc == nil || rc.Error != nil || rc.Blocked || len(rc.Requirements) == 0 {
		t.Fatalf("healthy fact: %+v", rc)
	}
	if len(rc.Runners) != 1 || !rc.Runners[0].Satisfied || !rc.Runners[0].Online || len(rc.Runners[0].Diagnostics) != 0 {
		t.Fatalf("healthy runners: %+v", rc.Runners)
	}
	healthySig := rc.Signature
	if healthySig == "" {
		t.Fatal("healthy fact must carry a signature")
	}

	// Blocked: the only Runner goes offline with a stale incompatible
	// capability block; the fact reports the requirement, the offline
	// Runner's redacted diagnostic and blocked=true.
	runtimeOfflineRunner(t, s, runnerID)
	s.runnersMu.Lock()
	rec := s.runners[runnerID]
	rec.snap.Capabilities = fullCLICaps(map[string][]string{p.CLIToolClaude: {"claude-y"}})
	s.runners[runnerID] = rec
	s.runnersMu.Unlock()
	pv = webProject(t, h, "demo")
	rc = pv.RuntimeCapability
	if rc == nil || !rc.Blocked || rc.Error != nil {
		t.Fatalf("blocked fact: %+v", rc)
	}
	if len(rc.Runners) != 1 || rc.Runners[0].Satisfied || rc.Runners[0].Online {
		t.Fatalf("blocked runners: %+v", rc.Runners)
	}
	d, ok := runtimeDiagnosticFor(rc.Runners[0].Diagnostics, "", RuntimeCapabilityReasonRunnerOffline)
	if !ok || d.Message == "" {
		t.Fatalf("offline diagnostic: %+v", d)
	}
	blockedSig := rc.Signature
	if blockedSig == healthySig {
		t.Fatal("blocked fact must have a new signature")
	}

	// Recovered: the Runner returns online and capable — blocked clears on
	// the next read with no manual cleanup, and the signature moves again.
	runtimeOnlineRunner(t, s, runnerID)
	s.runnersMu.Lock()
	rec = s.runners[runnerID]
	rec.snap.Capabilities = fullCLICaps(map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	s.runners[runnerID] = rec
	s.runnersMu.Unlock()
	pv = webProject(t, h, "demo")
	rc = pv.RuntimeCapability
	if rc == nil || rc.Blocked || rc.Error != nil || len(rc.Runners) != 1 || !rc.Runners[0].Satisfied {
		t.Fatalf("recovered fact: %+v", rc)
	}
	if rc.Signature == blockedSig {
		t.Fatal("recovered fact must have a new signature")
	}
}

// TestWebStatusCapabilityDiagnosticRedaction1085: an incompatible Runner's
// capability block can never push a credential or free-form path into the
// projected diagnostic.
func TestWebStatusCapabilityDiagnosticRedaction1085(t *testing.T) {
	t.Parallel()
	s, h, _, _, _ := modelEnv(t)
	const runnerID = "2222222222222222"
	addCapableRunner(t, s, runnerID, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	caps := fullCLICaps(map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	for i := range caps.CLITools {
		if caps.CLITools[i].Name == p.CLIToolCodex {
			caps.CLITools[i].State = p.ObservationUnavailable
			caps.CLITools[i].Reason = "token=exec-secret /etc/private path"
		}
	}
	s.runnersMu.Lock()
	rec := s.runners[runnerID]
	rec.snap.Capabilities = caps
	s.runners[runnerID] = rec
	s.runnersMu.Unlock()

	rc := webProject(t, h, "demo").RuntimeCapability
	if rc == nil || !rc.Blocked {
		t.Fatalf("expected blocked fact: %+v", rc)
	}
	d, ok := runtimeDiagnosticFor(rc.Runners[0].Diagnostics, "", RuntimeCapabilityReasonCLIUnavailable)
	if !ok {
		t.Fatalf("expected cli-unavailable diagnostic: %+v", rc.Runners[0].Diagnostics)
	}
	if d.Cause != "" || strings.Contains(d.Message, "exec-secret") || strings.Contains(d.Message, "/etc/private") {
		t.Fatalf("unvalidated reason leaked into projection: %+v", d)
	}
}

// TestWebStatusCapabilityReadFailure1085: a corrupt identity catalog degrades
// the one project's fact to a bounded redacted diagnostic; /api/status still
// answers 200 and the other project fields stay on the wire.
func TestWebStatusCapabilityReadFailure1085(t *testing.T) {
	t.Parallel()
	s, h, root, _, _ := modelEnv(t)
	const runnerID = "3333333333333333"
	addCapableRunner(t, s, runnerID, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	// Corrupt the durable catalog and drop the in-memory copy so the next
	// fact read really goes to disk.
	if err := os.WriteFile(filepath.Join(root, identityFile), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.identities.mu.Lock()
	s.identities.loaded = false
	s.identities.mu.Unlock()

	w := statusGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatalf("status must still answer 200 on fact read failure: %d", w.Code)
	}
	pv := webProject(t, h, "demo")
	if pv.RuntimeCapability == nil || pv.RuntimeCapability.Error == nil {
		t.Fatalf("expected error diagnostic: %+v", pv.RuntimeCapability)
	}
	rc := pv.RuntimeCapability
	if rc.Error == nil || *rc.Error == "" || len(*rc.Error) > 300 || strings.Contains(*rc.Error, "exec-secret") {
		t.Fatalf("error diagnostic not bounded/redacted: %q", *rc.Error)
	}
	if rc.Blocked || rc.Signature != "" || len(rc.Runners) != 0 || len(rc.Requirements) != 0 {
		t.Fatalf("failed fact must not invent a verdict: %+v", rc.RuntimeCapabilityFact)
	}
}
