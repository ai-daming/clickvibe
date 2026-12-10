package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReloadSettingsParsesHotFields(t *testing.T) {
	path := writeTempConfig(t, `{"node_id":[],"listen":false,"defaults":{"roles":12},"max_concurrent_tasks":6,"max_concurrent_pi_turns":2,
		"repos":[{"repo":" Acme/First ","base_branch":{},"max_active_tasks":2},{"repo":"acme/second"}]}`)
	got, err := ReloadSettings(path)
	if err != nil || got.Capacity != 6 || len(got.RepoCaps) != 2 || got.MaxConcurrentPiTurns != 2 ||
		got.RepoCaps["acme/first"] != 2 || got.RepoCaps["acme/second"] != 0 {
		t.Fatalf("ReloadSettings = %+v, err = %v", got, err)
	}
	if _, ok := got.RepoCaps["acme/second"]; !ok {
		t.Fatal("omitted cap should resolve to an unlimited file baseline")
	}
	got, err = ReloadSettings(writeTempConfig(t, `{"max_concurrent_tasks":4}`))
	if err != nil || got.Capacity != 4 || len(got.RepoCaps) != 0 || got.MaxConcurrentPiTurns != 4 {
		t.Fatalf("node-only ReloadSettings = %+v, err = %v", got, err)
	}
}

func TestReloadSettingsRejectsCapsWithBoundedErrors(t *testing.T) {
	const marker = "reload-secret-marker"
	for _, test := range []struct{ name, value string }{
		{"negative", "-1"},
		{"null", "null"},
		{"fraction", "0.5"},
		{"oversized", strings.Repeat("9", 500)},
		{"secret", `"` + strings.Repeat(marker, 100) + `"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := writeTempConfig(t, `{"max_concurrent_tasks":7,"repos":[
				{"repo":"acme/test","max_active_tasks":`+test.value+`}]}`)
			got, err := ReloadSettings(path)
			if err == nil || got.Capacity != 0 || got.RepoCaps != nil {
				t.Fatalf("invalid reload returned %+v, err = %v", got, err)
			}
			const want = "config: repos[0]: max_active_tasks must be a nonnegative integer"
			if !errors.Is(err, ErrInvalidMaxActiveTasks) || err.Error() != want {
				t.Fatalf("ReloadSettings error = %q, want %q", err, want)
			}
			if detail := err.Error(); len(detail) > 200 || strings.Contains(detail, marker) || strings.Contains(detail, "\n") {
				t.Fatalf("expected a bounded, sanitized cause, got %q", detail)
			}
		})
	}
}

func TestReloadSettingsRejectsNonObjectDocument(t *testing.T) {
	for _, test := range []struct{ name, body string }{
		{"null", " \nnull\t"},
		{"array", `["reload-secret-marker"]`},
		{"string", `"reload-secret-marker"`},
		{"number", "42"},
		{"boolean", "true"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := ReloadSettings(writeTempConfig(t, test.body))
			want := fmt.Sprintf("config: expected a valid JSON object (%d bytes)", len(test.body))
			if got.Capacity != 0 || got.RepoCaps != nil || err == nil || err.Error() != want {
				t.Fatalf("ReloadSettings = %+v, err = %v, want empty settings and %q", got, err, want)
			}
		})
	}
}

// TestReloadCapacityStaysNarrow pins the historical contract: the capacity
// reader validates only the node capacity (plus protected globs) and ignores
// hot fields it does not return, including max_concurrent_pi_turns, which
// ReloadSettings owns.
func TestReloadCapacityStaysNarrow(t *testing.T) {
	path := writeTempConfig(t, `{"max_concurrent_tasks":6,"max_concurrent_pi_turns":"bogus","repos":[]}`)
	capacity, err := ReloadCapacity(path)
	if err != nil || capacity != 6 {
		t.Fatalf("capacity = %d, err = %v, want narrow 6, nil", capacity, err)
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
	const invalidCapacity = "config: max_concurrent_tasks must be a positive integer"
	for _, spec := range []struct{ name, body, want string }{
		{"zero", `{"max_concurrent_tasks":0}`, invalidCapacity},
		{"negative", `{"max_concurrent_tasks":-1}`, invalidCapacity},
		{"wrong type", `{"max_concurrent_tasks":"3"}`, invalidCapacity},
		{"broken json", `{"max_concurrent_tasks":`, "config: invalid JSON syntax at byte offset 24"},
		{"trailing garbage", `{"max_concurrent_tasks":6} oops`, "config: invalid JSON syntax at byte offset 28"},
	} {
		path := writeTempConfig(t, spec.body)
		capacity, err := ReloadCapacity(path)
		if capacity != 0 || err == nil || err.Error() != spec.want {
			t.Fatalf("%s: capacity = %d, err = %v, want zero capacity and %q", spec.name, capacity, err, spec.want)
		}
	}
	if _, err := ReloadCapacity(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("missing file must error")
	}
}

func TestReloadSettingsRejectsMalformedJSON(t *testing.T) {
	const marker = "reload-secret-marker"
	path := writeTempConfig(t, "!"+marker)
	got, err := ReloadSettings(path)
	const want = "config: invalid JSON syntax at byte offset 1"
	if got.Capacity != 0 || got.RepoCaps != nil || err == nil || err.Error() != want {
		t.Fatalf("ReloadSettings = %+v, err = %v, want empty settings and %q", got, err, want)
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		t.Fatalf("error must not wrap raw json.SyntaxError: %v", err)
	}
	if detail := err.Error(); len(detail) > 200 || strings.Contains(detail, "\n") ||
		strings.Contains(detail, marker) || strings.Contains(detail, path) {
		t.Fatalf("expected a bounded, single-line, marker- and path-free cause, got %q", detail)
	}
}
