// Isolated npm execution and install-cache integrity audit for the managed
// model CLI prefix (Issue #1023). Kept separate from the hook/state flow so
// npm configuration isolation, staged install and integrity checks stay in
// one focused file.
package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// npmWorkDirName is the isolated work root inside a staging prefix. It is
// removed after audit and before atomic publication.
const npmWorkDirName = ".clickvibe-npm-work"

// npmIsolation names the isolated directories/config files for one npm run.
type npmIsolation struct {
	Root         string
	Home         string
	Tmp          string
	Cwd          string
	UserConfig   string
	GlobalConfig string
	Cache        string
}

// prepareNPMIsolation creates a neutral home/config/cache/cwd under root so
// no user, global or project npm configuration or cache can influence the
// install.
func prepareNPMIsolation(root, nodeBin string) (npmIsolation, []string, error) {
	iso := npmIsolation{
		Root:         root,
		Home:         filepath.Join(root, "home"),
		Tmp:          filepath.Join(root, "tmp"),
		Cwd:          filepath.Join(root, "cwd"),
		UserConfig:   filepath.Join(root, "home", "user.npmrc"),
		GlobalConfig: filepath.Join(root, "home", "global.npmrc"),
		Cache:        filepath.Join(root, "cache"),
	}
	for _, d := range []string{iso.Home, iso.Tmp, iso.Cwd, iso.Cache} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return npmIsolation{}, nil, fmt.Errorf("prepare isolated npm directory %s: %w", d, err)
		}
	}
	for _, f := range []string{iso.UserConfig, iso.GlobalConfig} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			return npmIsolation{}, nil, fmt.Errorf("prepare empty npm config %s: %w", f, err)
		}
	}
	pathDirs := []string{nodeBin}
	if hostGOOS == "windows" {
		if sr := os.Getenv("SystemRoot"); sr != "" {
			pathDirs = append(pathDirs, filepath.Join(sr, "System32"))
		}
	} else {
		pathDirs = append(pathDirs, "/usr/bin", "/bin")
	}
	env := procenv.BaseEnv(os.Environ(), pathDirs)
	overrides := []string{
		"HOME=" + iso.Home,
		"USERPROFILE=" + iso.Home,
		"TMPDIR=" + iso.Tmp,
		"TEMP=" + iso.Tmp,
		"TMP=" + iso.Tmp,
		"XDG_CONFIG_HOME=" + filepath.Join(iso.Home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(iso.Home, ".cache"),
		"XDG_STATE_HOME=" + filepath.Join(iso.Home, ".local", "state"),
		"XDG_DATA_HOME=" + filepath.Join(iso.Home, ".local", "share"),
		"NPM_CONFIG_USERCONFIG=" + iso.UserConfig,
		"npm_config_userconfig=" + iso.UserConfig,
		"NPM_CONFIG_GLOBALCONFIG=" + iso.GlobalConfig,
		"npm_config_globalconfig=" + iso.GlobalConfig,
		"NPM_CONFIG_CACHE=" + iso.Cache,
		"npm_config_cache=" + iso.Cache,
		"NPM_CONFIG_REGISTRY=" + officialNPMRegistry,
		"npm_config_registry=" + officialNPMRegistry,
		"NPM_CONFIG_UPDATE_NOTIFIER=false",
		"npm_config_update_notifier=false",
		"NO_UPDATE_NOTIFIER=1",
	}
	// BaseEnv never carries these keys, so appending the overrides gives
	// exactly-one semantics without an ambient duplicate winning.
	env = append(env, overrides...)
	return iso, env, nil
}

// installModelCLI runs the resolved Node.js's own npm CLI to install pkg
// into the staging prefix with isolated configuration and the official
// registry pinned. It leaves the isolated work root for the caller's audit
// and returns its cache directory.
func installModelCLI(ctx context.Context, nodeBin, prefix, pkg string) (npmInstallResult, error) {
	npmCli, err := findNPMCLI(nodeBin)
	if err != nil {
		return npmInstallResult{}, err
	}
	if err := os.MkdirAll(prefix, 0o755); err != nil {
		return npmInstallResult{}, fmt.Errorf("create %s: %w", prefix, err)
	}
	workRoot := filepath.Join(prefix, npmWorkDirName)
	iso, env, err := prepareNPMIsolation(workRoot, nodeBin)
	if err != nil {
		return npmInstallResult{}, err
	}
	ictx, cancel := context.WithTimeout(ctx, modelCLIInstallTimeout)
	defer cancel()
	cmd := exec.CommandContext(ictx, filepath.Join(nodeBin, nodeExeName()), npmArgs(npmCli, prefix, iso, pkg)...)
	cmd.Dir = iso.Cwd
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		if line := firstLine(out.String()); line != "" {
			return npmInstallResult{}, fmt.Errorf("%s", line)
		}
		if ictx.Err() != nil {
			return npmInstallResult{}, fmt.Errorf("npm install was interrupted or timed out: %w", ictx.Err())
		}
		return npmInstallResult{}, err
	}
	return npmInstallResult{CacheDir: iso.Cache}, nil
}

