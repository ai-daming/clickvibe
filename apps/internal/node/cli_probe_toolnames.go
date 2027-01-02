package node

// Issue #1220: the node probe's own development-tool vocabulary. The
// heartbeat's toolchain observations have two halves. Known tools keep the
// fixed observational metadata below — the concrete executable names and
// the version argvs their sanitized versions are read from — selected at
// their concrete <dir>/<name> paths (os.Stat follows a symlink such as a
// JDK's java link). Everything else that turns out to be an executable
// regular file directly inside a declared toolchain directory is inventoried
// by wire-safe name only: never invoked, never version-probed, never
// reported under an AI CLI identity or a platform fake tool alias. The
// inventory reads a bounded number of directory entries, sorts the unknown
// names for a stable report order, and truncation only ever shrinks the
// unknown-name list — a found known tool's observation is never dropped.
//
// This table is node-local: the Team command planner owns its own tool
// vocabulary and neither side reads the other's.

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// devTool is one known development tool a declared toolchain directory is
// version-probed for: the concrete executable name inside the directory and
// the argv that tool's own version output uses. The table deliberately
// excludes claude / codex / pi: an AI CLI path is never mistaken for a
// development tool identity.
type devTool struct {
	Name string
	Args []string
}

// knownDevTools is the fixed, ordered list of known development tools;
// order is the report order. The version args are node-only observational
// metadata (#1220): they feed the sanitized version each found tool
// reports, nothing else — `go version`, `java -version` (stderr),
// `javac -version`, `kubectl version --client`, and `--version` for the
// rest.
var knownDevTools = []devTool{
	{Name: "bazel", Args: []string{"--version"}},
	{Name: "cargo", Args: []string{"--version"}},
	{Name: "clang", Args: []string{"--version"}},
	{Name: "cmake", Args: []string{"--version"}},
	{Name: "docker", Args: []string{"--version"}},
	{Name: "gcc", Args: []string{"--version"}},
	{Name: "git", Args: []string{"--version"}},
	{Name: "go", Args: []string{"version"}},
	{Name: "gradle", Args: []string{"--version"}},
	{Name: "java", Args: []string{"-version"}},
	{Name: "javac", Args: []string{"-version"}},
	{Name: "kubectl", Args: []string{"version", "--client"}},
	{Name: "make", Args: []string{"--version"}},
	{Name: "mvn", Args: []string{"--version"}},
	{Name: "node", Args: []string{"--version"}},
	{Name: "npm", Args: []string{"--version"}},
	{Name: "python3", Args: []string{"--version"}},
	{Name: "rustc", Args: []string{"--version"}},
	{Name: "terraform", Args: []string{"--version"}},
}

// maxToolsPerPath bounds the number of tool entries one toolchain
// declaration reports (known tools first, then the inventory), so a huge
// bin directory can never inflate a heartbeat snapshot. It comfortably
// exceeds every real development-tool directory while keeping one
// declaration's report small.
const maxToolsPerPath = 64

// toolDirMaxEntries bounds how many directory entries one toolchain
// inventory reads (#1220): a declared directory is user configuration, and
// a huge or pathological directory must not turn a probe pass into an
// unbounded directory walk. A variable only so tests can shrink it;
// production never writes it.
var toolDirMaxEntries = 4096

// toolDirChunk is the per-call chunk of a bounded directory inventory read.
const toolDirChunk = 256

// isKnownToolName reports whether an inventory entry name is one of the
// known development tools: those are reported through their concrete-path
// selection and version runs, so the inventory never duplicates them (on a
// case-insensitive filesystem the listed spelling may differ from the
// known name).
func isKnownToolName(name string) bool {
	for _, spec := range knownDevTools {
		if strings.EqualFold(name, spec.Name) {
			return true
		}
	}
	return false
}

// isAICLIEntryName reports whether an inventory entry name is an AI CLI
// identity (claude / codex / pi) under the protocol's entry-identity rules:
// such an entry is never reported as a toolchain tool, whatever directory
// it sits in.
func isAICLIEntryName(name string) bool {
	id := p.CommandName([]string{name})
	for _, cli := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		if strings.EqualFold(id, cli) {
			return true
		}
	}
	return false
}

