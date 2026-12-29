package execprep

// Lockfile parsing, source/metadata verification, optional-package subset
// comparison and project npm configuration guard for the locked npm
// restoration planner. Nothing here executes npm or repository code.

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

// lockTree is a parsed npm packages map with the root "" entry removed.
// Installed records omit the root by construction; the current lock's root
// describes the project itself, not an installed dependency.
type lockTree map[string]map[string]any

// parseCurrentLock parses and verifies the current lockfile. Only
// supported verifiable sources qualify for an automatic restore:
// lockfileVersion 2/3 with a packages map whose non-root entries are
// registry tarballs (http/https .tgz resolved URL, version, integrity) and
// no link/git/file/workspace entries. Anything else is not provable and
// returns ok=false (the planner declines automatic installation).
func parseCurrentLock(data []byte) (lockTree, bool) {
	var doc struct {
		LockfileVersion float64                   `json:"lockfileVersion"`
		Packages        map[string]map[string]any `json:"packages"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, false
	}
	if doc.LockfileVersion != 2 && doc.LockfileVersion != 3 {
		return nil, false
	}
	if doc.Packages == nil {
		return nil, false
	}
	delete(doc.Packages, "")
	for key, meta := range doc.Packages {
		if !validLockKey(key) || !validRegistryPackage(meta) {
			return nil, false
		}
	}
	return lockTree(doc.Packages), true
}

// parseInstalledLock parses the copy's own npm install record
// (node_modules/.package-lock.json). It does not require source metadata to
// be valid here: the comparison against the verified current lock will
// reject any difference or unexpected key. Keys must still be clean
// relative lock paths so no installed key can point outside the worktree.
func parseInstalledLock(data []byte) (lockTree, bool) {
	var doc struct {
		Packages map[string]map[string]any `json:"packages"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, false
	}
	if doc.Packages == nil {
		return nil, false
	}
	delete(doc.Packages, "")
	for key, meta := range doc.Packages {
		if !validLockKey(key) || meta == nil {
			return nil, false
		}
	}
	return lockTree(doc.Packages), true
}