// npmArgs builds the install argv: a global install with an explicit
// prefix, the official registry pinned, strict TLS and the isolated empty
// user/global configs and cache. Config flags are passed explicitly on the
// command line so no environment or config file can redirect the source.
func npmArgs(npmCli, prefix string, iso npmIsolation, pkg string) []string {
	return []string{
		npmCli, "install",
		"--prefix", prefix,
		"--global",
		"--registry=" + officialNPMRegistry,
		"--strict-ssl=true",
		"--userconfig", iso.UserConfig,
		"--globalconfig", iso.GlobalConfig,
		"--cache", iso.Cache,
		"--no-audit", "--no-fund", "--loglevel=error",
		"--fetch-retries=2", "--fetch-retry-mintimeout=1000", "--fetch-retry-maxtimeout=10000",
		pkg,
	}
}

// findNPMCLI locates npm's CLI entry relative to the Node.js bin directory.
func findNPMCLI(nodeBin string) (string, error) {
	candidates := []string{
		filepath.Join(nodeBin, "..", "lib", "node_modules", "npm", "bin", "npm-cli.js"), // unix distribution
		filepath.Join(nodeBin, "..", "node_modules", "npm", "bin", "npm-cli.js"),        // windows installer layout
		filepath.Join(nodeBin, "node_modules", "npm", "bin", "npm-cli.js"),
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("no npm CLI found next to the Node.js runtime at %s", nodeBin)
}

// nodeExeName is the Node.js binary file name on this host.
func nodeExeName() string {
	if hostGOOS == "windows" {
		return "node.exe"
	}
	return "node"
}

// verifyModelCLIInstall checks the staged installed package version and the
// npm cache integrity records for the official registry before publication.
func verifyModelCLIInstall(prefix string, pin modelCLIPin, cacheDir string) error {
	pkgDir := filepath.Join(modelCLINodeModulesDir(prefix, hostGOOS), filepath.FromSlash(pin.Package))
	data, err := os.ReadFile(filepath.Join(pkgDir, "package.json"))
	if err != nil {
		return fmt.Errorf("read installed %s package.json: %w", pin.Package, err)
	}
	var installed struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &installed); err != nil {
		return fmt.Errorf("parse installed %s package.json: %w", pin.Package, err)
	}
	if installed.Name != pin.Package || installed.Version != pin.Version {
		return fmt.Errorf("installed package is %s@%s, expected pinned %s@%s", installed.Name, installed.Version, pin.Package, pin.Version)
	}
	return verifyNPMAuditCache(cacheDir, pin.TarballURL(officialNPMRegistry), pin.Integrity)
}