// validWireToolName mirrors the protocol's logical-token bound for a
// PathTool name: non-empty, at most 128 bytes, no path separators, no
// leading tilde, no control characters. An inventory name that fails it is
// dropped, never rewritten — raw filesystem names never travel unvetted.
func validWireToolName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	if strings.ContainsAny(name, `\`) || strings.HasPrefix(name, "~") {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == '\n' || r == '\r' {
			return false
		}
	}
	return true
}

// inventoryToolNames lists the names of the entries directly inside dir
// with a bounded read: at most toolDirMaxEntries entries are ever observed,
// read in toolDirChunk-sized chunks, so a huge or pathological declared
// directory can never turn one probe pass into an unbounded directory walk.
// The listed order is directory order; callers sort for a stable report.
func inventoryToolNames(dir string) []string {
	file, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer file.Close()
	var names []string
	read := 0
	for read < toolDirMaxEntries {
		n := toolDirChunk
		if remaining := toolDirMaxEntries - read; remaining < n {
			n = remaining
		}
		entries, err := file.ReadDir(n)
		read += len(entries)
		for _, ent := range entries {
			names = append(names, ent.Name())
		}
		if err != nil || len(entries) < n {
			break // end of directory, or a read error: keep what was read
		}
	}
	return names
}

// probeToolchainPaths walks the declared toolchain_paths in configuration
// order. A toolchain path is a development-tool directory: the known tools
// are probed at their concrete `<dir>/<name>` paths with their own version
// argvs, look at stdout first and stderr otherwise (`java -version` writes
// to stderr), and every other executable regular file directly inside the
// directory is inventoried by wire-safe name only — never invoked, never an
// AI CLI identity, never a platform fake tool alias.
//
// The tool version runs are unconfined by design: these are development
// tools outside the AI CLI sandbox self-check, and a JDK cannot run inside
// the macOS boundary without granting its whole installation. They run with
// the same minimal probe environment (a probe-local HOME/TMPDIR and the
// tool's own directory), so no ambient credential reaches them.
//
// A tool version run that hits the probe bound makes the declaration report
// unavailable/timeout: the path cannot be concluded within the bound.
func probeToolchainDecls(ctx context.Context, decls []string, home string, extraPathDirs []string) []p.PathObservation {
	var out []p.PathObservation
	// The pass's own toolchain directories plus any caller-supplied ones
	// ride the PATH of every dev-tool version run, so a tool that reaches
	// for a sibling tool in another declared directory still works.
	toolPathDirs := dedupePaths(append(resolvedToolchainDirs(decls, home), extraPathDirs...))
	for i, decl := range decls {
		obs := p.PathObservation{Kind: p.PathKindToolchain, Index: i}
		resolved, err := resolveProbeToolchainDir(decl, home)
		if err != nil {
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonPathInvalid
			out = append(out, obs)
			continue
		}
		var found []devTool
		for _, spec := range knownDevTools {
			exe := filepath.Join(resolved, spec.Name)
			if procenv.DarwinJavaSystemLauncher(exe) {
				continue
			}
			if isExecutableFile(exe) {
				found = append(found, spec)
			}
		}
		// The inventory: every other executable regular file directly inside
		// the declared directory, reported by wire-safe name only — never
		// invoked, never a known tool duplicate, never an AI CLI identity,
		// never a platform fake tool alias. Known tools keep their
		// observations regardless of what the listing bound saw.
		var unknown []string
		for _, name := range inventoryToolNames(resolved) {
			exe := filepath.Join(resolved, name)
			if isKnownToolName(name) || isAICLIEntryName(name) || !validWireToolName(name) || procenv.DarwinJavaSystemLauncher(exe) {
				continue
			}
			if !isExecutableFile(exe) {
				continue
			}
			unknown = append(unknown, name)
		}
		sort.Strings(unknown)
		obs.State = p.ObservationAvailable
		versions := map[string]string{}
		if len(found) > 0 {
			scratch, err := os.MkdirTemp("", "cvcliprobe-")
			if err != nil {
				obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonPathInvalid
				out = append(out, obs)
				continue
			}
			env := probeEnvWithDirs(scratch, filepath.Join(resolved, found[0].Name), toolPathDirs)
			sem := make(chan struct{}, cliProbeParallel)
			var wg sync.WaitGroup
			var mu sync.Mutex
			timedOut := false
			for _, spec := range found {
				wg.Add(1)
				go func(spec devTool) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					exe := filepath.Join(resolved, spec.Name)
					stdout, stderr, err := boundedCommand(ctx, append([]string{exe}, spec.Args...), scratch, env)
					if err != nil {
						if isDeadline(err) {
							mu.Lock()
							timedOut = true
							mu.Unlock()
						}
						return // a tool that refuses its version argv reports a name only
					}
					if v := versionFromOutput(stdout, stderr); v != "" {
						mu.Lock()
						versions[spec.Name] = v
						mu.Unlock()
					}
				}(spec)
			}
			wg.Wait()
			os.RemoveAll(scratch)
			if timedOut {
				obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonTimeout
				out = append(out, obs)
				continue
			}
		}
		for _, spec := range found {
			obs.Tools = append(obs.Tools, p.PathTool{Name: spec.Name, Version: versions[spec.Name]})
		}
		// Unknown inventory entries carry no version: they are never
		// invoked, so there is nothing to report beyond the wire-safe name,
		// and the report bound truncates them first.
		for _, name := range unknown {
			if len(obs.Tools) >= maxToolsPerPath {
				break
			}
			obs.Tools = append(obs.Tools, p.PathTool{Name: name})
		}
		out = append(out, obs)
	}
	return out
}

// versionFromOutput picks the logical version line from a command's output:
// the first non-empty line of stdout, else the first non-empty line of
// stderr (`java -version` writes there), sanitized.
func versionFromOutput(stdout, stderr string) string {
	if v := sanitizeVersion(stdout); v != "" {
		return v
	}
	return sanitizeVersion(stderr)
}
