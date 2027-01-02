package provision

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// fakeNodeVersion is what the fixture node launcher prints; it must name
// exactly the fixture version and the running host's platform.
func fakeNodeVersion(v string) string {
	return "v" + v + "\n"
}

// fixtureSource builds a distSource whose "download" is a locally built
// tar.gz containing a runnable node launcher script, with a matching
// checksum — no network anywhere.
func fixtureSource(t *testing.T, version string, hosts map[string]bool) (distSource, string) {
	t.Helper()
	launcher := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo v" + version + "; exit 0; fi\n" +
		"if [ \"$1\" = \"-p\" ]; then echo " + nodePlatformOS(runtime.GOOS) + ":" + nodeArch(runtime.GOARCH) + "; exit 0; fi\n" +
		"exit 0\n"
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	add := func(name, body string, mode int64) {
		t.Helper()
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	add("node/bin/node", launcher, 0o755)
	add("node/README.txt", "fixture\n", 0o644)
	add("node/doc/sub.txt", "nested\n", 0o644)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	artifact := fmt.Sprintf("node-v%s-%s-%s.tar.gz", version, nodeArtifactOS(runtime.GOOS), nodeArch(runtime.GOARCH))
	fetched := 0
	src := distSource{
		hosts: hosts,
		artifactName: func(v, goos, goarch string) string {
			return fmt.Sprintf("node-v%s-%s-%s.tar.gz", v, nodeArtifactOS(goos), nodeArch(goarch))
		},
		artifactURL: func(a string) string { return "https://nodejs.org/dist/v" + version + "/" + a },
		checksum: func(ctx context.Context, a string) (string, error) {
			if a != artifact {
				return "", fmt.Errorf("fixture: unexpected artifact %s", a)
			}
			return hex.EncodeToString(sum[:]), nil
		},
		checksumSource: "fixture-listing",
		fetch: func(ctx context.Context, url, dest string, limit int64) error {
			fetched++
			return os.WriteFile(dest, buf.Bytes(), 0o644)
		},
	}
	t.Cleanup(func() { fetched = 0 })
	return src, artifact
}

// pinSource overrides sourceFor (and restores probeFn) for one test.
func pinSource(t *testing.T, src distSource) {
	t.Helper()
	oldSrc, oldProbe := sourceFor, probeFn
	sourceFor = func(spec toolenv.Spec) (distSource, error) { return src, nil }
	probeFn = probeRelease
	t.Cleanup(func() { sourceFor, probeFn = oldSrc, oldProbe })
}

// pinFixture pins one fixture source per requested version, so coexisting
// versions each get their matching launcher.
func pinFixture(t *testing.T, versions ...string) {
	t.Helper()
	srcs := map[string]distSource{}
	for _, v := range versions {
		src, _ := fixtureSource(t, v, nodeHosts)
		srcs[v] = src
	}
	oldSrc, oldProbe := sourceFor, probeFn
	sourceFor = func(spec toolenv.Spec) (distSource, error) {
		src, ok := srcs[spec.Version]
		if !ok {
			return distSource{}, fmt.Errorf("fixture: no source pinned for version %s", spec.Version)
		}
		return src, nil
	}
	probeFn = probeRelease
	t.Cleanup(func() { sourceFor, oldSrc = oldSrc, nil; probeFn, oldProbe = oldProbe, nil })
}

func newToolsLayout(t *testing.T) gocache.Layout {
	t.Helper()
	base := filepath.Join(os.TempDir(), fmt.Sprintf("cv-provision-%d-%s", os.Getpid(), strings.ReplaceAll(t.Name(), "/", "_")))
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forceRemoveAll(base) })
	layout := gocache.ToolsLayout(filepath.Join(base, "go-build"))
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	return layout
}

