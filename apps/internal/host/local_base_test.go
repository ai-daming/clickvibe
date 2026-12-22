package host

import (
	"testing"
)

// Local Base resolves the target branch's current commit and reports a
// missing target as a failure without returning the previous SHA.
func TestLocalBaseTracksTargetAndFailsCleanly(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	ctx := t.Context()

	first := gitRevParse(t, p.Path, "refs/heads/main")
	base, err := h.Base(ctx)
	if err != nil || base != first {
		t.Fatalf("Base = %q, %v; want %s", base, err, first)
	}
	second := commitOnBranch(t, p.Path, "main", "advance.txt", "next")
	base, err = h.Base(ctx)
	if err != nil || base != second || base == first {
		t.Fatalf("advanced Base = %q, %v; want %s", base, err, second)
	}

	gitRunT(t, p.Path, "update-ref", "-d", "refs/heads/main")
	base, err = h.Base(ctx)
	if err == nil || base != "" {
		t.Fatalf("missing target Base = %q, %v; want an error and no old SHA", base, err)
	}
}
