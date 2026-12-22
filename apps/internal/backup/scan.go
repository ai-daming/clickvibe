package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func sha256Sum(m *Manifest) string {
	h := sha256.New()
	for _, e := range m.Entries {
		fmt.Fprintf(h, "%s\x00%s\x00%d\x00%d\x00", e.Path, e.Digest, e.Size, e.Mode)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Config is the minimal slice of server.json this package needs.
type Config struct {
	DataDir  string          `json:"data_dir"`
	Projects []ConfigProject `json:"projects"`
}

type ConfigProject struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// ReadConfig parses a server.json. Unknown fields are allowed so the
// full Server configuration is accepted unchanged.
func ReadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if c.DataDir == "" {
		return nil, fmt.Errorf("config %s: data_dir is empty", path)
	}
	for i, p := range c.Projects {
		if p.Name == "" || p.Path == "" {
			return nil, fmt.Errorf("config %s: projects[%d] needs name and path", path, i)
		}
		if p.Name == "data" || strings.Contains(p.Name, "/") {
			return nil, fmt.Errorf("config %s: project name %q is reserved", path, p.Name)
		}
	}
	return &c, nil
}

// rebuildableDir is the SQLite log projection inside the data directory.
// It is derived from the archives during normal Server startup and is
// therefore excluded from backups; restore relies on the documented
// rebuild instead of copying a database that may be mid-transaction.
const rebuildableDir = "index"

// scanEntry is one candidate file found by Scan.
type scanEntry struct {
	abs    string
	rel    string // restore-root-relative path, slash separated
	info   fs.FileInfo
	digest string
}

// Scan walks the quiesced source: the data directory (skipping the
// rebuildable index and refusing anything that is not a regular file),
// every project repository file-level including .git (skipping transient
// *.lock files), and the configuration bytes. Digests are computed in
// the same pass.
func Scan(cfg *Config, configPath string, allowActive bool) ([]scanEntry, error) {
	var out []scanEntry
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	leases, err := activeLeases(dataDir)
	if err != nil {
		return nil, err
	}
	if !allowActive && len(leases) > 0 {
		return nil, quiescentErr(dataDir, leases)
	}
	if err := walkTree(dataDir, "data/", []string{rebuildableDir}, func(e scanEntry) error {
		// The release-proof marker points at a specific backup destination;
		// it is operational state for release gating, not source content. A
		// snapshot must stay self-contained and must not carry a pointer to
		// the original target, so a restored installation never inherits a
		// marker it has not earned. `mark` re-creates it as needed.
		if e.rel == proofMarkerEntryPath {
			return nil
		}
		out = append(out, e)
		return nil
	}); err != nil {
		return nil, err
	}
	for _, p := range cfg.Projects {
		abs, err := filepath.Abs(p.Path)
		if err != nil {
			return nil, err
		}
		if err := walkTree(abs, projectPrefix(p.Name), []string{}, func(e scanEntry) error {
			out = append(out, e)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("project %s: %w", p.Name, err)
		}
	}
	// Record the configuration bytes so a restore can rebuild a starting
	// point for a fresh installation on another machine.
	if configPath != "" {
		e, err := scanFile(configPath, "config/"+filepath.Base(configPath))
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// activeLeases returns the lease files still present under
// <dataDir>/leases. A quiesced Server leaves none.
func activeLeases(dataDir string) ([]string, error) {
	dir := filepath.Join(dataDir, "leases")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("inspect %s: %w", dir, err)
	}
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// walkTree walks root and calls fn for every regular file, computing the
// digest in the same pass. Symlinks and other non-regular files are
// refused: the backup must preserve exact bytes and a link's target is
// outside the recorded set. skip lists top-level directory names.
func walkTree(root, prefix string, skip []string, fn func(scanEntry) error) error {
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", root)
	}
	skipSet := map[string]bool{}
	for _, s := range skip {
		skipSet[filepath.Join(root, s)] = true
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsDir() {
			if skipSet[p] {
				return filepath.SkipDir
			}
			return nil
		}
		// Transient Git lock files only exist while a writer holds them;
		// a quiesced repo has none, and copying one would restore a
		// stale lock. Skip rather than fail so an operator who forgot a
		// single lock is not blocked from protecting everything else.
		if d.Type().IsRegular() && isTransientLock(p) {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: not a regular file (type %s); refusing to guess", p, d.Type())
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		e, err := scanFile(p, prefix+filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		return fn(e)
	})
}

func isTransientLock(p string) bool {
	rest, ok := gitPortion(p)
	return ok && strings.HasSuffix(rest, ".lock")
}

// gitPortion reports whether p lives under a .git directory and returns
// the path portion below it.
func gitPortion(p string) (string, bool) {
	for base := filepath.Dir(p); ; base = filepath.Dir(base) {
		if filepath.Base(base) == ".git" {
			rel, err := filepath.Rel(base, p)
			if err != nil {
				return "", false
			}
			return filepath.ToSlash(rel), true
		}
		parent := filepath.Dir(base)
		if parent == base {
			return "", false
		}
	}
}

func scanFile(abs, rel string) (scanEntry, error) {
	info, err := os.Lstat(abs)
	if err != nil {
		return scanEntry{}, err
	}
	if !info.Mode().IsRegular() {
		return scanEntry{}, fmt.Errorf("%s: not a regular file", abs)
	}
	f, err := os.Open(abs)
	if err != nil {
		return scanEntry{}, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		f.Close()
		return scanEntry{}, err
	}
	if err := f.Close(); err != nil {
		return scanEntry{}, err
	}
	return scanEntry{
		abs:    abs,
		rel:    filepath.ToSlash(rel),
		info:   info,
		digest: hex.EncodeToString(h.Sum(nil)),
	}, nil
}
