//go:build darwin

package team

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// Explicit read grants for isolated launches (#1016). The macOS boundary
// denies every read by default, so each launch passes in the exact real
// files it legitimately needs: the selected program's actual executable
// file — resolved by the shared team.SandboxExecutable contract, the same
// resolution the kernel performs at exec — and, only when the trusted model
// dispatch marks the launch as a native model CLI one (one-shot, duplex,
// Codex App), the exact real configuration entries of the host identity
// source that the private CLI state actually links. Ordinary entries (shell
// exec, project checks, queue re-verification, platform verification) pass
// no identity context, so a check or shell that happens to run a model CLI
// argv under model-carrying environment values still receives only its own
// executable's exact file. The managed CLI state
// is writable to the model, so the grants are derived only from the
// selected host source and the shared manifest — never from the state
// directory's own contents; the state's actual links may only narrow that
// authorization (an entry absent from the state), and a state link that
// resolves to anything other than its expected host entry refuses the
// launch. Config entries are granted as exact real files only: a manifest
// entry that resolves to a directory is refused, because directory grants
// come solely from the independently authorized resource directories and
// caches (#1015) that already travel in the writable set. Native CLI
// package dependencies and the trusted clone's object store are independent
// of those identity grants. For a native
// model CLI launch whose resolved entry provably lies inside the
// initializer's published managed npm prefix layout, one further exact
// grant applies: the entry's own verified dependency payload — the
// global node_modules of the one managed prefix the resolved entry was
// installed into, proven by the prefix completion record and pinned
// package identity (single source: apps/internal/toolenv/modelcli.go).
// The payload is the whole node_modules, not only the pinned package,
// because npm hoists required and optional dependencies the CLI resolves
// at runtime (Codex's and Claude's platform binaries are siblings, Pi
// hoists dozens of transitive packages). Without it a Node launcher would
// start under the entry-file grant and fail on its first require() of a
// hoisted dependency or a vendored native sibling binary. A host or user
// CLI install without that record
// keeps the entry-file-only grant it had before. Nothing else is granted:
// no tool installation directory or prefix, no ambient PATH
// directory, no shebang-interpreter or runtime-library grant (the
// selected interpreter's own grant comes from the tool selection,
// #1021), no host-home,
// root or sibling-directory grant, and no scan of personal folders.

// sandboxLaunchReadGrants returns the read grants one isolated launch
// legitimately needs. An error means the selected program could not be
// resolved to an exact executable file — the launch must not start
// unprotected, and nothing has started when it is returned.
func sandboxLaunchReadGrants(argv []string, dir string, env []string, identity bool) ([]string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, nil
	}
	exe, err := launchGrantExecutable(argv[0], dir, env)
	if err != nil {
		return nil, err
	}
	grants := []string{exe}
	if objects, ok := gitReadRoots.Load(dir); ok {
		grants = append(grants, objects.(string))
	}
	if identity && nativeCLIFor(argv) == nativeCLIPi {
		grants = append(grants, piRuntimeReads(exe, env)...)
	}
	if identity && isCodexCLI(argv) {
		// Standalone Codex starts its own tool and execution helpers.
		// Grant only regular package files, never a sibling link or directory.
		bin := filepath.Dir(exe)
		for _, file := range []string{filepath.Join(bin, "codex-code-mode-host"), filepath.Join(bin, "codex-exec-server"), filepath.Join(filepath.Dir(bin), "codex-package.json")} {
			if fi, err := os.Lstat(file); err == nil && fi.Mode().IsRegular() {
				grants = append(grants, file)
			}
		}
	}
	if identity {
		if name := nativeCLIFor(argv); name != "" {
			// The entry's own verified managed npm payload (#1023): read-only,
			// the exact package directory, only when the published-layout
			// proof holds; anything else keeps the entry-file-only grant.
			if payload := toolenv.ModelCLIPayloadDir(name, exe); payload != "" {
				grants = append(grants, payload)
			}
			idGrants, err := cliIdentityReadGrants(name, envEntryValue(env, keyForCLI(name)))
			if err != nil {
				return nil, err
			}
			grants = append(grants, idGrants...)
		}
	}
	return dedupeReadGrants(grants), nil
}

// launchGrantExecutable resolves the exact executable file the launch will
// run, with the same semantics the entry's exec performs: an absolute
// program as configured, a bare name against the run's own PATH (never the
// working directory), and an explicitly checkout-relative program (the
// ./gradlew-style argv some entries accept) against the entry's working
// directory. SandboxExecutable then turns the selected program into the
// real regular executable file to grant.
func launchGrantExecutable(program, dir string, env []string) (string, error) {
	name := strings.TrimSpace(program)
	if filepath.IsAbs(name) {
		return SandboxExecutable(name, env)
	}
	if strings.ContainsAny(name, "/") {
		return SandboxExecutable(filepath.Join(dir, name), nil)
	}
	return SandboxExecutable(name, env)
}

