package gocache

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

const projectHomeDirectory = "home-cache"

var (
	errHomeNoCache   = errors.New("managed cache path missing")
	errHomePersonal  = errors.New("cache or snapshot covers personal home")
	errHomeOverlap   = errors.New("cache overlaps snapshot")
	errHomeWorkspace = errors.New("cache overlaps protected workspace")
	errHomeNoProject = errors.New("missing project identity")
	errHomeUnsafe    = errors.New("unsafe or changed filesystem entry")
)

// ProjectHome holds a private snapshot and the managed cache lease. Only
// trusted check callers should publish from their own successful snapshot.
type ProjectHome struct {
	lease    *Lease
	project  *os.Root
	baseline *os.Root
	home     *os.Root
}

// PrepareProjectHome seeds a new private home from this project's baseline.
// The destination is published only after the complete CoW clone succeeds.
func PrepareProjectHome(cachePath, project, home string, protected ...string) (*ProjectHome, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil, homeCacheError("clone", syscall.ENOTSUP)
	}
	h, err := openProjectHome(cachePath, project, home, protected)
	if err != nil {
		return nil, err
	}
	reader, err := leaseOn(h.project, leaseShared)
	if err != nil {
		h.Close()
		return nil, homeCacheError("snapshot lease", err)
	}
	h.home, err = cloneProjectHome(h.baseline, home)
	_ = reader.Close()
	if err != nil {
		h.Close()
		return nil, homeCacheError("clone", err)
	}
	h.touch()
	return h, nil
}

func openProjectHome(cachePath, project, home string, protected []string) (*ProjectHome, error) {
	layout := ToolsLayout(cachePath)
	if err := validateHomeLocations(cachePath, layout.Path, home, protected); err != nil {
		return nil, homeCacheError("initialize", err)
	}
	if project == "" {
		return nil, homeCacheError("initialize", errHomeNoProject)
	}
	if err := layout.Ensure(); err != nil {
		return nil, homeCacheError("initialize", err)
	}
	lease, err := layout.SharedLease()
	if err != nil {
		return nil, homeCacheError("lease", err)
	}
	h := &ProjectHome{lease: lease}
	if err := h.openBaseline(layout, project); err != nil {
		h.Close()
		return nil, homeCacheError("initialize", err)
	}
	return h, nil
}

func (h *ProjectHome) touch() {
	now := time.Now()
	_ = h.project.Chtimes(".", now, now)
}

func validateHomeLocations(cachePath, cache, home string, protected []string) error {
	if cachePath == "" {
		return errHomeNoCache
	}
	for _, path := range []string{cache, home} {
		if err := validateManagedPath(path); err != nil {
			return err
		}
	}
	cache, err := resolveAlias(filepath.Clean(cache))
	if err != nil {
		return err
	}
	home, err = resolveAlias(filepath.Clean(home))
	if err != nil {
		return err
	}
	if personal, err := os.UserHomeDir(); err == nil && filepath.IsAbs(personal) {
		if real, err := filepath.EvalSymlinks(personal); err == nil {
			personal = real
		}
		if homeContains(cache, personal) || homeContains(home, personal) {
			return errHomePersonal
		}
	}
	if homeContains(cache, home) || homeContains(home, cache) {
		return errHomeOverlap
	}
	for _, path := range protected {
		if path == "" {
			continue
		}
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		if homeContains(cache, real) || homeContains(real, cache) {
			return errHomeWorkspace
		}
	}
	return nil
}

func homeContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && filepath.IsLocal(rel)
}

func (h *ProjectHome) openBaseline(layout Layout, project string) error {
	root, err := os.OpenRoot(layout.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	projectPath := filepath.Join(projectHomeDirectory, fmt.Sprintf("%x", sha256.Sum256([]byte(project))))
	if err := validateManagedPath(filepath.Join(layout.Path, projectPath, "baseline")); err != nil {
		return err
	}
	if err := root.MkdirAll(projectPath, 0o700); err != nil {
		return err
	}
	h.project, err = root.OpenRoot(projectPath)
	if err != nil {
		return err
	}
	if err := h.project.Mkdir("baseline", 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	h.baseline, err = openHomeChild(h.project, "baseline")
	return err
}

func cloneProjectHome(baseline *os.Root, home string) (*os.Root, error) {
	parent, leaf := filepath.Split(filepath.Clean(home))
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	if err := validateManagedPath(parent); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if _, err := root.Lstat(leaf); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = fs.ErrExist
		}
		return nil, err
	}
	stagePath, err := os.MkdirTemp(parent, ".cv-home-")
	if err != nil {
		return nil, err
	}
	staged := filepath.Base(stagePath)
	defer root.RemoveAll(staged)
	snapshot, err := root.OpenRoot(staged)
	if err != nil {
		return nil, err
	}
	if err := snapshotHome(baseline, snapshot); err != nil {
		_ = snapshot.Close()
		return nil, err
	}
	if err := installNoReplace(root, staged, leaf); err != nil {
		_ = snapshot.Close()
		return nil, err
	}
	// The open descriptor still addresses the published directory. Keep it
	// so that no fallible open is required after the atomic publication.
	return snapshot, nil
}

// Promote adds reusable artifacts from the trusted check's snapshot while
// excluding other readers and writers of this project baseline.
func (h *ProjectHome) Promote() error {
	writer, err := leaseOn(h.project, leaseExclusive)
	if err != nil {
		return homeCacheError("promotion lease", err)
	}
	defer writer.Close()
	if err := promoteHome(h.home, h.baseline); err != nil {
		return homeCacheError("promotion", err)
	}
	return nil
}

// Close releases the snapshot descriptors and lease. The caller owns the
// private home's lifetime.
func (h *ProjectHome) Close() {
	if h.home != nil {
		_ = h.home.Close()
		h.home = nil
	}
	if h.baseline != nil {
		_ = h.baseline.Close()
		h.baseline = nil
	}
	if h.project != nil {
		_ = h.project.Close()
		h.project = nil
	}
	if h.lease != nil {
		_ = h.lease.Close()
		h.lease = nil
	}
}

func homeCacheError(stage string, err error) error {
	var errno syscall.Errno
	switch {
	case errors.As(err, &errno):
		return fmt.Errorf("project HOME %s: %w", stage, errno)
	case errors.Is(err, errLeaseBusy):
		return fmt.Errorf("project HOME %s: %w", stage, errLeaseBusy)
	case err == errHomeNoCache, err == errHomePersonal, err == errHomeOverlap, err == errHomeWorkspace, err == errHomeNoProject, err == errHomeUnsafe:
		return fmt.Errorf("project HOME %s: %w", stage, err)
	default:
		return fmt.Errorf("project HOME %s: unverified filesystem layout", stage)
	}
}
