package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// manifestVersion is bumped only on an incompatible manifest change.
const manifestVersion = 1

// LoadManifest reads and validates one manifest file.
func LoadManifest(path string) (*Manifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", path, err)
	}
	if m.Version != manifestVersion {
		return nil, fmt.Errorf("manifest %s: unsupported version %d (want %d)", path, m.Version, manifestVersion)
	}
	if m.ID == "" || len(m.Entries) == 0 {
		return nil, fmt.Errorf("manifest %s: missing id or entries", path)
	}
	for _, e := range m.Entries {
		if !validDigest(e.Digest) {
			return nil, fmt.Errorf("manifest %s: entry %s has invalid digest", path, e.Path)
		}
	}
	return &m, nil
}

// ListManifests returns the manifests in a destination sorted oldest
// first. A manifest that fails to parse is returned as an error entry in
// Problems rather than silently skipped.
func ListManifests(root string) (manifests []*Manifest, problems []string, err error) {
	dir := filepath.Join(root, manifestsDir)
	names, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var names2 []string
	for _, n := range names {
		if n.Type().IsRegular() && strings.HasSuffix(n.Name(), ".json") {
			names2 = append(names2, n.Name())
		}
	}
	sort.Strings(names2) // UTC timestamp prefix sorts chronologically
	for _, name := range names2 {
		m, err := LoadManifest(filepath.Join(dir, name))
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		manifests = append(manifests, m)
	}
	return manifests, problems, nil
}

// LatestManifest returns the newest successful manifest, or nil when the
// destination holds none.
func LatestManifest(root string) (*Manifest, []string, error) {
	ms, problems, err := ListManifests(root)
	if err != nil {
		return nil, problems, err
	}
	if len(ms) == 0 {
		return nil, problems, nil
	}
	return ms[len(ms)-1], problems, nil
}

// writeManifestAtomically writes the manifest JSON to a temporary file
// and renames it into place. A crash mid-write leaves only the temporary
// file behind — never a half-written manifest.
func writeManifestAtomically(root string, m *Manifest) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	name := "manifest-" + m.ID + ".json"
	dst := filepath.Join(root, manifestsDir, name)
	tmp, err := os.CreateTemp(filepath.Join(root, tempDir), "manifest-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dst)
}

// manifestID derives the unique, sortable manifest id: a UTC
// timestamp with nanosecond precision (so two runs in the same second
// still sort in creation order) plus the first eight digest hex chars
// of the entry list.
func manifestID(now time.Time, m *Manifest) string {
	h := sha256Sum(m)
	return now.UTC().Format("20060102T150405.000000000Z") + "-" + h[:8]
}

var errEmptyDestination = errors.New("destination does not look like a backup destination (missing objects/ and manifests/)")
