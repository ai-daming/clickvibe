//go:build darwin || linux

package gocache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProjectHomeRejectsUnsafeBaseline(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "go-build")
	home := filepath.Join(t.TempDir(), "home")
	const project = "project"
	handle, err := PrepareProjectHome(cache, project, home)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	personal := t.TempDir()
	t.Setenv("HOME", personal)
	sentinel := filepath.Join(personal, "credential")
	if err := os.WriteFile(sentinel, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := handle.baseline.Symlink(sentinel, "unsafe-link"); err != nil {
		t.Fatal(err)
	}

	private := filepath.Join(t.TempDir(), "home")
	_, err = PrepareProjectHome(cache, project, private)
	if !errors.Is(err, errHomeUnsafe) || !strings.Contains(err.Error(), "clone") || strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), personal) {
		t.Fatalf("unsafe clone diagnostic = %v", err)
	}
	if _, err := os.Lstat(private); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("refused clone made a partial HOME visible: %v", err)
	}
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatalf("cannot create private fallback: %v", err)
	}
}

func TestTrimProjectHomeRespectsLease(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "go-build")
	home := filepath.Join(t.TempDir(), "home")
	handle, err := PrepareProjectHome(cache, "project", home)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	cacheDir := filepath.Join(home, ".cache", "arbitrary")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "download"), []byte("asset"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := handle.Promote(); err != nil {
		t.Fatal(err)
	}
	projectDir := handle.project.Name()
	now := time.Now()
	old := now.Add(-15 * 24 * time.Hour)
	if err := filepath.WalkDir(projectDir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(path, old, old)
	}); err != nil {
		t.Fatal(err)
	}
	layout := ToolsLayout(cache)
	freed, failed, err := TrimTools(layout, Options{}, now, nil, nil)
	if freed != 0 || failed || err != nil {
		t.Fatalf("trim under lease = %d, %v, %v", freed, failed, err)
	}
	if _, err := os.Stat(projectDir); err != nil {
		t.Fatal(err)
	}
	handle.Close()
	freed, failed, err = TrimTools(layout, Options{}, now, nil, nil)
	if freed != 5 || failed || err != nil {
		t.Fatalf("trim after lease = %d, %v, %v", freed, failed, err)
	}
	if _, err := os.Stat(projectDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expired project baseline still exists: %v", err)
	}
}
