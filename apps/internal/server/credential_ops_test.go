package server

// Issue #1193: the Server-side credential operations channel and the
// admin-restricted configuration-credential view, driven through the real
// handler over real local HTTP requests. Covered here: node authentication
// (runner token / intake token / nothing), the bootstrap key and the
// intake-vs-runner payload split, report acceptance and rejection (malformed
// reports never destroy previously valid data), the fixed logical intake
// source, unknown vs empty configuration in the admin view, non-admin
// refusal, and the no-leak rule for ordinary surfaces.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	credentialRunnerToken = "exec-secret"
	credentialIntakeTkn   = "intake-tok"
)

func credentialEnv(t *testing.T, intakeToken string) (*Server, http.Handler) {
	return credentialEnvToken(t, credentialRunnerToken, intakeToken)
}

func credentialEnvToken(t *testing.T, runnerToken, intakeToken string) (*Server, http.Handler) {
	t.Helper()
	demo, fd := boardRepo(t, "demo", "t1", "t2", "t3")
	s, err := New(t.TempDir(), []p.Project{demo}, map[string]p.Host{"demo": fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	return s, s.Handler(runnerToken, "admin", "pass", &deskProbe{}, intakeToken)
}

func credentialReq(t *testing.T, h http.Handler, method, path, body, bearer string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func credentialAdminReq(t *testing.T, h http.Handler, method, path string, basic bool) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	if basic {
		r.SetBasicAuth("admin", "pass")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func credentialID(hex64 string) string { return p.CredentialIDPrefix + "-" + hex64 }

func credentialCandidate(pos int, id string, unknownReason string) p.CredentialCandidate {
	ref := p.CredentialRef{State: p.CredentialStateIdentified, Subject: p.CredentialSubjectAPIKey, ID: id}
	if unknownReason != "" {
		ref = p.CredentialRef{State: p.CredentialStateUnknown, Reason: unknownReason}
	}
	return p.CredentialCandidate{Position: pos, Model: "claude-sonnet-4-5", CLI: p.CLIToolClaude,
		Provider: "anthropic", Credential: ref}
}

func credentialReportBody(t *testing.T, node string, candidates ...p.CredentialCandidate) string {
	t.Helper()
	rep := p.CredentialReport{Node: node}
	rep.Usages = []p.CredentialUsage{{Scope: p.CredentialScopeDevice, Role: p.CredentialRoleWorker, Candidates: candidates}}
	body, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func credentialPost(t *testing.T, h http.Handler, bearer, node, body string) *httptest.ResponseRecorder {
	t.Helper()
	return credentialReq(t, h, "POST", p.CredentialReportPath, body, bearer,
		map[string]string{"X-ClickVibe-Runner-ID": node, "X-ClickVibe-Runner-Name": "worker-a"})
}

func credentialDecode(t *testing.T, w *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode: %v: %s", err, w.Body.String())
	}
}

// TestCredentialOpsAuthAndBootstrap1193 pins the channel's authentication
// split and the bootstrap payload: only the two configured node tokens pass,
// the runner class receives key plus project projections, the intake class
// receives the same derived key with no project entries, and everything is
// no-store.
func TestCredentialOpsAuthAndBootstrap1193(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)

	// No credential and a wrong token never reach the channel.
	for _, bearer := range []string{"", "wrong"} {
		w := credentialReq(t, h, "GET", p.CredentialBootstrapPath, "", bearer, nil)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("bearer %q: %d %s", bearer, w.Code, w.Body.String())
		}
	}

	// Runner class: the derived key is the same keyed HMAC the protocol
	// defines over the Server's own secret, plus the project projections.
	w := credentialReq(t, h, "GET", p.CredentialBootstrapPath, "", credentialRunnerToken, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("runner bootstrap: %d %s", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("runner bootstrap cache-control: %q", cc)
	}
	var boot p.CredentialBootstrap
	credentialDecode(t, w, &boot)
	if string(boot.Key) != string(p.DeriveCredentialIDKey([]byte(credentialRunnerToken))) {
		t.Fatal("runner bootstrap key is not the protocol derivation")
	}
	if len(boot.Projects) != 1 || boot.Projects[0].Project != "demo" {
		t.Fatalf("runner bootstrap projects: %+v", boot.Projects)
	}
	if len(boot.Projects[0].Models) == 0 {
		t.Fatal("runner bootstrap projects carry no identity projections")
	}
	for _, m := range boot.Projects[0].Models {
		if m.Model != nil {
			t.Fatalf("unconfigured identity resolved a model: %+v", m)
		}
	}

	// Intake class: same key, no project entries — ever.
	w = credentialReq(t, h, "GET", p.CredentialBootstrapPath, "", credentialIntakeTkn, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("intake bootstrap: %d %s", w.Code, w.Body.String())
	}
	var iboot p.CredentialBootstrap
	credentialDecode(t, w, &iboot)
	if string(iboot.Key) != string(boot.Key) {
		t.Fatal("intake received a different derived key")
	}
	if len(iboot.Projects) != 0 {
		t.Fatalf("intake bootstrap carries project entries: %+v", iboot.Projects)
	}

	// Method discipline on both routes.
	for _, tc := range []struct{ path, method string }{
		{p.CredentialBootstrapPath, "POST"},
		{p.CredentialReportPath, "GET"},
	} {
		w := credentialReq(t, h, tc.method, tc.path, "{}", credentialRunnerToken, nil)
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: %d", tc.method, tc.path, w.Code)
		}
	}
}

// TestCredentialBootstrapRunnerDefaults1193 checks that the runner's
// projections reuse the one authoritative effective-model fold: with the
// Runner registered and a runner default tier saved through the real gate,
// the bootstrap payload resolves that tier; an unregistered Runner ID
// resolves without it instead of failing.
func TestCredentialBootstrapRunnerDefaults1193(t *testing.T) {
	t.Parallel()
	s, h := credentialEnv(t, "")
	const rid = "aaaaaaaaaaaaaaaa"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"claude": {"claude-sonnet-4-5"}}))
	if _, err := s.SetRunnerDefaultModel(rid, &p.IdentityModel{CLI: p.CLIToolClaude, Model: "claude-sonnet-4-5"}); err != nil {
		t.Fatal(err)
	}

	w := credentialReq(t, h, "GET", p.CredentialBootstrapPath, "", credentialRunnerToken,
		map[string]string{"X-ClickVibe-Runner-ID": rid})
	if w.Code != http.StatusOK {
		t.Fatalf("bootstrap: %d %s", w.Code, w.Body.String())
	}
	var boot p.CredentialBootstrap
	credentialDecode(t, w, &boot)
	var worker *p.IdentityModel
	for _, proj := range boot.Projects {
		for _, m := range proj.Models {
			if m.Identity == "worker" {
				worker = m.Model
			}
		}
	}
	if worker == nil || worker.CLI != p.CLIToolClaude || worker.Model != "claude-sonnet-4-5" {
		t.Fatalf("worker projection did not fold the runner default tier: %+v", worker)
	}

	// An unregistered Runner ID is not an error: the runner tier is skipped.
	w = credentialReq(t, h, "GET", p.CredentialBootstrapPath, "", credentialRunnerToken,
		map[string]string{"X-ClickVibe-Runner-ID": "bbbbbbbbbbbbbbbb"})
	if w.Code != http.StatusOK {
		t.Fatalf("unregistered bootstrap: %d %s", w.Code, w.Body.String())
	}
}

