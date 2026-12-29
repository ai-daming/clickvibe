//go:build !windows

package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// TestFlatZipSourceStagesProbesAndPublishes exercises a flat ZIP official
// source end to end through the shared Acquire path: checksum verification,
// flat ZIP extraction, executable probe, marker/manifest publication and
// reuse, without any network.
func TestFlatZipSourceStagesProbesAndPublishes(t *testing.T) {
	body := zipOf(t,
		zipEntry{name: "LICENSE", body: "license", mode: 0o644},
		zipEntry{name: "bin/gh", body: "#!/bin/sh\necho \"gh version " + GHPinnedVersion + " (fixture)\"\n", mode: 0o755},
	)
	sum := sha256.Sum256(body)
	artifact := fmt.Sprintf("gh_%s_%s_%s.zip", GHPinnedVersion, runtime.GOOS, runtime.GOARCH)
	src := distSource{
		hosts: releaseHosts,
		artifactName: func(v, goos, goarch string) string {
			return fmt.Sprintf("gh_%s_%s_%s.zip", v, "flat", "fixture")
		},
		artifactURL: func(a string) string {
			return "https://github.com/cli/cli/releases/download/v" + GHPinnedVersion + "/" + a
		},
		flatArchive: func(goos string) bool { return true },
		checksum: func(ctx context.Context, a string) (string, error) {
			return hex.EncodeToString(sum[:]), nil
		},
		checksumSource: "fixture-checksums.txt",
		fetch: func(ctx context.Context, url, dest string, limit int64) error {
			return os.WriteFile(dest, body, 0o644)
		},
	}
	oldSource := sourceFor
	defer func() { sourceFor = oldSource }()
	sourceFor = func(spec toolenv.Spec) (distSource, error) { return src, nil }

	layout := newToolsLayout(t)
	spec := toolenv.Spec{Tool: toolenv.GH, Version: GHPinnedVersion}
	inst, err := Acquire(context.Background(), layout, spec)
	if err != nil {
		t.Fatalf("acquire flat zip fixture: %v", err)
	}
	if err := inst.Close(); err != nil {
		t.Fatal(err)
	}
	_ = artifact
	if _, err := os.Stat(filepath.Join(toolenv.BinDir(inst.Dir), "gh")); err != nil {
		t.Fatalf("published flat zip missing bin/gh: %v", err)
	}
	// Reuse validates the published manifest without re-preparing.
	again, err := Acquire(context.Background(), layout, spec)
	if err != nil || again.Dir != inst.Dir {
		t.Fatalf("reuse flat zip release: dir=%s err=%v", again.Dir, err)
	}
	_ = again.Close()

	// A checksum mismatch never publishes.
	badRoot := t.TempDir()
	badLayout := gocache.ToolsLayout(badRoot)
	if err := badLayout.Ensure(); err != nil {
		t.Fatal(err)
	}
	wrong := sha256.Sum256([]byte("different"))
	src.checksum = func(ctx context.Context, a string) (string, error) { return hex.EncodeToString(wrong[:]), nil }
	sourceFor = func(spec toolenv.Spec) (distSource, error) { return src, nil }
	badSpec := toolenv.Spec{Tool: toolenv.GH, Version: "2.108.1"}
	if _, err := Acquire(context.Background(), badLayout, badSpec); err == nil {
		t.Fatal("checksum mismatch must fail acquisition")
	} else if !containsAll(err.Error(), "checksum mismatch") {
		t.Fatalf("unexpected mismatch error: %v", err)
	}
	release := toolenv.Dir(badLayout.Path, badSpec, runtime.GOOS, runtime.GOARCH)
	if _, statErr := os.Stat(release); !os.IsNotExist(statErr) {
		t.Fatalf("failed acquisition must not publish %s: %v", release, statErr)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}