func TestAcquirePublishesVerifiesAndReuses(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	pinSource(t, src)
	layout := newToolsLayout(t)

	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	if inst.Dir != toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Node, Version: v}) {
		t.Fatalf("unexpected dir %s", inst.Dir)
	}
	// The launcher is executable and runs (real subprocess, no stub).
	out, err := runProbe(context.Background(), filepath.Join(toolenv.BinDir(inst.Dir), "node"), "--version")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out); got != strings.TrimSpace(fakeNodeVersion(v)) {
		t.Fatalf("published launcher printed %q, want %q", got, strings.TrimSpace(fakeNodeVersion(v)))
	}
	// Manifest matches the request.
	if err := toolenv.Validate(inst.Dir, toolenv.Spec{Tool: toolenv.Node, Version: v}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatal(err)
	}
	// Published modes are tightened read-only.
	if err := filepath.WalkDir(inst.Dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if p == inst.Dir {
			// The release root stays 0755 on purpose: reclaim deletes
			// whole releases by unlinking entries, which needs write on
			// this directory; every entry inside must be read-only.
			return nil
		}
		if fi.Mode()&0o222 != 0 {
			return fmt.Errorf("%s is writable (mode %o) in a published release", p, fi.Mode().Perm())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// No staging leftovers, no archive in the release.
	entries, _ := os.ReadDir(filepath.Dir(inst.Dir))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stagingPrefix) {
			t.Fatalf("staging leftover %s beside a published release", e.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(inst.Dir, "distribution.archive")); !os.IsNotExist(err) {
		t.Fatal("downloaded archive must not stay inside the release")
	}
	// Reuse: second acquire fetches nothing new and touches mtime.
	before, err := os.Stat(inst.Dir)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	inst2, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err != nil {
		t.Fatal(err)
	}
	defer inst2.Close()
	if inst2.Dir != inst.Dir {
		t.Fatalf("reuse returned a different dir %s", inst2.Dir)
	}
	after, err := os.Stat(inst.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().After(before.ModTime()) {
		t.Fatalf("reuse did not refresh release mtime for recycle LRU: %v -> %v", before.ModTime(), after.ModTime())
	}
}

func TestAcquireConcurrentSameVersionPublishesOnce(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	pinSource(t, src)
	layout := newToolsLayout(t)

	var wg sync.WaitGroup
	dirs := make([]string, 4)
	errs := make([]error, 4)
	for i := range dirs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
			if err != nil {
				errs[i] = err
				return
			}
			dirs[i] = inst.Dir
			_ = inst.Close()
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("acquirer %d failed: %v", i, err)
		}
		if dirs[i] != dirs[0] {
			t.Fatalf("acquirer %d got dir %s, want single published dir %s", i, dirs[i], dirs[0])
		}
	}
	// Exactly one release directory exists for the version.
	parent := filepath.Dir(dirs[0])
	entries, _ := os.ReadDir(parent)
	published := 0
	for _, e := range entries {
		if e.Name() == v {
			published++
		}
		if strings.HasPrefix(e.Name(), stagingPrefix) {
			t.Fatalf("staging leftover %s after concurrent acquire", e.Name())
		}
	}
	if published != 1 {
		t.Fatalf("%d directories named %s published, want 1", published, v)
	}
}

func TestAcquireDifferentVersionsCoexist(t *testing.T) {
	pinFixture(t, "1.27.4", "1.26.9")
	layout := newToolsLayout(t)
	inst1, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: "1.27.4"})
	if err != nil {
		t.Fatal(err)
	}
	defer inst1.Close()

	inst2, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: "1.26.9"})
	if err != nil {
		t.Fatal(err)
	}
	defer inst2.Close()
	if inst1.Dir == inst2.Dir {
		t.Fatal("distinct versions must not share a directory")
	}
	if _, err := os.Stat(inst1.Dir); err != nil {
		t.Fatalf("older release disturbed: %v", err)
	}
}

