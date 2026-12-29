package server

// #1083: the snippet reference scans over the identity catalog — which
// identities (global, project-exclusive local or project overlay) mount one
// global snippet. snippet.go's DeleteSnippet and SnippetReferences call these
// under the shared lock order identities.mu -> snippets.mu, so an identity
// write and a snippet delete can never interleave.

import (
	"slices"
	"sort"
)

// ---- snippet reference queries ----

// identitySnippetRefsLocked returns the sorted identity keys that mount
// snippet id, across the global catalog and every project's local layer and
// overlays. The caller holds identities.mu and snippets.mu (or neither, and
// calls this through snippetReferencesForLocked). Keys are "global:<id>",
// "project:<project>:<id>" for local identities and
// "project:<project>:<id>:overlay" for overlay references.
func identitySnippetRefsLocked(cat identityCatalog, snippetID string) []string {
	refs := []string{}
	add := func(key string, ids []string) {
		if slices.Contains(ids, snippetID) {
			refs = append(refs, key)
		}
	}
	for id, v := range cat.Global {
		add("global:"+id, v.SnippetIDs)
	}
	projects := make([]string, 0, len(cat.Projects))
	for name := range cat.Projects {
		projects = append(projects, name)
	}
	sort.Strings(projects)
	for _, name := range projects {
		pj := cat.Projects[name]
		for _, v := range pj.Local {
			add("project:"+name+":"+v.ID, v.SnippetIDs)
		}
		ovs := make([]string, 0, len(pj.Overlays))
		for id := range pj.Overlays {
			ovs = append(ovs, id)
		}
		sort.Strings(ovs)
		for _, id := range ovs {
			ov := pj.Overlays[id]
			add("project:"+name+":"+id+":overlay", ov.SnippetIDs)
			add("project:"+name+":"+id+":overlay", ov.SnippetIDsAppend)
		}
	}
	sort.Strings(refs)
	return refs
}

// identitySnippetReferenced reports whether any identity in the catalog
// references snippetID. The caller holds identities.mu.
func identitySnippetReferenced(cat identityCatalog, snippetID string) bool {
	for _, v := range cat.Global {
		if slices.Contains(v.SnippetIDs, snippetID) {
			return true
		}
	}
	for _, pj := range cat.Projects {
		for _, v := range pj.Local {
			if slices.Contains(v.SnippetIDs, snippetID) {
				return true
			}
		}
		for _, ov := range pj.Overlays {
			if slices.Contains(ov.SnippetIDs, snippetID) || slices.Contains(ov.SnippetIDsAppend, snippetID) {
				return true
			}
		}
	}
	return false
}

// snippetReferenceKeys returns the reference keys for one snippet. It takes
// identities.mu and must be called WITHOUT snippets.mu held (lock order is
// identities.mu -> snippets.mu).
func (s *Server) snippetReferenceKeys(snippetID string) ([]string, error) {
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return nil, err
	}
	return identitySnippetRefsLocked(cat, snippetID), nil
}
