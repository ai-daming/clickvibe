// Package provision delivers official toolchain distributions into
// the runner's managed tool cache (see apps/internal/toolenv for the
// shared contract). Acquire is the fixed entry point for callers: given
// the managed tool cache layout and a toolenv.Spec it returns an
// Installation whose Dir holds a published, verified toolchain release,
// holding the cache's shared lease until Close.
//
// Managed families (#1019/#1030): Go, Node.js, JDK, Python and pnpm all
// share the same Acquire entry, manifest/lock/lease/staging/publish flow
// and read-only published layout. A published release is keyed by one
// exact published version token. Go/Node keep their exact versions; pnpm
// is requested at an exact version; JDK and Python accept a compatibility
// line ("21", "3", "3.12") as well as an exact token: an already
// published release accepted by toolenv.Satisfies is reused first, and
// otherwise the pinned official release metadata resolves the request to
// one exact stable release that is stored under that exact version.
//
// Provisioning guarantees, per issues #1019/#1030 and the runner
// environments design (section 4):
//
//   - Official HTTPS sources only: Go from go.dev (controlled redirects
//     to dl.google.com), Node.js from nodejs.org, JDK from Adoptium
//     Temurin's official metadata and GitHub release assets, Python from
//     python-build-standalone's official GitHub release assets, and pnpm
//     from registry.npmjs.org. No mirrors, no install scripts, no
//     system-component installation, and no repository- or caller-
//     controlled URLs.
//   - The official checksum/integrity is verified before anything is
//     extracted, and the running tool is functionally probed before
//     publication (Go/Node version+platform, JDK full javac compile+java
//     run, Python script execution, pnpm executed under a Node.js runtime).
//     A failed or interrupted preparation never publishes partial content
//     and never touches an existing release.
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
// spec.Version names one release to store and validate; Node.js accepts an
// optional leading "v" and is canonicalized before the directory, lock and
// manifest are chosen. pnpm requires an exact version. JDK and Python
// accept a compatibility line or exact version and return an Installation
// whose Dir/manifest name the exact published release token (callers read
// the manifest and validate that exact token, then check Satisfies against
// their requested line). Calls for the same exact release serialize on a
// per-release lock and reuse one published copy; different versions never
// block or overwrite each other.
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
		return nil, false, fmt.Errorf("acquire: invalid tool spec %s/%q: unsupported tool family or unsafe version", spec.Tool, spec.Version)
	}
	if spec.Tool == toolenv.Node {
		// Canonical Node version: the optional leading "v" is dropped so
		// "v22.14.0" and "22.14.0" name exactly one release directory,
		// lock file and download. Without this normalization the two
		// spellings would publish and retain two identical copies.
		spec.Version = strings.TrimPrefix(spec.Version, "v")
	}
	if !layout.Managed {
		return nil, false, errors.New("acquire requires the managed tool cache layout (gocache.ResolveTools), an unmanaged layout has no lease or ownership marker")
	}
	if runtime.GOOS == "windows" {
		switch spec.Tool {
		case toolenv.Go:
			return nil, false, fmt.Errorf("acquire %s %s: Go is not provisioned on Windows in this wave; Node.js, Git and gh official Windows releases are supported", spec.Tool, spec.Version)
		case toolenv.JDK, toolenv.Python, toolenv.Pnpm:
			return nil, false, fmt.Errorf("acquire %s %s on %s/%s: windows hosts are not provisioned; supported hosts are linux and darwin on amd64/arm64", spec.Tool, spec.Version, runtime.GOOS, runtime.GOARCH)
		}
	}
	if spec.Tool == toolenv.Pnpm && !exactPnpmVersion(spec.Version) {
		return nil, false, exactPnpmError(spec, runtime.GOOS, runtime.GOARCH)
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
	// From here on every failed return gives the lease back; a successful
	// return keeps it with the Installation until Close.
	succeeded := false
	defer func() {
		if !succeeded && inst.lease != nil {
			_ = inst.lease.Close()
			inst.lease = nil
		}
	}()

	// Every managed path component between the cache root and the release
	// parent must be a real directory: a swapped-in symlink anywhere in
	// between would carry lock, staging and release files outside the
	// managed cache.
	parent := filepath.Dir(inst.Dir)
	if err := verifyRealDirPath(layout.Path, parent); err != nil {
		return nil, false, fmt.Errorf("acquire %s %s: %w", spec.Tool, spec.Version, err)
	}
	// Language toolchains accept compatibility lines ("21", "3", "3.12"),
	// and so do short Go/Node declarations ("1.27", "22", "22.14"). Reuse
	// the highest already published compatible release first with no
	// network; otherwise resolve the line against pinned official metadata
	// and store under the exact published token.
	if compatibilityLineRequest(spec) {
		requested := spec
		if cached, ok, err := findCompatibleRelease(ctx, parent, requested, runtime.GOOS, runtime.GOARCH); err != nil {
			return nil, false, err
		} else if ok {
			spec.Version = cached
			inst.Dir = toolenv.HostDir(layout.Path, spec)
		} else {
			exact, err := resolveSpecFor(ctx, requested, runtime.GOOS, runtime.GOARCH)
			if err != nil {
				return nil, false, err
			}
			if err := ensureResolvedCompatible(requested, exact, runtime.GOOS, runtime.GOARCH); err != nil {
				return nil, false, err
			}
			spec.Version = exact
			inst.Dir = toolenv.HostDir(layout.Path, spec)
		}
	}
	lock, err := acquireReleaseLock(ctx, inst.Dir, spec, lockWaitTimeout)
	if err != nil {
		return nil, false, err
	}
	defer lock.Close()

	// A reuse candidate must be a real directory: a symlinked or special
	// path is never used as if it were the published release.
	if fi, lerr := os.Lstat(inst.Dir); lerr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil, false, fmt.Errorf("acquire %s %s: existing path %s is not a real release directory, refusing", spec.Tool, spec.Version, inst.Dir)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return nil, false, fmt.Errorf("acquire %s %s: inspect release directory %s: %w", spec.Tool, spec.Version, inst.Dir, lerr)
	}
	if err := toolenv.Validate(inst.Dir, spec, runtime.GOOS, runtime.GOARCH); err == nil {
		// pnpm is not self-contained: it only runs under a Node.js runtime.
		// Manifest validation cannot prove that pairing, so a reused pnpm
		// release is probed exactly like a freshly fetched one — under the
		// explicitly selected Node when the caller pinned one (WithNodeRuntime),
		// otherwise the deterministic managed-cache/PATH fallback. A cache
		// published under a different Node must not be fast-path accepted
		// when the selected Node cannot run it. The probe never modifies the
		// release, so a failure leaves the published copy intact for retry.
		if spec.Tool == toolenv.Pnpm {
			if perr := probeRelease(ctx, inst.Dir, spec, runtime.GOOS, runtime.GOARCH); perr != nil {
				return nil, false, fmt.Errorf("acquire %s %s on %s/%s: cached release cannot run under the selected Node.js runtime: %w; the existing release is preserved, select a compatible Node.js release and retry", spec.Tool, spec.Version, runtime.GOOS, runtime.GOARCH, perr)
			}
		}
		// Published release: touch its mtime for the recycle LRU and hand
		// it out. Content is never modified, so an active version is never
		// disturbed.
		if err := touchRelease(inst.Dir); err != nil {
			return nil, false, err
		}
		succeeded = true
		return inst, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		// A directory exists but is not a matching published release. It
		// may be actively used by someone; this wave never overwrites an
		// existing release directory — the reclaim wave removes retired
		// ones under its exclusive lease.
		return nil, false, fmt.Errorf("acquire %s %s: refusing to overwrite existing release directory %s: %w", spec.Tool, spec.Version, inst.Dir, err)
	}

	src, err := sourceFor(spec)
	if err != nil {
		return nil, false, fmt.Errorf("acquire %s %s on %s/%s: %w", spec.Tool, spec.Version, runtime.GOOS, runtime.GOARCH, err)
	}
	fresh, perr := prepare(ctx, layout.Path, inst.Dir, spec, src)
	if perr != nil {
		return nil, false, perr
	} else if !fresh {
		succeeded = true
		return inst, false, nil
	}
	succeeded = true
	return inst, true, nil
}