// cliIdentityReadGrants returns the exact real configuration entries of the
// host identity source selected for one CLI (#1015, #1016). The source is
// the authoritative one cliStateSource resolves for the same manifest key —
// the Runner process's own environment and home, never the launch
// environment a project script could influence — so ordinary tasks cannot
// enable model configuration reads through an environment value.
//
// state is the launch's private CLI state directory. It is model-writable,
// so it never authorizes anything by itself: the trusted manifest source is
// narrowed by the state's own actual links, and only an existing state
// link that resolves exactly to its expected host entry yields a grant —
// the exact real file for file entries, the exact real directory for the
// manifest's directory resources (the same resources an Intake state
// links). A copied or missing state entry yields no grant — its content is
// either inside the readable private state or absent — and a link that
// resolves to anything other than its expected host entry means the
// identity boundary cannot be verified and refuses the launch. File entries
// are exact file types only: a host entry that is neither a regular file
// nor a directory is never granted.
func cliIdentityReadGrants(name, state string) ([]string, error) {
	key, defaultDir, files := cliStateManifest(name)
	if key == "" || state == "" {
		return nil, nil
	}
	src, err := cliStateSource(key, defaultDir)
	if err != nil {
		return nil, fmt.Errorf("CLI state: %w", err)
	}
	var grants []string
	for _, file := range files {
		host, err := filepath.EvalSymlinks(filepath.Join(src, file))
		if err != nil {
			// Narrowed: the host source has no such entry.
			continue
		}
		if fi, err := os.Stat(host); err != nil || !(fi.Mode().IsRegular() || fi.IsDir()) {
			// Exact file types only; a special file is never granted.
			continue
		}
		link := filepath.Join(state, file)
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			// Copied or missing: nothing reads through to the host
			// entry, so the host entry is not granted.
			continue
		}
		linked, err := filepath.EvalSymlinks(link)
		if err != nil || linked != host {
			return nil, fmt.Errorf("CLI state: %s entry %s does not match the expected host entry %s", state, file, host)
		}
		grants = append(grants, filepath.Clean(host))
	}
	return grants, nil
}

// keyForCLI returns the identity environment key of one supported CLI.
func keyForCLI(name string) string {
	key, _, _ := cliStateManifest(name)
	return key
}

// envEntryValue returns the value of one environment variable in the run's
// final environment.
func envEntryValue(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

// dedupeReadGrants drops duplicates while keeping the order.
func dedupeReadGrants(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// SandboxArgvReadLaunch is the native-launch grant form of SandboxArgvRead
// for a read-only self-check of one native model CLI (the Runner's `--version`
// probe, #1079): the read grants are exactly the verified native launch
// grants the real model launch would carry for the same argv and environment
// — the program's exact executable file, the entry's verified managed npm
// payload (#1023) and the Pi runtime/sibling helper reads — derived from the
// same (sanitized) environment, never widened, and no identity configuration
// grant applies because the probe passes no private CLI state. On Darwin the
// granted executable file is what actually execs, exactly like
// sandboxCommandReadOnly. An error means the boundary could not be
// established or the program could not be resolved to an exact executable
// file, and the command must not run.
func SandboxArgvReadLaunch(argv []string, dir string, writable, env []string) ([]string, error) {
	grants, err := sandboxLaunchReadGrants(argv, dir, env, true)
	if err != nil {
		return nil, err
	}
	boxed, err := sandboxArgvReadGrants(argv, dir, writable, grants, false)
	if err != nil {
		return nil, err
	}
	if len(grants) > 0 && len(boxed) > len(argv) {
		boxed[len(boxed)-len(argv)] = grants[0]
	}
	return boxed, nil
}

// sandboxArgvReadGrants applies the platform boundary with the launch's
// explicit read grants.
func sandboxArgvReadGrants(argv []string, dir string, writable, readable []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, readable, readOnlyDir)
}

// Bind the trusted source when preparing a shared clone. Its writable
// objects/info/alternates must never determine sandbox grants.
var gitReadRoots sync.Map

func sourceGitDir(repo string) string {
	if info, err := os.Stat(filepath.Join(repo, ".git")); err == nil && info.IsDir() {
		repo = filepath.Join(repo, ".git")
	}
	return repo
}

func rememberIntegration(repo, wt string) func() {
	gitReadRoots.Store(wt, sourceGitDir(repo))
	return func() { forgetClone(wt) }
}

func rememberClone(repo, wt string) func() {
	_, loaded := gitReadRoots.LoadOrStore(wt, filepath.Join(sourceGitDir(repo), "objects"))
	return func() {
		if !loaded {
			forgetClone(wt)
		}
	}
}

func forgetClone(wt string) { gitReadRoots.Delete(wt) }

func privateGitEnv(wt string) []string {
	return append(scrubEnv(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "HOME="+wt)
}
