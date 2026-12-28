// Package provision delivers official Go and Node.js distributions into
// the runner's managed tool cache (see apps/internal/toolenv for the
// shared contract). Acquire is the fixed entry point for callers: given
// the managed tool cache layout and a toolenv.Spec it returns an
// Installation whose Dir holds a published, verified toolchain release,
// holding the cache's shared lease until Close.
//
// Provisioning guarantees, per issue #1019 and the runner environments
// design (section 4):
//
//   - Official HTTPS sources only: Go artifacts come from go.dev (with
//     controlled redirects to dl.google.com), Node.js artifacts from
//     nodejs.org. No mirrors, no install scripts, no system-component
//     installation, and no repository- or caller-controlled URLs.
//   - The official checksum is verified before anything is extracted,
//     and the running binary is probed for its version and platform
//     before publication. A failed or interrupted preparation never
//     publishes partial content and never touches an existing release.
//   - Publishers of the same tool/version serialise on a per-release
//     exclusive lock inside the cache; concurrent acquirers of the same
//     spec reuse the single published copy, while different versions
//     prepare concurrently without blocking each other.
//   - Published releases and their contents are read-only (0444/0555), so
//     task-writable state can never land inside a distribution.
//   - Every successful use refreshes the release directory's mtime so the
//     recycle wave's LRU keeps active versions.
package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// Stage timeouts. Every external step has a concrete bound so a hung
// download or probe surfaces as a named failure instead of blocking the
// team forever. A caller deadline on ctx always wins over these.
const (
	// lockWaitTimeout bounds how long an acquirer waits for the
	// per-release exclusive lock held by a concurrent publisher.
	lockWaitTimeout = 5 * time.Minute
	// downloadTimeout bounds one artifact or checksum download.
	downloadTimeout = 15 * time.Minute
	// probeTimeout bounds one version-probe subprocess.
	probeTimeout = 60 * time.Second
	// maxArtifactBytes bounds one downloaded artifact (Go and Node.js
	// official archives are well below this).
	maxArtifactBytes = 800 << 20
	// maxChecksumBytes bounds a checksum listing.
	maxChecksumBytes = 8 << 20
)

// stagingPrefix names leftover staging directories cleaned under the
// per-release lock before a new preparation; it is agreed with the
// reclaim wave, which never deletes inside a release directory.
const stagingPrefix = ".staging-"

// lockSuffix marks a per-release lock file, agreed with the reclaim wave:
// a lock file is never a release directory.
const lockSuffix = ".lock"

// Installation is a ready-to-use toolchain release directory plus the
// shared tool-cache lease it depends on. Close releases the lease; the
// directory itself stays published for reuse and recycle.
type Installation struct {
	Dir string

	lease *gocache.Lease
	lock  *releaseLock
}

// Close releases the shared lease acquired by Acquire. The published
// release directory is never removed here; recycle is the reclaim wave's
// decision. The per-release lock is already released before Acquire
// returns, so Close is safe to call once and only releases the lease.
func (i *Installation) Close() error {
	if i == nil || i.lease == nil {
		return nil
	}
	err := i.lease.Close()
	i.lease = nil
	if err != nil {
		return fmt.Errorf("release shared tool cache lease: %w", err)
	}
	return nil
}

// Acquire returns a verified, published toolchain release for spec under
// the managed tool cache layout, preparing it from the official source
// when not yet published. The returned Installation holds the shared
// tool-cache lease until Close, so the recycle wave's exclusive lease can
// never reclaim the release while it is in use.
//
// Failure contract: every failure is specific (which step, which URL or
// file, redacted cause) and leaves any existing published release and the
// cache untouched. Acquire is safe to retry after any failure, including
// an interruption during download or extraction: leftover staging is
// cleaned under the per-release lock before the next preparation.
func Acquire(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*Installation, error) {
	inst, _, err := acquire(ctx, layout, spec)
	return inst, err
}

// acquire is Acquire with an extra result reporting whether the release
// was freshly prepared (used by tests and diagnostics).
func acquire(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*Installation, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("acquire %s %s: %w", spec.Tool, spec.Version, err)
	}
	if !spec.Valid() {
		return nil, false, fmt.Errorf("acquire: invalid tool spec %s/%q: only go and node with a path-safe version are supported", spec.Tool, spec.Version)
	}
	if !layout.Managed {
		return nil, false, errors.New("acquire requires the managed tool cache layout (gocache.ResolveTools), an unmanaged layout has no lease or ownership marker")
	}
	if runtime.GOOS == "windows" {
		return nil, false, fmt.Errorf("acquire %s %s: windows hosts are not provisioned in this wave; supported hosts are linux and darwin", spec.Tool, spec.Version)
	}
	src, err := sourceFor(spec)
	if err != nil {
		return nil, false, err
	}

	// The shared lease is held for the whole Acquire (and, via the
	// Installation, for the caller's whole use): the recycle wave's
	// exclusive lease blocks against it, so nothing under the cache can
	// be reclaimed while we prepare or run.
	if err := layout.Ensure(); err != nil {
		return nil, false, fmt.Errorf("acquire %s %s: ensure managed tool cache: %w", spec.Tool, spec.Version, err)
	}
	lease, err := layout.SharedLease()
	if err != nil {
		return nil, false, fmt.Errorf("acquire %s %s: shared tool cache lease: %w", spec.Tool, spec.Version, err)
	}
	inst := &Installation{Dir: toolenv.HostDir(layout.Path, spec), lease: lease}
	// From here on every return must give the lease back on failure.
	defer func() {
		if inst.lease != nil {
			_ = inst.lease.Close()
			inst.lease = nil
		}
	}()

	lock, err := acquireReleaseLock(ctx, inst.Dir, spec, lockWaitTimeout)
	if err != nil {
		return nil, false, err
	}
	defer lock.Close()

	if err := toolenv.Validate(inst.Dir, spec, runtime.GOOS, runtime.GOARCH); err == nil {
		// Published release: touch its mtime for the recycle LRU and hand
		// it out. Content is never modified, so an active version is never
		// disturbed.
		if err := touchRelease(inst.Dir); err != nil {
			return nil, false, err
		}
		return inst, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		// A directory exists but is not a matching published release. It
		// may be actively used by someone; this wave never overwrites an
		// existing release directory — the reclaim wave removes retired
		// ones under its exclusive lease.
		return nil, false, fmt.Errorf("acquire %s %s: refusing to overwrite existing release directory %s: %w", spec.Tool, spec.Version, inst.Dir, err)
	}

	if err := prepare(ctx, layout.Path, inst.Dir, spec, src); err != nil {
		return nil, false, err
	}
	return inst, true, nil
}

