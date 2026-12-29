// Package toolenv defines the shared provisioning contract and directory
// layout for managed Go and Node.js toolchains under the runner's managed
// tool cache (see apps/internal/gocache/toolcache.go). This wave delivers
// only the contract: tool/version naming, the release directory layout,
// the published-release manifest and an atomic publish step. Download,
// functional probing, version resolution, task execution entry, lease
// integration and recycle/reclaim are implemented by later waves on top
// of exactly these primitives.
//
// The supply parameters deliberately carry only the tool and the version.
// The operating system and architecture always come from the runtime host
// (runtime.GOOS / runtime.GOARCH), so repository content can never steer
// a provisioning request toward an arbitrary download target.
package toolenv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Tool names one managed toolchain family. Only explicitly supported
// families are accepted; anything else is rejected before any directory
// or download decision is made. JDK, Python and project-specified package
// managers are adapted in separate issues.
type Tool string

// Supported tool families. Go and Node are the runner toolchains; Git and
// GH are the standalone initialization entry's managed clients, published
// through the same verified-release contract.
const (
	Go   Tool = "go"
	Node Tool = "node"
	Git  Tool = "git"
	GH   Tool = "gh"
)

// Valid reports whether t is a supported tool family.
func (t Tool) Valid() bool {
	return t == Go || t == Node || t == Git || t == GH
}

// Spec names one toolchain a later wave may provision and a task may
// request. It intentionally carries no URL, mirror or archive path: the
// trusted source, checksum and artifact selection are decided by the
// provisioning implementation, never by callers.
type Spec struct {
	Tool    Tool
	Version string
}

// Valid reports whether the spec names a supported tool and a safe
// version string. A version must be non-empty, free of path separators,
// "..", whitespace, control characters and URL schemes, so it can only
// ever denote a single path-safe directory name.
func (s Spec) Valid() bool {
	if !s.Tool.Valid() || s.Version == "" || len(s.Version) > 100 {
		return false
	}
	if s.Version != filepath.Clean(s.Version) || strings.ContainsRune(s.Version, '\\') {
		return false
	}
	if strings.HasPrefix(s.Version, "-") || s.Version == "." {
		return false
	}
	if strings.ContainsAny(s.Version, "/ \t\r\n") || strings.Contains(s.Version, "..") {
		return false
	}
	if strings.ContainsAny(s.Version, "://?#@") || strings.Contains(s.Version, ":") {
		return false
	}
	for _, r := range s.Version {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// ManifestName is the manifest file inside every published release
// directory. It records exactly what was published so a later wave can
// verify a directory against the request before putting it on a PATH.
const ManifestName = "clickvibe-tool.json"

// Manifest is the published-release marker. It records only what the
// later use and recycle waves are specified to read. It is an identity
// record, not a trust root: it never replaces verifying the downloaded
// distribution's trusted source and checksum or signature, which the
// provisioning implementation must complete before publishing.
type Manifest struct {
	Tool    Tool   `json:"tool"`
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
}

// Dir returns the release directory for the spec on the given
// system/architecture under the managed tool cache root:
//
//	<root>/toolchain/<tool>/<os>-<arch>/<version>
//
// The toolchain/ top-level directory is deliberately not part of
// gocache's trimmable top dirs, so the existing trim never touches
// published toolchains; recycle is a later wave's explicit decision.
// Dir does not create anything.
func Dir(root string, s Spec, goos, goarch string) string {
	return filepath.Join(root, "toolchain", string(s.Tool), goos+"-"+goarch, s.Version)
}

// BinDir returns the executable directory inside a release directory.
// Both Go and Node.js distributions keep their launchers under bin/.
func BinDir(releaseDir string) string {
	return filepath.Join(releaseDir, "bin")
}

// HostDir returns the release directory for the spec on the running host.
func HostDir(root string, s Spec) string {
	return Dir(root, s, runtime.GOOS, runtime.GOARCH)
}

// WriteManifest atomically writes the manifest into the release directory
// (temporary file plus rename inside the same directory), so a reader
// never observes a partial manifest.
func WriteManifest(releaseDir string, m Manifest) error {
	// Layout: <root>/toolchain/<tool>/<os>-<arch>/<version>.
	if m.Tool != Tool(filepath.Base(filepath.Dir(filepath.Dir(releaseDir)))) {
		return fmt.Errorf("manifest tool %q does not match release directory %s", m.Tool, releaseDir)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode tool manifest: %w", err)
	}
	data = append(data, '\n')
	tmp := filepath.Join(releaseDir, "."+ManifestName+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write tool manifest: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(releaseDir, ManifestName)); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("publish tool manifest: %w", err)
	}
	return nil
}

// ReadManifest reads and parses the manifest of a release directory. A
// missing or malformed manifest is an error: an unrecorded directory is
// not a published release.
func ReadManifest(releaseDir string) (Manifest, error) {
	data, err := os.ReadFile(filepath.Join(releaseDir, ManifestName))
	if err != nil {
		return Manifest{}, fmt.Errorf("read tool manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse tool manifest: %w", err)
	}
	return m, nil
}

// ErrMismatch reports a release directory that exists but does not match
// the requested spec — it must never be used as if it did.
var ErrMismatch = errors.New("published toolchain does not match the request")

// Validate checks a release directory against the request: a manifest
// must exist and record exactly the requested tool, version, os and arch.
func Validate(releaseDir string, s Spec, goos, goarch string) error {
	m, err := ReadManifest(releaseDir)
	if err != nil {
		return err
	}
	if m.Tool != s.Tool || m.Version != s.Version || m.OS != goos || m.Arch != goarch {
		return fmt.Errorf("%w: manifest %s/%s/%s-%s, requested %s/%s/%s-%s",
			ErrMismatch, m.Tool, m.Version, m.OS, m.Arch, s.Tool, s.Version, goos, goarch)
	}
	return nil
}

// ErrAlreadyPublished reports that the destination release directory
// already exists. Under the tool cache's exclusive lease this means
// another publisher completed the same release first: the staged copy is
// discarded and the existing directory is reused.
var ErrAlreadyPublished = errors.New("toolchain release already published")

// PublishStaged atomically moves a fully prepared staged directory into
// its final release location. The caller must hold the managed tool
// cache's shared lease (gocache Layout SharedLease, proving the cache is
// owned and live) and a per-release exclusive lock for exactly this
// tool/version/os/arch — the lock file is provisioned and held by the
// supply wave, so preparing one new version never blocks on or blocks
// other versions the way a global exclusive lease would. Under that
// per-release lock the existence check plus rename is race-free among
// publishers of the same release. If the destination already exists,
// ErrAlreadyPublished is returned and the staged directory is left
// untouched for the caller to remove; on success the staged path no
// longer exists. No content is inspected here — verification of the
// staged content is the provisioning wave's responsibility.
func PublishStaged(staged, releaseDir string) error {
	if staged == releaseDir {
		return errors.New("staged and release directories are the same path")
	}
	if _, err := os.Lstat(releaseDir); err == nil {
		return ErrAlreadyPublished
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect release directory: %w", err)
	}
	parent := filepath.Dir(releaseDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("prepare release parent: %w", err)
	}
	if err := os.Rename(staged, releaseDir); err != nil {
		// A concurrent publish that completed between the Lstat and the
		// rename surfaces as a directory-exists error; report it as the
		// benign already-published outcome.
		if isDirExistsErr(err) {
			return ErrAlreadyPublished
		}
		return fmt.Errorf("publish toolchain release: %w", err)
	}
	return nil
}

func isDirExistsErr(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "exists") ||
		strings.Contains(strings.ToLower(err.Error()), "file in use")
}
