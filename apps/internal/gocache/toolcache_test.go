package gocache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestToolCacheRootDerivation(t *testing.T) {
	cases := []struct {
		goCache string
		want    string
	}{
		{"/home/u/.local/clickvibe/cache/go-build", "/home/u/.local/clickvibe/cache/tools"},
		{"/var/lib/clickvibe/cache/go-build/", "/var/lib/clickvibe/cache/tools"},
		{"/tmp/runner/go-cache", "/tmp/runner/go-cache-tools"},
		{"/go-build", "/go-build-tools"},
	}
	for _, tc := range cases {
		if got := ToolCacheRoot(tc.goCache); got != tc.want {
			t.Errorf("ToolCacheRoot(%q) = %q, want %q", tc.goCache, got, tc.want)
		}
	}
}

func TestToolsLayoutMarkerAndLease(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if tools.Path != filepath.Join(base, "tools") {
		t.Fatalf("unexpected tools path: %s", tools.Path)
	}
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tools.Path, ToolsMarker)); err != nil {
		t.Fatalf("missing tools marker: %v", err)
	}
	if err := tools.Owned(); err != nil {
		t.Fatalf("tools.Owned() failed: %v", err)
	}
	// Go build cache layout must NOT accept a tool cache marker.
	wrong := Layout{Path: tools.Path, Managed: true}
	if err := wrong.Owned(); err == nil {
		t.Fatal("go build layout must not adopt a tool cache marker")
	}
	// Foreign unmarked dir must be refused without writing a marker.
	foreign := filepath.Join(base, "foreign", "tools")
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	fl := ToolsLayout(filepath.Join(base, "foreign", "go-build"))
	if err := fl.Ensure(); err == nil {
		t.Fatal("foreign unmarked tool cache must be refused")
	}
	if _, err := os.Lstat(filepath.Join(foreign, ToolsMarker)); !os.IsNotExist(err) {
		t.Fatal("no marker may be written into foreign tool cache")
	}
	// Shared leases cooperate; exclusive trim is blocked while held.
	l1, err := tools.SharedLease()
	if err != nil {
		t.Fatal(err)
	}
	defer l1.Close()
	l2, err := tools.SharedLease()
	if err != nil {
		t.Fatalf("second shared lease must succeed: %v", err)
	}
	defer l2.Close()
	var notes []string
	_, failed, _ := TrimTools(tools, Options{}, time.Now(), nil, func(s string) { notes = append(notes, s) })
	if failed {
		t.Fatalf("lease contention is a protective skip, not a failure: %v", notes)
	}
	if len(notes) == 0 || !strings.Contains(notes[0], "active lease") {
		t.Fatalf("expected active-lease skip note, got %v", notes)
	}
}

