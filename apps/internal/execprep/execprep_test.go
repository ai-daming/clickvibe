package execprep

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

func fakeHostBin(t *testing.T, dir, name, version string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	arg := "version"
	if name == "node" {
		arg = "--version"
	}
	script := "#!/bin/sh\nif [ \"$1\" = \"" + arg + "\" ]; then echo " + version + "; fi\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func writeFakeRelease(t *testing.T, root string, spec toolenv.Spec, script string) string {
	t.Helper()
	dir := toolenv.HostDir(root, spec)
	if err := os.MkdirAll(toolenv.BinDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := "go"
	if spec.Tool == toolenv.Node {
		bin = "node"
	}
	if err := os.WriteFile(filepath.Join(toolenv.BinDir(dir), bin), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func ensureToolsLayout(t *testing.T, cachePath string) string {
	t.Helper()
	layout := gocache.ToolsLayout(cachePath)
	if err := layout.Ensure(); err != nil {
		t.Fatalf("ensure tools layout: %v", err)
	}
	return layout.Path
}

func emptyDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "empty-bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func normalizeExisting(t *testing.T) func(string) (string, error) {
	t.Helper()
	return func(dir string) (string, error) {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", err
		}
		return filepath.Clean(real), nil
	}
}

func envLookup(env []string, key string) (string, bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

func requireMissing(t *testing.T, err error) *MissingError {
	t.Helper()
	if err == nil {
		t.Fatal("expected a typed missing-prerequisite error")
	}
	var me *MissingError
	if !errors.As(err, &me) {
		t.Fatalf("error is %T, want *MissingError: %v", err, err)
	}
	return me
}

func TestPrepareUntouchedCommands(t *testing.T) {
	base := t.TempDir()
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	for _, d := range []string{wt, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cacheCalled := false
	acquireCalled := false
	for _, argv := range [][]string{
		{"make", "check"},
		{"./node", "script.js"},
		{"/usr/bin/node", "script.js"},
		{"C:\\tools\\node.exe", "script.js"},
		nil,
	} {
		res, err := Prepare(context.Background(), Request{
			Argv: argv, Worktree: wt, Tmp: tmp,
			Cache: func() (string, string, string) {
				cacheCalled = true
				return "", "", ""
			},
			Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				acquireCalled = true
				return nil, errors.New("must not acquire")
			},
			Normalize: normalizeExisting(t),
			Guard: func([]string, string) error {
				return errors.New("must not guard")
			},
		})
		if err != nil {
			t.Fatalf("%v: unexpected error: %v", argv, err)
		}
		if len(res.Additions) != 0 || len(res.Selections) != 0 {
			t.Fatalf("%v: untouched command returned additions=%v selections=%v", argv, res.Additions, res.Selections)
		}
		if len(argv) == 0 {
			if len(res.Launch) != 0 {
				t.Fatalf("empty argv launch = %v, want empty", res.Launch)
			}
		} else if !slices.Equal(res.Launch, argv) {
			t.Fatalf("%v: launch argv = %v, want unchanged", argv, res.Launch)
		}
		if res.Close == nil {
			t.Fatalf("%v: Close must always be non-nil", argv)
		}
		res.Close()
	}
	if cacheCalled || acquireCalled {
		t.Fatalf("untouched commands must not touch cache or supply: cache=%v acquire=%v", cacheCalled, acquireCalled)
	}
}

func TestPrepareHostSelectionFacts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell script as the fake host tool")
	}
	t.Run("go", func(t *testing.T) {
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "go", "go version go1.27.5 linux/amd64")
		t.Setenv("PATH", binDir)
		base := t.TempDir()
		wt := filepath.Join(base, "wt")
		tmp := filepath.Join(base, "tmp")
		for _, d := range []string{wt, tmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		called := false
		res, err := Prepare(context.Background(), Request{
			Argv: []string{"go", "test", "./..."}, Worktree: wt, Tmp: tmp,
			Cache: func() (string, string, string) {
				called = true
				return "", "", ""
			},
			Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				called = true
				return nil, errors.New("must not acquire a compatible host")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if called {
			t.Fatal("compatible host must not touch cache or supply")
		}
		if len(res.Selections) != 1 {
			t.Fatalf("selections = %+v, want one", res.Selections)
		}
		sel := res.Selections[0]
		wantEntry, _ := filepath.Abs(filepath.Join(binDir, "go"))
		if sel.Tool != toolenv.Go || sel.Version != DefaultGoVersion || sel.Source != SourceHost {
			t.Fatalf("selection = %+v", sel)
		}
		if sel.Entry != wantEntry || sel.Release != "" {
			t.Fatalf("selection entry/release = %q/%q, want %q/empty", sel.Entry, sel.Release, wantEntry)
		}
		if !slices.Equal(sel.Env, []string{"GOTOOLCHAIN=local"}) {
			t.Fatalf("selection env = %v, want GOTOOLCHAIN=local", sel.Env)
		}
		if res.Launch[0] != wantEntry || !slices.Equal(res.Launch[1:], []string{"test", "./..."}) {
			t.Fatalf("launch = %v, want entry %q plus original args", res.Launch, wantEntry)
		}
		if !slices.Equal(res.Additions, sel.Env) {
			t.Fatalf("additions = %v, want selection env %v", res.Additions, sel.Env)
		}
	})
	t.Run("node-npm-sibling", func(t *testing.T) {
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "node", "v26.13.1")
		if err := os.WriteFile(filepath.Join(binDir, "npm"), []byte("#!/bin/sh\n"), 0o700); err != nil {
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
		res, err := Prepare(context.Background(), Request{
			Argv: []string{"npm", "install"}, Worktree: wt, Tmp: tmp,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		sel := res.Selections[0]
		wantEntry, _ := filepath.Abs(filepath.Join(binDir, "npm"))
		if sel.Tool != toolenv.Node || sel.Version != "26.13.1" || sel.Source != SourceHost || sel.Entry != wantEntry {
			t.Fatalf("selection = %+v, want host npm %q", sel, wantEntry)
		}
		if len(sel.Env) != 0 || len(res.Additions) != 0 {
			t.Fatalf("host node must not add environment, got sel=%v additions=%v", sel.Env, res.Additions)
		}
		if res.Launch[0] != wantEntry {
			t.Fatalf("launch = %v, want npm entry %q", res.Launch, wantEntry)
		}
	})
	t.Run("host-missing-sibling", func(t *testing.T) {
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "go", "go version go1.27.5 linux/amd64")
		t.Setenv("PATH", binDir)
		base := t.TempDir()
		wt := filepath.Join(base, "wt")
		tmp := filepath.Join(base, "tmp")
		for _, d := range []string{wt, tmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		acquired := false
		_, err := Prepare(context.Background(), Request{
			Argv: []string{"gofmt", "-l", "."}, Worktree: wt, Tmp: tmp,
			Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				acquired = true
				return nil, errors.New("must not acquire around a host missing gofmt")
			},
		})
		me := requireMissing(t, err)
		if me.Stage != StageHostEntry || me.Command != "gofmt" || me.Tool != toolenv.Go {
			t.Fatalf("missing error = %+v", me)
		}
		if !strings.Contains(err.Error(), "gofmt") || !strings.Contains(err.Error(), "complete host toolchain distribution") {
			t.Fatalf("error must name the concrete prerequisite, got %v", err)
		}
		if acquired {
			t.Fatal("a host missing the sibling must not trigger supply")
		}
	})
}

func TestPrepareRequirementSelectsManagedVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell script as the fake host tool")
	}
	t.Setenv("PATH", emptyDir(t))
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}
	release := writeFakeRelease(t, root, spec, "#!/bin/sh\n")
	if err := os.WriteFile(filepath.Join(toolenv.BinDir(release), "npm"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	for _, d := range []string{wt, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	acquired := 0
	guardCalls := 0
	var plannedEnv, postEnv []string
	var postRelease string
	cacheCalls := 0
	res, err := Prepare(context.Background(), Request{
		Argv: []string{"npm", "ci"}, Worktree: wt, Tmp: tmp,
		Env: []string{"TMPDIR=" + tmp, "PATH=/custom/bin"},
		Cache: func() (string, string, string) {
			cacheCalls++
			return cachePath, root, ""
		},
		Acquire: func(ctx context.Context, layout gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
			acquired++
			if got != spec {
				t.Fatalf("Acquire spec = %+v, want %+v", got, spec)
			}
			if layout.Path != root || !layout.Managed {
				t.Fatalf("Acquire layout = %+v, want managed root %s", layout, root)
			}
			return &provision.Installation{Dir: release}, nil
		},
		Normalize: normalizeExisting(t),
		Guard: func(additions []string, gotRelease string) error {
			guardCalls++
			if guardCalls == 1 {
				plannedEnv = additions
			} else {
				postEnv = additions
				postRelease = gotRelease
			}
			return nil
		},
		Requirement: func(tool toolenv.Tool, _ string) (Constraint, bool) {
			if tool == toolenv.Node {
				return Constraint{Version: "v22.14.0", Exact: true}, true
			}
			return Constraint{}, false
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	if acquired != 1 || cacheCalls != 1 {
		t.Fatalf("Acquire=%d cache=%d, want 1 each", acquired, cacheCalls)
	}
	if guardCalls < 2 {
		t.Fatalf("guard calls = %d, want planned pre-check and real release check", guardCalls)
	}
	if len(plannedEnv) != 0 {
		t.Fatalf("planned-path guard saw additions %v, want nil", plannedEnv)
	}
	if !slices.Equal(postEnv, res.Additions) {
		t.Fatalf("real-release guard additions = %v, want total additions %v", postEnv, res.Additions)
	}
	realRelease, err := filepath.EvalSymlinks(release)
	if err != nil {
		t.Fatal(err)
	}
	if postRelease != filepath.Clean(realRelease) {
		t.Fatalf("real-release guard got %q, want canonical %q", postRelease, realRelease)
	}
	if len(res.Selections) != 1 {
		t.Fatalf("selections = %+v, want one", res.Selections)
	}
	sel := res.Selections[0]
	if sel.Tool != toolenv.Node || sel.Version != "22.14.0" || sel.Source != SourceManaged {
		t.Fatalf("selection = %+v, want managed Node 22.14.0", sel)
	}
	wantEntry := filepath.Join(release, "bin", "npm")
	if sel.Entry != wantEntry || sel.Release != release {
		t.Fatalf("selection entry/release = %q/%q, want %q/%q", sel.Entry, sel.Release, wantEntry, release)
	}
	if res.Launch[0] != wantEntry || !slices.Equal(res.Launch[1:], []string{"ci"}) {
		t.Fatalf("launch = %v, want managed npm + original args", res.Launch)
	}
	path, ok := envLookup(res.Additions, "PATH")
	if !ok || path != filepath.Join(release, "bin")+string(os.PathListSeparator)+"/custom/bin" {
		t.Fatalf("PATH addition = %q, want release bin prepended to caller PATH", path)
	}
	if home, ok := envLookup(res.Additions, "HOME"); !ok || !strings.HasPrefix(home, tmp+string(filepath.Separator)) {
		t.Fatalf("HOME addition = %q, want task-private under %s", home, tmp)
	}
	if v, _ := envLookup(res.Additions, "TMPDIR"); v != tmp {
		t.Fatalf("TMPDIR addition = %q, want %q", v, tmp)
	}
}

func TestPrepareRequirementHostCompatibility(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell script as the fake host tool")
	}
	t.Run("compatible-host-reused", func(t *testing.T) {
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "node", "v22.15.0")
		t.Setenv("PATH", binDir)
		base := t.TempDir()
		wt := filepath.Join(base, "wt")
		tmp := filepath.Join(base, "tmp")
		for _, d := range []string{wt, tmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		acquired := false
		res, err := Prepare(context.Background(), Request{
			Argv: []string{"node", "script.js"}, Worktree: wt, Tmp: tmp,
			Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				acquired = true
				return nil, errors.New("compatible host must be reused")
			},
			// A range constraint (>=22.14) keeps a satisfying host exactly
			// as it is, mirroring what Resolve derives for engines ranges.
			Requirement: func(_ toolenv.Tool, actual string) (Constraint, bool) {
				return Constraint{Version: actual, Exact: true}, true
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if acquired {
			t.Fatal("compatible host must not provision")
		}
		sel := res.Selections[0]
		if sel.Version != "22.15.0" || sel.Source != SourceHost {
			t.Fatalf("selection = %+v, want host 22.15.0", sel)
		}
	})
	t.Run("different-major-provisions-requirement", func(t *testing.T) {
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "node", "v26.13.0")
		t.Setenv("PATH", binDir)
		base := t.TempDir()
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		spec := toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}
		release := writeFakeRelease(t, root, spec, "#!/bin/sh\n")
		wt := filepath.Join(base, "wt")
		tmp := filepath.Join(base, "tmp")
		for _, d := range []string{wt, tmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		acquired := 0
		res, err := Prepare(context.Background(), Request{
			Argv: []string{"node", "script.js"}, Worktree: wt, Tmp: tmp,
			Cache: func() (string, string, string) { return cachePath, root, "" },
			Acquire: func(ctx context.Context, layout gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
				acquired++
				if got != spec {
					t.Fatalf("Acquire spec = %+v, want %+v", got, spec)
				}
				return &provision.Installation{Dir: release}, nil
			},
			Normalize: normalizeExisting(t),
			Guard:     func([]string, string) error { return nil },
			// A range constraint the host violates provisions the minimal
			// satisfying release.
			Requirement: func(_ toolenv.Tool, actual string) (Constraint, bool) {
				if actual == "22.15.0" {
					return Constraint{Version: actual, Exact: true}, true
				}
				return Constraint{Version: "22.14.0", Exact: false}, true
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if acquired != 1 || res.Selections[0].Source != SourceManaged || res.Selections[0].Version != "22.14.0" {
			t.Fatalf("acquired=%d selection=%+v, want managed 22.14.0", acquired, res.Selections[0])
		}
	})
	t.Run("exact-pin-refuses-different-host-patch", func(t *testing.T) {
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "node", "v22.15.0")
		t.Setenv("PATH", binDir)
		base := t.TempDir()
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		spec := toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}
		release := writeFakeRelease(t, root, spec, "#!/bin/sh\n")
		wt, tmp := filepath.Join(base, "wt"), filepath.Join(base, "tmp")
		for _, d := range []string{wt, tmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		acquired := 0
		res, err := Prepare(context.Background(), Request{
			Argv: []string{"node", "script.js"}, Worktree: wt, Tmp: tmp,
			Cache: func() (string, string, string) { return cachePath, root, "" },
			Acquire: func(_ context.Context, _ gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
				acquired++
				if got != spec {
					t.Fatalf("Acquire spec = %+v, want %+v", got, spec)
				}
				return &provision.Installation{Dir: release}, nil
			},
			Normalize: normalizeExisting(t),
			Guard:     func([]string, string) error { return nil },
			// An exact pin may not reuse a different host patch release.
			Requirement: func(toolenv.Tool, string) (Constraint, bool) {
				return Constraint{Version: "22.14.0", Exact: true}, true
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if acquired != 1 || res.Selections[0].Source != SourceManaged || res.Selections[0].Version != "22.14.0" {
			t.Fatalf("acquired=%d selection=%+v, want managed 22.14.0 for an exact pin", acquired, res.Selections[0])
		}
	})
}

func TestPrepareMissingCacheTypedAndBounded(t *testing.T) {
	t.Setenv("PATH", emptyDir(t))
	base := t.TempDir()
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	for _, d := range []string{wt, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_, err := Prepare(context.Background(), Request{
		Argv: []string{"go", "test"}, Worktree: wt, Tmp: tmp,
		Cache:   func() (string, string, string) { return "", "", "" },
		Acquire: provision.Acquire,
	})
	me := requireMissing(t, err)
	if me.Tool != toolenv.Go || me.Version != DefaultGoVersion || me.Stage != StageCache || me.Command != "go" {
		t.Fatalf("missing error = %+v", me)
	}
	if !strings.Contains(err.Error(), "go_build_cache") || !strings.Contains(err.Error(), "managed tool cache") {
		t.Fatalf("error must state the missing prerequisite, got %v", err)
	}

	longIssue := strings.Repeat("x", 900) + "TAIL-CAUSE"
	_, err = Prepare(context.Background(), Request{
		Argv: []string{"node", "script.js"}, Worktree: wt, Tmp: tmp,
		Cache: func() (string, string, string) {
			return filepath.Join(base, "go-build"), "", longIssue
		},
		Acquire: provision.Acquire,
	})
	me = requireMissing(t, err)
	if me.Stage != StageCache || me.Tool != toolenv.Node {
		t.Fatalf("missing error = %+v", me)
	}
	text := err.Error()
	if len(text) > missingErrorLimit {
		t.Fatalf("MissingError length = %d, want <= %d", len(text), missingErrorLimit)
	}
	if strings.ContainsAny(text, "\r\n") {
		t.Fatalf("MissingError must be one line: %q", text)
	}
	if !strings.HasSuffix(text, "TAIL-CAUSE") {
		t.Fatalf("bounded diagnostics must keep the trailing cause, got %q", text)
	}
}

func TestPrepareRefusesBeforeAcquire(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell script as the fake host tool")
	}
	t.Setenv("PATH", emptyDir(t))
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	for _, d := range []string{wt, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cache := func() (string, string, string) { return cachePath, root, "" }
	noAcquire := func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
		t.Fatal("Acquire must not run for a refused preparation")
		return nil, nil
	}

	t.Run("nil-normalize", func(t *testing.T) {
		_, err := Prepare(context.Background(), Request{
			Argv: []string{"go", "test"}, Worktree: wt, Tmp: tmp,
			Cache: cache, Acquire: noAcquire,
			Guard: func([]string, string) error { return nil },
		})
		if me := requireMissing(t, err); me.Stage != StageReleasePath {
			t.Fatalf("missing error = %+v, want stage %s", me, StageReleasePath)
		}
	})
	t.Run("nil-guard", func(t *testing.T) {
		_, err := Prepare(context.Background(), Request{
			Argv: []string{"go", "test"}, Worktree: wt, Tmp: tmp,
			Cache: cache, Acquire: noAcquire,
			Normalize: normalizeExisting(t),
		})
		if me := requireMissing(t, err); me.Stage != StageWriteGuard {
			t.Fatalf("missing error = %+v, want stage %s", me, StageWriteGuard)
		}
	})
	t.Run("layout-mismatch", func(t *testing.T) {
		other := ensureToolsLayout(t, filepath.Join(base, "other", "go-build"))
		_, err := Prepare(context.Background(), Request{
			Argv: []string{"go", "test"}, Worktree: wt, Tmp: tmp,
			Cache:   func() (string, string, string) { return cachePath, other, "" },
			Acquire: noAcquire, Normalize: normalizeExisting(t),
			Guard: func([]string, string) error { return nil },
		})
		if me := requireMissing(t, err); me.Stage != StageCache {
			t.Fatalf("missing error = %+v, want stage %s", me, StageCache)
		}
	})
	t.Run("planned-guard-refusal", func(t *testing.T) {
		guarded := 0
		_, err := Prepare(context.Background(), Request{
			Argv: []string{"go", "test"}, Worktree: wt, Tmp: tmp,
			Cache: cache, Acquire: noAcquire, Normalize: normalizeExisting(t),
			Guard: func(additions []string, release string) error {
				guarded++
				if len(additions) != 0 {
					t.Fatalf("planned guard additions = %v, want nil", additions)
				}
				return errors.New("task-writable directory covers the managed release")
			},
		})
		if me := requireMissing(t, err); me.Stage != StageWriteGuard {
			t.Fatalf("missing error = %+v, want stage %s", me, StageWriteGuard)
		}
		if guarded != 1 {
			t.Fatalf("guard calls = %d, want 1 planned refusal", guarded)
		}
		if !strings.Contains(err.Error(), "covers the managed release") {
			t.Fatalf("error must keep the guard cause, got %v", err)
		}
	})
	t.Run("acquire-failure", func(t *testing.T) {
		_, err := Prepare(context.Background(), Request{
			Argv: []string{"go", "test"}, Worktree: wt, Tmp: tmp,
			Cache: cache, Normalize: normalizeExisting(t),
			Guard: func([]string, string) error { return nil },
			Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				return nil, errors.New("official source unavailable")
			},
		})
		me := requireMissing(t, err)
		if me.Stage != StageProvision || !strings.Contains(err.Error(), "official source unavailable") {
			t.Fatalf("missing error = %+v", me)
		}
	})
	t.Run("validate-failure", func(t *testing.T) {
		bad := filepath.Join(root, "toolchain", string(toolenv.Go), runtime.GOOS+"-"+runtime.GOARCH, DefaultGoVersion)
		if err := os.MkdirAll(toolenv.BinDir(bad), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := Prepare(context.Background(), Request{
			Argv: []string{"go", "test"}, Worktree: wt, Tmp: tmp,
			Cache: cache, Normalize: normalizeExisting(t),
			Guard: func([]string, string) error { return nil },
			Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				return &provision.Installation{Dir: bad}, nil
			},
		})
		if me := requireMissing(t, err); me.Stage != StageValidate {
			t.Fatalf("missing error = %+v, want stage %s", me, StageValidate)
		}
	})
	t.Run("missing-entry", func(t *testing.T) {
		spec := toolenv.Spec{Tool: toolenv.Node, Version: DefaultNodeVersion}
		release := writeFakeRelease(t, root, spec, "#!/bin/sh\n")
		_, err := Prepare(context.Background(), Request{
			Argv: []string{"npm", "install"}, Worktree: wt, Tmp: tmp,
			Cache: cache, Normalize: normalizeExisting(t),
			Guard: func([]string, string) error { return nil },
			Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				return &provision.Installation{Dir: release}, nil
			},
		})
		me := requireMissing(t, err)
		if me.Stage != StageReleaseEntry || me.Tool != toolenv.Node {
			t.Fatalf("missing error = %+v, want stage %s", me, StageReleaseEntry)
		}
		if !strings.Contains(err.Error(), "no executable npm") || !strings.Contains(err.Error(), "requested command") {
			t.Fatalf("error must state the concrete prerequisite, got %v", err)
		}
	})
}

func TestPreparePostAcquireGuardRefusal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell script as the fake host tool")
	}
	t.Setenv("PATH", emptyDir(t))
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: DefaultNodeVersion}
	release := writeFakeRelease(t, root, spec, "#!/bin/sh\n")
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	for _, d := range []string{wt, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	acquired := 0
	guarded := 0
	_, err := Prepare(context.Background(), Request{
		Argv: []string{"node", "script.js"}, Worktree: wt, Tmp: tmp,
		Cache: func() (string, string, string) { return cachePath, root, "" },
		Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired++
			return &provision.Installation{Dir: release}, nil
		},
		Normalize: normalizeExisting(t),
		Guard: func(additions []string, gotRelease string) error {
			guarded++
			if guarded == 1 {
				return nil // planned path accepted
			}
			if len(additions) == 0 {
				t.Fatal("real-release guard must see the prepared additions")
			}
			realRelease, err := filepath.EvalSymlinks(release)
			if err != nil {
				t.Fatal(err)
			}
			if gotRelease != filepath.Clean(realRelease) {
				t.Fatalf("real-release guard got %q, want %q", gotRelease, realRelease)
			}
			return errors.New("task-writable directory covers the managed release")
		},
	})
	me := requireMissing(t, err)
	if me.Stage != StageWriteGuard {
		t.Fatalf("missing error = %+v, want stage %s", me, StageWriteGuard)
	}
	if acquired != 1 || guarded != 2 {
		t.Fatalf("Acquire=%d guard=%d, want 1/2", acquired, guarded)
	}
}
