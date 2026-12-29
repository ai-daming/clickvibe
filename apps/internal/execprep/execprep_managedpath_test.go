package execprep

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// The recognition must adopt only a binary whose every path component
// matches the caller's managed tool cache layout
// (<root>/toolchain/<tool>/<os>-<arch>/<version>/bin/<name>); anything
// else — a similar prefix, a neighboring release, another tool's
// directory, a wrong depth — stays a plain host entry.
func TestCacheReleaseDirExactLayoutOnly(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "toolchain", "node", runtime.GOOS+"-"+runtime.GOARCH, "26.13.0")
	entry := filepath.Join(release, "bin", "node")
	if got, version := cacheReleaseDir(entry, root, toolenv.Node); got != release || version != "26.13.0" {
		t.Fatalf("cacheReleaseDir = %q/%q, want %q/26.13.0", got, version, release)
	}
	for name, path := range map[string]string{
		"outside root":            "/opt/homebrew/bin/node",
		"wrong tool":              filepath.Join(root, "toolchain", "go", runtime.GOOS+"-"+runtime.GOARCH, "1.25.3", "bin", "node"),
		"wrong os-arch":           filepath.Join(root, "toolchain", "node", "windows-amd64", "26.13.0", "bin", "node.exe"),
		"not under bin":           filepath.Join(root, "toolchain", "node", runtime.GOOS+"-"+runtime.GOARCH, "26.13.0", "lib", "node"),
		"missing version":         filepath.Join(root, "toolchain", "node", runtime.GOOS+"-"+runtime.GOARCH, "bin", "node"),
		"too deep":                filepath.Join(root, "toolchain", "node", runtime.GOOS+"-"+runtime.GOARCH, "26.13.0", "bin", "sub", "node"),
		"no toolchain top dir":    filepath.Join(root, "node", runtime.GOOS+"-"+runtime.GOARCH, "26.13.0", "bin", "node"),
		"model-cli payload root":  filepath.Join(root, "managed", "model-cli", "pi", "bin", "pi"),
		"root itself":             root,
		"sibling top-level entry": filepath.Join(root, "toolchain"),
	} {
		if got, _ := cacheReleaseDir(path, root, toolenv.Node); got != "" {
			t.Fatalf("%s: cacheReleaseDir(%s) = %q, want no adoption", name, path, got)
		}
	}
}

// A compatible host binary that provably lies inside the configured managed
// tool cache layout is selected as a managed release (#1023): the selection
// carries the release directory, the boundary normalizes and guards it the
// same way as a provisioned release, and the launch stays pinned to the
// exact probed entry. A cache-root release must never be reduced to a host
// entry file, which on macOS would grant only the entry and leave the
// payload unreadable under default-deny.
func TestPreparePathResolvedCacheReleaseIsManaged(t *testing.T) {
	root := t.TempDir()
	spec := toolenv.Spec{Tool: toolenv.Node, Version: "26.13.1"}
	release := toolenv.HostDir(root, spec)
	binDir := toolenv.BinDir(release)
	fakeHostBin(t, binDir, "node", "v26.13.1")
	if err := toolenv.WriteManifest(release, toolenv.Manifest{Tool: toolenv.Node, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	base := t.TempDir()
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	for _, d := range []string{wt, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var normalized []string
	res, err := Prepare(context.Background(), Request{
		Argv: []string{"node", "-e", "1"}, Worktree: wt, Tmp: tmp,
		Cache: func() (string, string, string) { return filepath.Join(root, "go-build"), root, "" },
		Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			t.Fatal("must not acquire: the cache release is already on PATH")
			return nil, errors.New("unreachable")
		},
		Normalize: func(dir string) (string, error) {
			normalized = append(normalized, dir)
			return dir, nil
		},
		Guard: func([]string, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	if len(res.Selections) != 1 {
		t.Fatalf("selections = %+v, want one", res.Selections)
	}
	sel := res.Selections[0]
	if sel.Source != SourceManaged || sel.Release != release {
		t.Fatalf("selection = %+v, want managed with release %q", sel, release)
	}
	if sel.Entry != filepath.Join(binDir, "node") {
		t.Fatalf("entry = %q, want the exact probed cache release binary", sel.Entry)
	}
	if !slices.Contains(normalized, release) {
		t.Fatalf("release %s was not normalized like a provisioned release: %v", release, normalized)
	}
	if res.Launch[0] != sel.Entry {
		t.Fatalf("launch = %v, want pinned to %q", res.Launch, sel.Entry)
	}
}

// A directory that merely mimics the managed cache layout — no manifest,
// or a manifest recording another version — is never promoted to a managed
// release: the selection stays a plain host entry (entry file only).
func TestPrepareLayoutMimicWithoutManifestStaysHost(t *testing.T) {
	for name, manifest := range map[string]*toolenv.Manifest{
		"no manifest":   nil,
		"wrong version": {Tool: toolenv.Node, Version: "0.0.1", OS: runtime.GOOS, Arch: runtime.GOARCH},
		"wrong tool":    {Tool: toolenv.Go, Version: "26.13.1", OS: runtime.GOOS, Arch: runtime.GOARCH},
		"wrong os":      {Tool: toolenv.Node, Version: "26.13.1", OS: "windows", Arch: runtime.GOARCH},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			spec := toolenv.Spec{Tool: toolenv.Node, Version: "26.13.1"}
			release := toolenv.HostDir(root, spec)
			binDir := toolenv.BinDir(release)
			fakeHostBin(t, binDir, "node", "v26.13.1")
			if manifest != nil {
				// Written directly: WriteManifest refuses a record that
				// contradicts the release directory, which is exactly the
				// mismatch being simulated here.
				data, _ := json.Marshal(manifest)
				if err := os.WriteFile(filepath.Join(release, toolenv.ManifestName), data, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", binDir)
			base := t.TempDir()
			wt := filepath.Join(base, "wt")
			tmp := filepath.Join(base, "tmp")
			for _, d := range []string{wt, tmp} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			res, err := Prepare(context.Background(), Request{
				Argv: []string{"node", "-e", "1"}, Worktree: wt, Tmp: tmp,
				Cache: func() (string, string, string) { return filepath.Join(root, "go-build"), root, "" },
				Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
					t.Fatal("must not acquire: the host entry satisfies the requirement")
					return nil, errors.New("unreachable")
				},
				Normalize: func(dir string) (string, error) {
					t.Fatal("must not normalize: the mimic is never promoted")
					return dir, nil
				},
				Guard: func([]string, string) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer res.Close()
			sel := res.Selections[0]
			if sel.Source != SourceHost || sel.Release != "" {
				t.Fatalf("selection = %+v, want plain host selection", sel)
			}
		})
	}
}

// A compatible host binary outside the managed cache layout keeps the
// existing host selection: no release, no normalization, exact entry file.
func TestPreparePlainHostSelectionUnchanged(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	fakeHostBin(t, binDir, "node", "v26.13.1")
	t.Setenv("PATH", binDir)
	base := t.TempDir()
	root := filepath.Join(base, "tools")
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	for _, d := range []string{wt, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	normalized := false
	res, err := Prepare(context.Background(), Request{
		Argv: []string{"node", "-e", "1"}, Worktree: wt, Tmp: tmp,
		Cache:     func() (string, string, string) { return "", root, "" },
		Normalize: func(dir string) (string, error) { normalized = true; return dir, nil },
		Guard:     func([]string, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	sel := res.Selections[0]
	if sel.Source != SourceHost || sel.Release != "" {
		t.Fatalf("selection = %+v, want plain host selection", sel)
	}
	if normalized {
		t.Fatal("a host selection must not normalize a release")
	}
}
