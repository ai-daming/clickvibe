package server

// Issue #1193: the node-authenticated operations channel for the
// configuration-credential identification, over the paths the shared
// protocol already fixed (p.CredentialBootstrapPath GET and
// p.CredentialReportPath POST).
//
// Authentication reuses the two existing Bearer credentials exactly as the
// rest of the system splits them:
//
//   - Bearer CV_SERVER_TOKEN — the Runner operations channel (the same
//     credential /api/v1/exec already demands). A Runner additionally names
//     itself with the existing device identity convention, the
//     X-ClickVibe-Runner-ID header (as the diagnostics route does).
//   - Bearer CV_INTAKE_TOKEN — the Intake operations channel. The Intake is
//     ONE logical source per Server (the single configured intake endpoint
//     and its single token are the authoritative fact), so the Server
//     attributes every intake-authenticated report to the fixed logical
//     node "intake", separate from the Runner ID namespace. No instance
//     header exists or is invented; the intake-authenticated bootstrap
//     carries the derived key and no project entries.
//
// The bootstrap payload carries the derived credential-ID key: a key
// derived from the Server's own private master material (the server token)
// with p.DeriveCredentialIDKey, so every node derives comparable IDs. It
// rides ONLY this node-authenticated channel — never admin results, never
// heartbeats, never logs. Both responses are no-store.

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The intake token reaches the Server handler only as extraSecrets[0]
// (cmd/clickvibe-server passes channels.Token first); empty means no Intake
// is configured and the intake class of this channel stays closed.
func opsIntakeToken(extraSecrets []string) string {
	if len(extraSecrets) == 0 {
		return ""
	}
	return extraSecrets[0]
}

// credentialOpsCaller classifies an ops request by its Bearer credential.
// ok is false for every request that presents neither configured token.
func credentialOpsCaller(r *http.Request, secret, intakeToken string) (intake bool, ok bool) {
	tok, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !isBearer {
		return false, false
	}
	if secret != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(secret)) == 1 {
		return false, true
	}
	if intakeToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(intakeToken)) == 1 {
		return true, true
	}
	return false, false
}

// credentialIDPattern is the derived credential-ID shape the protocol
// commits to (p.CredentialIDPrefix "-" 64 lowercase hex). A report entry
// claiming an identified credential with any other ID shape is malformed
// and the whole report is refused — the Server never stores an ID it
// cannot compare honestly across devices.
var credentialIDPattern = regexp.MustCompile(`^` + p.CredentialIDPrefix + `-[0-9a-f]{64}$`)

// credentialReportMaxBytes bounds one report body. The DTO carries only
// redacted conclusions (fixed enums, short labels, derived IDs), so even a
// maximal honest report is far smaller; the bound refuses anything bigger.
const credentialReportMaxBytes = 256 << 10

