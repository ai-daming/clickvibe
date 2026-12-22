package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RunOptions controls one backup run.
type RunOptions struct {
	// AllowActive overrides the quiescence refusal for an operator who
	// explicitly accepts a possibly torn snapshot. It is never set by
	// default and the refusal message names the lease files found.
	AllowActive bool
	// FallbackDests lists additional content-addressed backup
	// destinations, consulted in order, when a released local segment can
	// no longer be served by the shared catalog itself (object lost or
	// corrupt). A fallback object is reused only after its digest verifies
	// against the manifest entry and it has been copied, digest-checked,
	// into the primary destination. If no source can serve a segment, Run
	// fails with ErrIncompleteSnapshot instead of writing a manifest.
	FallbackDests []string
	// Now is the timestamp recorded in the manifest; defaults to time.Now.
	Now func() time.Time
}

// Run performs one backup of the configured sources into the
// destination. It scans the sources first, copies every object (reusing
// already-verified ones), and only after all objects are in place
// writes the manifest atomically — a failed or interrupted run leaves a
// destination with at most extra verified objects and no new manifest,
// so the last successful manifest still describes the previous backup.
// Sources are only read, never written.
func Run(dest string, configPath string, opts RunOptions) (*Manifest, error) {
	cfg, err := ReadConfig(configPath)
	if err != nil {
		return nil, err
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if !opts.AllowActive {
		if leases, err := activeLeases(mustAbs(cfg.DataDir)); err == nil && len(leases) > 0 {
			return nil, quiescentErr(mustAbs(cfg.DataDir), leases)
		}
	}
	if err := initDestination(dest); err != nil {
		return nil, err
	}
	store := Store{Root: dest}

	scan, err := Scan(cfg, configPath, opts.AllowActive)
	if err != nil {
		// Scan re-checks quiescence with the full context; surface that
		// error instead of the pre-check when both agree on refusal.
		return nil, err
	}

	parent, problems, err := LatestManifest(dest)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("destination has unreadable manifests, refusing to build on unknown lineage: %v", problems)
	}

	// Sort entries for a stable, inspectable manifest.
	sort.Slice(scan, func(i, j int) bool { return scan[i].rel < scan[j].rel })

	m := &Manifest{Version: manifestVersion, Source: Source{DataDir: mustAbs(cfg.DataDir)}}
	for _, p := range cfg.Projects {
		m.Source.Projects = append(m.Source.Projects, ProjectSource{Name: p.Name, Path: mustAbs(p.Path)})
	}
	if parent != nil {
		m.Parent = parent.ID
	}
	for _, e := range scan {
		digest, written, err := store.Put(e.abs)
		if err != nil {
			return nil, fmt.Errorf("store %s: %w", e.rel, err)
		}
		if digest != e.digest {
			// The source changed underneath the scan; a quiesced source
			// does not do this, so refuse rather than record torn state.
			return nil, fmt.Errorf("source changed during backup: %s now hashes to %s, scanned as %s", e.rel, digest, e.digest)
		}
		m.Entries = append(m.Entries, Entry{Path: e.rel, Digest: digest, Size: e.info.Size(), Mode: uint32(e.info.Mode().Perm())})
		m.Stats.Files++
		m.Stats.Bytes += e.info.Size()
		if written {
			m.Stats.NewObjects++
			m.Stats.NewBytes += e.info.Size()
		}
	}
	// Authoritative segment coverage comes from the source's own tier
	// catalog, never from what a previous manifest happened to list.
	catalog, err := readTierSegments(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	present := make(map[string]bool, len(scan))
	for _, e := range scan {
		present[e.rel] = true
	}
	// Segments the source no longer holds locally must still be covered
	// by every snapshot: the catalog is the source of truth for which
	// those are, so this holds on a first backup into an empty
	// destination, after switching destinations, and when the parent
	// manifest predates the release alike.
	cover := make(map[string]Entry, len(catalog))
	for key, seg := range catalog {
		p := dataEntryPath(key)
		if present[p] {
			continue // the local copy is back; the scan already covers it
		}
		if !validDigest(seg.Digest) {
			return nil, fmt.Errorf("%w: tier catalog records segment %s with a digest that is not a sha256", ErrIncompleteSnapshot, key)
		}
		if seg.Size < 0 {
			return nil, fmt.Errorf("%w: tier catalog records segment %s with a negative size", ErrIncompleteSnapshot, key)
		}
		cover[p] = Entry{Path: p, Digest: seg.Digest, Size: seg.Size}
	}
	if parent != nil {
		for _, pe := range parent.Entries {
			if present[pe.Path] {
				continue
			}
			if _, ok := cover[pe.Path]; ok {
				continue // already required (and sized) by the catalog
			}
			if isSegmentEntry(pe.Path) {
				return nil, fmt.Errorf("%w: segment %s is gone from the source but the tier catalog records no release for it", ErrIncompleteSnapshot, pe.Path)
			}
			// The issuearchive lifecycle legitimately retires files the
			// source once held: online events are reclaimed after the
			// verified archive carries them, artifacts are compressed and
			// later expired behind tombstones, end marks are withdrawn
			// when an issue reactivates. The source state is the truth,
			// so the snapshot reflects it instead of failing forever;
			// the deletion stays visible in the stats.
			m.Stats.DroppedFiles++
		}
	}
	// Carry the permission the parent recorded when it has one; a
	// segment the source wrote itself uses the Server's segment mode.
	const segmentMode = 0o600
	parentModes := map[string]uint32{}
	if parent != nil {
		for _, pe := range parent.Entries {
			parentModes[pe.Path] = pe.Mode
		}
	}
	for _, p := range sortedKeys(cover) {
		want := cover[p]
		if mode, ok := parentModes[p]; ok && mode != 0 {
			want.Mode = mode
		} else {
			want.Mode = segmentMode
		}
		e, fromFallback, err := recoverReleased(store, opts.FallbackDests, want)
		if err != nil {
			return nil, err
		}
		m.Entries = append(m.Entries, e)
		m.Stats.Files++
		m.Stats.Bytes += e.Size
		m.Stats.CatalogFiles++
		m.Stats.CatalogBytes += e.Size
		if fromFallback {
			m.Stats.NewObjects++
			m.Stats.NewBytes += e.Size
		}
	}
	// Parent-resolved entries are appended after the scan, so re-sort for
	// a stable, inspectable manifest and a deterministic manifest id.
	sort.Slice(m.Entries, func(i, j int) bool { return m.Entries[i].Path < m.Entries[j].Path })
	m.Created = opts.Now().UTC().Format(time.RFC3339)
	m.ID = manifestID(opts.Now(), m)
	if err := writeManifestAtomically(dest, m); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}
	return m, nil
}

