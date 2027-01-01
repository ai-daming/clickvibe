package host

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var _ protocol.IssueDependencyHost = (*localHost)(nil)

// Local references are GitSocial issue hashes. Never resolve a foreign
// project's identifier against this repository by dropping its qualifier.
func (h *localHost) localBlockers(refs []string) ([]string, error) {
	var ids []string
	for _, ref := range refs {
		repo, id, ok := strings.Cut(ref, "#")
		if !ok || id == "" || (repo != "" && repo != h.project.Name && repo != h.project.Repo) {
			return nil, fmt.Errorf("cannot resolve local blocker %q", ref)
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// GitSocial records blocked-by atomically at creation. Verify the stored
// links, never rewrite a changed relationship on replay.
func (h *localHost) SyncIssueDependencies(ctx context.Context, id string, want []string, _ string, add bool) error {
	if add {
		return nil
	}
	expected, err := h.localBlockers(want)
	if err != nil {
		return err
	}
	issue, err := h.Get(ctx, id)
	if err != nil {
		return err
	}
	slices.Sort(issue.Dependencies)
	if !slices.Equal(expected, issue.Dependencies) {
		return fmt.Errorf("local blockers on %s differ from authorized dependencies", id)
	}
	return nil
}
