package intakeagent

import (
	"context"
	"path/filepath"
	"testing"
)

func TestLeadThreadTools(t *testing.T) {
	req := leadTestRequest()
	l := &leadTurn{req: req, snap: filepath.Join(t.TempDir(), "repo")}
	ctx := context.WithValue(t.Context(), leadKey{}, l)
	ctx, _ = withTools(ctx, intakeTools(req))

	steps := []struct {
		actions        []string
		createOnly     bool
		confirmedScope string
	}{
		{actions: []string{"cancel", "direct"}, createOnly: true},
		{actions: []string{"cancel", "confirm"}, confirmedScope: "认证名优先"},
		{actions: []string{"confirm"}},
	}
	ids := map[string]string{"codex": "codex-thread", "claude": "claude-thread"}
	for i, step := range steps {
		req.Actions = step.actions
		req.CreateOnlyAllowed = step.createOnly
		req.ConfirmedScope = step.confirmedScope
		l.req = req
		ctx, _ = withTools(ctx, intakeTools(req))
		if !toolAllowed(ctx, "create_issue") {
			t.Fatalf("step %d: create_issue unavailable", i)
		}
		if i == len(steps)-1 && toolAllowed(ctx, "cancel") {
			t.Fatalf("confirm button round must not expose cancel")
		}
		for _, backend := range []string{"codex", "claude"} {
			j, err := l.journal(t.TempDir(), backend, leadThreadTools(ctx))
			if err != nil {
				t.Fatalf("step %d backend %s journal: %v", i, backend, err)
			}
			if i > 0 && j.id != ids[backend] {
				t.Fatalf("step %d backend %s resumed %q, want %q", i, backend, j.id, ids[backend])
			}
			if err := j.save(ids[backend]); err != nil {
				t.Fatalf("step %d backend %s save: %v", i, backend, err)
			}
		}
	}

	req.Actions = []string{"cancel"}
	req.CreateOnlyAllowed = false
	req.ConfirmedScope = ""
	l.req = req
	ctx, _ = withTools(ctx, intakeTools(req))
	if toolAllowed(ctx, "create_issue") {
		t.Fatal("create_issue must be unavailable")
	}
	for _, backend := range []string{"codex", "claude"} {
		j, err := l.journal(t.TempDir(), backend, leadThreadTools(ctx))
		if err != nil {
			t.Fatalf("revoked backend %s journal: %v", backend, err)
		}
		if j.id != "" {
			t.Fatalf("revoked backend %s reused journal %q", backend, j.id)
		}
	}
}
