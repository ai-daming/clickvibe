package runlog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeCheckDiagnosticConfinementAndCleanup(t *testing.T) {
	root := t.TempDir()
	task := "../untrusted/task"
	id, err := WriteMergeCheckDiagnostic(root, task, "error: assertion failed\n")
	if err != nil {
		t.Fatal(err)
	}
	path := MergeCheckDiagnosticPath(root, task, id)
	if filepath.Dir(filepath.Dir(path)) != root || MergeCheckDiagnosticPath(root, "other-task", id) != "" {
		t.Fatalf("unexpected resolution %q", path)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("diagnostic mode: %v, %v", info, err)
	}
	if _, err := WriteMergeCheckDiagnostic(root, task, strings.Repeat("x", MergeCheckDiagnosticLimit+1)); err == nil {
		t.Fatal("accepted oversized output")
	}
	outside := t.TempDir()
	target := filepath.Join(outside, "sentinel")
	if err := os.WriteFile(target, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if got := MergeCheckDiagnosticPath(root, task, id); got != "" {
		t.Fatalf("resolved a symlink file: %q", got)
	}
	if err := RemoveMergeCheckDiagnostics(root, task); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, mergeCheckDir(task))); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteMergeCheckDiagnostic(root, task, "error"); err == nil {
		t.Fatal("accepted a symlink directory")
	}
	for range 2 {
		if err := RemoveMergeCheckDiagnostics(root, task); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 || entries[0].Name() != "sentinel" {
		t.Fatalf("operations escaped log root: %v, %v", entries, err)
	}
}
