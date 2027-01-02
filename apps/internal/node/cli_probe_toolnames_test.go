package node

// Issue #1220: a declared toolchain directory is inventoried as well as
// probed. The known development tools keep their fixed version argvs
// (node-local observational metadata); every other executable regular file
// directly inside the declared directory is reported by its wire-safe name
// only — never invoked, never version-probed, and never reported under an
// AI CLI identity or a platform fake tool alias. The inventory reads a
// bounded number of directory entries, sorts the unknown names for a stable
// report order, and truncation never drops a found known tool's observation.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func toolchainResult(t *testing.T, dir string) []p.PathObservation {
	t.Helper()
	return probeToolchainDecls(context.Background(), probeConfig(t, []string{dir}, nil).declaredProbePaths(p.PathKindToolchain), t.TempDir(), nil)
}

// Unknown executables are reported by name only — no version, after the
// known tools in sorted order, and never invoked: each fixture's script
// would leave a marker file if the probe ran it, and the marker must stay
// absent after the pass.
func TestToolchainInventoryUnknownExecutablesNameOnly(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "go"), `[ "$1" = "version" ] || exit 2
echo "go version go1.99 fixture"`)
	marker := filepath.Join(t.TempDir(), "invoked.log")
	unknownFixture := func(name, output string) {
		scriptFixture(t, filepath.Join(dir, name), fmt.Sprintf("echo ran >> %q\necho %q\n", marker, output))
	}
	unknownFixture("ffmpeg", "ffmpeg version 7.1 fixture")
	unknownFixture("jq", "jq-1.8 fixture")
	unknownFixture("Bwrap", "bwrap 0.10 fixture")

	res := toolchainResult(t, dir)
	if len(res) != 1 || res[0].State != p.ObservationAvailable || res[0].Reason != "" {
		t.Fatalf("toolchain = %+v, want one available observation", res)
	}
	got := map[string]string{}
	var order []string
	for _, tool := range res[0].Tools {
		got[tool.Name] = tool.Version
		order = append(order, tool.Name)
	}
	if got["go"] != "go version go1.99 fixture" {
		t.Fatalf("known tool entries = %+v, want the go fixture version", res[0].Tools)
	}
	for _, name := range []string{"ffmpeg", "jq", "Bwrap"} {
		v, ok := got[name]
		if !ok {
			t.Fatalf("inventory missing %q in %+v", name, res[0].Tools)
		}
		if v != "" {
			t.Fatalf("unknown tool %q reports version %q, want name only", name, v)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("an unknown inventory entry was invoked: marker stat = %v", err)
	}
	// Known tools first in the fixed known order, then the unknown names sorted.
	if strings.Join(order, ",") != "go,Bwrap,ffmpeg,jq" {
		t.Fatalf("tools order = %v, want known tools first then sorted inventory", order)
	}
	if err := (p.RunnerCapabilities{CustomPaths: res}).Validate(); err != nil {
		t.Fatalf("invalid observation: %v (%+v)", err, res[0])
	}
}

// AI CLI identities are never reported as toolchain inventory, whatever the
// filesystem's case rules: on a case-insensitive filesystem the `Pi` fixture
// rewrites the `pi` entry, on a case-sensitive one both exist — either way
// no case variant of claude/codex/pi may appear in the report.
func TestToolchainInventoryExcludesCLIToolIdentities(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "codex"), `echo "codex 9.9"`)
	scriptFixture(t, filepath.Join(dir, "claude"), `echo "claude 9.9"`)
	scriptFixture(t, filepath.Join(dir, "pi"), `echo "pi 9.9"`)
	scriptFixture(t, filepath.Join(dir, "Pi"), `echo "pi 9.9"`)
	scriptFixture(t, filepath.Join(dir, "other-tool"), `echo "other 1.0"`)

	res := toolchainResult(t, dir)
	if len(res) != 1 || res[0].State != p.ObservationAvailable {
		t.Fatalf("toolchain = %+v, want one available observation", res)
	}
	var names []string
	for _, tool := range res[0].Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "other-tool" {
		t.Fatalf("tools = %v, want only other-tool: an AI CLI identity is never toolchain inventory", names)
	}
}

// Inventory names must satisfy the protocol's wire token bounds: a name
// with a control character or over 128 bytes is dropped, never rewritten, a
// 128-byte name is exactly at the accepted bound, and the observation still
// validates.
func TestToolchainInventoryDropsUnwirableNames(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "go"), `[ "$1" = "version" ] || exit 2
echo "go version go1.99 fixture"`)
	scriptFixture(t, filepath.Join(dir, "bad\x01tool"), `echo "nope"`)
	scriptFixture(t, filepath.Join(dir, strings.Repeat("l", 129)), `echo "nope"`)
	scriptFixture(t, filepath.Join(dir, strings.Repeat("v", 128)), `echo "at the bound"`)

	res := toolchainResult(t, dir)
	if len(res) != 1 || res[0].State != p.ObservationAvailable {
		t.Fatalf("toolchain = %+v, want one available observation", res)
	}
	var names []string
	for _, tool := range res[0].Tools {
		names = append(names, tool.Name)
	}
	want := "go," + strings.Repeat("v", 128)
	if strings.Join(names, ",") != want {
		t.Fatalf("tools = %v, want exactly %q: unwirable names are dropped, not rewritten", names, want)
	}
	if err := (p.RunnerCapabilities{CustomPaths: res}).Validate(); err != nil {
		t.Fatalf("invalid observation: %v (%+v)", err, res[0])
	}
}

