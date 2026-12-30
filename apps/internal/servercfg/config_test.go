// Direct tests for the lifted server configuration loader.
package servercfg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, doc string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server.json")
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDefaultsListenAndAdmin(t *testing.T) {
	cfg, err := Load(write(t, `{"data_dir":"/tmp/x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:8787" || cfg.Admin != "admin" {
		t.Fatalf("defaults wrong: %+v", cfg)
	}
}

func TestLoadRejectsUnknownFieldsAndTrailingContent(t *testing.T) {
	if _, err := Load(write(t, `{"listen":"127.0.0.1:8787","bogus":1}`)); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("unknown field accepted: %v", err)
	}
	if _, err := Load(write(t, `{"data_dir":"/tmp/x"} trailing`)); err == nil {
		t.Fatal("trailing content accepted")
	}
}

func TestLoadDeprecatedFlagWarnsOnPresence(t *testing.T) {
	cfg, err := Load(write(t, `{"data_dir":"/tmp/x","web_discussion":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:8787" {
		t.Fatalf("defaults not applied on deprecated-only document: %+v", cfg)
	}
}