// prepare downloads, verifies, extracts, probes and publishes one release.
// It runs under the per-release exclusive lock: only one preparation for
// exactly this tool/version/os/arch is ever in flight.
func prepare(ctx context.Context, root, releaseDir string, spec toolenv.Spec, src distSource) error {
	parent := filepath.Dir(releaseDir)
	if err := cleanStaging(parent, spec); err != nil {
		return err
	}
	staged, err := os.MkdirTemp(parent, stagingPrefix+spec.Version+"-")
	if err != nil {
		return fmt.Errorf("acquire %s %s: create staging directory: %w", spec.Tool, spec.Version, err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(staged)
		}
	}()

	artifactName := src.artifactName(spec.Version, runtime.GOOS, runtime.GOARCH)
	if artifactName == "" {
		return fmt.Errorf("acquire %s %s: no official %s distribution is published for %s/%s", spec.Tool, spec.Version, spec.Tool, runtime.GOOS, runtime.GOARCH)
	}
	wantSum, err := src.checksum(ctx, artifactName)
	if err != nil {
		return err
	}
	fetch := src.fetch
	if fetch == nil {
		fetch = src.fetchHTTP
	}
	if err := fetch(ctx, src.artifactURL(artifactName), filepath.Join(staged, "distribution.archive"), maxArtifactBytes); err != nil {
		return err
	}
	if err := verifySum(filepath.Join(staged, "distribution.archive"), wantSum, src.checksumSource); err != nil {
		return err
	}
	if err := extractArchive(filepath.Join(staged, "distribution.archive"), staged); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(staged, "distribution.archive")); err != nil {
		return fmt.Errorf("acquire %s %s: remove downloaded archive: %w", spec.Tool, spec.Version, err)
	}
	if err := probeFn(ctx, staged, spec, runtime.GOOS, runtime.GOARCH); err != nil {
		return err
	}
	if err := toolenv.WriteManifest(staged, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		return fmt.Errorf("acquire %s %s: %w", spec.Tool, spec.Version, err)
	}
	if err := toolenv.Validate(staged, spec, runtime.GOOS, runtime.GOARCH); err != nil {
		return fmt.Errorf("acquire %s %s: staged release failed validation: %w", spec.Tool, spec.Version, err)
	}
	// Tighten modes last so the manifest write above still works; after
	// this the whole staged tree is read-only, and it stays that way in
	// its published location.
	if err := tightenModes(staged); err != nil {
		return fmt.Errorf("acquire %s %s: tighten release modes: %w", spec.Tool, spec.Version, err)
	}
	if err := toolenv.PublishStaged(staged, releaseDir); err != nil {
		if errors.Is(err, toolenv.ErrAlreadyPublished) {
			// A publisher holding an older-generation lock finished while
			// we prepared; its release is verified by the manifest below.
			// The staged copy is discarded.
			if verr := toolenv.Validate(releaseDir, spec, runtime.GOOS, runtime.GOARCH); verr != nil {
				return fmt.Errorf("acquire %s %s: release published concurrently but invalid: %w", spec.Tool, spec.Version, verr)
			}
			if err := touchRelease(releaseDir); err != nil {
				return err
			}
			published = true // staged is reused, not ours to remove
			return nil
		}
		return fmt.Errorf("acquire %s %s: %w", spec.Tool, spec.Version, err)
	}
	published = true
	if err := touchRelease(releaseDir); err != nil {
		return err
	}
	return nil
}

// cleanStaging removes leftover staging directories of this version left
// by an interrupted earlier preparation. Safe because we hold the
// per-release lock: no other stager for this version exists.
func cleanStaging(parent string, spec toolenv.Spec) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("acquire %s %s: list release parent for stale staging: %w", spec.Tool, spec.Version, err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, stagingPrefix+spec.Version+"-") || !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if err := os.RemoveAll(filepath.Join(parent, name)); err != nil {
			return fmt.Errorf("acquire %s %s: remove stale staging %s: %w", spec.Tool, spec.Version, name, err)
		}
	}
	return nil
}

// touchRelease refreshes the release directory's mtime — the recycle
// wave's activity signal — without touching any content.
func touchRelease(releaseDir string) error {
	now := time.Now()
	if err := os.Chtimes(releaseDir, now, now); err != nil {
		return fmt.Errorf("touch release directory %s for recycle activity: %w", releaseDir, err)
	}
	return nil
}

// sourceFor resolves the pinned official source for a spec; a variable
// only so tests can pin a fixture source without any network.
var sourceFor = officialSource