// serveCredentialBootstrap answers GET p.CredentialBootstrapPath with the
// derived credential-ID key plus — for a Runner only — the per-project
// identity/role/model projections the node needs to recognize its local
// configuration credentials. The projection resolves through the same
// projectRequirements fold the claim-time freeze runs with: a projection
// that cannot be solved carries no model (unknown), never a guess. An
// unregistered Runner ID is not an error: the runner-default tier is simply skipped, because
// bootstrap must answer before the first claim registered the device.
func (s *Server) serveCredentialBootstrap(w http.ResponseWriter, r *http.Request, secret, intakeToken string) {
	w.Header().Set("Cache-Control", "no-store")
	intake, ok := credentialOpsCaller(r, secret, intakeToken)
	if !ok {
		http.Error(w, "node authentication required", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	out := p.CredentialBootstrap{
		Key: p.DeriveCredentialIDKey([]byte(secret)),
		// #1195: the protocol version of the quota-report extension this
		// Server accepts. Old nodes ignore it; new nodes only report quota
		// observations when the version matches what they implement.
		QuotaReportVersion: p.CredentialQuotaReportVersion,
		// #1194: the protocol version of the credential-selection extension
		// this Server accepts — the private original ingress kind and the
		// intake call's credential_selection field. Old nodes ignore it; new
		// nodes keep selection evidence off the wire toward an old Server.
		SelectionArchiveVersion: p.CredentialSelectionArchiveVersion,
	}
	if !intake {
		runner := requestRunner(r, nil).id
		out.Projects = s.credentialBootstrapProjects(runner)
	}
	writeOpsJSON(w, http.StatusOK, out)
}

// credentialBootstrapProjects resolves, per project, every identity's
// effective model through the same solve the claim-time freeze runs with
// (credentialProjectIdentityModels): the model and the source scope always
// describe one resolution. The runner default tier applies only when the
// header names a registered Runner; a catalog load failure leaves the
// whole projection empty — never a partial guess.
func (s *Server) credentialBootstrapProjects(runnerID string) []p.CredentialProjectModels {
	runner := runnerID
	if runner != "" {
		s.runnersMu.Lock()
		_, registered := s.runners[runner]
		s.runnersMu.Unlock()
		if !registered {
			runner = ""
		}
	}
	names := s.Projects()
	out := make([]p.CredentialProjectModels, 0, len(names))
	for _, name := range names {
		models, ok := s.credentialProjectIdentityModels(name, runner)
		if !ok {
			return nil
		}
		out = append(out, p.CredentialProjectModels{Project: name, Models: models})
	}
	return out
}

// credentialProjectIdentityModels resolves one project's identity models
// and source scopes from one authoritative solve: the exact
// projectRequirements fold the claim-time freeze (freezeIdentitySnapshot)
// runs, with the requesting Runner's raw own default. Unlike the
// management-API read (EffectiveModel → effectiveRunnerDefault) the raw
// catalog entry never substitutes the global default into the runner tier:
// a registered Runner without its own default leaves that tier nil, so an
// identity's own model survives the mid-sequence fold exactly as the
// launch freezes it. The scope attribution consumes the same tier inputs
// the same solve consumed, so scope and model always describe one
// resolution, per the #1193 report scope vocabulary (device / project /
// identity); a disabled identity or an all-empty fold leaves the model nil
// with no scope — nothing configured, nothing attributed, nothing guessed.
// An invalid identity ID is skipped entirely, as the projection always did.
// The bool answers whether the catalog loaded at all.
func (s *Server) credentialProjectIdentityModels(project, runnerID string) ([]p.CredentialIdentityModel, bool) {
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return nil, false
	}
	var runnerDefault *p.IdentityModel
	if runnerID != "" {
		runnerDefault = cat.RunnerDefaults[runnerID]
	}
	pj := cat.Projects[project]
	reqs := map[string]*p.IdentityModel{}
	for _, r := range projectRequirements(cat, project, runnerDefault) {
		reqs[r.ID] = r.Model
	}
	// projectRequirements already folded enablement and overlay enablement
	// into the map: a present entry IS the enabled identity's own solve, so
	// the projection reuses it instead of re-running the same judgment. The
	// entry order keeps the projection's own conventions: global identities
	// in sortedIdentities order, local identities by ID, invalid IDs skipped.
	out := []p.CredentialIdentityModel{}
	for _, g := range sortedIdentities(cat.Global) {
		if !p.ValidIdentityID(g.ID) {
			continue
		}
		m := p.CredentialIdentityModel{Identity: g.ID, Role: string(g.Role)}
		var spec *p.IdentityOverlay
		if o, has := pj.Overlays[g.ID]; has {
			spec = &o
		}
		if m.Model = reqs[g.ID].Clone(); m.Model != nil {
			m.Scope = credentialScopeGlobalIdentity(cat.GlobalDefault, g.Model, runnerDefault, pj.Default, specModel(spec))
		}
		out = append(out, m)
	}
	local := append([]p.TeamIdentity(nil), pj.Local...)
	sort.SliceStable(local, func(i, j int) bool { return local[i].ID < local[j].ID })
	for _, l := range local {
		if !p.ValidIdentityID(l.ID) {
			continue
		}
		m := p.CredentialIdentityModel{Identity: l.ID, Role: string(l.Role)}
		if m.Model = reqs[l.ID].Clone(); m.Model != nil {
			m.Scope = credentialScopeLocalIdentity(cat.GlobalDefault, runnerDefault, pj.Default, l.Model)
		}
		out = append(out, m)
	}
	return out, true
}

// serveCredentialReport accepts POST p.CredentialReportPath: a node's
// redacted configuration-credential conclusions over its authenticated
// operations channel. A malformed report (bad DTO shape, bad candidate
// order, a non-protocol ID shape) is refused whole and leaves the node's
// previously stored valid data untouched.
func (s *Server) serveCredentialReport(w http.ResponseWriter, r *http.Request, secret, intakeToken string) {
	w.Header().Set("Cache-Control", "no-store")
	intake, ok := credentialOpsCaller(r, secret, intakeToken)
	if !ok {
		http.Error(w, "node authentication required", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, credentialReportMaxBytes))
	dec.DisallowUnknownFields()
	var rep p.CredentialReport
	if err := dec.Decode(&rep); err != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid credential report", http.StatusBadRequest)
		return
	}
	if err := rep.Validate(); err != nil {
		// The validation errors never echo a user-controlled field value.
		http.Error(w, "credential report rejected", http.StatusUnprocessableEntity)
		return
	}
	node, err := credentialReportNode(rep.Node, intake, r, secret, intakeToken)
	if err != nil {
		http.Error(w, "credential report rejected", http.StatusUnprocessableEntity)
		return
	}
	rep.Node = node
	for _, u := range rep.Usages {
		for _, c := range u.Candidates {
			if c.Credential.State == p.CredentialStateIdentified && !credentialIDPattern.MatchString(c.Credential.ID) {
				http.Error(w, "credential report rejected", http.StatusUnprocessableEntity)
				return
			}
		}
	}
	if err := s.storeCredentialReport(node, rep); err != nil {
		http.Error(w, "credential report storage failed", http.StatusInternalServerError)
		return
	}
	// Success answers exactly HTTP 200 with a minimal JSON body: the shared
	// intake client (intakeapi.Client.do) treats only 200 as success and
	// decodes the response body, so a bare 204 would read as a failure.
	writeOpsJSON(w, http.StatusOK, struct{}{})
}