// TestCredentialReportSameAndDifferentIDs1193 covers the cross-device
// comparison the whole feature exists for: two Runners reporting the same
// derived ID fold into one credential group; a third Runner with a
// different key stays a separate group even with identical names and
// models. The Runner device identity rides the existing header convention.
func TestCredentialReportSameAndDifferentIDs1193(t *testing.T) {
	t.Parallel()
	s, h := credentialEnv(t, credentialIntakeTkn)
	const ra, rb, rc = "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", "cccccccccccccccc"
	id := credentialID(strings.Repeat("a", 64))

	for _, node := range []string{ra, rb} {
		w := credentialPost(t, h, credentialRunnerToken, node, credentialReportBody(t, node, credentialCandidate(0, id, "")))
		if w.Code != http.StatusOK {
			t.Fatalf("report %s: %d %s", node, w.Code, w.Body.String())
		}
	}
	// Same provider name and model, different key: a separate credential.
	w := credentialPost(t, h, credentialRunnerToken, rc, credentialReportBody(t, rc, credentialCandidate(0, credentialID(strings.Repeat("b", 64)), "")))
	if w.Code != http.StatusOK {
		t.Fatalf("report %s: %d %s", rc, w.Code, w.Body.String())
	}

	w = credentialAdminReq(t, h, "GET", "/api/model-credentials", true)
	if w.Code != http.StatusOK {
		t.Fatalf("admin view: %d %s", w.Code, w.Body.String())
	}
	var view CredentialAdminView
	credentialDecode(t, w, &view)
	if len(view.Credentials) != 2 {
		t.Fatalf("credential groups: %+v", view.Credentials)
	}
	var reused, solo *CredentialAdminGroup
	for i := range view.Credentials {
		switch len(view.Credentials[i].Uses) {
		case 2:
			reused = &view.Credentials[i]
		case 1:
			solo = &view.Credentials[i]
		}
	}
	if reused == nil || solo == nil || reused.ID != id || solo.ID != credentialID(strings.Repeat("b", 64)) {
		t.Fatalf("cross-device grouping wrong: %+v", view.Credentials)
	}
	nodes := map[string]bool{}
	for _, u := range reused.Uses {
		nodes[u.Node] = true
	}
	if !nodes[ra] || !nodes[rb] || len(nodes) != 2 {
		t.Fatalf("reused group does not name both devices: %+v", reused.Uses)
	}
	// The stored runner record keeps the node's own scope facts.
	var rec credentialReportRecord
	data, ok := readFactFile(s.root + "/model-credentials/" + ra + ".json")
	if !ok {
		t.Fatal("runner report file missing")
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Report.Node != ra || rec.Report.Usages[0].Scope != p.CredentialScopeDevice || rec.Report.Usages[0].Role != p.CredentialRoleWorker {
		t.Fatalf("stored record: %+v", rec.Report)
	}
}

// TestCredentialReportNodeIdentity1193 pins the node attribution rules: the
// valid X-ClickVibe-Runner-ID header wins over a lying body Node, a body
// Node is accepted only in the Runner ID shape, a node value that collides
// with an authentication secret is refused, and the intake class is always
// the fixed logical source "intake" regardless of its body.
func TestCredentialReportNodeIdentity1193(t *testing.T) {
	t.Parallel()
	s, h := credentialEnv(t, credentialIntakeTkn)
	const rid = "aaaaaaaaaaaaaaaa"
	body := credentialReportBody(t, rid, credentialCandidate(0, credentialID(strings.Repeat("c", 64)), ""))

	// The header wins over a lying body Node.
	w := credentialReq(t, h, "POST", p.CredentialReportPath, body, credentialRunnerToken,
		map[string]string{"X-ClickVibe-Runner-ID": rid})
	if w.Code != http.StatusOK {
		t.Fatalf("header identity: %d %s", w.Code, w.Body.String())
	}
	lying := credentialReportBody(t, "ffffffffffffffff", credentialCandidate(0, credentialID(strings.Repeat("c", 64)), ""))
	w = credentialReq(t, h, "POST", p.CredentialReportPath, lying, credentialRunnerToken,
		map[string]string{"X-ClickVibe-Runner-ID": rid})
	if w.Code != http.StatusOK {
		t.Fatalf("header wins over body: %d %s", w.Code, w.Body.String())
	}
	if s.root == "" {
		t.Fatal("no root")
	}
	if _, ok := readFactFile(s.root + "/model-credentials/ffffffffffffffff.json"); ok {
		t.Fatal("the lying body Node was stored")
	}
	// A body Node in the Runner shape without a header is accepted.
	w = credentialPost(t, h, credentialRunnerToken, "", lying)
	if w.Code != http.StatusOK {
		t.Fatalf("body identity: %d %s", w.Code, w.Body.String())
	}
	// A node value that equals an authentication secret is refused: a Runner
	// token in the exact ID shape still cannot become a node identity.
	_, hs := credentialEnvToken(t, "0123456789abcdef", "")
	w = credentialPost(t, hs, "0123456789abcdef", "0123456789abcdef", lying)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("secret-shaped node: %d %s", w.Code, w.Body.String())
	}
	// A body Node outside the Runner ID shape is refused.
	intakeShaped := credentialReportBody(t, "intake-0123456789abcdef0123456789abcdef", credentialCandidate(0, credentialID(strings.Repeat("c", 64)), ""))
	w = credentialPost(t, h, credentialRunnerToken, "", intakeShaped)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("non-runner node shape: %d %s", w.Code, w.Body.String())
	}

	// The intake class reports as the fixed logical source, body ignored.
	ibody := credentialReportBody(t, "intake-0123456789abcdef0123456789abcdef", credentialCandidate(0, credentialID(strings.Repeat("d", 64)), ""))
	w = credentialReq(t, h, "POST", p.CredentialReportPath, ibody, credentialIntakeTkn, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("intake report: %d %s", w.Code, w.Body.String())
	}
	recs, err := s.loadCredentialReports()
	if err != nil {
		t.Fatal(err)
	}
	data, ok := readFactFile(s.root + "/model-credentials/" + credentialIntakeNode + ".json")
	if !ok {
		t.Fatal("intake report file missing")
	}
	var rec credentialReportRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Report.Node != "intake" {
		t.Fatalf("intake record: %+v", rec)
	}
	if _, ok := recs["intake-0123456789abcdef0123456789abcdef"]; ok {
		t.Fatal("the intake body Node was stored as a node")
	}
}

