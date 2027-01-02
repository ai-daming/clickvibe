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

// CredentialAdminGroup folds one derived credential ID across every node
// that reported using it.
type CredentialAdminGroup struct {
	ID   string               `json:"id"`
	Uses []CredentialAdminUse `json:"uses"`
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
	for _, id := range order {
		view.Credentials = append(view.Credentials, CredentialAdminGroup{ID: id, Uses: groups[id]})
	}
	return view, nil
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
