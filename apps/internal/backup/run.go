package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// RunOptions controls one backup run.
type RunOptions struct {
	// AllowActive overrides the quiescence refusal for an operator who
	// explicitly accepts a possibly torn snapshot. It is never set by
	// default and the refusal message names the lease files found.
	AllowActive bool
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
	m.Created = opts.Now().UTC().Format(time.RFC3339)
	m.ID = manifestID(opts.Now(), m)
	if err := writeManifestAtomically(dest, m); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}
	return m, nil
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
	for _, d := range []string{objectsDir, manifestsDir} {
		if _, err := os.Stat(filepath.Join(dest, d)); err != nil {
			if os.IsNotExist(err) {
				empty, e := dirEmpty(dest)
				if e != nil {
					return e
				}
				if !empty {
					return errEmptyDestination
				}
				if err := os.MkdirAll(filepath.Join(dest, d), 0o755); err != nil {
					return err
				}
				continue
			}
			return err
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
