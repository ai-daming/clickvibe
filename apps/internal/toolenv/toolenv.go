// Package toolenv defines the shared provisioning contract and directory
// layout for managed toolchains under the runner's managed tool cache (see
// apps/internal/gocache/toolcache.go). This package delivers only the
// contract: tool/version naming, the release directory layout, the
// published-release manifest, shared version compatibility (Satisfies) and
// an atomic publish step. Download sources, functional probing, version
// resolution, task execution entry, lease integration and recycle/reclaim
// are implemented by later waves on top of exactly these primitives.
//
// Wave split for the managed tool families (issues #1019 and #1030):
//
//   - Supply wave: per-tool official download sources, checksum
//     verification, extraction and functional probing in
//     apps/internal/toolenv/provision, behind the unchanged Acquire entry.
//     Until a family's source and verifier land there, Acquire fails with
//     a specific "not provisioned in this wave" error and never downloads.
//     The supply wave resolves a compatibility-line request to one exact
//     published release and stores it under that exact version; a release
//     may be reused for any request Satisfies accepts.
//   - Entry wave: command-name resolution, host-binary probing and task
//     launch in apps/internal/team (toolentry*.go), using per-step declared
//     facts from apps/internal/checkenv. This package ships no entry logic,
//     so unrelated commands never trigger a download.
//
// Tool families and their entry rules:
//
//   - Go and Node.js keep their #1019 contract unchanged.
//   - JDK and Python are standalone language toolchains provisioned by an
//     exact resolved release version (see Satisfies for how a requested
//     compatibility line such as "JDK 21" or "Python 3" is fulfilled by
//     one published release). A JDK release is a full JDK, not a JRE: its
//     BinDir provides at least java and javac. A Python release provides
//     python3 in BinDir.
//   - npm ships inside the Node.js distribution: there is no npm tool.
//     An npm/npx command entry follows the Node.js selection of that
//     entry's directory, and a subdirectory npm entry wins over a root
//     pnpm declaration. pnpm is a separate tool requested at the exact
//     version the project declares (for example 10.34.10); its BinDir
//     provides pnpm, and its launcher runs under the selected Node.js
//     release on PATH. The supply wave's functional probe owns checking
//     that pairing.
//
// The supply parameters deliberately carry only the tool and the version.
// The operating system and architecture always come from the runtime host
// (runtime.GOOS / runtime.GOARCH), so repository content can never steer
// a provisioning request toward an arbitrary download target.
//
// Release identity and reuse: Spec.Version names one exact published
// release token and is both the release directory name and the manifest
// version (Node.js accepts an optional leading "v" and Acquire
// canonicalizes it). A caller that has a requested compatibility line
// checks it against a published release with Satisfies(requested,
// published); ReadManifest/Validate then verify the chosen directory and
// host without trusting the caller's request string as the stored version.
package toolenv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Tool names one managed toolchain family. Only explicitly supported
// families are accepted; anything else is rejected before any directory
// or download decision is made. npm is deliberately absent: it ships
// inside the Node.js distribution and follows the Node.js entry.
type Tool string

// Supported tool families. Go and Node are the runner toolchains; Git and
// GH are the standalone initialization entry's managed clients, published
// through the same verified-release contract.
const (
	// Go and Node.js are the #1019 families.
	Go   Tool = "go"
	Node Tool = "node"
	Git Tool = "git"
	GH  Tool = "gh"
	// JDK and Python are the #1030 language toolchains. They are
	// requested as compatibility lines ("21", "3") or exact versions and
	// fulfilled by one exact published release (Satisfies). A published
	// JDK is a complete JDK (java and javac), never a JRE-only build.
	JDK    Tool = "jdk"
	Python Tool = "python"
	// Pnpm is the project-specified package manager (#1030). Its version
	// is always the exact version the project declares (for example
	// 10.34.10), and its published launcher runs under the selected
	// Node.js release.
	Pnpm Tool = "pnpm"
)

// Valid reports whether t is a supported tool family.
func (t Tool) Valid() bool {
	switch t {
	case Go, Node, Git, GH, JDK, Python, Pnpm:
		return true
	}
	return false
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
// Every supported distribution keeps its launchers under bin/: Go and
// Node.js as before, and the supply wave must lay out JDK, Python and
// pnpm the same way (JDK bin/java, Python bin/python3, pnpm bin/pnpm),
// so the entry wave has one uniform launcher directory per release.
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

// Satisfies reports whether one exact published release version fulfils a
// requested version. The request may be an exact version or a
// compatibility line: a shorter dotted numeric prefix ("21" for JDK,
// "3" or "3.12" for Python) that any release with the same leading
// components satisfies, whatever its trailing patch components are.
// Satisfies is the shared reuse semantic: a supply wave resolves a line
// request to one exact published version, and any later request that
// Satisfies accepts reuses that release instead of preparing another.
//
// Both arguments are stripped of an optional leading "v" and compared as
// dotted numeric components up to the requested length; build metadata
// from "+" onward in either argument (Temurin's 21.0.5+11) is ignored.
// Every remaining component must be purely numeric: pre-release,
// milestone or unparseable versions (such as 3.13.0rc1) never satisfy or
// are never satisfied by a numeric version. A request longer than the
// published version or a mismatching leading component is also never
// compatible.
func Satisfies(requested, published string) bool {
	req, ok := versionComponents(strings.TrimPrefix(requested, "v"))
	if !ok {
		return false
	}
	have, ok := versionComponents(strings.TrimPrefix(published, "v"))
	if !ok || len(req) > len(have) {
		return false
	}
	for i, r := range req {
		if have[i] != r {
			return false
		}
	}
	return true
}

// versionComponents parses a version into its dot-separated numeric
// components, ignoring a "+build" suffix. Any empty or non-numeric
// component makes the whole version incomparable.
func versionComponents(v string) ([]int, bool) {
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	if v == "" {
		return nil, false
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			return nil, false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return nil, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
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
