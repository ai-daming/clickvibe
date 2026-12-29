package node

import (
	"encoding/json"
	"errors"
	"os"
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

// TestConfigValidateProbePaths exercises the runner.json declarations
// through Config.Validate: tilde and absolute paths are accepted, relative
// or bare-user declarations are refused, and duplicates are caught after
// resolution so "~/bin" and the same absolute home path cannot both be
// declared. Error text never carries the path or the home directory.
func TestConfigValidateProbePaths(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory in this test environment")
	}
	cfg := validProbeConfig(t)
	cfg.ToolchainPaths = []string{"~/tools/jdk-21/bin", "/opt/custom/bin"}
	cfg.CLIPaths = []string{"~/.local/bin/codex", filepath.Join(home, "bin", "pi")}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid absolute + tilde declarations rejected: %v", err)
	}

	// ~/bin and <home>/bin are the same local path: the Index correlation
	// would be ambiguous, so the duplicate is refused.
	cfg = validProbeConfig(t)
	cfg.CLIPaths = []string{"~/bin", filepath.Join(home, "bin")}
	if err := cfg.Validate(); err == nil {
		t.Fatal("duplicate after tilde resolution accepted")
	}

	for _, tc := range []struct {
		name string
		set  func(*Config)
		want string
	}{
		{"relative toolchain path", func(c *Config) { c.ToolchainPaths = []string{"tools/jdk-21/bin"} }, "toolchain_paths"},
		{"relative cli path", func(c *Config) { c.CLIPaths = []string{"bin/codex"} }, "cli_paths"},
		{"empty cli path", func(c *Config) { c.CLIPaths = []string{""} }, "cli_paths entries must not be empty"},
		{"blank toolchain path", func(c *Config) { c.ToolchainPaths = []string{"  "} }, "toolchain_paths entries must not be empty"},
		{"another user's home", func(c *Config) { c.CLIPaths = []string{"~other/bin/codex"} }, "cli_paths"},
		{"duplicate toolchain path", func(c *Config) { c.ToolchainPaths = []string{"/opt/x", "/opt/x/"} }, "toolchain_paths contains a duplicate entry"},
	} {
		cfg := validProbeConfig(t)
		tc.set(&cfg)
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want error containing %q", tc.name, err, tc.want)
		}
		// The local configuration error never leaks the declaration.
		if err != nil {
			for _, leak := range []string{"tools/jdk-21", "bin/codex", home, "~other"} {
				if leak != "" && strings.Contains(err.Error(), leak) {
					t.Errorf("%s: error leaks %q: %v", tc.name, leak, err)
				}
			}
		}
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
