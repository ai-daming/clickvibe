package provision

// Regression tests for the acquire lease lifecycle, unambiguous staging
// boundaries, symlink refusal on managed paths, Node version-alias
// normalization and the ErrAlreadyPublished staged-cleanup contract.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// nodeFixtureSource builds a distSource whose "download" is a tar.gz with
// a runnable node launcher script reporting exactly version and the host
// platform — no network anywhere.
func nodeFixtureSource(t *testing.T, version string) distSource {
	t.Helper()
	launcher := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo v" + version + "; exit 0; fi\n" +
		"if [ \"$1\" = \"-p\" ]; then echo " + nodePlatformOS(runtime.GOOS) + ":" + nodeArch(runtime.GOARCH) + "; exit 0; fi\n" +
		"exit 0\n"
	src, _ := fixtureSourceNamed(t, "node-"+version, "node/bin/node", launcher, func(v, goos, goarch string) string {
		return fmt.Sprintf("node-v%s-%s-%s.tar.gz", v, nodeArtifactOS(goos), nodeArch(goarch))
	})
	return src
}

// TestSharedLeaseHeldUntilLastCloseBlocksTrimToolchains proves the acquire
// lease bug fix: every successful Acquire holds its own shared lease, and
// the reclaim wave's TrimToolchains may only run its real reclamation
// after the last holder closes.
func TestSharedLeaseHeldUntilLastCloseBlocksTrimToolchains(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	pinSource(t, src)
	layout := newToolsLayout(t)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: v}

	i1, fresh1, err := acquire(context.Background(), layout, spec)
	if err != nil || !fresh1 {
		t.Fatalf("first acquire: fresh=%v err=%v", fresh1, err)
	}
	i2, fresh2, err := acquire(context.Background(), layout, spec)
	if err != nil || fresh2 {
		t.Fatalf("second acquire must reuse: fresh=%v err=%v", fresh2, err)
	}
	if i1.Dir != i2.Dir {
		t.Fatalf("reuse must name the same release: %s vs %s", i1.Dir, i2.Dir)
	}

	// Both holders alive: reclaim must be skipped as a protective skip,
	// never a failure, and nothing is reclaimed.
	notes := func() (all []string) {
		reclaimed, failed, err := gocache.TrimToolchains(layout, gocache.Options{Retain: time.Nanosecond}, time.Now().Add(time.Hour), func(s string) { all = append(all, s) })
		if err != nil || failed {
			t.Fatalf("TrimToolchains with live holders: reclaimed=%d failed=%v err=%v", reclaimed, failed, err)
		}
		if reclaimed != 0 {
			t.Fatalf("reclaimed %d while two holders are alive", reclaimed)
		}
		return all
	}
	if n := notes(); len(n) == 0 || !strings.Contains(strings.Join(n, "; "), "active lease is held") {
		t.Fatalf("TrimToolchains with live holders must report the held lease, notes: %v", n)
	}

	// One holder closes: the other still protects the release.
	if err := i1.Close(); err != nil {
		t.Fatal(err)
	}
	if n := notes(); len(n) == 0 || !strings.Contains(strings.Join(n, "; "), "active lease is held") {
		t.Fatalf("TrimToolchains with one live holder must report the held lease, notes: %v", n)
	}

	// Last holder closes: real reclamation becomes possible and removes
	// the release.
	if err := i2.Close(); err != nil {
		t.Fatal(err)
	}
	var reclaimed int64
	var failed bool
	var tErr error
	reclaimed, failed, tErr = gocache.TrimToolchains(layout, gocache.Options{Retain: time.Nanosecond}, time.Now().Add(time.Hour), func(string) {})
	if tErr != nil || failed {
		t.Fatalf("TrimToolchains after last close: failed=%v err=%v", failed, tErr)
	}
	if reclaimed == 0 {
		t.Fatal("TrimToolchains after last close must reclaim the release")
	}
	if _, err := os.Stat(i2.Dir); !os.IsNotExist(err) {
		t.Fatalf("release must be gone after reclamation: %v", err)
	}
}

