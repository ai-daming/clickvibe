//go:build linux

package gocache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestProjectHomeOverlayLeases(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "go-build")
	memberHome := filepath.Join(t.TempDir(), "home")
	member, err := PrepareHomeOverlay(cache, "project", memberHome)
	if err != nil {
		t.Fatal(err)
	}
	defer member.Close()
	if duplicate, err := PrepareHomeOverlay(cache, "project", memberHome); !errors.Is(err, ErrHomeOverlayBusy) {
		if duplicate != nil {
			duplicate.Close()
		}
		t.Fatalf("active upper was reused: %v", err)
	}
	checks, err := PrepareHomeOverlay(cache, "project", filepath.Join(t.TempDir(), "home"))
	if err != nil {
		t.Fatal(err)
	}
	defer checks.Close()
	lower, upper, _ := checks.Paths()
	if err := os.Mkdir(filepath.Join(upper, ".cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, ".cache", "asset"), []byte("download"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checks.Promote(); !errors.Is(err, errLeaseBusy) {
		t.Fatalf("promotion while lower is in use: %v", err)
	}
	asset := filepath.Join(lower, ".cache", "asset")
	if _, err := os.Stat(asset); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("active lower was modified: %v", err)
	}
	member.Close()
	if err := checks.Promote(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(asset); err != nil || string(data) != "download" {
		t.Fatalf("promoted cache = %q, %v", data, err)
	}
}
