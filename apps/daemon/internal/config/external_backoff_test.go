package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mustParseBackoff(t *testing.T, doc string) Config {
	t.Helper()
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return cfg
}

func backoffConfigDoc(member string) string {
	return `{"node_id":"n","state_dir":"state"` + member + `,"repos":[{"repo":"acme/test"}]}`
}

// The startup default is the 1m/5m/15m/30m schedule and the shared accessor
// caps consecutive failures at the last configured interval.
func TestExternalRetryBackoffDefaults(t *testing.T) {
	cfg := mustParseBackoff(t, backoffConfigDoc(""))
	for attempt, want := range map[int]time.Duration{
		0: time.Minute, -3: time.Minute, 1: time.Minute, 2: 5 * time.Minute,
		3: 15 * time.Minute, 4: 30 * time.Minute, 5: 30 * time.Minute, 99: 30 * time.Minute,
	} {
		if got := cfg.ExternalBackoffDelay(attempt); got != want {
			t.Fatalf("ExternalBackoffDelay(%d) = %s, want %s", attempt, got, want)
		}
	}
}

// A configured schedule replaces the default member by member and still
// caps at its own last interval.
func TestExternalRetryBackoffConfiguredSchedule(t *testing.T) {
	cfg := mustParseBackoff(t, backoffConfigDoc(`,"external_retry_backoff":["2m","7m"]`))
	for attempt, want := range map[int]time.Duration{
		1: 2 * time.Minute, 2: 7 * time.Minute, 3: 7 * time.Minute, 50: 7 * time.Minute,
	} {
		if got := cfg.ExternalBackoffDelay(attempt); got != want {
			t.Fatalf("ExternalBackoffDelay(%d) = %s, want %s", attempt, got, want)
		}
	}
	// A single-entry schedule is the constant spacing, including attempt 1.
	single := mustParseBackoff(t, backoffConfigDoc(`,"external_retry_backoff":["90s"]`))
	if got := single.ExternalBackoffDelay(7); got != 90*time.Second {
		t.Fatalf("single-entry delay = %s, want 1m30s", got)
	}
	// The type accessor falls back to the default on an empty schedule.
	var empty ExternalRetryBackoff
	if got := empty.Delay(2); got != 5*time.Minute {
		t.Fatalf("empty schedule delay = %s, want the 5m default", got)
	}
}

// Invalid schedules are rejected with a bounded field-naming diagnostic.
func TestExternalRetryBackoffRejected(t *testing.T) {
	for name, member := range map[string]string{
		"empty array":  `"external_retry_backoff":[]`,
		"zero":         `"external_retry_backoff":["1m","0s"]`,
		"negative":     `"external_retry_backoff":["-5m"]`,
		"not string":   `"external_retry_backoff":[60]`,
		"malformed":    `"external_retry_backoff":["soon"]`,
		"not array":    `"external_retry_backoff":"1m"`,
		"null literal": `"external_retry_backoff":null`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(backoffConfigDoc("," + member)))
			// null means omitted and must apply the default, not reject.
			if name == "null literal" {
				if err != nil {
					t.Fatalf("null member rejected: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Parse accepted %s", member)
			}
		})
	}
}

// The reload mechanism resolves the member like the other node-wide caps:
// omitted or null resets the customized schedule to the startup default, a
// present value applies, and an invalid value rejects the whole snapshot.
func TestExternalRetryBackoffReload(t *testing.T) {
	base := mustParseBackoff(t, backoffConfigDoc(`,"external_retry_backoff":["2m","9m"]`))
	path := filepath.Join(t.TempDir(), "daemon.json")

	// Omitted member: the customized schedule resets to the default.
	if err := os.WriteFile(path, []byte(`{"max_concurrent_tasks":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	settings, err := ReloadSnapshot(path, base)
	if err != nil {
		t.Fatal(err)
	}
	if got := settings.Baseline.ExternalBackoffDelay(1); got != time.Minute {
		t.Fatalf("omitted reload delay = %s, want the 1m default", got)
	}
	if got := settings.ExternalRetryBackoff.Delay(3); got != 15*time.Minute {
		t.Fatalf("narrow reload delay = %s, want the 15m default", got)
	}

	// Present member: applied to the snapshot baseline.
	if err := os.WriteFile(path, []byte(`{"external_retry_backoff":["3m","8m"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	settings, err = ReloadSnapshot(path, base)
	if err != nil {
		t.Fatal(err)
	}
	if got := settings.Baseline.ExternalBackoffDelay(3); got != 8*time.Minute {
		t.Fatalf("configured reload delay = %s, want 8m", got)
	}

	// Invalid member: the whole snapshot fails.
	if err := os.WriteFile(path, []byte(`{"external_retry_backoff":["3m","nope"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReloadSnapshot(path, base); err == nil {
		t.Fatal("ReloadSnapshot accepted an invalid external_retry_backoff")
	}
	if _, err := ReloadSettings(path); err == nil {
		t.Fatal("ReloadSettings accepted an invalid external_retry_backoff")
	}
}