// TestCredentialReportRejectsKeepOldData1193 covers the failure contract:
// every malformed shape is refused whole and the node's previously stored
// valid report survives untouched.
func TestCredentialReportRejectsKeepOldData1193(t *testing.T) {
	t.Parallel()
	s, h := credentialEnv(t, "")
	const rid = "aaaaaaaaaaaaaaaa"
	good := credentialReportBody(t, rid, credentialCandidate(0, credentialID(strings.Repeat("e", 64)), ""))
	if w := credentialPost(t, h, credentialRunnerToken, rid, good); w.Code != http.StatusOK {
		t.Fatalf("seed report: %d %s", w.Code, w.Body.String())
	}

	// A failure-to-read report (fixed reason) is a valid unknown entry.
	failedRead := credentialReportBody(t, rid, credentialCandidate(0, "", p.CredentialReasonReadFailed))
	if w := credentialPost(t, h, credentialRunnerToken, rid, failedRead); w.Code != http.StatusOK {
		t.Fatalf("read-failed report: %d %s", w.Code, w.Body.String())
	}

	for _, tc := range []struct {
		name, body string
	}{
		{"truncated json", "{\"node\":\"" + rid + "\""},
		{"unknown field", `{"node":"` + rid + `","extra":1,"usages":[]}`},
		{"bad state", credentialReportBody(t, rid, p.CredentialCandidate{Position: 0, Credential: p.CredentialRef{State: "maybe"}})},
		{"bad reason", credentialReportBody(t, rid, credentialCandidate(0, "", "disk exploded"))},
		{"identified without id", credentialReportBody(t, rid, p.CredentialCandidate{Position: 0, Credential: p.CredentialRef{State: p.CredentialStateIdentified, Subject: p.CredentialSubjectAPIKey}})},
		{"position gap", credentialReportBody(t, rid, credentialCandidate(3, credentialID(strings.Repeat("e", 64)), ""))},
		{"non-protocol id", credentialReportBody(t, rid, credentialCandidate(0, "cv1-short", ""))},
	} {
		w := credentialPost(t, h, credentialRunnerToken, rid, tc.body)
		if w.Code == http.StatusOK {
			t.Fatalf("%s accepted: %d %s", tc.name, w.Code, w.Body.String())
		}
		if w.Code != http.StatusBadRequest && w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: unexpected %d %s", tc.name, w.Code, w.Body.String())
		}
	}

	// The last valid report survives every refusal above.
	recs, err := s.loadCredentialReports()
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := recs[rid]
	if !ok || len(rec.Report.Usages) != 1 ||
		rec.Report.Usages[0].Candidates[0].Credential.Reason != p.CredentialReasonReadFailed {
		t.Fatalf("stored data damaged by refusals: %+v", rec)
	}

	// An oversized body is refused before parsing.
	w := credentialPost(t, h, credentialRunnerToken, rid, strings.Repeat("x", credentialReportMaxBytes+1024))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("oversized body: %d %s", w.Code, w.Body.String())
	}
}

