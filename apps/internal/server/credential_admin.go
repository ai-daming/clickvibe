package server

// Issue #1193: the admin-restricted configuration-credential view.
//
// Routing (under the console gate, JSON):
//
//	GET /api/model-credentials   every known node's latest report plus the
//	                             cross-device credential groups
//
// The route follows the Server's real console-API convention (/api/* behind
// the console gate, admin facts require the verified admin stamp
// p.AdminUser) rather than the issue's sketch /v1/admin/model-credentials;
// this is the recorded adjustment. A non-admin caller — an ordinary open
// console visitor, a site session without Basic, or any unauthenticated
// request — answers 401 and never learns whether any node reported.
//
// The view lets an administrator distinguish, without any credential value:
//
//   - a node that reported (its usages, exactly as the node concluded them),
//   - a node with an explicitly empty report (usages: [] — genuinely nothing
//     configured), and
//   - a node with no report at all (report: null — unknown; an old node that
//     never learned the contract, or an Intake configured on this Server
//     that has not reported yet). An Intake that is not configured has no
//     entry at all.
//
// The credentials groups fold every stored report by derived credential ID,
// so "the same key reused across devices" is one group naming every node
// and binding that uses it, and two different keys stay independent even
// when their names, models and providers are identical. IDs appear here
// only; they never reach ordinary heartbeats, agent-visible context,
// diagnostics or logs.

