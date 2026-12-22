package backup

import (
	"fmt"
	"time"
)

// DestinationStatus summarises a backup destination: every manifest,
// the most recent success and the cumulative distinct object set.
type DestinationStatus struct {
	Root        string         `json:"root"`
	Manifests   []ManifestInfo `json:"manifests"`
	Problems    []string       `json:"problems,omitempty"`
	LastCreated string         `json:"last_success,omitempty"`
	LastID      string         `json:"last_id,omitempty"`
	Objects     int            `json:"distinct_objects"`
	Bytes       int64          `json:"distinct_bytes"`
}

// ManifestInfo describes one manifest in the status view.
type ManifestInfo struct {
	ID       string   `json:"id"`
	Created  string   `json:"created"`
	Parent   string   `json:"parent,omitempty"`
	Stats    Stats    `json:"stats"`
	Coverage Coverage `json:"coverage"`
}

// Coverage names the recorded sources so an operator can see what a
// backup actually covered.
type Coverage struct {
	DataDir  string   `json:"data_dir"`
	Projects []string `json:"projects"`
}

// Status reads a destination without touching any source. It reports
// the last successful backup, per-run coverage and increment sizes, and
// the cumulative distinct object set actually present. Damaged manifests
// are listed in Problems instead of being silently skipped.
func Status(root string) (*DestinationStatus, error) {
	ms, problems, err := ListManifests(root)
	if err != nil {
		return nil, err
	}
	st := &DestinationStatus{Root: root, Problems: problems}
	seen := map[string]int64{} // digest -> size
	for _, m := range ms {
		st.Manifests = append(st.Manifests, ManifestInfo{
			ID: m.ID, Created: m.Created, Parent: m.Parent, Stats: m.Stats,
			Coverage: Coverage{DataDir: m.Source.DataDir},
		})
		for _, p := range m.Source.Projects {
			st.Manifests[len(st.Manifests)-1].Coverage.Projects = append(
				st.Manifests[len(st.Manifests)-1].Coverage.Projects, p.Name)
		}
		st.LastCreated = m.Created
		st.LastID = m.ID
		for _, e := range m.Entries {
			seen[e.Digest] = e.Size
		}
	}
	for _, size := range seen {
		st.Objects++
		st.Bytes += size
	}
	return st, nil
}

// PendingChange describes one file whose current bytes are not covered
// by the destination yet.
type PendingChange struct {
	Path   string `json:"path"`
	Reason string `json:"reason"` // new | changed | deleted
	Bytes  int64  `json:"bytes,omitempty"`
}

// Pending reports what a backup run would add to the destination now:
// files absent from the latest manifest, files whose digest differs
// (unless SizeOnly, which classifies by size and is approximate), and
// manifest paths that vanished from the source. It scans the source and
// therefore requires the same quiescence as Run.
func Pending(dest, configPath string, sizeOnly bool) ([]PendingChange, *Manifest, error) {
	cfg, err := ReadConfig(configPath)
	if err != nil {
		return nil, nil, err
	}
	parent, problems, err := LatestManifest(dest)
	if err != nil {
		return nil, nil, err
	}
	if len(problems) > 0 {
		return nil, nil, fmt.Errorf("destination has unreadable manifests: %v", problems)
	}
	// Pending scans the source and enforces the same quiescence as Run.
	scan, err := Scan(cfg, configPath, false)
	if err != nil {
		return nil, nil, err
	}
	covered := map[string]Entry{}
	if parent != nil {
		covered = parent.entryByPath()
	}
	current := map[string]scanEntry{}
	var pending []PendingChange
	for _, e := range scan {
		current[e.rel] = e
		prev, ok := covered[e.rel]
		switch {
		case !ok:
			pending = append(pending, PendingChange{Path: e.rel, Reason: "new", Bytes: e.info.Size()})
		case e.digest == prev.Digest:
			// covered
		case sizeOnly && e.info.Size() == prev.Size:
			// same size: unchanged by approximation, not counted
		default:
			pending = append(pending, PendingChange{Path: e.rel, Reason: "changed", Bytes: e.info.Size()})
		}
	}
	for path := range covered {
		if _, ok := current[path]; !ok {
			pending = append(pending, PendingChange{Path: path, Reason: "deleted"})
		}
	}
	return pending, parent, nil
}

// FormatCreated renders a manifest timestamp in UTC for display.
func FormatCreated(rfc3339 string) string {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return rfc3339
	}
	return t.UTC().Format("2006-01-02 15:04:05 UTC")
}