// validLockKey accepts only clean slash-separated lock keys local to the
// project directory. Traversal, absolute paths, backslashes, empty/./..
// segments and Windows volume/stream syntax are rejected before any path
// is joined or inspected.
func validLockKey(key string) bool {
	if key == "" || key == "." || key == ".." {
		return false
	}
	if strings.ContainsAny(key, "\\:") {
		return false
	}
	if strings.HasPrefix(key, "/") || strings.Contains(key, "//") {
		return false
	}
	if path.Clean(key) != key {
		return false
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// validRegistryPackage verifies one lock package entry is a registry
// tarball with an integrity hash. A link entry, git/file/workspace source,
// or non-.tgz URL is not a supported verifiable source and never gets an
// automatic install. This is also what keeps npm's pacote git.js nested
// dependency preparation (which runs a nested npm without --ignore-scripts)
// out of the automatic path.
func validRegistryPackage(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	if _, hasLink := meta["link"]; hasLink {
		return false
	}
	version, ok := meta["version"].(string)
	if !ok || strings.TrimSpace(version) == "" {
		return false
	}
	resolved, ok := meta["resolved"].(string)
	if !ok || resolved == "" {
		return false
	}
	u, err := url.Parse(resolved)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if !strings.HasSuffix(strings.ToLower(u.Path), ".tgz") {
		return false
	}
	integrity, ok := meta["integrity"].(string)
	if !ok || !validIntegrity(integrity) {
		return false
	}
	return true
}

func validIntegrity(s string) bool {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return false
	}
	for _, tok := range fields {
		ok := false
		for _, prefix := range []string{"sha512-", "sha384-", "sha256-", "sha1-"} {
			if strings.HasPrefix(tok, prefix) && len(tok) > len(prefix) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// isOptionalPackage reports whether the lock marks a package as optional
// (including devOptional), so its legitimate omission from an installed
// tree is accepted as a subset.
func isOptionalPackage(meta map[string]any) bool {
	if v, ok := meta["optional"].(bool); ok && v {
		return true
	}
	if v, ok := meta["devOptional"].(bool); ok && v {
		return true
	}
	return false
}

// installedProvesCurrentLock compares the copy's own install record with
// the current verified lock tree. Every installed entry must match the
// current lock entry exactly (version, resolved, integrity and all other
// metadata), and its directory must exist beneath the entry directory. A
// current non-optional entry missing from the record, or an optional entry
// whose directory is unexpectedly present while absent from the record,
// means the copy cannot prove the current lock is installed. Optional
// entries legitimately omitted by npm (for example a foreign-platform
// package) are accepted only when their directory is absent.
func installedProvesCurrentLock(baseReal, rootReal string, current, installed lockTree) bool {
	if installed == nil {
		return false
	}
	for key, installedMeta := range installed {
		currentMeta, ok := current[key]
		if !ok || !reflect.DeepEqual(installedMeta, currentMeta) {
			return false
		}
	}
	for key, currentMeta := range current {
		_, _, present, err := resolveLockedContained(baseReal, rootReal, key)
		if err != nil {
			return false
		}
		recorded := false
		if _, ok := installed[key]; ok {
			recorded = true
		}
		if recorded {
			if !present {
				return false
			}
			continue
		}
		if !isOptionalPackage(currentMeta) {
			// Mandatory locked package missing from the copy's own
			// install record.
			return false
		}
		if present {
			// The record omits this optional package but a directory
			// still exists: stale/untracked content could mask the
			// current lock, so the state is not proven.
			return false
		}
	}
	return true
}

// unsafeNPMConfigKeys are project .npmrc keys capable of selecting
// executable installation hooks or redirecting configuration to another
// file. Any of them in the entry directory or an ancestor up to the
// worktree root makes the automatic restore decline; explicit project
// install commands remain untouched.
var unsafeNPMConfigKeys = map[string]bool{
	"ignore-scripts":                true,
	"script-shell":                  true,
	"node-options":                  true,
	"node-gyp":                      true,
	"allow-scripts":                 true,
	"dangerously-allow-all-scripts": true,
	"strict-allow-scripts":          true,
	"userconfig":                    true,
	"globalconfig":                  true,
	"shell":                         true,
}

// npmrcHasUnsafeHookConfig scans an .npmrc for any key capable of choosing
// an executable installation hook or redirecting configuration. It is
// deliberately conservative: comments and blank lines are ignored, key
// matching is case-insensitive, and the value does not change the refusal.
func npmrcHasUnsafeHookConfig(data []byte) bool {
	s := strings.TrimPrefix(string(data), "\ufeff")
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		key := line
		if i := strings.IndexAny(line, "= \t"); i >= 0 {
			key = line[:i]
		}
		key = strings.TrimSpace(key)
		key = strings.Trim(key, `"'`)
		key = strings.ReplaceAll(strings.ToLower(key), "_", "-")
		if unsafeNPMConfigKeys[key] {
			return true
		}
	}
	return false
}

// projectNPMConfigUnsafe checks the entry directory and its ancestors up
// to the worktree root for .npmrc files. Every read goes through the
// shared bounded worktree reader; a symlink escape, FIFO, unreadable,
// truncated or hook-selecting config returns true (decline automatic
// restore). Missing .npmrc files are fine.
func projectNPMConfigUnsafe(ctx context.Context, reader checkenv.Reader, rootReal, realDir string) bool {
	for cur := realDir; ; {
		if !lockedWithin(rootReal, cur) {
			return true
		}
		rel, err := relForConfig(cur, rootReal)
		if err != nil {
			return true
		}
		f, rerr := reader.Read(ctx, rel)
		if rerr != nil {
			if !errors.Is(rerr, checkenv.ErrNotFound) {
				return true
			}
		} else {
			if !f.Complete || npmrcHasUnsafeHookConfig(f.Data) {
				return true
			}
		}
		if cur == rootReal {
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur || !lockedWithin(rootReal, parent) {
			return true
		}
		cur = parent
	}
}

func relForConfig(dir, rootReal string) (string, error) {
	rel, err := filepath.Rel(rootReal, dir)
	if err != nil {
		return "", err
	}
	if rel == "." || rel == "" {
		return ".npmrc", nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", errors.New("config directory escapes worktree")
	}
	return filepath.ToSlash(filepath.Join(rel, ".npmrc")), nil
}
