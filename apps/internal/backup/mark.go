package backup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ProofMarkerName is the marker file, relative to the Server data
// directory, that records one independently verified backup manifest.
// The tiering side consults it before releasing any redundant local
// copy; an unreadable, stale or mismatching marker means "not verified"
// and must fail closed.
const ProofMarkerName = "tier/backup-proof.json"

// proofMarkerEntryPath is the marker's manifest entry path. Snapshots
// exclude it: a restored installation must not carry a running pointer
// to the original backup destination.
const proofMarkerEntryPath = "data/" + ProofMarkerName

// Proof is the content of the marker file. BackupDest is the absolute,
// cleaned destination root; the tiering gate compares it against its own
// destination so an offload target can never serve as its own evidence.
type Proof struct {
	Version    int    `json:"version"`
	BackupDest string `json:"backup_dest"`
	Manifest   string `json:"manifest"`
	VerifiedAt string `json:"verified_at"`
	OK         bool   `json:"ok"`
	// SourceDataDir is the absolute data directory the marked manifest
	// was taken from. A marker without it cannot be attributed to a
	// source and every release-time check must fail closed.
	SourceDataDir string `json:"source_data_dir"`
}

// MarkVerified proves one manifest restorable and records the result in
// the Server data directory. It verifies the whole object store, then
// performs a full isolated restore into proofDir (which must be an
// empty directory outside every recorded source path) — a restore that
// completes has already re-verified every byte against the manifest.
// The manifest must have been taken from exactly the dataDir being
// marked: a manifest from any other source is refused, so a marker can
// never vouch for a directory it does not describe. Sources are never
// written except for the single marker file.
func MarkVerified(dest, manifestRef, dataDir, proofDir string, now time.Time) (*Proof, error) {
	m, err := resolveManifest(dest, manifestRef)
	if err != nil {
		return nil, err
	}
	if filepath.Clean(m.Source.DataDir) != filepath.Clean(mustAbs(dataDir)) {
		return nil, fmt.Errorf("manifest %s was taken from source %s, refusing to mark it as verified for %s", m.ID, m.Source.DataDir, dataDir)
	}
	store := Store{Root: dest}
	if bad, err := store.Verify(); err != nil {
		return nil, err
	} else if len(bad) > 0 {
		return nil, fmt.Errorf("destination has %d corrupt object(s), not marking verified: %v", len(bad), firstBounded(bad))
	}
	rm, err := Restore(dest, m.ID, proofDir, RestoreOptions{Overwrite: false})
	if err != nil {
		return nil, fmt.Errorf("restore proof failed: %w", err)
	}
	p := &Proof{
		Version:       1,
		BackupDest:    mustAbs(dest),
		Manifest:      rm.ID,
		VerifiedAt:    now.UTC().Format(time.RFC3339),
		OK:            true,
		SourceDataDir: mustAbs(dataDir),
	}
	if err := WriteProof(dataDir, p); err != nil {
		return nil, err
	}
	return p, nil
}

// WriteProof stores the marker atomically under the Server data
// directory. The directory is created if needed; the file is written to
// a temporary file and renamed, so the marker never appears half-written.
func WriteProof(dataDir string, p *Proof) error {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return fmt.Errorf("server data dir %s: %w", dataDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("server data dir %s is not a directory", dataDir)
	}
	dir := filepath.Join(abs, filepath.Dir(ProofMarkerName))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dst := filepath.Join(abs, filepath.FromSlash(ProofMarkerName))
	tmp, err := os.CreateTemp(dir, ".backup-proof-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dst)
}

// firstBounded keeps failure diagnostics bounded.
func firstBounded(list []string) []string {
	if len(list) <= 3 {
		return list
	}
	return append(list[:3:3], fmt.Sprintf("…(%d more)", len(list)-3))
}
func ReadProof(dataDir string) (*Proof, error) {
	b, err := os.ReadFile(filepath.Join(dataDir, filepath.FromSlash(ProofMarkerName)))
	if err != nil {
		return nil, err
	}
	var p Proof
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("backup proof marker does not parse: %w", err)
	}
	if !p.OK || p.Version != 1 {
		return nil, fmt.Errorf("backup proof marker not ok (version %d, ok %v)", p.Version, p.OK)
	}
	return &p, nil
}
