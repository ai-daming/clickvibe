package team

// Issue #1085: the consumption side of the fold-resolved frozen snapshot.
// The Server freezes the #1082 four-tier fold resolved for the
// authenticated Runner into the Job snapshot (#1085 wave 2); these tests
// pin that the Team actually executes those frozen models — including over
// an unrelated Runner-local fallback command — and that an identity whose
// fold resolves no model keeps the Runner-local command unchanged.

import (
	"slices"
	"testing"

	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestSnapshotModelsDriveMemberCommand1085 proves the resolution the Team
// binds at run start: a frozen identity with a concrete model wins over the
// Runner-local role command (both the canonical role bindings via
// Models.Command and a Lead-staffed worker via the specialist definition's
// own model), and a frozen identity without a model keeps the local
// command — the no-model compatibility fallback.
func TestSnapshotModelsDriveMemberCommand1085(t *testing.T) {
	localFallback := []string{"claude", "-p", "--model", "local-fallback"}
	local := protocol.Models{Lead: localFallback, Worker: localFallback, Reviewer: localFallback}

	codexModel := &protocol.IdentityModel{CLI: "codex", Model: "gpt-x"}
	snap := protocol.IdentitySnapshot{Identities: []protocol.FrozenIdentity{
		{ID: "lead", Role: protocol.IdentityRoleLead, Prompt: "lead"},
		{ID: "worker", Role: protocol.IdentityRoleWorker, Prompt: "worker", Model: codexModel},
		{ID: "reviewer", Role: protocol.IdentityRoleReviewer, Prompt: "reviewer"},
	}}
	models := snapshotModels(local, snap)

	// The canonical worker role binds through Models.Command, the exact
	// resolution bindFrozenRoles uses: the frozen model wins over the local
	// fallback.
	if got := models.Command("worker"); !slices.Equal(got, identityModelArgv(local, "worker", codexModel)) {
		t.Fatalf("worker command %v, want the frozen codex model argv", got)
	}
	// An identity whose frozen model is empty keeps the Runner-local
	// command — no invented model, no silent substitution.
	if got := models.Command("lead"); !slices.Equal(got, localFallback) {
		t.Fatalf("lead command %v, want the Runner-local fallback", got)
	}
	if got := models.Command("reviewer"); !slices.Equal(got, localFallback) {
		t.Fatalf("reviewer command %v, want the Runner-local fallback", got)
	}

	// A Lead-staffed worker resolves the specialist definition's own model
	// first (bindWorkerSpecialist): the frozen model again wins over the
	// local worker command.
	for _, sp := range models.Specialists {
		if sp.ID == "worker" && len(sp.Model) > 0 {
			if !slices.Equal(sp.Model, identityModelArgv(local, "worker", codexModel)) {
				t.Fatalf("worker specialist argv %v, want the frozen codex model argv", sp.Model)
			}
			return
		}
	}
	t.Fatal("snapshot lost the worker specialist definition")
}
