package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReloadCapacityAcceptsFullConfigDocument(t *testing.T) {
	path := writeTempConfig(t, `{"node_id":"n1","state_dir":"/tmp/s","max_concurrent_tasks":6,"repos":[]}`)
	capacity, err := ReloadCapacity(path)
	if err != nil || capacity != 6 {
		t.Fatalf("capacity = %d, err = %v, want 6", capacity, err)
	}
}

// TestReloadCapacityOmittedKeyUsesStartupDefault verifies that a valid JSON
// object without the hot key reloads to the startup default instead of
// erroring, matching startup Parse semantics.
func TestReloadCapacityOmittedKeyUsesStartupDefault(t *testing.T) {
	path := writeTempConfig(t, `{"node_id":"n1","state_dir":"/tmp/s","repos":[]}`)
	capacity, err := ReloadCapacity(path)
	if err != nil || capacity != 3 {
		t.Fatalf("capacity = %d, err = %v, want startup default 3", capacity, err)
	}
}

func TestReloadCapacityRejectsInvalid(t *testing.T) {
	for _, spec := range []struct{ name, body string }{
		{"zero", `{"max_concurrent_tasks":0}`},
		{"negative", `{"max_concurrent_tasks":-1}`},
		{"wrong type", `{"max_concurrent_tasks":"3"}`},
		{"broken json", `{"max_concurrent_tasks":`},
		{"trailing garbage", `{"max_concurrent_tasks":6} oops`},
	} {
		path := writeTempConfig(t, spec.body)
		capacity, err := ReloadCapacity(path)
		if err == nil {
			t.Fatalf("%s: expected error, got capacity %d", spec.name, capacity)
		}
		if strings.Contains(err.Error(), spec.body) {
			t.Fatalf("%s: error must not quote file contents: %v", spec.name, err)
		}
	}
	if _, err := ReloadCapacity(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("missing file must error")
	}
}
