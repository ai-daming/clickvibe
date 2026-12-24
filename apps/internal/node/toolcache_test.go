package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestTrimToolCacheRespectsInheritedEnvAndGOCACHE(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := gocache.ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-20 * 24 * time.Hour)
	writeAged := func(rel string, n int) string {
		t.Helper()
		full := filepath.Join(tools.Path, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, make([]byte, n), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(full, old, old); err != nil {
			t.Fatal(err)
		}
		return full
	}
	npmFile := writeAged("npm/old.tgz", 1200)
	pwFile := writeAged("playwright/chromium-old/bin/chrome", 2400)
	_ = os.Chtimes(filepath.Dir(pwFile), old, old)
	_ = os.Chtimes(filepath.Join(tools.Path, "playwright", "chromium-old"), old, old)
	goModFile := writeAged("go-mod/cache/download/old.zip", 800)

	// Inherited GOCACHE skips go-build trim, while inherited GOMODCACHE protects go-mod.
	// Managed npm and playwright must still be reclaimed.
	t.Setenv("GOCACHE", filepath.Join(base, "user-go-build"))
	t.Setenv("GOMODCACHE", filepath.Join(base, "user-gomod"))
	t.Setenv("npm_config_cache", "")
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "")
	t.Setenv("PIP_CACHE_DIR", "")
	t.Setenv("npm_config_cache_dir", "")
	t.Setenv("npm_config_store_dir", "")
	t.Setenv("PNPM_CONFIG_CACHE_DIR", "")
	t.Setenv("PNPM_CONFIG_STORE_DIR", "")
	t.Setenv("YARN_GLOBAL_FOLDER", "")
	t.Setenv("YARN_CACHE_FOLDER", "")
	t.Setenv("GRADLE_USER_HOME", "")
	t.Setenv("MAVEN_USER_HOME", "")
	t.Setenv("MAVEN_OPTS", "")

	var notes []string
	rec, failed, lastFail := trimGoBuildCacheFacts(Config{GoBuildCache: goCache}, now, func(s string) { notes = append(notes, s) })
	if failed {
		t.Fatalf("unexpected failure: %s (notes=%v)", lastFail, notes)
	}
	if !rec.Happened || !rec.Known || rec.Bytes != 3600 {
		t.Fatalf("reclaim = %+v, want Happened=true Known=true Bytes=3600", rec)
	}
	if _, err := os.Stat(npmFile); !os.IsNotExist(err) {
		t.Fatalf("expired npm file must be reclaimed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tools.Path, "playwright", "chromium-old")); !os.IsNotExist(err) {
		t.Fatalf("expired playwright browser must be reclaimed: %v", err)
	}
	if _, err := os.Stat(goModFile); err != nil {
		t.Fatalf("protected go-mod file must remain: %v", err)
	}
}

func TestTrimToolCacheSkippedWhileClaimInUse(t *testing.T) {
	base := t.TempDir()
	runtime := filepath.Join(base, "runtime")
	claim := filepath.Join(runtime, strings.Repeat("a", 48))
	if err := os.MkdirAll(claim, 0o700); err != nil {
		t.Fatal(err)
	}
	goCache := filepath.Join(base, "go-build")
	tools := gocache.ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	f := filepath.Join(tools.Path, "pip", "old.whl")
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("cached"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, old, old); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCACHE", "")
	t.Setenv("PIP_CACHE_DIR", "")
	var notes []string
	rec, failed, _ := trimGoBuildCacheFacts(Config{Runtime: runtime, GoBuildCache: goCache}, time.Now(), func(s string) { notes = append(notes, s) })
	if failed || rec.Happened {
		t.Fatalf("active claim grace window must skip tool cache trim: rec=%+v failed=%v notes=%v", rec, failed, notes)
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("cached file must survive while claim is active: %v", err)
	}
}

func TestCollectStorageReportsManagedToolCache(t *testing.T) {
	t.Setenv("GOCACHE", "")
	base := t.TempDir()
	runtime := filepath.Join(base, "runtime")
	if err := os.MkdirAll(runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	// Nested under runtime: CountedInAdmin must be true.
	goCache := filepath.Join(runtime, "cache", "go-build")
	tools := gocache.ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 512)
	if err := os.MkdirAll(filepath.Join(tools.Path, "npm"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools.Path, "npm", "pkg.tgz"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	rep := collectStorage(Config{Runtime: runtime, GoBuildCache: goCache}, time.Now(), sweepFacts{})
	var found *p.StorageEntry
	for i := range rep.Entries {
		if rep.Entries[i].Kind == p.StorageToolCache {
			found = &rep.Entries[i]
		}
	}
	if found == nil {
		t.Fatalf("expected %s entry in report: %+v", p.StorageToolCache, rep.Entries)
	}
	if found.State != p.StorageMeasured || found.Label != p.StorageToolCacheLabel || !found.CountedInAdmin {
		t.Fatalf("unexpected tool cache entry: %+v", *found)
	}
	if found.Bytes <= int64(len(payload)) {
		t.Fatalf("expected tool cache bytes > %d, got %d", len(payload), found.Bytes)
	}

	// Foreign unmarked tool cache must not be adopted into the report.
	foreignBase := t.TempDir()
	foreignTools := filepath.Join(foreignBase, "tools")
	if err := os.MkdirAll(foreignTools, 0o700); err != nil {
		t.Fatal(err)
	}
	rep2 := collectStorage(Config{Runtime: runtime, GoBuildCache: filepath.Join(foreignBase, "go-build")}, time.Now(), sweepFacts{})
	for _, e := range rep2.Entries {
		if e.Kind == p.StorageToolCache {
			t.Fatalf("foreign unmarked tool cache must stay out of report: %+v", e)
		}
	}

	// Missing managed tool cache is reported as missing with fixed reason.
	missingBase := t.TempDir()
	rep3 := collectStorage(Config{Runtime: runtime, GoBuildCache: filepath.Join(missingBase, "go-build")}, time.Now(), sweepFacts{})
	foundMissing := false
	for _, e := range rep3.Entries {
		if e.Kind == p.StorageToolCache && e.State == p.StorageMissing && e.Reason == "the configured tool cache path does not exist" {
			foundMissing = true
		}
	}
	if !foundMissing {
		t.Fatalf("expected missing tool cache entry: %+v", rep3.Entries)
	}
}
