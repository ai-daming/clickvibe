package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReloadSettingsParsesHotFields(t *testing.T) {
	path := writeTempConfig(t, `{"node_id":[],"listen":false,"defaults":{"roles":12},"max_concurrent_tasks":6,
		"repos":[{"repo":" Acme/First ","base_branch":{},"max_active_tasks":2},{"repo":"acme/second"}]}`)
	got, err := ReloadSettings(path)
	if err != nil || got.Capacity != 6 || len(got.RepoCaps) != 2 ||
		got.RepoCaps["acme/first"] != 2 || got.RepoCaps["acme/second"] != 0 {
		t.Fatalf("ReloadSettings = %+v, err = %v", got, err)
	}
	if _, ok := got.RepoCaps["acme/second"]; !ok {
		t.Fatal("omitted cap should resolve to an unlimited file baseline")
	}
	got, err = ReloadSettings(writeTempConfig(t, `{"max_concurrent_tasks":4}`))
	if err != nil || got.Capacity != 4 || len(got.RepoCaps) != 0 {
		t.Fatalf("node-only ReloadSettings = %+v, err = %v", got, err)
	}
}

func TestReloadSettingsRejectsCapsWithBoundedErrors(t *testing.T) {
	const marker = "reload-secret-marker"
	for _, test := range []struct {
		name, value string
		want        error
	}{
		{"negative", "-1", ErrInvalidMaxActiveTasks},
		{"null", "null", ErrInvalidMaxActiveTasks},
		{"fraction", "0.5", ErrInvalidMaxActiveTasks},
		{"oversized", strings.Repeat("9", 500), ErrInvalidMaxActiveTasks},
		{"secret", `"` + strings.Repeat(marker, 100) + `"`, ErrInvalidMaxActiveTasks},
		{"syntax", "!" + marker, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeTempConfig(t, `{"max_concurrent_tasks":7,"repos":[
				{"repo":"acme/test","max_active_tasks":`+test.value+`}]}`)
			got, err := ReloadSettings(path)
			if err == nil || got.Capacity != 0 || got.RepoCaps != nil {
				t.Fatalf("invalid reload returned %+v, err = %v", got, err)
			}
			if test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("ReloadSettings error = %v, want %v", err, test.want)
			}
			if detail := err.Error(); len(detail) > 200 || strings.Contains(detail, marker) || strings.Contains(detail, "\n") {
				t.Fatalf("expected a bounded, sanitized cause, got %q", detail)
			}
		})
	}
}

func TestReloadSettingsRejectsNullDocument(t *testing.T) {
	path := writeTempConfig(t, " \nnull\t")
	got, err := ReloadSettings(path)
	const want = "config: expected a valid JSON object (7 bytes)"
	if got.Capacity != 0 || got.RepoCaps != nil || err == nil || err.Error() != want {
		t.Fatalf("ReloadSettings = %+v, err = %v, want empty settings and %q", got, err, want)
	}
}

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
