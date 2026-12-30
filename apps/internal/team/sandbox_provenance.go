package team

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// sandboxReadOnlyKey carries trusted, launch-scoped read-only path grants
// into the platform sandbox builder. Only trusted production call sites add
// values here (a private clone's provenance and the like); no value is ever
// derived from repository-controlled configuration or a worktree link.
type sandboxReadOnlyKey struct{}

// withSandboxReadOnly attaches exact trusted read-only host paths to ctx.
func withSandboxReadOnly(ctx context.Context, paths ...string) context.Context {
	if len(paths) == 0 {
		return ctx
	}
	prev, _ := ctx.Value(sandboxReadOnlyKey{}).([]string)
	out := make([]string, 0, len(prev)+len(paths))
	out = append(out, prev...)
	for _, p := range paths {
		if p != "" {
			out = append(out, p)
		}
	}
	return context.WithValue(ctx, sandboxReadOnlyKey{}, out)
}

// sandboxReadOnlyFromContext returns the trusted read-only grants attached
// to ctx, if any.
func sandboxReadOnlyFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	paths, _ := ctx.Value(sandboxReadOnlyKey{}).([]string)
	return append([]string(nil), paths...)
}

// sandboxTrustedSelectionKey marks a Team launch whose argv[0] came from
// trusted administrative configuration (a configured model or project check)
// or a fixed system tool, so an absolute executable there is an explicit
// selection. The exported SandboxArgv entry used by platform verification
// never carries this mark: an absolute requester path is not an
// administrator grant unless it already lies under the workspace or an
// authorized tool location.
type sandboxTrustedSelectionKey struct{}

func withSandboxTrustedSelection(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sandboxTrustedSelectionKey{}, true)
}

func sandboxTrustedSelectionFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(sandboxTrustedSelectionKey{}).(bool)
	return v
}

// Trusted clone provenance: a private clone created by the Team or by the
// queue re-verification shares objects with the trusted Runner project
// repository through Git alternates. The sandbox must expose exactly that
// trusted object directory read-only so Git can resolve the clone's objects,
// never whatever a repository-controlled .git/objects/info/alternates file
// happens to name. The association is recorded at clone preparation from the
// trusted repository argument and looked up by the private clone path.
var trustedCloneMu sync.Mutex
var trustedCloneObjects = map[string][]string{}

// recordTrustedClone records the trusted object directories of repo for the
// private clone at wt. Both the clone and the trusted repository paths are
// normalized without following a repository-controlled symlink inside the
// clone.
func recordTrustedClone(repo, wt string) {
	if repo == "" || wt == "" {
		return
	}
	objects := trustedRepoObjectDir(repo)
	if objects == "" {
		return
	}
	key := canonicalCloneKey(wt)
	if key == "" {
		return
	}
	trustedCloneMu.Lock()
	trustedCloneObjects[key] = []string{objects}
	trustedCloneMu.Unlock()
}

// forgetTrustedClone removes the provenance of a removed private clone.
func forgetTrustedClone(wt string) {
	if key := canonicalCloneKey(wt); key != "" {
		trustedCloneMu.Lock()
		delete(trustedCloneObjects, key)
		trustedCloneMu.Unlock()
	}
}

// trustedCloneObjectDirs returns the trusted object directories recorded for
// the private clone at wt, or nil when none was recorded. An absolute or
// relative alternates entry inside the clone never contributes here.
func trustedCloneObjectDirs(wt string) []string {
	key := canonicalCloneKey(wt)
	if key == "" {
		return nil
	}
	trustedCloneMu.Lock()
	defer trustedCloneMu.Unlock()
	return append([]string(nil), trustedCloneObjects[key]...)
}

func canonicalCloneKey(wt string) string {
	if wt == "" || !filepath.IsAbs(wt) {
		return ""
	}
	clean := filepath.Clean(wt)
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		clean = filepath.Clean(real)
	}
	return clean
}

// trustedRepoObjectDir returns the object directory of the trusted project
// repository (bare or ordinary). It intentionally does not read any
// alternates file of that repository: only the repository's own objects are
// granted.
func trustedRepoObjectDir(repo string) string {
	clean := filepath.Clean(repo)
	for _, candidate := range []string{
		filepath.Join(clean, ".git", "objects"),
		filepath.Join(clean, "objects"),
	} {
		if fi, err := os.Stat(candidate); err == nil && fi.IsDir() {
			if real, rerr := filepath.EvalSymlinks(candidate); rerr == nil {
				return filepath.Clean(real)
			}
			return candidate
		}
	}
	return ""
}

// Trusted CLI state profile links: provisionCLI installs selected host
// configuration entries into the private state directory (symlinks on Unix,
// copies on Windows). Only the exact host sources installed by that trusted
// #1015 provisioning step are recorded; the mutable state directory is never
// enumerated for grants, so a CLI or worktree cannot add a profile link and
// turn it into an extra read grant.
var cliStateMu sync.Mutex
var cliStateSources = map[string]string{} // installed state entry -> host source

func registerCLIStateSource(dest, source string) {
	if dest == "" || source == "" {
		return
	}
	cliStateMu.Lock()
	cliStateSources[filepath.Clean(dest)] = source
	cliStateMu.Unlock()
}

func forgetCLIStateSources(stateDir string) {
	if stateDir == "" {
		return
	}
	root := filepath.Clean(stateDir) + string(filepath.Separator)
	cliStateMu.Lock()
	for dest := range cliStateSources {
		if strings.HasPrefix(dest, root) {
			delete(cliStateSources, dest)
		}
	}
	cliStateMu.Unlock()
}

// trustedCLIStateReadOnly returns the host source paths recorded for the
// private CLI state directories present in env.
func trustedCLIStateReadOnly(env []string) []string {
	roots := map[string]bool{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" || !filepath.IsAbs(v) {
			continue
		}
		switch envKey(k) {
		case "PI_CODING_AGENT_DIR", "CODEX_HOME", "CLAUDE_CONFIG_DIR":
			roots[filepath.Clean(v)+string(filepath.Separator)] = true
		}
	}
	if len(roots) == 0 {
		return nil
	}
	cliStateMu.Lock()
	defer cliStateMu.Unlock()
	seen := map[string]bool{}
	var out []string
	for dest, source := range cliStateSources {
		for root := range roots {
			if strings.HasPrefix(dest, root) {
				if !seen[source] {
					seen[source] = true
					out = append(out, source)
				}
				break
			}
		}
	}
	return out
}

// endpointArgGrants returns the trusted ephemeral endpoint files modeltools
// created under teamDir for one model launch (a Claude --mcp-config JSON or
// a Pi extension module). Only an absolute regular clickvibe-* file inside
// teamDir named by those launcher flags is granted; no other argument path
// ever becomes a read grant.
func endpointArgGrants(teamDir string, argv []string) []string {
	if teamDir == "" {
		return nil
	}
	root := filepath.Clean(teamDir) + string(filepath.Separator)
	var out []string
	seen := map[string]bool{}
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] != "--mcp-config" && argv[i] != "-e" {
			continue
		}
		p := argv[i+1]
		if !filepath.IsAbs(p) {
			continue
		}
		clean := filepath.Clean(p)
		if !strings.HasPrefix(clean, root) {
			continue
		}
		base := filepath.Base(clean)
		if !strings.HasPrefix(base, "clickvibe-") || (!strings.HasSuffix(base, ".json") && !strings.HasSuffix(base, ".mjs")) {
			continue
		}
		fi, err := os.Lstat(clean)
		if err != nil || !fi.Mode().IsRegular() || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	return out
}
