package protocol

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSessionLogMovesOutOfNativeStateRoot(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "sessions")
	data := FormatSessionRecord(42, "start marker")
	if err := os.WriteFile(legacy, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if path, _, err := LstatSessionLog(dir); err != nil || path != legacy {
		t.Fatalf("legacy recovery path = %q, error %v", path, err)
	}
	if err := MigrateSessionLog(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(legacy, "api", "g1"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := MigrateSessionLog(dir); err != nil {
		t.Fatal(err)
	}
	path, _, err := LstatSessionLog(dir)
	if err != nil || path != filepath.Join(dir, SessionsFile) {
		t.Fatalf("current recovery path = %q, error %v", path, err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != data {
		t.Fatalf("process records were lost in migration: %q, %v", got, err)
	}
}
