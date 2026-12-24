package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// RestoreOptions controls one restore.
type RestoreOptions struct {
	// Overwrite allows restoring into an existing non-empty directory.
	// Every conflicting file is still rewritten from verified objects.
	Overwrite bool
}

// Restore materialises a manifest into an isolated target directory. All
// objects are digest-verified before and while writing; a single bad
// object aborts the restore before any target file is replaced. The
// target must not overlap the recorded source paths, and the sources are
// never touched. After a successful restore the rebuilt indexes are
// produced by normal Server startup, and Git repositories are usable as
// plain clones with all local refs intact.
func Restore(dest, manifestRef, target string, opts RestoreOptions) (*Manifest, error) {
	m, err := resolveManifest(dest, manifestRef)
	if err != nil {
		return nil, err
	}
	if err := checkIsolation(m, dest, target); err != nil {
		return nil, err
	}
	// Pre-flight: every entry path must be legal on this platform and
	// every existing directory component below the target must be a
	// real directory, all before the target is touched at all.
	for _, e := range m.Entries {
		p, err := localizeEntryPath(e.Path)
		if err != nil {
			return nil, err
		}
		if err := checkTargetComponents(target, p); err != nil {
			return nil, err
		}
	}
	// Pre-flight: every object must exist and verify before the target
	// is touched at all.
	for _, e := range m.Entries {
		p := objectPath(dest, e.Digest)
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("object %s for %s: %w", e.Digest, e.Path, err)
		}
		if !info.Mode().IsRegular() || info.Size() != e.Size {
			return nil, fmt.Errorf("object %s for %s: size %d does not match manifest %d", e.Digest, e.Path, info.Size(), e.Size)
		}
		if err := verifyFile(p, e.Digest); err != nil {
			return nil, fmt.Errorf("object %s for %s: %w", e.Digest, e.Path, err)
		}
	}
	if err := prepareTarget(target, opts.Overwrite); err != nil {
		return nil, err
	}
	for _, e := range m.Entries {
		if err := writeFileVerified(dest, target, e); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// resolveManifest accepts a manifest id, a file name in the destination,
// or an explicit path. "latest" selects the newest manifest.
func resolveManifest(dest, ref string) (*Manifest, error) {
	if ref == "" || ref == "latest" {
		m, problems, err := LatestManifest(dest)
		if err != nil {
			return nil, err
		}
		if len(problems) > 0 {
			return nil, fmt.Errorf("destination has unreadable manifests: %v", problems)
		}
		if m == nil {
			return nil, fmt.Errorf("destination %s has no manifests", dest)
		}
		return m, nil
	}
	if filepath.IsAbs(ref) {
		return LoadManifest(ref)
	}
	if strings.HasSuffix(ref, ".json") {
		return LoadManifest(filepath.Join(dest, manifestsDir, ref))
	}
	ms, problems, err := ListManifests(dest)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("destination has unreadable manifests: %v", problems)
	}
	for _, m := range ms {
		if strings.HasPrefix(m.ID, ref) || strings.Contains(filepath.Base(manifestName(m)), ref) {
			return m, nil
		}
	}
	return nil, fmt.Errorf("no manifest matches %q in %s", ref, dest)
}

func manifestName(m *Manifest) string { return "manifest-" + m.ID + ".json" }

// checkIsolation refuses a target that overlaps the backup destination
// or any recorded source path: restore must never rewrite what it
// reads, nor land inside the destination it restores from. The pairwise
// verdict is the shared pathsOverlap hook: a plain prefix check plus
// canonical ancestor resolution on Unix, and filesystem-identity
// resolution on Windows so case aliases, 8.3 short names and joins
// cannot smuggle a target into a live source — any unresolvable path
// fails closed.
func checkIsolation(m *Manifest, dest, target string) error {
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	abs = filepath.Clean(abs)
	live := append([]string{dest, m.Source.DataDir}, projectPaths(m)...)
	for _, src := range live {
		s := filepath.Clean(mustAbs(src))
		if pathsOverlap(abs, s) {
			return fmt.Errorf("%w: target %s overlaps %s", ErrOverlap, target, src)
		}
	}
	return nil
}

// drivePrefix matches a leading absolute Windows drive form such as
// C:/ or D:\ — but not the relative C:foo — which is never a legal
// relative entry path on any platform.
var drivePrefix = regexp.MustCompile(`^[A-Za-z]:[/\\]`)

// localizeEntryPath converts a manifest slash path to a local path and
// refuses paths that are empty, denote the root itself, or carry a
// leading Windows drive form; a colon or backslash inside a Unix file
// name stays legal.
func localizeEntryPath(slash string) (string, error) {
	p, err := filepath.Localize(slash)
	if err != nil {
		return "", fmt.Errorf("entry path %q: %w", slash, err)
	}
	if filepath.Clean(p) == "." {
		return "", fmt.Errorf("entry path %q denotes the restore root", slash)
	}
	if drivePrefix.MatchString(p) {
		return "", fmt.Errorf("entry path %q uses a Windows drive form", slash)
	}
	return p, nil
}

// checkTargetComponents rejects links and non-directories in existing
// parents below the offline target. Missing directories are created later,
// and renameReplace handles the file itself.
func checkTargetComponents(target, local string) error {
	cur := target
	for {
		seg, rest, ok := strings.Cut(local, string(filepath.Separator))
		if !ok {
			return nil
		}
		local = rest
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("restore target path %s: %w", cur, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("restore target path %s is not a directory", cur)
		}
	}
}

func projectPaths(m *Manifest) []string {
	var out []string
	for _, p := range m.Source.Projects {
		out = append(out, p.Path)
	}
	return out
}

// prepareTarget refuses an existing non-empty target unless Overwrite.
func prepareTarget(target string, overwrite bool) error {
	info, err := os.Stat(target)
	switch {
	case err == nil:
		if !info.IsDir() {
			return fmt.Errorf("restore target %s is not a directory", target)
		}
		empty, err := dirEmpty(target)
		if err != nil {
			return err
		}
		if !empty && !overwrite {
			return fmt.Errorf("restore target %s exists and is not empty; choose an isolated empty directory or pass Overwrite", target)
		}
	case os.IsNotExist(err):
		if err := os.MkdirAll(target, 0o755); err != nil {
			return err
		}
	default:
		return err
	}
	return nil
}

// writeFileVerified writes one entry from its object into the target,
// re-verifying the digest of the bytes that land on disk and restoring
// the recorded file mode. The write goes through a temporary file in the
// final directory and is renamed, so an interrupted restore never leaves
// a half-written file in place of a complete one.
func writeFileVerified(dest, target string, e Entry) error {
	if !validDigest(e.Digest) {
		return fmt.Errorf("entry %s has invalid digest", e.Path)
	}
	obj := objectPath(dest, e.Digest)
	dst := filepath.Join(target, filepath.FromSlash(e.Path))
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".restore-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	src, err := os.Open(obj)
	if err != nil {
		tmp.Close()
		return fmt.Errorf("object %s for %s: %w", e.Digest, e.Path, err)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), src)
	src.Close()
	if err != nil {
		tmp.Close()
		return fmt.Errorf("restore %s: %w", e.Path, err)
	}
	if n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.Digest {
		tmp.Close()
		return fmt.Errorf("restore %s: restored bytes do not match manifest digest", e.Path)
	}
	if err := tmp.Chmod(os.FileMode(e.Mode)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// renameReplace keeps the write atomic everywhere and, on Windows,
	// can replace a read-only stale file without deleting it first.
	return renameReplace(tmpName, dst)
}
