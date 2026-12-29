package node

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func validProbeConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		Server:  "http://127.0.0.1:8787",
		Runtime: t.TempDir(),
		Models:  p.Models{Lead: []string{"l"}, Worker: []string{"w"}, Reviewer: []string{"r"}},
	}
}

// TestResolveDeclaredPath pins the shared config interpretation: absolute
// paths and home-anchored ~/ paths resolve locally; everything else is
// refused. The declared text itself is never rewritten.
func TestResolveDeclaredPath(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "runner")
	good := map[string]string{
		"/opt/custom/bin":         filepath.Clean("/opt/custom/bin"),
		"/opt/custom/bin/":        filepath.Clean("/opt/custom/bin"),
		"/opt/a/../bin":           filepath.Clean("/opt/bin"),
		"~/tools/jdk-21/bin":      filepath.Join(home, "tools", "jdk-21", "bin"),
		"~/.local/bin":            filepath.Join(home, ".local", "bin"),
		"~":                       home,
		"  ~/tools/jdk-21/bin  ":  filepath.Join(home, "tools", "jdk-21", "bin"),
		"/opt/custom/bin/../tool": filepath.Clean("/opt/custom/tool"),
	}
	for decl, want := range good {
		got, err := ResolveDeclaredPath(decl, home)
		if err != nil {
			t.Errorf("ResolveDeclaredPath(%q) rejected: %v", decl, err)
			continue
		}
		if got != want {
			t.Errorf("ResolveDeclaredPath(%q) = %q, want %q", decl, got, want)
		}
	}

	// "~/" anchors to the home directory itself.
	if got, err := ResolveDeclaredPath("~/", home); err != nil || got != home {
		t.Errorf("ResolveDeclaredPath(~/)= %q, %v; want %q", got, err, home)
	}

	bad := map[string]error{
		"":                 errProbePathEmpty,
		"   ":              errProbePathEmpty,
		"tools/jdk-21/bin": errProbePathNotAbs,
		"./bin":            errProbePathNotAbs,
		"~other/tools":     errProbePathUserOnly,
		"~notahome":        errProbePathUserOnly,
	}
	for decl, wantErr := range bad {
		got, err := ResolveDeclaredPath(decl, home)
		if !errors.Is(err, wantErr) {
			t.Errorf("ResolveDeclaredPath(%q) = %q, %v; want %v", decl, got, err, wantErr)
		}
	}

	// Without a home directory a home-anchored declaration cannot resolve,
	// and a bare "~" is refused instead of silently resolving to nothing.
	for _, decl := range []string{"~/tools", "~"} {
		if _, err := ResolveDeclaredPath(decl, ""); !errors.Is(err, errProbePathHome) {
			t.Errorf("ResolveDeclaredPath(%q, no home) error = %v, want errProbePathHome", decl, err)
		}
	}
}

// TestInvalidDeclaredPathsObserveNotAbort pins the #1079 failure contract:
// a syntactically invalid declaration (relative, empty, another user's
// home) or a duplicate never aborts Serve — Config.Validate accepts them
// and the probe reports unavailable/path-invalid at each declaration's own
// index, while valid entries at their indices still resolve.
func TestInvalidDeclaredPathsObserveNotAbort(t *testing.T) {
	good := filepath.Join(t.TempDir(), "codex")
	scriptFixture(t, good, `echo codex`)
	cfg := validProbeConfig(t)
	cfg.CLIPaths = []string{"bin/relative", "", "~other/bin/codex", good}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("invalid declarations must not abort startup: %v", err)
	}
	res := probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)
	if len(res.paths) != 4 {
		t.Fatalf("paths = %+v, want four observations", res.paths)
	}
	for i, o := range res.paths[:3] {
		if o.Kind != p.PathKindCLI || o.Index != i || o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonPathInvalid {
			t.Fatalf("invalid declaration %d reported %+v, want unavailable/path-invalid at its own index", i, o)
		}
	}
	if o := res.paths[3]; o.State != p.ObservationAvailable || len(o.Tools) != 1 || o.Tools[0].Name != p.CLIToolCodex {
		t.Fatalf("valid declaration after invalid ones = %+v, want available with codex", o)
	}

	// Duplicate declarations each report by their own distinct index.
	cfg = validProbeConfig(t)
	cfg.CLIPaths = []string{good, good}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("duplicate declarations must not abort startup: %v", err)
	}
	res = probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)
	if len(res.paths) != 2 || res.paths[0].Index != 0 || res.paths[1].Index != 1 ||
		res.paths[0].State != p.ObservationAvailable || res.paths[1].State != p.ObservationAvailable {
		t.Fatalf("duplicates = %+v, want two available observations at distinct indices", res.paths)
	}
}

// TestConfigProbePathFieldsDecode pins the runner.json wire names and that
// an old config without them still loads.
func TestConfigProbePathFieldsDecode(t *testing.T) {
	base := `{"server":"http://127.0.0.1:8787","runtime":"/tmp/rt","capacity":1,"poll_seconds":5,"models":{"lead":["l"],"worker":["w"],"reviewer":["r"]}`
	var legacy Config
	if err := json.Unmarshal([]byte(base+`}`), &legacy); err != nil {
		t.Fatalf("legacy config decode: %v", err)
	}
	if legacy.ToolchainPaths != nil || legacy.CLIPaths != nil {
		t.Fatalf("legacy config grew probe paths: %+v", legacy)
	}

	var cfg Config
	doc := base + `,"toolchain_paths":["~/tools/jdk-21/bin"],"cli_paths":["~/.local/bin/codex"]}`
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		t.Fatalf("new config decode with DisallowUnknownFields: %v", err)
	}
	if len(cfg.ToolchainPaths) != 1 || cfg.ToolchainPaths[0] != "~/tools/jdk-21/bin" {
		t.Errorf("toolchain_paths = %q", cfg.ToolchainPaths)
	}
	if len(cfg.CLIPaths) != 1 || cfg.CLIPaths[0] != "~/.local/bin/codex" {
		t.Errorf("cli_paths = %q", cfg.CLIPaths)
	}
	// The declared text stays exactly what the user configured.
	if got := cfg.declaredProbePaths(p.PathKindToolchain); len(got) != 1 || got[0] != "~/tools/jdk-21/bin" {
		t.Errorf("declaredProbePaths(toolchain) = %q", got)
	}
	if got := cfg.declaredProbePaths(p.PathKindCLI); len(got) != 1 || got[0] != "~/.local/bin/codex" {
		t.Errorf("declaredProbePaths(cli) = %q", got)
	}
	if got := cfg.declaredProbePaths("path"); got != nil {
		t.Errorf("unknown kind returned %q", got)
	}
}

// TestConfigProbePathsOrderIsCorrelationKey pins that the declaration slice
// order is preserved verbatim: later waves report Index against exactly
// this order, so the config layer must not sort or dedupe reorder it.
func TestConfigProbePathsOrderIsCorrelationKey(t *testing.T) {
	cfg := validProbeConfig(t)
	cfg.CLIPaths = []string{"/opt/b/bin/codex", "~/.local/bin/codex", "/opt/a/bin/codex"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid order rejected: %v", err)
	}
	got := cfg.declaredProbePaths(p.PathKindCLI)
	want := []string{"/opt/b/bin/codex", "~/.local/bin/codex", "/opt/a/bin/codex"}
	if len(got) != len(want) {
		t.Fatalf("order changed: %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("index %d = %q, want %q", i, got[i], want[i])
		}
	}
}