// credentialReportNode resolves the stored node identity. The Server never
// trusts a node name it did not attribute itself: an intake-authenticated
// report belongs to the fixed logical source "intake"; a runner report uses
// the existing X-ClickVibe-Runner-ID header when valid and falls back to the
// body's Node only when that matches the Runner ID shape. A node value that
// equals an authentication secret is refused.
func credentialReportNode(bodyNode string, intake bool, r *http.Request, secret, intakeToken string) (string, error) {
	if intake {
		return credentialIntakeNode, credentialSecretCollision("intake", secret, intakeToken)
	}
	id := r.Header.Get("X-ClickVibe-Runner-ID")
	if !runnerIDPattern.MatchString(id) {
		id = bodyNode
		if !runnerIDPattern.MatchString(id) {
			return "", errors.New("invalid report Runner identity")
		}
	}
	if credentialSecretCollision(id, secret, intakeToken) != nil {
		return "", errors.New("invalid report Runner identity")
	}
	return id, nil
}

func credentialSecretCollision(node, secret, intakeToken string) error {
	if node != "" && secret != "" && subtle.ConstantTimeCompare([]byte(node), []byte(secret)) == 1 {
		return errors.New("node identity collides with an authentication secret")
	}
	if node != "" && intakeToken != "" && subtle.ConstantTimeCompare([]byte(node), []byte(intakeToken)) == 1 {
		return errors.New("node identity collides with an authentication secret")
	}
	return nil
}

// The fixed logical intake source, separate from the Runner ID namespace.
const credentialIntakeNode = "intake"

// credentialReportRecord is one node's latest accepted report with the
// arrival time the Server stamped.
type credentialReportRecord struct {
	ReportedAt time.Time          `json:"reported_at"`
	Report     p.CredentialReport `json:"report"`
}

// credentialMu serializes the model-credentials fact store. Lock order:
// credentialMu is leaf-only — it never nests under any other lock.
var credentialMu sync.Mutex

func credentialReportPath(root, node string) string {
	return filepath.Join(root, "model-credentials", node+".json")
}

// storeCredentialReport overwrites the node's latest report atomically. A
// failed write leaves the previous report on disk untouched.
func (s *Server) storeCredentialReport(node string, rep p.CredentialReport) error {
	credentialMu.Lock()
	defer credentialMu.Unlock()
	dir := filepath.Join(s.root, "model-credentials")
	if err := ensureManagedDirUnder(s.root, dir); err != nil {
		return err
	}
	// #1195: quota observations are timestamped facts, so the stored state
	// is merged per observation by its last-attempt time, never by arrival
	// order. HTTP retries and reconnects can deliver reports out of order;
	// a late OLD report must never overwrite a NEWER stored fact or drop
	// the retained last success. The merge is strictly per node and per
	// credential ID — never across keys or nodes.
	if prev, ok := s.readCredentialReportLocked(node); ok {
		rep = mergeQuotaObservations(prev.Report, rep)
	}
	rec := credentialReportRecord{ReportedAt: s.now().UTC(), Report: rep}
	return s.atomicWrite(credentialReportPath(s.root, node), rec)
}

// readCredentialReportLocked reads one node's stored record. The caller
// holds credentialMu.
func (s *Server) readCredentialReportLocked(node string) (credentialReportRecord, bool) {
	data, ok := readFactFile(credentialReportPath(s.root, node))
	if !ok {
		return credentialReportRecord{}, false
	}
	var rec credentialReportRecord
	if json.Unmarshal(data, &rec) != nil || rec.Report.Node == "" {
		return credentialReportRecord{}, false
	}
	return rec, true
}