// releaseExtractRoot names the directory a staged archive is extracted
// into. The official Windows Node.js zip keeps node.exe, npm.cmd and
// node_modules/ at its root; publish them inside bin/ so the shared release
// layout (toolenv.BinDir) and every consumer see one stable executable
// directory on every platform. Every other official archive extracts to
// the staged release root (wrapper directories are stripped there).
func releaseExtractRoot(staged string, spec toolenv.Spec, goos string) string {
	if goos == "windows" && spec.Tool == toolenv.Node {
		return toolenv.BinDir(staged)
	}
	return staged
}

// prepare downloads, verifies, extracts, probes and publishes one release.
// It runs under the per-release exclusive lock: only one preparation for
// exactly this tool/version/os/arch is ever in flight.
func prepare(ctx context.Context, root, releaseDir string, spec toolenv.Spec, src distSource) (bool, error) {
	parent := filepath.Dir(releaseDir)
	if err := cleanStaging(parent, spec); err != nil {
		return false, err
	}
	staged, err := os.MkdirTemp(parent, stagingPrefix+spec.Version+"-")
	if err != nil {
		return false, fmt.Errorf("acquire %s %s: create staging directory: %w", spec.Tool, spec.Version, err)
	}
	// The staged tree is always ours to remove: on failure (including an
	// interruption after modes were tightened read-only, which
	// forceRemoveAll handles), after a successful publish (the staged path
	// no longer exists), and in the ErrAlreadyPublished branch where a
	// concurrent publisher won the rename race and our copy is discarded.
	defer func() {
		_ = forceRemoveAll(staged)
	}()

	contextErr := func(step string, err error) error {
		return fmt.Errorf("acquire %s %s on %s/%s: %s: %w; existing releases are preserved, check the source/platform condition and retry", spec.Tool, spec.Version, runtime.GOOS, runtime.GOARCH, step, err)
	}
	artifactName := src.artifactName(spec.Version, runtime.GOOS, runtime.GOARCH)
	if artifactName == "" {
		return false, fmt.Errorf("acquire %s %s on %s/%s: no official %s distribution is published for this platform; use a supported linux/darwin amd64/arm64 host or install a compatible host toolchain", spec.Tool, spec.Version, runtime.GOOS, runtime.GOARCH, spec.Tool)
	}
	wantSum, err := src.checksum(ctx, artifactName)
	if err != nil {
		return false, contextErr("resolve official checksum", err)
	}
	fetch := src.fetch
	if fetch == nil {
		fetch = src.fetchHTTP
	}
	if err := fetch(ctx, src.artifactURL(artifactName), filepath.Join(staged, "distribution.archive"), maxArtifactBytes); err != nil {
		return false, contextErr("download official distribution", err)
	}
	if err := verifySum(filepath.Join(staged, "distribution.archive"), wantSum, src.checksumSource); err != nil {
		return false, contextErr("verify official checksum", err)
	}
	flat := false
	if src.flatArchive != nil {
		flat = src.flatArchive(runtime.GOOS)
	}
	extractRoot := releaseExtractRoot(staged, spec, runtime.GOOS)
	if extractRoot != staged {
		if err := os.MkdirAll(extractRoot, 0o755); err != nil {
			return false, fmt.Errorf("acquire %s %s: create release bin directory: %w", spec.Tool, spec.Version, err)
		}
	}
	if err := extractArchive(filepath.Join(staged, "distribution.archive"), extractRoot, flat); err != nil {
		return false, contextErr("extract official distribution", err)
	}
	if err := os.Remove(filepath.Join(staged, "distribution.archive")); err != nil {
		return false, fmt.Errorf("acquire %s %s: remove downloaded archive: %w", spec.Tool, spec.Version, err)
	}
	if src.postExtract != nil {
		if err := src.postExtract(staged, spec); err != nil {
			return false, contextErr("prepare staged release layout", err)
		}
	}
	if err := probeFn(ctx, staged, spec, runtime.GOOS, runtime.GOARCH); err != nil {
		return false, contextErr("verify staged toolchain functionally", err)
	}
	if err := toolenv.WriteManifest(staged, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		return false, fmt.Errorf("acquire %s %s: %w", spec.Tool, spec.Version, err)
	}
	if err := toolenv.Validate(staged, spec, runtime.GOOS, runtime.GOARCH); err != nil {
		return false, fmt.Errorf("acquire %s %s: staged release failed validation: %w", spec.Tool, spec.Version, err)
	}
	// Tighten modes last so the manifest write above still works; after
	// this the whole staged tree is read-only, and it stays that way in
	// its published location.
	if err := tightenModes(staged); err != nil {
		return false, fmt.Errorf("acquire %s %s: tighten release modes: %w", spec.Tool, spec.Version, err)
	}
	if err := toolenv.PublishStaged(staged, releaseDir); err != nil {
		if errors.Is(err, toolenv.ErrAlreadyPublished) {
			// A publisher holding an older-generation lock finished while
			// we prepared; its release is verified by the manifest below.
			// The staged copy is discarded.
			if verr := toolenv.Validate(releaseDir, spec, runtime.GOOS, runtime.GOARCH); verr != nil {
				return false, fmt.Errorf("acquire %s %s: release published concurrently but invalid: %w", spec.Tool, spec.Version, verr)
			}
			if err := touchRelease(releaseDir); err != nil {
				return false, err
			}
			return false, nil // staged is discarded by the deferred forceRemoveAll
		}
		return false, fmt.Errorf("acquire %s %s: %w", spec.Tool, spec.Version, err)
	}
	if err := touchRelease(releaseDir); err != nil {
		return false, err
	}
	return true, nil
}

