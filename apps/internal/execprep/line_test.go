package execprep

// Compatibility-line selection tests (#1030 through the shared #1021
// preparation): short Go/Node declarations stay lines through Resolve,
// resolve real published patches from the cache without bypassing the
// supply layer's line filter, and out-of-line hosts fall back to managed
// provisioning while exact pins keep exact equality.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

func lineTestDirs(t *testing.T) (wt, tmp string) {
	t.Helper()
	base := t.TempDir()
	wt = filepath.Join(base, "wt")
	tmp = filepath.Join(base, "tmp")
	for _, d := range []string{wt, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return wt, tmp
}

func writeLineFile(t *testing.T, wt, name, body string) {
	t.Helper()
	p := filepath.Join(wt, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func lineRelease(t *testing.T, root string, tool toolenv.Tool, version string) string {
	t.Helper()
	spec := toolenv.Spec{Tool: tool, Version: version}
	dir := toolenv.HostDir(root, spec)
	if err := os.MkdirAll(toolenv.BinDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	bin, script := "node", "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v"+version+"; else exit 0; fi\n"
	if tool == toolenv.Go {
		bin = "go"
		script = "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'go version go" + version + " linux/amd64'; else exit 0; fi\n"
	}
	if err := os.WriteFile(filepath.Join(toolenv.BinDir(dir), bin), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if tool == toolenv.Node {
		npm := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 11.20.0; else exit 0; fi\n"
		if err := os.WriteFile(filepath.Join(toolenv.BinDir(dir), "npm"), []byte(npm), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: tool, Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPrepareGoLineReusesPublishedReleaseAndRejectsOutOfLineHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell launchers")
	}
	wt, tmp := lineTestDirs(t)
	writeLineFile(t, wt, "go.mod", "module example.test/line\n\ngo 1.27\n")
	req, err := Resolve(context.Background(), wt, checkenv.Entry{Index: 0, Argv: []string{"go", "version"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}

	cachePath := filepath.Join(t.TempDir(), "go-build")
	root := ensureToolsLayout(t, cachePath)
	release := lineRelease(t, root, toolenv.Go, "1.27.3")
	stubSpec := toolenv.Spec{Tool: toolenv.Go, Version: "1.27"}
	build := func(hostVersion string, expectAcquire bool) Result {
		t.Helper()
		host := filepath.Join(t.TempDir(), "host-bin")
		if hostVersion != "" {
			fakeHostBin(t, host, "go", "go version go"+hostVersion+" linux/amd64")
		} else {
			if err := os.MkdirAll(host, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		acquired := 0
		res, err := Prepare(context.Background(), Request{
			Argv: []string{"go", "version"}, Worktree: wt, Tmp: tmp,
			Env:   []string{"PATH=" + host, "TMPDIR=" + tmp},
			Cache: func() (string, string, string) { return cachePath, root, "" },
			Acquire: func(_ context.Context, _ gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
				acquired++
				if got != stubSpec {
					t.Fatalf("Acquire spec = %+v, want compatibility line %+v", got, stubSpec)
				}
				return &provision.Installation{Dir: release}, nil
			},
			Normalize:   normalizeExisting(t),
			Guard:       func([]string, string) error { return nil },
			Requirement: req,
		})
		if err != nil {
			t.Fatalf("Prepare(host %q): %v", hostVersion, err)
		}
		if expectAcquire && acquired != 1 {
			t.Fatalf("host %q: Acquire called %d times, want 1", hostVersion, acquired)
		}
		if !expectAcquire && acquired != 0 {
			t.Fatalf("host %q: compatible line host must be reused without Acquire (called %d)", hostVersion, acquired)
		}
		return res
	}

	// A host below the declared minimum is rejected and the short
	// declaration stays the compatibility line for supply.
	for _, out := range []string{"1.26.5", "1.22.1", ""} {
		res := build(out, true)
		defer res.Close()
		sel := res.Selections[0]
		if sel.Version != "1.27" || sel.Source != SourceManaged || sel.Release != release || sel.ActualVersion != "1.27.3" {
			t.Fatalf("host %q selection = %+v, want managed line 1.27 release %s", out, sel, release)
		}
	}
	// The go directive is a minimum (#1021): a newer stable host on the
	// same or a later minor is kept, and the same-line host is reused.
	for _, host := range []string{"1.27.4", "1.28.0"} {
		res := build(host, false)
		defer res.Close()
		sel := res.Selections[0]
		if sel.Source != SourceHost || sel.Version != host || sel.ActualVersion != host {
			t.Fatalf("minimum host selection = %+v, want host %s kept", sel, host)
		}
	}
}

func TestPrepareNodeLineAppliesEnginesFilterThroughProvision(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell launchers")
	}
	wt, tmp := lineTestDirs(t)
	writeLineFile(t, wt, ".node-version", "22\n")
	writeLineFile(t, wt, "package.json", `{"engines":{"node":"<22.15.0"}}`)
	req, err := Resolve(context.Background(), wt, checkenv.Entry{Index: 0, Argv: []string{"node", "x.js"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	// Two valid cached releases: the higher 22.24.0 violates the declared
	// filter, so production provision.Acquire must reuse the satisfying
	// lower 22.14.0 with no network and no fabricated exact minimum.
	cachePath := filepath.Join(t.TempDir(), "go-build")
	root := ensureToolsLayout(t, cachePath)
	low := lineRelease(t, root, toolenv.Node, "22.14.0")
	_ = lineRelease(t, root, toolenv.Node, "22.24.0")
	host := emptyDir(t)
	res, err := Prepare(context.Background(), Request{
		Argv: []string{"node", "x.js"}, Worktree: wt, Tmp: tmp,
		Env:         []string{"PATH=" + host, "TMPDIR=" + tmp},
		Cache:       func() (string, string, string) { return cachePath, root, "" },
		Acquire:     provision.Acquire,
		Normalize:   normalizeExisting(t),
		Guard:       func([]string, string) error { return nil },
		Requirement: req,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	sel := res.Selections[0]
	if sel.Source != SourceManaged || sel.Version != "22" || sel.Release != low || sel.ActualVersion != "22.14.0" {
		t.Fatalf("filtered line selection = %+v, want managed line 22 release %s", sel, low)
	}
	if sel.NPMVersion != "11.20.0" {
		t.Fatalf("companion npm evidence = %q, want 11.20.0", sel.NPMVersion)
	}
	// A release violating the filters is refused before running.
	writeLineFile(t, wt, "package.json", `{"engines":{"node":">=22.30.0"}}`)
	req2, err := Resolve(context.Background(), wt, checkenv.Entry{Index: 0, Argv: []string{"node", "x.js"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	high := lineRelease(t, root, toolenv.Node, "22.24.0")
	_, err = Prepare(context.Background(), Request{
		Argv: []string{"node", "x.js"}, Worktree: wt, Tmp: tmp,
		Env:   []string{"PATH=" + host, "TMPDIR=" + tmp},
		Cache: func() (string, string, string) { return cachePath, root, "" },
		Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			return &provision.Installation{Dir: high}, nil
		},
		Normalize:   normalizeExisting(t),
		Guard:       func([]string, string) error { return nil },
		Requirement: req2,
	})
	if err == nil || !strings.Contains(err.Error(), "declared constraints") {
		t.Fatalf("violating release error = %v, want declared-constraints refusal", err)
	}
}

func TestPrepareNodeLineHostFilterAndExactPin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell launchers")
	}
	// Host on line but violating the engines filter is not reused; a host
	// inside the filter is reused; an exact pin still refuses another patch.
	for _, tc := range []struct {
		name        string
		files       map[string]string
		hostNode    string
		hostNPM     string
		wantHost    bool
		wantAcquire toolenv.Spec
	}{
		{"line-host-inside-filter", map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":">=22.14.0"}}`}, "22.15.0", "11.20.0", true, toolenv.Spec{}},
		{"line-host-outside-filter", map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":">=22.14.0"}}`}, "22.13.0", "11.20.0", false, toolenv.Spec{Tool: toolenv.Node, Version: "22"}},
		{"line-host-other-major", map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":">=22.14.0"}}`}, "26.13.1", "11.20.0", false, toolenv.Spec{Tool: toolenv.Node, Version: "22"}},
		{"exact-pin-refuses-newer-patch", map[string]string{".node-version": "22.14.0\n"}, "22.15.0", "11.20.0", false, toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt, tmp := lineTestDirs(t)
			for name, body := range tc.files {
				writeLineFile(t, wt, name, body)
			}
			req, err := Resolve(context.Background(), wt, checkenv.Entry{Index: 0, Argv: []string{"node", "x.js"}, Dir: "."})
			if err != nil {
				t.Fatal(err)
			}
			host := filepath.Join(t.TempDir(), "host-bin")
			fHostNodeDist(t, host, tc.hostNode, tc.hostNPM)
			cachePath := filepath.Join(t.TempDir(), "go-build")
			root := ensureToolsLayout(t, cachePath)
			releaseVersion := tc.wantAcquire.Version
			if releaseVersion == "22" {
				releaseVersion = "22.14.0"
			}
			release := ""
			if tc.wantAcquire.Version != "" {
				release = lineRelease(t, root, toolenv.Node, releaseVersion)
			}
			acquired := 0
			res, err := Prepare(context.Background(), Request{
				Argv: []string{"node", "x.js"}, Worktree: wt, Tmp: tmp,
				Env:   []string{"PATH=" + host, "TMPDIR=" + tmp},
				Cache: func() (string, string, string) { return cachePath, root, "" },
				Acquire: func(_ context.Context, _ gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
					acquired++
					if got != tc.wantAcquire {
						return nil, errors.New("unexpected spec: " + string(got.Tool) + "@" + got.Version)
					}
					return &provision.Installation{Dir: release}, nil
				},
				Normalize:   normalizeExisting(t),
				Guard:       func([]string, string) error { return nil },
				Requirement: req,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer res.Close()
			sel := res.Selections[0]
			if tc.wantHost {
				if acquired != 0 || sel.Source != SourceHost || sel.ActualVersion != tc.hostNode {
					t.Fatalf("host selection = %+v acquired=%d, want host %s", sel, acquired, tc.hostNode)
				}
				return
			}
			if acquired != 1 || sel.Source != SourceManaged || sel.Release != release {
				t.Fatalf("managed selection = %+v acquired=%d, want release %s", sel, acquired, release)
			}
		})
	}
}