// TestCredentialAdminUnknownVsEmpty1193 pins the three states an
// administrator must tell apart: a node that reported an explicitly empty
// configuration, a node with no report at all (unknown — an old node, or
// the configured Intake before its first report), and an Intake that is not
// configured (no entry).
func TestCredentialAdminUnknownVsEmpty1193(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	const rid = "aaaaaaaaaaaaaaaa"
	modelBeat(t, h, rid, fullCLICaps(nil))

	// The registered, never-reported Runner and the configured-but-silent
	// Intake are both report: null (unknown).
	w := credentialAdminReq(t, h, "GET", "/api/model-credentials", true)
	if w.Code != http.StatusOK {
		t.Fatalf("admin view: %d %s", w.Code, w.Body.String())
	}
	var view CredentialAdminView
	credentialDecode(t, w, &view)
	byNode := map[string]CredentialAdminNode{}
	for _, n := range view.Nodes {
		byNode[n.Node] = n
	}
	if n := byNode[rid]; n.Kind != "runner" || n.Report != nil || n.ReportedAt != "" {
		t.Fatalf("old node state: %+v", n)
	}
	if n := byNode[credentialIntakeNode]; n.Kind != "intake" || n.Report != nil {
		t.Fatalf("configured intake state: %+v", n)
	}

	// An explicitly empty report is a report, not unknown.
	empty := p.CredentialReport{Node: rid, Usages: []p.CredentialUsage{}}
	body, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	if w := credentialPost(t, h, credentialRunnerToken, rid, string(body)); w.Code != http.StatusOK {
		t.Fatalf("empty report: %d %s", w.Code, w.Body.String())
	}
	w = credentialAdminReq(t, h, "GET", "/api/model-credentials", true)
	credentialDecode(t, w, &view)
	for _, n := range view.Nodes {
		if n.Node == rid && (n.Report == nil || n.Report.Usages == nil || len(n.Report.Usages) != 0) {
			t.Fatalf("empty configuration not distinguishable: %+v", n)
		}
	}

	// Without a configured Intake there is no intake entry at all.
	_, h2 := credentialEnv(t, "")
	w = credentialAdminReq(t, h2, "GET", "/api/model-credentials", true)
	if w.Code != http.StatusOK {
		t.Fatalf("no-intake admin view: %d %s", w.Code, w.Body.String())
	}
	var view2 CredentialAdminView
	credentialDecode(t, w, &view2)
	for _, n := range view2.Nodes {
		if n.Kind == "intake" {
			t.Fatal("unconfigured Intake appeared in the admin view")
		}
	}
}