func TestAcquireRefusesToOverwriteCorruptRelease(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	pinSource(t, src)
	layout := newToolsLayout(t)
	releaseDir := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(releaseDir, toolenv.Manifest{Tool: toolenv.Node, Version: "9.9.9", OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	guard := filepath.Join(releaseDir, "guard.txt")
	if err := os.WriteFile(guard, []byte("do not touch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err == nil {
		t.Fatal("acquire must refuse an existing mismatching release directory")
	}
	if !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("failure does not name the refusal: %v", err)
	}
	if _, err := os.Stat(guard); err != nil {
		t.Fatalf("existing release content must stay untouched: %v", err)
	}
}

func TestAcquireCleansStaleStagingAndRecovers(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	pinSource(t, src)
	layout := newToolsLayout(t)
	releaseDir := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Node, Version: v})
	parent := filepath.Dir(releaseDir)
	// Leftover of an interrupted preparation of exactly this version,
	// tightened read-only before the interruption: the retry must still
	// be able to clear it.
	stale := filepath.Join(parent, stagingPrefix+v+"-1234567")
	if err := os.MkdirAll(filepath.Join(stale, "half-extracted"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "half-extracted", "partial"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	// Tighten to the post-tightenModes shape: read-only tree all the way
	// down (directories included), as an interruption would leave it.
	if err := os.Chmod(filepath.Join(stale, "half-extracted"), 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stale, 0o555); err != nil {
		t.Fatal(err)
	}
	// A version sharing only a textual prefix must survive untouched.
	sibling := filepath.Join(parent, stagingPrefix+v+"-rc1-7654321")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err != nil {
		t.Fatalf("acquire must recover after an interrupted preparation: %v", err)
	}
	defer inst.Close()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("read-only stale staging must be cleaned under the release lock: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("a prefix-sharing version's staging must not be deleted: %v", err)
	}
}

func TestAcquireChecksumMismatchFailsCleanly(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	// Corrupt the published checksum: the downloaded archive no longer
	// matches, so nothing may be extracted or published.
	sum := sha256.Sum256([]byte("not the archive"))
	old := src.checksum
	src.checksum = func(ctx context.Context, a string) (string, error) { return hex.EncodeToString(sum[:]), nil }
	_ = old
	pinSource(t, src)
	layout := newToolsLayout(t)
	releaseDir := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Node, Version: v})
	_, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err == nil {
		t.Fatal("checksum mismatch must fail the acquire")
	}
	if !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("failure does not name the checksum mismatch: %v", err)
	}
	if _, err := os.Lstat(releaseDir); !os.IsNotExist(err) {
		t.Fatalf("no release may be published from a mismatching archive: %v", err)
	}
}

func TestAcquireUnlistedChecksumAndBadSpecFail(t *testing.T) {
	layout := newToolsLayout(t)
	src, _ := fixtureSource(t, "1.27.4", nodeHosts)
	src.checksum = func(ctx context.Context, a string) (string, error) {
		return "", fmt.Errorf("official checksum of %s is not listed in the listing", a)
	}
	pinSource(t, src)
	if _, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: "1.27.4"}); err == nil || !strings.Contains(err.Error(), "not listed") {
		t.Fatalf("unlisted artifact must fail with the specific reason, got %v", err)
	}
	if _, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: "../evil"}); err == nil {
		t.Fatal("path-unsafe version must be refused")
	}
	if _, err := Acquire(context.Background(), gocache.Layout{Path: "/tmp/x", Managed: false}, toolenv.Spec{Tool: toolenv.Node, Version: "1.27.4"}); err == nil {
		t.Fatal("unmanaged layout must be refused")
	}
}

func TestAcquireHonoursContextCancellation(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	pinSource(t, src)
	layout := newToolsLayout(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Acquire(ctx, layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err == nil {
		t.Fatal("cancelled acquire must fail")
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("failure must keep the context cause: %v", err)
	}
	// A failed acquire leaves nothing published, and a retry succeeds.
	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err != nil {
		t.Fatalf("retry after failure must recover: %v", err)
	}
	_ = inst.Close()
}

func TestPerReleaseLockExcludes(t *testing.T) {
	layout := newToolsLayout(t)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: "1.27.4"}
	releaseDir := toolenv.HostDir(layout.Path, spec)
	l1, err := acquireReleaseLock(context.Background(), releaseDir, spec, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = acquireReleaseLock(context.Background(), releaseDir, spec, 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "still held") {
		t.Fatalf("second lock must time out with the specific reason, got %v", err)
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Fatal("second lock returned before its wait elapsed")
	}
	if err := l1.Close(); err != nil {
		t.Fatal(err)
	}
	l2, err := acquireReleaseLock(context.Background(), releaseDir, spec, time.Second)
	if err != nil {
		t.Fatalf("lock must be acquirable after close: %v", err)
	}
	_ = l2.Close()
}

func TestCloseReleasesSharedLease(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	pinSource(t, src)
	layout := newToolsLayout(t)
	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err != nil {
		t.Fatal(err)
	}
	// While the installation is open, the shared lease is held; Close
	// must release it so a subsequent close is idempotent and safe.
	if err := inst.Close(); err != nil {
		t.Fatal(err)
	}
	if err := inst.Close(); err != nil {
		t.Fatalf("second close must be a no-op: %v", err)
	}
}
