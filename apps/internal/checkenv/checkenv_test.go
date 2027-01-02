package checkenv

import (
	"context"
	"errors"
	"testing"
)

// mapReader is a minimal fixed-snapshot Reader, mirroring what the Server
// (fixed commit) and Team (worktree) implementations must provide in wave 2.
type mapReader struct {
	files     map[string]string
	truncated map[string]bool
}

func (r *mapReader) Read(_ context.Context, path string) (File, error) {
	if r.truncated[path] {
		return File{Data: []byte(r.files[path]), Complete: false}, nil
	}
	src, ok := r.files[path]
	if !ok {
		return File{}, ErrNotFound
	}
	return File{Data: []byte(src), Complete: true}, nil
}

func TestReaderClassifiesFullMissingTruncated(t *testing.T) {
	r := &mapReader{files: map[string]string{".node-version": "26.13.0\n"}, truncated: map[string]bool{"big.lock": true}}
	ctx := context.Background()

	f, err := r.Read(ctx, ".node-version")
	if err != nil || !f.Complete || string(f.Data) != "26.13.0\n" {
		t.Fatalf("full read: file=%+v err=%v", f, err)
	}

	f, err = r.Read(ctx, "apps/web/package-lock.json")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: want ErrNotFound, got file=%+v err=%v", f, err)
	}

	f, err = r.Read(ctx, "big.lock")
	if err != nil || f.Complete {
		t.Fatalf("truncated: want incomplete file, got file=%+v err=%v", f, err)
	}
}

func TestSnapshotKeepsProvenanceAndSeparatesKinds(t *testing.T) {
	s := &Snapshot{
		Entries: []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"}},
		Facts: []Fact{
			{Kind: FactHard, Tool: "node", Constraint: "26.13.0", Origin: Origin{File: ".node-version", Entry: 0}},
			{Kind: FactRecommended, Tool: "pnpm", Constraint: "12.4.1", Origin: Origin{File: "package.json", Entry: -1}},
			{Kind: FactCIExample, Tool: "node", Constraint: "22", Origin: Origin{File: ".github/workflows/ci.yml", Entry: 0}},
		},
		Unknowns:  []Unknown{{Tool: "npm", Cause: UnknownTruncated, Origin: Origin{File: "apps/web/package-lock.json", Entry: 0}}},
		Conflicts: []Conflict{{Facts: []Fact{{Tool: "node", Constraint: "26.13.0"}, {Tool: "node", Constraint: "22"}}, Note: "root file vs CI job"}},
	}

	hard := s.StepFacts(0)
	if len(hard) != 2 || hard[0].Kind != FactHard || hard[1].Kind != FactCIExample {
		t.Fatalf("StepFacts: got %+v", hard)
	}
	if len(s.Conflicts) != 1 || len(s.Conflicts[0].Facts) != 2 {
		t.Fatalf("conflicts: got %+v", s.Conflicts)
	}
	if s.Unknowns[0].Cause != UnknownTruncated {
		t.Fatalf("unknown cause: got %+v", s.Unknowns[0])
	}
}