// cleanStaging removes leftover staging directories of exactly this
// version left by an interrupted earlier preparation. The staging name is
// ".staging-<version>-<random>": the suffix must be precisely the MkdirTemp
// random digits, so a version that merely shares a textual prefix —
// acquiring 1.27.4 never deletes 1.27.4-rc1's staging ("-rc1" is not
// digits) — is left untouched. The reclaim wave clears every .staging-*
// leftover under the tool cache's exclusive lease, which is why anything
// outside this exact shape is not deleted here. Removal uses
// forceRemoveAll: an interruption after mode tightening leaves a fully
// read-only tree that a plain RemoveAll cannot unlink. Safe because we
// hold the per-release lock: no other stager for this version exists.
func cleanStaging(parent string, spec toolenv.Spec) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("acquire %s %s: list release parent for stale staging: %w", spec.Tool, spec.Version, err)
	}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), stagingPrefix+spec.Version+"-")
		if !ok || !isRandomSuffix(rest) || !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if err := forceRemoveAll(filepath.Join(parent, e.Name())); err != nil {
			return fmt.Errorf("acquire %s %s: remove stale staging %s: %w", spec.Tool, spec.Version, e.Name(), err)
		}
	}
	return nil
}

// isRandomSuffix reports whether s is exactly an os.MkdirTemp random
// suffix: non-empty decimal digits only. This is the unambiguous version
// boundary of a staging name.
func isRandomSuffix(s string) bool {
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
