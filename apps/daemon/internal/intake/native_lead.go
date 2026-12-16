package intake

import (
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
)

// rememberNativeLead records the recoverable native lead session reference for
// this successful turn. A nil ref means this turn has no recoverable session
// and clears any stale reference.
func (r *record) rememberNativeLead(ref *leadsession.Ref, repo config.Repo, o WorkerOptions) {
	if ref == nil {
		r.NativeLead = nil
		return
	}
	copied := *ref
	copied.Provider = o.AgentProvider
	if o.AgentBackend != "" {
		copied.Backend = o.AgentBackend
	}
	if o.AgentModel != "" {
		copied.Model = o.AgentModel
	}
	copied.Fingerprint = leadsession.Fingerprint(repo.Roles.Lead, repo.ModelConnections)
	if copied.BaseSHA == "" && r.NativeLead != nil &&
		r.NativeLead.ID == copied.ID &&
		r.NativeLead.Key == copied.Key &&
		r.NativeLead.Fingerprint == copied.Fingerprint {
		copied.BaseSHA = r.NativeLead.BaseSHA
	}
	r.NativeLead = &copied
}
