package execprep

// Companion npm selection evidence and hard npm constraint verification.
// The npm launcher used is always the one shipped by the selected Node
// distribution itself (its bin/npm on Unix, bin/npm.cmd on Windows): never
// an ambient npm found elsewhere on PATH, and never a separately supplied
// npm package. The probe runs in a neutral empty working directory with an
// isolated HOME/config so no repository .npmrc or package.json config can
// run during host-side selection or evidence probing.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

const npmProbeTimeout = 10 * time.Second

// companionNPMEntry resolves npm inside the selected Node distribution's
// bin directory only. It never searches the ambient PATH.
func companionNPMEntry(binDir string) (string, error) {
	abs, err := filepath.Abs(binDir)
	if err != nil {
		return "", err
	}
	entry, err := procenv.ExecutableLookup("npm", []string{abs})
	if err != nil {
		return "", fmt.Errorf("no companion npm in %s: %w", binDir, err)
	}
	return entry, nil
}

// probeNPMVersion runs the selected distribution's own npm launcher with
// --version in an isolated neutral directory/environment. It returns the
// reported version (leading "v" removed) or an error. An empty version with
// nil error means the launcher ran but printed no version and cannot be
// treated as verified actual evidence.
func probeNPMVersion(ctx context.Context, req Request, nodeBinDir string) (string, error) {
	entry, err := companionNPMEntry(nodeBinDir)
	if err != nil {
		return "", err
	}
	root, err := neutralProbeRoot(req.Tmp, req.Worktree)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(root)
	cwd := filepath.Join(root, "cwd")
	home := filepath.Join(root, "home")
	tmp := filepath.Join(root, "tmp")
	for _, d := range []string{cwd, home, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", fmt.Errorf("prepare neutral npm probe directory: %w", err)
		}
	}
	userConfig := filepath.Join(home, ".npmrc")
	globalConfig := filepath.Join(home, "global.npmrc")
	if err := os.WriteFile(userConfig, nil, 0o600); err != nil {
		return "", fmt.Errorf("prepare neutral npm user config: %w", err)
	}
	if err := os.WriteFile(globalConfig, nil, 0o600); err != nil {
		return "", fmt.Errorf("prepare neutral npm global config: %w", err)
	}
	binDir, err := filepath.Abs(nodeBinDir)
	if err != nil {
		return "", err
	}
	pathDirs := []string{binDir}
	if runtime.GOOS == "windows" {
		if sr := os.Getenv("SystemRoot"); sr != "" {
			pathDirs = append(pathDirs, filepath.Join(sr, "System32"))
		}
	} else {
		pathDirs = append(pathDirs, "/usr/bin", "/bin")
	}
	env := procenv.BaseEnv(os.Environ(), pathDirs)
	overrides := []string{
		"HOME=" + home,
		"USERPROFILE=" + home,
		"TMPDIR=" + tmp,
		"TEMP=" + tmp,
		"TMP=" + tmp,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"NPM_CONFIG_USERCONFIG=" + userConfig,
		"npm_config_userconfig=" + userConfig,
		"NPM_CONFIG_GLOBALCONFIG=" + globalConfig,
		"npm_config_globalconfig=" + globalConfig,
		"NPM_CONFIG_PREFIX=" + filepath.Join(home, ".npm-global"),
		"npm_config_prefix=" + filepath.Join(home, ".npm-global"),
		"NPM_CONFIG_CACHE=" + filepath.Join(home, ".npm"),
		"npm_config_cache=" + filepath.Join(home, ".npm"),
		"COREPACK_HOME=" + filepath.Join(home, ".cache", "node", "corepack"),
		"NPM_CONFIG_UPDATE_NOTIFIER=false",
		"npm_config_update_notifier=false",
		"NO_UPDATE_NOTIFIER=1",
	}
	env = append(overrideEnv(env, overrides), overrides...)

	pctx, cancel := context.WithTimeout(ctx, npmProbeTimeout)
	defer cancel()
	cmd, err := launcherCommand(pctx, entry, "--version")
	if err != nil {
		return "", err
	}
	cmd.Dir = cwd
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("probe bundled npm %s --version: %w (stderr: %s)", entry, err, truncateProbe(stderr.String(), 200))
	}
	out := strings.TrimSpace(stdout.String())
	if i := strings.IndexAny(out, "\r\n"); i >= 0 {
		out = strings.TrimSpace(out[:i])
	}
	if out == "" {
		return "", nil
	}
	return strings.TrimPrefix(out, "v"), nil
}

func neutralProbeRoot(taskTmp, worktree string) (string, error) {
	if taskTmp != "" && !pathWithin(worktree, taskTmp) {
		if fi, err := os.Stat(taskTmp); err == nil && fi.IsDir() {
			if root, err := os.MkdirTemp(taskTmp, "execprep-npm-probe-"); err == nil {
				return root, nil
			}
		}
	}
	return os.MkdirTemp("", "execprep-npm-probe-")
}

// pathWithin reports whether p is base itself or lies under base. A probe
// cwd must never inherit a project tree's package.json/.npmrc by walking up
// from the worktree, so a task tmp inside the checkout is not used.
func pathWithin(base, p string) bool {
	if base == "" || p == "" {
		return false
	}
	rel, err := filepath.Rel(base, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func truncateProbe(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// npmConstraintError verifies the selected Node distribution's own npm
// actual version against the hard npm constraints. It never treats an
// empty/unparsable actual as satisfied and never falls back to ambient npm.
func npmConstraintError(constraints []string, actual string) error {
	if len(constraints) == 0 {
		return nil
	}
	if actual == "" {
		return fmt.Errorf("bundled npm reported no verifiable version; hard npm constraints %s cannot be verified", quoteConstraints(constraints))
	}
	av, ok := checkenv.ParseStableVersion(actual)
	if !ok {
		return fmt.Errorf("bundled npm reported unusable version %q; hard npm constraints %s cannot be verified", actual, quoteConstraints(constraints))
	}
	for _, expr := range constraints {
		r, ok := checkenv.ParseVersionConstraint(expr)
		if !ok {
			return fmt.Errorf("hard npm constraint %q cannot be parsed or verified", expr)
		}
		if !r.Satisfies(av) {
			return fmt.Errorf("bundled npm %s does not satisfy hard npm constraint %q", actual, expr)
		}
	}
	return nil
}

func quoteConstraints(cs []string) string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = fmt.Sprintf("%q", c)
	}
	return strings.Join(parts, ", ")
}

// setNPMEvidence returns the actual npm version evidence for a selected
// Node distribution. Missing or failing companion npm is reported as empty
// evidence (not an error) unless a hard npm constraint needs verification;
// callers check npmConstraintError separately when constraints exist.
func setNPMEvidence(ctx context.Context, req Request, tool toolenv.Tool, nodeBinDir string) string {
	if tool != toolenv.Node {
		return ""
	}
	v, err := probeNPMVersion(ctx, req, nodeBinDir)
	if err != nil {
		return ""
	}
	return v
}