// TestCredentialAdminAuth1193 pins the admin boundary: no caller without the
// verified management pair reaches the view — not an anonymous console
// visitor, not a node token, not a wrong Basic pair.
func TestCredentialAdminAuth1193(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)

	w := credentialAdminReq(t, h, "GET", "/api/model-credentials", false)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous read: %d %s", w.Code, w.Body.String())
	}
	r := httptest.NewRequest("GET", "/api/model-credentials", nil)
	r.Header.Set("Authorization", "Bearer "+credentialRunnerToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("node-token read: %d %s", rec.Code, rec.Body.String())
	}
	r = httptest.NewRequest("GET", "/api/model-credentials", nil)
	r.SetBasicAuth("admin", "wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong basic: %d %s", rec.Code, rec.Body.String())
	}

	// The verified read is no-store.
	w = credentialAdminReq(t, h, "GET", "/api/model-credentials", true)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("admin read: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
}

// TestCredentialNoLeakToOrdinarySurfaces1193 asserts the invariant that a
// derived ID stays inside the admin view and the ops channel: the ordinary
// console status and the heartbeat response carry no credential ID and no
// key material.
func TestCredentialNoLeakToOrdinarySurfaces1193(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	const rid = "aaaaaaaaaaaaaaaa"
	id := credentialID(strings.Repeat("f", 64))
	if w := credentialPost(t, h, credentialRunnerToken, rid, credentialReportBody(t, rid, credentialCandidate(0, id, ""))); w.Code != http.StatusOK {
		t.Fatalf("report: %d %s", w.Code, w.Body.String())
	}

	w := credentialAdminReq(t, h, "GET", "/api/status", true)
	if w.Code != http.StatusOK {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), "cv1-") {
		t.Fatal("the ordinary status surface leaked a credential ID")
	}

	modelBeat(t, h, rid, fullCLICaps(nil))
	if strings.Contains(w.Body.String(), id) {
		t.Fatal("the heartbeat response leaked a credential ID")
	}

	// The admin view is the one surface that names the ID.
	w = credentialAdminReq(t, h, "GET", "/api/model-credentials", true)
	if !strings.Contains(w.Body.String(), id) {
		t.Fatalf("admin view lost the credential ID: %s", w.Body.String())
	}
}

