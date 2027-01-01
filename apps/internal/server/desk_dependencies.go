package server

import (
	"context"
	"slices"
	"sort"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Only authorized content can create a relationship. Human edits to the
// live body cannot authorize new edges. Use the immutable attempted body
// and confirmed local IDs, including blockers outside this batch.
func nativeRefs(pr p.Project, body string) []string {
	var refs []string
	for _, ref := range p.DeclaredDependencies(body) {
		repo, n, _ := strings.Cut(ref, "#")
		if repo == "" || repo == pr.Name || strings.EqualFold(repo, pr.Repo) {
			repo = pr.Repo
		}
		refs = append(refs, repo+"#"+n)
	}
	sort.Strings(refs)
	return slices.Compact(refs)
}

// First add missing edges on protected new Issues. Then do a read-only
// pass over the entire batch, including independent and resumed items.
func (s *Server) deskNativeDependencies(ctx context.Context, st *deskSeriesState) (string, error) {
	h, ok := s.hosts[st.Project].(p.IssueDependencyHost)
	pr := s.projects[st.Project]
	if !ok {
		return "", nil
	}
	ids := deskResolvedIDs(st)
	ctx = p.WithDeskWriteGate(ctx, s.DeskWriteGateFor(st.Project, st.Series, st.Current, 0))
	for _, add := range []bool{true, false} {
		for key, rec := range st.Items {
			if rec.Withdrawn || rec.State == p.DeskItemReused {
				continue
			}
			refs := nativeRefs(pr, deskRenderBody(rec.Intent, ids))
			if add && (len(refs) == 0 || rec.State == p.DeskItemReleased) {
				continue
			}
			if add {
				rc, err := deskRequestReceipt(s.root, st.Project, rec.Intent.RequestID)
				if err != nil {
					return key, err
				}
				if rc.IgnoreRemoved || rc.RemovePending {
					continue
				}
			}
			if err := h.SyncIssueDependencies(ctx, rec.IssueID, refs, rec.Intent.RequestID, add); err != nil {
				return key, err
			}
		}
	}
	return "", nil
}