// fixtureSourceNamed builds a distSource whose "download" is a locally
// built tar.gz containing launcherPath (with its top-level wrapper
// directory) holding launcher's content, checksum included — no network
// anywhere.
func fixtureSourceNamed(t *testing.T, tag, launcherPath, launcher string, artifactName func(v, goos, goarch string) string) (distSource, string) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	header := &tar.Header{Name: launcherPath, Mode: 0o755, Size: int64(len(launcher)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(launcher)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	artifact := artifactName(fixtureTagVersion(tag), runtime.GOOS, runtime.GOARCH)
	return distSource{
		hosts: nodeHosts,
		artifactName: func(v, goos, goarch string) string {
			return artifactName(v, goos, goarch)
		},
		artifactURL: func(a string) string { return "https://nodejs.org/dist/" + a },
		checksum: func(ctx context.Context, a string) (string, error) {
			if a != artifact {
				return "", fmt.Errorf("fixture: unexpected artifact %s", a)
			}
			return hex.EncodeToString(sum[:]), nil
		},
		checksumSource: "fixture-listing",
		fetch: func(ctx context.Context, url, dest string, limit int64) error {
			return os.WriteFile(dest, buf.Bytes(), 0o644)
		},
	}, artifact
}

// fixtureTagVersion extracts the trailing version token of tag names like
// "node-22.14.0". Versions are digits and dots in fixtures.
func fixtureTagVersion(tag string) string {
	if i := strings.LastIndex(tag, "-"); i >= 0 {
		return tag[i+1:]
	}
	return tag
}

// TestNodeVersionAliasesShareOneRelease proves the "v" prefix
// normalization: v22.14.0 and 22.14.0 must land on one release directory,
// one lock and one publication, never two alias copies.
func TestNodeVersionAliasesShareOneRelease(t *testing.T) {
	src := nodeFixtureSource(t, "22.14.0")
	pinSource(t, src)
	layout := newToolsLayout(t)

	i1, fresh1, err := acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: "v22.14.0"})
	if err != nil || !fresh1 {
		t.Fatalf("acquire v22.14.0: fresh=%v err=%v", fresh1, err)
	}
	defer i1.Close()
	if want := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}); i1.Dir != want {
		t.Fatalf("canonical dir = %s, want %s", i1.Dir, want)
	}
	i2, fresh2, err := acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"})
	if err != nil || fresh2 {
		t.Fatalf("acquire 22.14.0 must reuse the v-spelled release: fresh=%v err=%v", fresh2, err)
	}
	defer i2.Close()
	if i2.Dir != i1.Dir {
		t.Fatalf("aliases must share one release: %s vs %s", i1.Dir, i2.Dir)
	}
}

// TestErrAlreadyPublishedDiscardsOwnStaged proves the ErrAlreadyPublished
// branch cleans up its own staged tree: when a concurrent publisher wins
// the rename race while we probe, our staging copy must be fully removed.
func TestErrAlreadyPublishedDiscardsOwnStaged(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	pinSource(t, src)
	layout := newToolsLayout(t)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: v}
	releaseDir := toolenv.HostDir(layout.Path, spec)

	// Simulate a concurrent publisher winning the rename race during our
	// probe: it publishes the release between our extraction and our
	// PublishStaged.
	oldProbe := probeFn
	probeFn = func(ctx context.Context, staged string, s toolenv.Spec, goos, goarch string) error {
		if err := probeRelease(ctx, staged, s, goos, goarch); err != nil {
			return err
		}
		if err := os.MkdirAll(releaseDir, 0o755); err != nil {
			return err
		}
		return toolenv.WriteManifest(releaseDir, toolenv.Manifest{Tool: s.Tool, Version: s.Version, OS: goos, Arch: goarch})
	}
	t.Cleanup(func() { probeFn = oldProbe })

	inst, fresh, err := acquire(context.Background(), layout, spec)
	if err != nil {
		t.Fatalf("acquire must succeed reusing the concurrently published release: %v", err)
	}
	defer inst.Close()
	if fresh {
		t.Fatal("acquire must report reuse, not a fresh publish, after ErrAlreadyPublished")
	}
	parent := filepath.Dir(releaseDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stagingPrefix) {
			t.Fatalf("our own staged tree must be discarded, leftover %s", e.Name())
		}
	}
}

// TestAcquireRefusesSymlinkedAncestor proves a swapped-in symlink between
// the cache root and the release parent refuses the acquire instead of
// carrying lock/staging files outside the managed cache.
func TestAcquireRefusesSymlinkedAncestor(t *testing.T) {
	const v = "1.27.4"
	src, _ := fixtureSource(t, v, nodeHosts)
	pinSource(t, src)
	layout := newToolsLayout(t)
	hostDir := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.RemoveAll(filepath.Dir(hostDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Dir(hostDir)); err != nil {
		t.Fatal(err)
	}
	_, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: v})
	if err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("acquire must refuse a symlinked managed ancestor, got %v", err)
	}
}

// TestLockAndReuseRefuseAbnormalShapes proves the lock file, lock
// directory and reuse candidate all reject swapped-in symlinks and
// non-directory shapes.
func TestLockAndReuseRefuseAbnormalShapes(t *testing.T) {
	const v = "1.27.4"
	layout := newToolsLayout(t)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: v}
	hostDir := toolenv.HostDir(layout.Path, spec)
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lockPath := lockPathFor(hostDir, spec)

	// Lock path swapped for a symlink: refused, nothing opened outside.
	outside := filepath.Join(t.TempDir(), "evil.lock")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, lockPath); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireReleaseLock(context.Background(), hostDir, spec, time.Second); err == nil || strings.Contains(err.Error(), "still held") {
		t.Fatalf("symlinked lock file must be refused, got %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("symlink target must stay untouched: %v", err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	// Lock path swapped for a directory: not a regular file, refused.
	if err := os.Mkdir(lockPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireReleaseLock(context.Background(), hostDir, spec, time.Second); err == nil || strings.Contains(err.Error(), "still held") {
		t.Fatalf("directory in place of the lock file must be refused, got %v", err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	// Reuse candidate swapped for a symlink: never used as the release.
	good := filepath.Join(t.TempDir(), "real-release")
	if err := os.MkdirAll(good, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(toolenv.Manifest{Tool: toolenv.Node, Version: v, OS: runtime.GOOS, Arch: runtime.GOARCH})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(good, toolenv.ManifestName), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(hostDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(good, hostDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(context.Background(), layout, spec); err == nil || !strings.Contains(err.Error(), "not a real release directory") {
		t.Fatalf("symlinked release directory must be refused on reuse, got %v", err)
	}
}