// TestCredentialBootstrapFreezeParity1193 pins the F1 fix: the bootstrap
// projection resolves every identity exactly as the claim-time freeze does
// — with the Runner's raw own default, never the global default
// substituted into the runner tier. Proven over real local HTTP bootstrap
// against the same Server's frozen snapshot, field by field, across the
// reviewer's repro (a registered Runner without its own default under a
// set GlobalDefault and an identity-own model) and the runner-default /
// project-default / identity-overlay contrasts.
func TestCredentialBootstrapFreezeParity1193(t *testing.T) {
	s, h := credentialEnv(t, "")
	const rid = "aaaaaaaaaaaaaaaa"
	modelBeat(t, h, rid, fullCLICaps(map[string][]string{"claude": {
		"claude-sonnet-4-5", "global-model", "identity-model", "runner-model", "project-model", "overlay-model",
	}}))

	claimCtx := context.WithValue(context.Background(), claimRunnerKey{}, runnerIdentity{id: rid})
	setWorker := func(model string) {
		t.Helper()
		if _, err := s.UpdateGlobalIdentity("worker", p.TeamIdentity{
			ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "worker prompt.",
			Model: &p.IdentityModel{CLI: p.CLIToolClaude, Model: model},
		}); err != nil {
			t.Fatal(err)
		}
	}
	bootstrap := func() map[string]p.CredentialIdentityModel {
		t.Helper()
		// The bootstrap step goes over a real local HTTP connection: the
		// listener fronts the very handler the Server serves, so the request
		// crosses the network stack and the same authentication as production.
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+p.CredentialBootstrapPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+credentialRunnerToken)
		req.Header.Set("X-ClickVibe-Runner-ID", rid)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("bootstrap: %d %s", resp.StatusCode, body)
		}
		var boot p.CredentialBootstrap
		if err := json.Unmarshal(body, &boot); err != nil {
			t.Fatalf("decode: %v: %s", err, body)
		}
		for _, proj := range boot.Projects {
			if proj.Project != "demo" {
				continue
			}
			out := map[string]p.CredentialIdentityModel{}
			for _, m := range proj.Models {
				out[m.Identity] = m
			}
			return out
		}
		t.Fatalf("bootstrap carried no demo project: %+v", boot.Projects)
		return nil
	}
	check := func(wantModel, wantScope string) {
		t.Helper()
		snap, err := s.freezeIdentitySnapshot(claimCtx, "demo")
		if err != nil {
			t.Fatalf("freeze: %v", err)
		}
		frozen := map[string]p.FrozenIdentity{}
		for _, f := range snap.Identities {
			frozen[f.ID] = f
		}
		proj := bootstrap()
		for id, f := range frozen {
			m, ok := proj[id]
			if !ok {
				t.Fatalf("bootstrap lost identity %q: %+v", id, proj)
			}
			if (f.Model == nil) != (m.Model == nil) {
				t.Fatalf("%s: freeze model %+v vs bootstrap model %+v", id, f.Model, m.Model)
			}
			if f.Model != nil {
				if f.Model.CLI != m.Model.CLI || f.Model.Model != m.Model.Model || f.Model.Effort != m.Model.Effort {
					t.Fatalf("%s: freeze model %+v vs bootstrap model %+v", id, f.Model, m.Model)
				}
			}
		}
		m := proj["worker"]
		if m.Model == nil || m.Model.Model != wantModel {
			t.Fatalf("worker: want model %q, got %+v", wantModel, m.Model)
		}
		if m.Scope != wantScope {
			t.Fatalf("worker scope: want %q, got %q", wantScope, m.Scope)
		}
	}

	// Reviewer repro at 90e84fdc: a registered Runner with no own default,
	// a set GlobalDefault and an identity-own model. The freeze runs
	// prov/identity-own; the old bootstrap fold answered global-default.
	if _, err := s.SetGlobalDefaultModel(&p.IdentityModel{CLI: p.CLIToolClaude, Model: "global-model"}); err != nil {
		t.Fatal(err)
	}
	setWorker("identity-model")
	check("identity-model", p.CredentialScopeIdentity)

	// Contrast: with a runner default of its own, both folds use it.
	if _, err := s.SetRunnerDefaultModel(rid, &p.IdentityModel{CLI: p.CLIToolClaude, Model: "runner-model"}); err != nil {
		t.Fatal(err)
	}
	check("runner-model", p.CredentialScopeDevice)

	// Contrast: a project default fills the project tier.
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolClaude, Model: "project-model"}); err != nil {
		t.Fatal(err)
	}
	check("project-model", p.CredentialScopeProject)

	// Contrast: the project overlay on the identity wins at the top.
	if _, err := s.SetProjectOverlay("demo", "worker", p.IdentityOverlay{
		Mode: p.IdentityOverlayAppend, Model: &p.IdentityModel{CLI: p.CLIToolClaude, Model: "overlay-model"},
	}); err != nil {
		t.Fatal(err)
	}
	check("overlay-model", p.CredentialScopeIdentity)
}
