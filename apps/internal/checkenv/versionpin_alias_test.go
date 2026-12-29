package checkenv

// Review round: equal-length identical numeric pins must not conflict.
// String deduplication cannot collapse distinct spellings of one release
// ("v22.14.0" beside "22.14.0"), so the numeric comparison itself must
// recognize the alias; genuinely different pins of the same length still
// conflict.

import (
	"context"
	"testing"
)

func TestResolveEqualLengthAliasPinsDoNotConflict(t *testing.T) {
	ctx := context.Background()
	alias := map[string]string{
		".node-version":         "v22.14.0\n",
		"apps/web/package.json": `{"engines":{"node":"22.14.0"}}`,
	}
	s := Resolve(ctx, &mapReader{files: alias}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("alias spellings of one release must not conflict: %+v", s.Conflicts)
	}

	distinct := map[string]string{
		".node-version":         "22.14.0\n",
		"apps/web/package.json": `{"engines":{"node":"22.15.0"}}`,
	}
	s = Resolve(ctx, &mapReader{files: distinct}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	if len(s.Conflicts) != 1 {
		t.Fatalf("distinct equal-length pins must still conflict: %+v", s.Conflicts)
	}

	// A short pin beside a range with releases on the line stays
	// conflict-free; a provably disjoint range stays a conflict.
	partial := map[string]string{
		".node-version":         "22\n",
		"apps/web/package.json": `{"engines":{"node":">=22.14.0"}}`,
	}
	s = Resolve(ctx, &mapReader{files: partial}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("line partially intersecting the range must not conflict: %+v", s.Conflicts)
	}
	disjoint := map[string]string{
		".node-version":         "22\n",
		"apps/web/package.json": `{"engines":{"node":">=23.0.0"}}`,
	}
	s = Resolve(ctx, &mapReader{files: disjoint}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	if len(s.Conflicts) != 1 {
		t.Fatalf("provably disjoint line and range must conflict: %+v", s.Conflicts)
	}
}