func TestTrimToolsRetentionCapacityAtomicAndProtected(t *testing.T) {
	base := t.TempDir()
	tools := ToolsLayout(filepath.Join(base, "go-build"))
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	oldTime := now.Add(-20 * 24 * time.Hour)
	coldTime := now.Add(-3 * time.Hour)
	hotTime := now.Add(-10 * time.Minute)

	writeAged := func(rel string, size int, mt time.Time) string {
		t.Helper()
		p := filepath.Join(tools.Path, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Expired npm file -> removed by retention; empty subdir pruned.
	oldNpm := writeAged("npm/old/entry.tgz", 1000, oldTime)
	// 2. Expired Playwright browser dir -> removed atomically.
	oldPW := writeAged("playwright/chromium-old/bin/chrome", 2000, oldTime)
	_ = os.Chtimes(filepath.Dir(oldPW), oldTime, oldTime)
	_ = os.Chtimes(filepath.Join(tools.Path, "playwright", "chromium-old"), oldTime, oldTime)
	// 3. Mixed-age Playwright browser dir (one old file + one hot file) -> kept whole!
	mixedOld := writeAged("playwright/chromium-mixed/old-lib", 500, oldTime)
	mixedHot := writeAged("playwright/chromium-mixed/chrome", 500, hotTime)
	// 4. Read-only Go module @version dirs under a read-only parent:
	//    expired mod@v1.0.0 is removed cleanly while hot mod@v2.0.0 stays
	//    and the read-only parent keeps its original 0555 mode.
	modParent := filepath.Join(tools.Path, "go-mod", "example.com", "pkg")
	modDir := filepath.Join(modParent, "mod@v1.0.0")
	modFile := filepath.Join(modDir, "mod.go")
	modKeepDir := filepath.Join(modParent, "mod@v2.0.0")
	modKeepFile := filepath.Join(modKeepDir, "mod.go")
	for _, spec := range []struct {
		dir, file string
		mt        time.Time
		sz        int
	}{
		{modDir, modFile, oldTime, 1500},
		{modKeepDir, modKeepFile, hotTime, 300},
	} {
		if err := os.MkdirAll(spec.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(spec.file, make([]byte, spec.sz), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(spec.file, spec.mt, spec.mt); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(spec.dir, spec.mt, spec.mt); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(spec.dir, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(modParent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(modParent, 0o755)
		_ = os.Chmod(modDir, 0o755)
		_ = os.Chmod(modKeepDir, 0o755)
	})
	// 5. Protected top-level dir (e.g. inherited PIP_CACHE_DIR) -> untouched even if expired.
	protPip := writeAged("pip/old.whl", 3000, oldTime)
	// 6. Capacity test: cold file (>1h old) removed, hot file (<1h old) kept.
	coldYarn := writeAged("yarn/cache/cold.zip", 4000, coldTime)
	hotYarn := writeAged("yarn/cache/hot.zip", 4000, hotTime)
	// 7. Hard-linked file -> never removed.
	hlOrig := writeAged("maven-repo/orig.jar", 500, oldTime)
	hlPeer := filepath.Join(base, "outside-peer.jar")
	if err := os.Link(hlOrig, hlPeer); err != nil {
		t.Fatal(err)
	}
	// 8. Symlink inside tool cache -> never followed or removed.
	outsideTarget := filepath.Join(base, "outside-secret.txt")
	if err := os.WriteFile(outsideTarget, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(tools.Path, "gradle", "link.txt")
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, linkPath); err != nil {
		t.Fatal(err)
	}
	// 9. Foreign file directly under tools root -> untouched.
	foreignFile := filepath.Join(tools.Path, "unrelated.dat")
	if err := os.WriteFile(foreignFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	reclaimed, failed, lastErr := TrimTools(
		tools,
		Options{Retain: 14 * 24 * time.Hour, Capacity: 4500},
		now,
		map[string]bool{"pip": true},
		nil,
	)
	if failed {
		t.Fatalf("TrimTools failed unexpectedly: %v", lastErr)
	}
	wantReclaimed := int64(1000 + 2000 + 1500 + 4000)
	if reclaimed != wantReclaimed {
		t.Fatalf("reclaimed = %d, want %d", reclaimed, wantReclaimed)
	}
	// Removed items:
	for _, p := range []string{oldNpm, filepath.Dir(oldNpm), filepath.Join(tools.Path, "playwright", "chromium-old"), modDir, coldYarn} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed, err=%v", p, err)
		}
	}
	// Top-level tool subdirs remain.
	for _, top := range []string{"npm", "playwright", "go-mod", "pip", "yarn"} {
		if _, err := os.Stat(filepath.Join(tools.Path, top)); err != nil {
			t.Errorf("top-level tool dir %s should remain: %v", top, err)
		}
	}
	// Parent dir of removed Go module keeps its original read-only mode (0555).
	if fi, err := os.Lstat(modParent); err != nil {
		t.Fatalf("modParent missing: %v", err)
	} else if fi.Mode().Perm() != 0o555 {
		t.Errorf("modParent perm = %o, want 0555", fi.Mode().Perm())
	}
	// Preserved items:
	for _, p := range []string{mixedOld, mixedHot, modKeepFile, protPip, hotYarn, hlOrig, hlPeer, linkPath, outsideTarget, foreignFile, filepath.Join(tools.Path, ToolsMarker), filepath.Join(tools.Path, LeaseName)} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("expected %s to be preserved: %v", p, err)
		}
	}
}

func TestTrimToolsSkipsForeignAndMissing(t *testing.T) {
	base := t.TempDir()
	// Missing: silent no-op.
	missing := ToolsLayout(filepath.Join(base, "absent", "go-build"))
	var notes []string
	rec, failed, err := TrimTools(missing, Options{}, time.Now(), nil, func(s string) { notes = append(notes, s) })
	if rec != 0 || failed || err != nil || len(notes) != 0 {
		t.Fatalf("missing cache should skip silently: rec=%d failed=%v err=%v notes=%v", rec, failed, err, notes)
	}
	// Foreign unmarked directory: skip without deleting contents.
	foreign := filepath.Join(base, "tools")
	data := filepath.Join(foreign, "npm", "keep.tgz")
	if err := os.MkdirAll(filepath.Dir(data), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(data, []byte("user"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, failed, err = TrimTools(ToolsLayout(filepath.Join(base, "go-build")), Options{}, time.Now(), nil, func(s string) { notes = append(notes, s) })
	if rec != 0 || failed || err != nil {
		t.Fatalf("foreign cache should skip cleanly: rec=%d failed=%v err=%v", rec, failed, err)
	}
	if _, err := os.Stat(data); err != nil {
		t.Fatal("foreign tool cache content must stay intact")
	}
	// Ensure symlinked lease file is refused.
	owned := ToolsLayout(filepath.Join(base, "owned", "go-build"))
	if err := owned.Ensure(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(owned.Path, LeaseName)); err != nil {
		t.Fatal(err)
	}
	_, failed, _ = TrimTools(owned, Options{}, time.Now(), nil, nil)
	if !failed {
		t.Fatal("symlinked lease file must fail trim closed")
	}
	// Confirm lock file wasn't created outside.
	if f, err := os.OpenFile(target, os.O_RDWR, 0o600); err == nil {
		_ = lockLease(f, leaseExclusive)
		f.Close()
	}
}

func TestToolCacheSpecSharingClassification(t *testing.T) {
	// Identity-scoped tool homes: Gradle cannot redirect its download cache
	// out of GRADLE_USER_HOME, and that home also holds init scripts,
	// gradle.properties credentials and the daemon registry; MAVEN_USER_HOME
	// holds settings.xml and security credentials. They must never resolve to
	// the shared root; Maven's shareable repo goes through MAVEN_OPTS.
	identityScoped := map[string]bool{"GRADLE_USER_HOME": true, "MAVEN_USER_HOME": true}
	seen := map[string]bool{}
	for _, spec := range ToolCacheSpecs {
		if seen[spec.Env] {
			t.Errorf("duplicate spec for %s", spec.Env)
		}
		seen[spec.Env] = true
		if spec.Shared == identityScoped[spec.Env] {
			t.Errorf("%s: Shared=%v does not match identity-scoped expectation", spec.Env, spec.Shared)
		}
	}
	for _, env := range []string{"GRADLE_USER_HOME", "MAVEN_USER_HOME"} {
		if !identityScoped[env] {
			t.Fatalf("test setup: %s must be listed as identity-scoped", env)
		}
	}
	shared := SharedToolCacheSpecs()
	if len(shared) == 0 || len(shared) >= len(ToolCacheSpecs) {
		t.Fatalf("SharedToolCacheSpecs returned %d of %d specs", len(shared), len(ToolCacheSpecs))
	}
	for _, spec := range shared {
		if identityScoped[spec.Env] {
			t.Errorf("identity-scoped %s must be excluded from SharedToolCacheSpecs", spec.Env)
		}
	}
}

func TestTrimToolsStillTrimsLegacyGradleMavenHomes(t *testing.T) {
	// GRADLE_USER_HOME / MAVEN_USER_HOME no longer point at the shared root,
	// but remnants written by older runners remain regenerable downloads and
	// must still be trimmable under their exclusive lease.
	base := t.TempDir()
	tools := ToolsLayout(filepath.Join(base, "go-build"))
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-20 * 24 * time.Hour)
	write := func(rel string, size int, mt time.Time) {
		t.Helper()
		p := filepath.Join(tools.Path, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	write("gradle/caches/modules-2_old/file.jar", 700, old)
	write("maven/old/artifact.jar", 300, old)
	hot := filepath.Join(tools.Path, "gradle", "caches", "modules-2_hot")
	if err := os.MkdirAll(hot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hot, "file.jar"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	reclaimed, failed, err := TrimTools(tools, Options{Retain: time.Hour, Capacity: 1 << 30}, time.Now(), nil, nil)
	if err != nil || failed {
		t.Fatalf("trim failed: %v %v", err, failed)
	}
	if reclaimed != 1000 {
		t.Fatalf("reclaimed = %d, want 1000", reclaimed)
	}
	if _, err := os.Stat(filepath.Join(tools.Path, "gradle", "caches", "modules-2_old")); !os.IsNotExist(err) {
		t.Fatalf("expired legacy gradle entry must be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(hot, "file.jar")); err != nil {
		t.Fatalf("recent gradle entry must be kept: %v", err)
	}
}