// mergeQuotaObservations folds the new report's quota observations into
// the same node's stored ones, per credential ID, by last-attempt time:
//
//   - A report that omits quota_observations entirely (an old-protocol
//     node, or a field the node sends nothing for) carries no quota facts;
//     the stored observations stand for the credentials that report still
//     identifies. Absence is not a removal within the same report, but a
//     credential the node no longer lists in usages is dropped entirely —
//     never reattached from the stored history.
//   - The newer last_attempt wins, whatever the arrival order. Equal
//     attempt times (including both absent) keep the stored observation:
//     a late duplicate of the same attempt adds no new fact.
//   - A winning failure (unavailable) retains the most recent, time-legal
//     last success among what it carried and what is stored — the
//     "previous success survives the failure" rule. A carried snapshot
//     older than the stored one is never allowed to demote it; a snapshot
//     observed after the winning attempt time is never resurrected.
//   - fresh/stale winners keep their own snapshot; an explicit
//     not-provided or unknown winner means exactly that (the node knows
//     the credential and reports no quota fact now), so no stored success
//     is reattached to them — the DTO forbids it too.
//   - Stored observations for credentials the new report still identifies
//     but no longer lists stand until the node reports them again; ones
//     the node no longer identifies are dropped with the credential.
//
// Nothing crosses nodes: the caller scopes this to one node's records.
func mergeQuotaObservations(prev, rep p.CredentialReport) p.CredentialReport {
	stored := make(map[string]p.CredentialQuotaObservation, len(prev.QuotaObservations))
	for _, o := range prev.QuotaObservations {
		stored[o.CredentialID] = o
	}
	// #1195: no fast return for a report that omits quota_observations —
	// the same-report ID filter below must still run, so stored history is
	// only reattached for credentials the new report still identifies.
	for i, o := range rep.QuotaObservations {
		prevObs, ok := stored[o.CredentialID]
		if !ok {
			continue
		}
		winner := o
		if !o.LastAttempt.After(prevObs.LastAttempt) {
			winner = prevObs
		}
		if winner.State == p.CredentialQuotaStateUnavailable {
			// Compare both sides' success snapshots: a late legal success
			// carried by the losing observation must not be dropped just
			// because the winning failure stored no history of its own.
			winner.LastSuccess = newestLegalSuccess(prevObs.LastSuccess, o.LastSuccess, winner.LastAttempt)
		}
		rep.QuotaObservations[i] = winner
		delete(stored, o.CredentialID)
	}
	identified := identifiedCredentialIDs(rep)
	for _, o := range prev.QuotaObservations {
		if _, reported := stored[o.CredentialID]; reported && identified[o.CredentialID] {
			rep.QuotaObservations = append(rep.QuotaObservations, o)
		}
	}
	return rep
}

// newestLegalSuccess picks the most recent last-success snapshot among the
// candidates that is time-legal for the winning failure attempt: a real
// observation time, not later than the attempt itself (the DTO contract).
func newestLegalSuccess(a, b *p.CredentialQuotaSnapshot, attempt time.Time) *p.CredentialQuotaSnapshot {
	legal := func(s *p.CredentialQuotaSnapshot) bool {
		return s != nil && !s.ObservedAt.IsZero() && !s.ObservedAt.After(attempt)
	}
	var best *p.CredentialQuotaSnapshot
	for _, s := range []*p.CredentialQuotaSnapshot{a, b} {
		if !legal(s) {
			continue
		}
		if best == nil || s.ObservedAt.After(best.ObservedAt) {
			best = s
		}
	}
	return best
}

// identifiedCredentialIDs collects the credential IDs the report's usages
// identify.
func identifiedCredentialIDs(rep p.CredentialReport) map[string]bool {
	ids := map[string]bool{}
	for _, u := range rep.Usages {
		for _, c := range u.Candidates {
			if c.Credential.State == p.CredentialStateIdentified {
				ids[c.Credential.ID] = true
			}
		}
	}
	return ids
}

// loadCredentialReports reads every stored node report. A damaged or
// unreadable fact file is skipped, never invented: the node then shows as
// unknown in the admin view, which is exactly the honest state.
func (s *Server) loadCredentialReports() (map[string]credentialReportRecord, error) {
	credentialMu.Lock()
	defer credentialMu.Unlock()
	dir := filepath.Join(s.root, "model-credentials")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]credentialReportRecord{}, nil
		}
		return nil, err
	}
	out := map[string]credentialReportRecord{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, ok := readFactFile(filepath.Join(dir, e.Name()))
		if !ok {
			continue
		}
		var rec credentialReportRecord
		if json.Unmarshal(data, &rec) != nil || rec.Report.Node == "" {
			continue
		}
		out[strings.TrimSuffix(e.Name(), ".json")] = rec
	}
	return out, nil
}

// sortedCredentialNodes returns the stored node keys in deterministic order.
func sortedCredentialNodes(records map[string]credentialReportRecord) []string {
	nodes := make([]string, 0, len(records))
	for node := range records {
		nodes = append(nodes, node)
	}
	sort.Strings(nodes)
	return nodes
}

func writeOpsJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