// verifyNPMAuditCache verifies the isolated npm cache: every recorded
// request-cache URL must be HTTPS on the official registry, every cached
// tarball's content must match its recorded integrity, and the pinned
// top-level tarball URL must be recorded with exactly the pinned integrity.
func verifyNPMAuditCache(cacheDir, targetURL, wantIntegrity string) error {
	if !strings.HasPrefix(wantIntegrity, "sha512-") {
		return fmt.Errorf("pinned integrity %q is not a sha512 entry", wantIntegrity)
	}
	indexDir := filepath.Join(cacheDir, "_cacache", "index-v5")
	if fi, err := os.Stat(indexDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("npm cache has no readable integrity index at %s", indexDir)
	}
	foundTarget := false
	tarballs := 0
	err := filepath.WalkDir(indexDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		entries, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read npm cache index %s: %w", p, err)
		}
		for _, line := range strings.Split(string(entries), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			_, payload, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			var rec struct {
				Key       string `json:"key"`
				Integrity string `json:"integrity"`
				Metadata  struct {
					URL string `json:"url"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal([]byte(payload), &rec); err != nil {
				continue
			}
			if !strings.HasPrefix(rec.Key, "make-fetch-happen:request-cache:") {
				continue
			}
			rawURL := strings.TrimPrefix(rec.Key, "make-fetch-happen:request-cache:")
			u, perr := url.Parse(rawURL)
			if perr != nil || u.Scheme != "https" || u.Hostname() != "registry.npmjs.org" {
				return fmt.Errorf("npm contacted non-official source %s", boundText(rawURL))
			}
			if rec.Metadata.URL != "" && rec.Metadata.URL != rawURL {
				return fmt.Errorf("npm cache metadata URL %s does not match key %s", boundText(rec.Metadata.URL), boundText(rawURL))
			}
			if strings.HasSuffix(strings.ToLower(u.Path), ".tgz") || rawURL == targetURL {
				if rec.Integrity == "" {
					return fmt.Errorf("npm cache entry for %s has no integrity", boundText(rawURL))
				}
				if err := verifyCacheContent(cacheDir, rec.Integrity); err != nil {
					return fmt.Errorf("npm cache tarball %s failed integrity verification: %w", boundText(rawURL), err)
				}
				tarballs++
				if rawURL == targetURL {
					if rec.Integrity != wantIntegrity {
						return fmt.Errorf("npm resolved %s with integrity %q, expected pinned %q", pinLabel(rawURL), rec.Integrity, wantIntegrity)
					}
					foundTarget = true
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if tarballs == 0 || !foundTarget {
		return fmt.Errorf("npm cache has no verified record for pinned %s", pinLabel(targetURL))
	}
	return nil
}

func pinLabel(rawURL string) string { return boundText(rawURL) }

// verifyCacheContent decodes an SRI integrity entry and hashes the
// corresponding cacache content file, refusing missing, malformed or
// mismatched content.
func verifyCacheContent(cacheDir, integrity string) error {
	algo, b64, ok := strings.Cut(integrity, "-")
	if !ok || b64 == "" {
		return fmt.Errorf("malformed integrity %q", boundText(integrity))
	}
	want, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fmt.Errorf("malformed integrity digest: %w", err)
	}
	var newHash func() hash.Hash
	switch algo {
	case "sha512":
		newHash = sha512.New
	case "sha256":
		newHash = sha256.New
	case "sha1":
		newHash = sha1.New
	default:
		return fmt.Errorf("unsupported integrity algorithm %q", boundText(algo))
	}
	if len(want) != newHash().Size() {
		return fmt.Errorf("integrity digest length %d does not match %s", len(want), algo)
	}
	hexDigest := hex.EncodeToString(want)
	contentPath := filepath.Join(cacheDir, "_cacache", "content-v2", algo,
		hexDigest[:2], hexDigest[2:4], hexDigest[4:])
	f, err := os.Open(contentPath)
	if err != nil {
		return fmt.Errorf("open cached content: %w", err)
	}
	defer f.Close()
	h := newHash()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash cached content: %w", err)
	}
	if !bytes.Equal(h.Sum(nil), want) {
		return fmt.Errorf("cached content does not match its recorded %s integrity", algo)
	}
	return nil
}

// modelCLIStagingPrefix names one staging directory under the model-cli
// parent; the suffix is os.MkdirTemp's random digits.
const modelCLIStagingPrefix = ".staging-"

// cleanModelCLIStaging removes leftover staging and replaced directories
// of exactly this CLI left by an interrupted earlier preparation. It runs
// under the per-CLI lock.
func cleanModelCLIStaging(parent, name string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		for _, pref := range []string{modelCLIStagingPrefix + name + "-", ".replaced-" + name + "-"} {
			rest, ok := strings.CutPrefix(e.Name(), pref)
			if !ok || !isAllDigits(rest) {
				continue
			}
			if err := forceRemoveAll(filepath.Join(parent, e.Name())); err != nil {
				return fmt.Errorf("remove %s: %w", e.Name(), err)
			}
		}
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// forceRemoveAll removes a tree even when parts are read-only (npm can
// leave read-only files from packages), making directories writable first.
func forceRemoveAll(path string) error {
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil // never follow a symlink to chmod its target
		}
		// Clear read-only on every non-symlink entry: Unix needs writable
		// parent directories to unlink children, and Windows also refuses
		// to delete files carrying the read-only attribute.
		_ = os.Chmod(p, 0o700)
		return nil
	})
	return os.RemoveAll(path)
}