import (
	"net/http"
	"sort"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// credentialQuotaStaleAfter is the admin-view staleness margin for a
// stored fresh observation: a last successful snapshot older than this is
// presented as stale. The node's quota reporting cycle is minutes; fifteen
// minutes leaves several full cycles of margin, so ordinary jitter or one
// missed cycle never demotes a live observation, while a node that stopped
// reporting cannot advertise fresh indefinitely. The default is fixed and
// deliberately does not depend on the node's own clock: the Server clock
// and the snapshot's sampling time (observed_at) decide, and the entry
// keeps the node's reported times so the administrator can see how old it
// really is. Failed (unavailable) observations are never rewritten by
// this rule — their state and old times stand as reported.
const credentialQuotaStaleAfter = 15 * time.Minute

// CredentialAdminUse is one binding inside a credential group: where (node),
// in which configuration scope and role, and the candidate's position in
// its configured primary/backup order.
type CredentialAdminUse struct {
	Node     string `json:"node"`
	Scope    string `json:"scope"`
	Role     string `json:"role"`
	Project  string `json:"project,omitempty"`
	Identity string `json:"identity,omitempty"`
	Position int    `json:"position"`
	Model    string `json:"model,omitempty"`
	CLI      string `json:"cli,omitempty"`
	Provider string `json:"provider,omitempty"`
	Subject  string `json:"subject,omitempty"`
}

// CredentialAdminQuota is one node's quota observation for the group's
// credential, exactly as the node reported it (#1195). The node-side DTO
// is reused verbatim — state, fixed failure reason, last attempt time and
// the last successful snapshot with its windows, tier and observed time —
// so the admin sees the node's own conclusion, never a Server-side merge
// across keys or providers. A credential nobody has observed yet (or an
// old node that never learned the contract) has no entry here: absence
// reads as unknown, distinct from every explicit state. How old an entry
// is, is judged from its own last_attempt / observed_at times against the
// node's reported_at — no separate freshness machinery.
//
// One Server-side judgment is layered on top at read time: a node that
// stops reporting leaves its stored "fresh" observation frozen forever,
// so the read derives stale from the snapshot's own sampling time against
// the Server clock (credentialQuotaStaleAfter). The state label is the
// only thing that changes; the failure states, the times and the snapshot
// stay exactly as reported.
type CredentialAdminQuota struct {
	Node string `json:"node"`
	p.CredentialQuotaObservation
}

// CredentialAdminGroup folds one derived credential ID across every node
// that reported using it.
type CredentialAdminGroup struct {
	ID   string               `json:"id"`
	Uses []CredentialAdminUse `json:"uses"`
	// Quota lists, per reporting node, that node's latest observation for
	// this credential, in deterministic node order.
	Quota []CredentialAdminQuota `json:"quota,omitempty"`
}

// CredentialAdminNode is one known node's latest report state. Report nil
// means no report ever arrived (unknown); a report with empty usages means
// the node genuinely found nothing configured.
type CredentialAdminNode struct {
	Node       string              `json:"node"`
	Kind       string              `json:"kind"` // runner | intake
	Report     *p.CredentialReport `json:"report"`
	ReportedAt string              `json:"reported_at,omitempty"`
}

// CredentialAdminView is the whole management read.
type CredentialAdminView struct {
	Nodes       []CredentialAdminNode  `json:"nodes"`
	Credentials []CredentialAdminGroup `json:"credentials"`
}

// ModelCredentials assembles the view. intakeConfigured is the Server's own
// single fact about its configured Intake endpoint: when true, the fixed
// logical source "intake" is listed even before its first report arrives
// (unknown), so an administrator can tell "configured, not yet reported"
// from "not configured".
func (s *Server) ModelCredentials(intakeConfigured bool) (CredentialAdminView, error) {
	view := CredentialAdminView{Nodes: []CredentialAdminNode{}, Credentials: []CredentialAdminGroup{}}
	records, err := s.loadCredentialReports()
	if err != nil {
		return view, err
	}
	// Known Runner nodes: every heartbeat-registered Runner (online or not)
	// plus any node that reported and is not currently registered.
	online, offline := s.runnerFacts()
	known := map[string]bool{}
	for _, e := range online {
		known[e.ID] = true
	}
	for _, id := range offline {
		known[id] = true
	}
	for node := range records {
		if node != credentialIntakeNode {
			known[node] = true
		}
	}
	ids := make([]string, 0, len(known))
	for id := range known {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		view.Nodes = append(view.Nodes, credentialAdminNode(id, records[id]))
	}
	if intakeConfigured {
		view.Nodes = append(view.Nodes, credentialAdminNode(credentialIntakeNode, records[credentialIntakeNode]))
	}
	// Cross-device groups: fold by derived ID in deterministic order.
	groups, order := credentialUseGroups(records)
	// #1195: attach each node's quota observations to the group of the
	// credential they observe, reusing the node DTO verbatim. Observations
	// reference only credentials their own report identifies, so every
	// observation lands in a group that exists.
	quota := map[string][]CredentialAdminQuota{}
	for _, node := range sortedCredentialNodes(records) {
		rec := records[node]
		for _, o := range rec.Report.QuotaObservations {
			if _, seen := groups[o.CredentialID]; !seen {
				continue
			}
			quota[o.CredentialID] = append(quota[o.CredentialID],
				CredentialAdminQuota{Node: node, CredentialQuotaObservation: adminQuotaObservation(o, s.now())})
		}
	}
	sort.Strings(order)
	for _, id := range order {
		view.Credentials = append(view.Credentials, CredentialAdminGroup{ID: id, Uses: groups[id], Quota: quota[id]})
	}
	return view, nil
}

// credentialUseGroups folds every stored report's identified candidates
// by derived credential ID — the same grouping the #1193 view shows and
// the #1196 plan view reuses verbatim. The returned order is sorted and
// deterministic. Credentials whose identification or ID shape the report
// contract does not accept are skipped, never guessed.
func credentialUseGroups(records map[string]credentialReportRecord) (map[string][]CredentialAdminUse, []string) {
	groups := map[string][]CredentialAdminUse{}
	var order []string
	for _, node := range sortedCredentialNodes(records) {
		rec := records[node]
		for _, u := range rec.Report.Usages {
			for _, c := range u.Candidates {
				if c.Credential.State != p.CredentialStateIdentified || !credentialIDPattern.MatchString(c.Credential.ID) {
					continue
				}
				id := c.Credential.ID
				if _, seen := groups[id]; !seen {
					order = append(order, id)
				}
				groups[id] = append(groups[id], CredentialAdminUse{
					Node: node, Scope: u.Scope, Role: u.Role,
					Project: u.Project, Identity: u.Identity,
					Position: c.Position, Model: c.Model, CLI: c.CLI, Provider: c.Provider,
					Subject: c.Credential.Subject,
				})
			}
		}
	}
	sort.Strings(order)
	return groups, order
}

// adminQuotaObservation applies the read-time staleness judgment: a fresh
// observation whose last successful snapshot was sampled more than
// credentialQuotaStaleAfter ago (Server clock, not the node's) is shown as
// stale. Everything else — states, reasons, attempt and observation
// times, the snapshot itself — passes through verbatim.
func adminQuotaObservation(o p.CredentialQuotaObservation, now time.Time) p.CredentialQuotaObservation {
	if o.State == p.CredentialQuotaStateFresh && o.LastSuccess != nil &&
		!o.LastSuccess.ObservedAt.IsZero() && now.Sub(o.LastSuccess.ObservedAt) > credentialQuotaStaleAfter {
		o.State = p.CredentialQuotaStateStale
	}
	return o
}

func credentialAdminNode(node string, rec credentialReportRecord) CredentialAdminNode {
	kind := "runner"
	if node == credentialIntakeNode {
		kind = "intake"
	}
	out := CredentialAdminNode{Node: node, Kind: kind}
	if rec.Report.Node != "" {
		rep := rec.Report
		out.Report = &rep
		out.ReportedAt = rec.ReportedAt.Format(time.RFC3339Nano)
	}
	return out
}

// serveModelCredentials answers GET /api/model-credentials for a verified
// admin only; every other caller answers 401 with no node or credential
// facts. The response is no-store: a cached admin report could survive the
// very reuse or rotation the next read must see.
func (s *Server) serveModelCredentials(w http.ResponseWriter, r *http.Request, intakeConfigured bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeSnippetErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, admin := p.AdminUser(r.Context()); !admin {
		writeSnippetErr(w, http.StatusUnauthorized, "管理认证失败：模型配置凭据读取需要已通过认证的管理员凭据")
		return
	}
	view, err := s.ModelCredentials(intakeConfigured)
	if err != nil {
		writeSnippetErr(w, http.StatusInternalServerError, "模型配置凭据读取失败："+err.Error())
		return
	}
	writeSnippetJSON(w, http.StatusOK, view)
}