// recoverReleased covers one released segment from catalog copies. The
// primary destination (if it already holds the bytes, e.g. via the
// parent snapshot) is authoritative; only when it cannot serve them is
// a fallback destination consulted — probed both as a backup store
// (content-addressed object) and as a tier destination (mirrored layout
// under the segment's original path) — and its bytes are reused only
// after digest verification, followed by a digest-checked copy into the
// primary store. Nothing unverifiable is ever written into a manifest.
func recoverReleased(store Store, fallbacks []string, want Entry) (Entry, bool, error) {
	key := strings.TrimPrefix(want.Path, "data/")
	if err := checkCatalogObject(store.Root, want); err == nil {
		return want, false, nil
	}
	for _, fb := range fallbacks {
		// A fallback can serve the segment either as a content-addressed
		// backup object or, in a tier destination's mirrored layout, at
		// the segment's original path; both must verify before use.
		src := ""
		if checkCatalogObject(fb, want) == nil {
			src = objectPath(fb, want.Digest)
		} else if mirrored := filepath.Join(fb, filepath.FromSlash(key)); verifyMirroredObject(mirrored, want) == nil {
			src = mirrored
		}
		if src == "" {
			continue
		}
		if _, _, err := store.Put(src); err != nil {
			return Entry{}, false, fmt.Errorf("copy released segment %s from fallback %s: %w", want.Path, fb, err)
		}
		return want, true, nil
	}
	return Entry{}, false, fmt.Errorf("%w: released segment %s (%s) is not verifiable in the shared catalog nor in any fallback destination", ErrIncompleteSnapshot, want.Path, want.Digest)
}

// verifyMirroredObject checks a tier destination's mirrored copy: a
// regular file of the recorded size at the segment's original path that
// still hashes to the catalog digest.
func verifyMirroredObject(p string, want Entry) error {
	info, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != want.Size {
		return fmt.Errorf("mirrored copy %s for %s is not the recorded %d bytes", p, want.Path, want.Size)
	}
	return verifyFile(p, want.Digest)
}

// isSegmentEntry reports whether a manifest path is a history segment
// under the Server's issuearchive layout
// (data/issuearchive/<hash>/segments/<file>).
func isSegmentEntry(path string) bool {
	rest := strings.TrimPrefix(path, "data/")
	parts := strings.Split(rest, "/")
	return len(parts) == 4 && parts[0] == "issuearchive" && parts[2] == "segments" && parts[1] != "" && parts[3] != ""
}

// sortedKeys keeps catalog-driven coverage deterministic.
func sortedKeys(m map[string]Entry) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkCatalogObject reports nil only when the object for e exists as a
// regular file of the recorded size and still hashes to its digest.
func checkCatalogObject(root string, e Entry) error {
	p := objectPath(root, e.Digest)
	info, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != e.Size {
		return fmt.Errorf("object %s for %s is not the recorded %d bytes", e.Digest, e.Path, e.Size)
	}
	return verifyFile(p, e.Digest)
}

// initDestination creates the destination layout, refusing a directory
// that exists but does not look like a backup destination (or is a
// plain file), so a typo cannot scatter objects into an unrelated
// directory. An empty existing directory is accepted.
func initDestination(dest string) error {
	info, err := os.Stat(dest)
	if err != nil {
		if os.IsNotExist(err) {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			for _, d := range []string{objectsDir, manifestsDir, tempDir} {
				if err := os.MkdirAll(filepath.Join(dest, d), 0o755); err != nil {
					return err
				}
			}
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("destination %s is not a directory", dest)
	}
	// Decide emptiness before creating anything: creating the first
	// layout directory would otherwise make the destination look
	// non-empty and reject a pre-provisioned empty directory.
	missing := []string{}
	for _, d := range []string{objectsDir, manifestsDir} {
		if _, err := os.Stat(filepath.Join(dest, d)); err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			missing = append(missing, d)
		}
	}
	if len(missing) > 0 {
		empty, e := dirEmpty(dest)
		if e != nil {
			return e
		}
		if !empty {
			return errEmptyDestination
		}
		for _, d := range missing {
			if err := os.MkdirAll(filepath.Join(dest, d), 0o755); err != nil {
				return err
			}
		}
	}
	return os.MkdirAll(filepath.Join(dest, tempDir), 0o755)
}

func dirEmpty(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

func mustAbs(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}