// A bounded directory read truncates the inventory without ever dropping a
// found known tool's observation: known tools are selected at their concrete
// paths, so a capped listing only shrinks the unknown-name list.
func TestToolchainInventoryTruncationKeepsKnownTools(t *testing.T) {
	prev := toolDirMaxEntries
	toolDirMaxEntries = 3
	t.Cleanup(func() { toolDirMaxEntries = prev })

	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "go"), `[ "$1" = "version" ] || exit 2
echo "go version go1.99 fixture"`)
	scriptFixture(t, filepath.Join(dir, "java"), `[ "$1" = "-version" ] || exit 2
echo 'openjdk version "21.0.1" fixture' >&2`)
	for i := 0; i < 10; i++ {
		scriptFixture(t, filepath.Join(dir, fmt.Sprintf("tool-%02d", i)), `echo x`)
	}

	res := toolchainResult(t, dir)
	if len(res) != 1 || res[0].State != p.ObservationAvailable {
		t.Fatalf("toolchain = %+v, want one available observation", res)
	}
	got := map[string]string{}
	for _, tool := range res[0].Tools {
		got[tool.Name] = tool.Version
	}
	if got["go"] != "go version go1.99 fixture" || got["java"] != `openjdk version "21.0.1" fixture` {
		t.Fatalf("known tools = %+v, want go and java with their versions even under a truncated listing", res[0].Tools)
	}
	if len(res[0].Tools) > maxToolsPerPath {
		t.Fatalf("tools count = %d, want at most %d", len(res[0].Tools), maxToolsPerPath)
	}
	for _, tool := range res[0].Tools {
		if tool.Name == "go" || tool.Name == "java" {
			continue
		}
		if len(tool.Name) != len("tool-00") || strings.HasPrefix(tool.Name, "tool-") == false {
			t.Fatalf("inventory name %q is not one of the fixture tools", tool.Name)
		}
	}
	if err := (p.RunnerCapabilities{CustomPaths: res}).Validate(); err != nil {
		t.Fatalf("invalid observation: %v (%+v)", err, res[0])
	}
}

// The per-declaration report bound caps the total tool entries: known tools
// keep their observations first, the sorted unknown names fill the rest, and
// the overflow is truncated.
func TestToolchainInventoryReportBoundCapsTools(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "go"), `[ "$1" = "version" ] || exit 2
echo "go version go1.99 fixture"`)
	for i := 0; i < maxToolsPerPath+6; i++ {
		scriptFixture(t, filepath.Join(dir, fmt.Sprintf("tool-%02d", i)), `echo x`)
	}

	res := toolchainResult(t, dir)
	if len(res) != 1 || res[0].State != p.ObservationAvailable {
		t.Fatalf("toolchain = %+v, want one available observation", res)
	}
	if len(res[0].Tools) != maxToolsPerPath {
		t.Fatalf("tools count = %d, want exactly the bound %d", len(res[0].Tools), maxToolsPerPath)
	}
	if res[0].Tools[0].Name != "go" || res[0].Tools[0].Version != "go version go1.99 fixture" {
		t.Fatalf("first tool = %+v, want the known tool with its version ahead of any truncation", res[0].Tools[0])
	}
	for i, tool := range res[0].Tools[1:] {
		if want := fmt.Sprintf("tool-%02d", i); tool.Name != want || tool.Version != "" {
			t.Fatalf("tool[%d] = %+v, want sorted inventory name %q with no version", i+1, tool, want)
		}
	}
}

// A directory with only unknown executables — no known tool — still reports
// available with the inventory, and no scratch run is needed: nothing is
// invoked.
func TestToolchainInventoryWithoutKnownTools(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "htop"), `echo "htop 3.3"`)
	scriptFixture(t, filepath.Join(dir, "rg"), `echo "ripgrep 14.1"`)

	res := toolchainResult(t, dir)
	if len(res) != 1 || res[0].State != p.ObservationAvailable || res[0].Reason != "" {
		t.Fatalf("toolchain = %+v, want one available observation", res)
	}
	var names []string
	for _, tool := range res[0].Tools {
		if tool.Version != "" {
			t.Fatalf("tool %+v carries a version but no unknown tool is ever version-probed", tool)
		}
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "htop,rg" {
		t.Fatalf("tools = %v, want the sorted unknown inventory", names)
	}
}
