package backup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// The tier catalog (tier/catalog.json, maintained by the Server's
// tiering side) is the authoritative transfer metadata for history
// segments: it records, per segment key (the data-dir-relative original
// path), the digest and size of the verified offloaded copy and its
// state (offloaded / released). Backup manifests are only a copy index;
// which segments a snapshot must cover is decided from this catalog, so
// a first backup into a fresh destination, a destination switch or a
// parent manifest that predates a release all cover exactly the
// segments the source's own metadata requires.

// tierSegment is one catalog record the backup side relies on.
type tierSegment struct {
	Key    string
	Digest string
	Size   int64
	State  string
}

// tierCatalogFile mirrors the Server's tiering layout: the catalog sits
// directly under the data directory's tier/ folder.
const tierCatalogRel = "tier/catalog.json"

// readTierSegments parses the source's tier catalog. A missing catalog
// means no tiering has happened and nothing must be covered; a catalog
// that exists but cannot be parsed fails the run — the segments it
// describes may already be released, so guessing is never safe.
func readTierSegments(dataDir string) (map[string]tierSegment, error) {
	b, err := os.ReadFile(filepath.Join(dataDir, filepath.FromSlash(tierCatalogRel)))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read tier catalog: %w", err)
	}
	var raw struct {
		Entries []struct {
			Key    string `json:"key"`
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
			State  string `json:"state"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("tier catalog %s is unreadable, refusing to decide segment coverage from a corrupt source of truth: %w", tierCatalogRel, err)
	}
	out := make(map[string]tierSegment, len(raw.Entries))
	for _, e := range raw.Entries {
		if e.Key == "" {
			return nil, fmt.Errorf("tier catalog %s has an entry without a key", tierCatalogRel)
		}
		if _, dup := out[e.Key]; dup {
			return nil, fmt.Errorf("tier catalog %s records segment %s twice", tierCatalogRel, e.Key)
		}
		out[e.Key] = tierSegment{Key: e.Key, Digest: e.SHA256, Size: e.Size, State: e.State}
	}
	return out, nil
}
