//go:build darwin

package gocache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProjectHomeNativeAPFSJourney(t *testing.T) {
	cachePath := filepath.Join(t.TempDir(), "go-build")
	project := "example.com/project"
	otherProject := "example.com/other"

	const (
		fontRelPath = ".cache/unknown-builder/fonts/index.bin"
		fontContent = "font-index-v1"
		secretRel   = ".gitconfig"
		secret      = "fake-secret-token"
	)

	writeHomeFile := func(home, rel, content string) {
		t.Helper()
		path := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	readHomeFile := func(home, rel string) (string, bool) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(rel)))
		if os.IsNotExist(err) {
			return "", false
		}
		if err != nil {
			t.Fatalf("read %s: %v", filepath.Join(home, filepath.FromSlash(rel)), err)
		}
		return string(data), true
	}

	requireHomeFile := func(home, rel, want string) {
		t.Helper()
		got, ok := readHomeFile(home, rel)
		if !ok {
			t.Fatalf("expected %s in home %s", rel, home)
		}
		if got != want {
			t.Fatalf("%s in home %s = %q, want %q", rel, home, got, want)
		}
	}

	requireMissingHomeFile := func(home, rel string) {
		t.Helper()
		if got, ok := readHomeFile(home, rel); ok {
			t.Fatalf("unexpected %s in home %s with content %q", rel, home, got)
		}
	}

	prepare := func(projectName, home string) *ProjectHome {
		t.Helper()
		ph, err := PrepareProjectHome(cachePath, projectName, home, filepath.Dir(home))
		if err != nil {
			t.Fatalf("PrepareProjectHome(%q, %q): %v", projectName, home, err)
		}
		t.Cleanup(func() { ph.Close() })
		return ph
	}

	newHome := func() string {
		return filepath.Join(t.TempDir(), "home")
	}
	coldHome := newHome()
	cold := prepare(project, coldHome)

	writeHomeFile(coldHome, fontRelPath, fontContent)
	writeHomeFile(coldHome, secretRel, secret)

	if err := cold.Promote(); err != nil {
		t.Fatalf("Promote cold home: %v", err)
	}

	firstHome := newHome()
	prepare(project, firstHome)
	secondHome := newHome()
	prepare(project, secondHome)

	requireHomeFile(firstHome, fontRelPath, fontContent)
	requireMissingHomeFile(firstHome, secretRel)
	requireHomeFile(secondHome, fontRelPath, fontContent)
	requireMissingHomeFile(secondHome, secretRel)

	writeHomeFile(firstHome, fontRelPath, "font-index-mutated")
	writeHomeFile(firstHome, ".cache/unknown-builder/fonts/extra.bin", "extra")

	requireHomeFile(secondHome, fontRelPath, fontContent)
	requireMissingHomeFile(secondHome, ".cache/unknown-builder/fonts/extra.bin")

	laterHome := newHome()
	prepare(project, laterHome)
	requireHomeFile(laterHome, fontRelPath, fontContent)
	requireMissingHomeFile(laterHome, secretRel)
	requireMissingHomeFile(laterHome, ".cache/unknown-builder/fonts/extra.bin")

	trustedHome := newHome()
	trusted := prepare(project, trustedHome)
	writeHomeFile(trustedHome, fontRelPath, "font-index-v2")
	now := time.Now().Add(time.Second)
	if err := os.Chtimes(filepath.Join(trustedHome, fontRelPath), now, now); err != nil {
		t.Fatal(err)
	}
	if err := trusted.Promote(); err != nil {
		t.Fatal(err)
	}
	updatedHome := newHome()
	prepare(project, updatedHome)
	requireHomeFile(updatedHome, fontRelPath, "font-index-v2")
	requireHomeFile(secondHome, fontRelPath, fontContent)

	otherHome := newHome()
	prepare(otherProject, otherHome)
	requireMissingHomeFile(otherHome, fontRelPath)
	requireMissingHomeFile(otherHome, secretRel)

}
