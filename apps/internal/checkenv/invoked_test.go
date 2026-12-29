package checkenv

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestResolveInvokedFamilies covers the shared execution-preparation
// metadata (#1021 wave 3): the managed Go/Node families an entry provably
// invokes — directly, through a `sh -c` command string, or through a
// traced shell script on a provable path — while a wrapper that invokes
// nothing managed (python) records none.
func TestResolveInvokedFamilies(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "ci.sh"), []byte("#!/bin/sh\nnode build.js\ngo test ./...\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	snap := Resolve(context.Background(), NewWorktreeReader(root), []Entry{
		{Index: 0, Argv: []string{"go", "test", "./..."}, Dir: "."},
		{Index: 1, Argv: []string{"sh", "-c", "cd web && npm run build"}, Dir: "."},
		{Index: 2, Argv: []string{"bash", "scripts/ci.sh"}, Dir: "."},
		{Index: 3, Argv: []string{"python3", "tools/check.py"}, Dir: "."},
	})
	cases := map[int][]string{
		0: {"go"},
		1: {"node"},
		2: {"go", "node"},
		3: nil,
	}
	for idx, want := range cases {
		got := snap.InvokedFamilies(idx)
		if len(got) != len(want) {
			t.Fatalf("entry %d: InvokedFamilies = %v, want %v", idx, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("entry %d: InvokedFamilies = %v, want %v", idx, got, want)
			}
		}
	}
	// The metadata never appears as a version fact.
	if len(snap.StepFacts(3)) != 0 && snap.InvokedFamilies(3) != nil {
		t.Fatalf("python entry recorded invoked metadata: %v", snap.InvokedFamilies(3))
	}
}
