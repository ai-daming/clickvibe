// Safe extraction and read-only hardening for official staged tool
// distributions (Issue #1019), extended for the Windows/macOS ZIP artifacts
// used by the standalone initialization entry (#1023).
package provision

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// extractArchive unpacks an official tar.gz or zip distribution whose
// every entry is verified safe: relative paths inside dst, no path escape,
// no absolute target, and symlinks only as relative links that resolve
// inside dst. Zip archives may not contain symlinks. Files land with their
// archive mode (executable bits preserved, non-executable 0644),
// directories 0o755; tightenModes finishes the hardening after verification.
//
// Contract: unless the pinned source declares the archive flat, the
// official distributions wrap everything in one top-level directory (go/,
// node-v<version>/, gh_<version>_.../). The wrapper is determined from the
// first entry and every subsequent entry must carry exactly that prefix —
// a root-level entry, a differently wrapped entry, or a textual-prefix
// sibling ("good/x" under wrapper "go/") is refused, and a failed
// extraction never publishes (prepare discards the whole staged tree).
// Flat archives (MinGit and the Windows gh zip) keep their entries rooted
// at dst but go through the same containment checks. Every file operation
// runs through os.Root anchored at dst, so a missed check can never land
// content outside the staged tree.
func extractArchive(archivePath, dst string, flat bool) error {
	isZip, err := isZipArchive(archivePath)
	if err != nil {
		return err
	}
	if isZip {
		return extractZipArchive(archivePath, dst, flat)
	}
	return extractTarArchive(archivePath, dst, flat)
}

// isZipArchive reports whether path starts with a zip local/central header.
// The archive format is chosen from the bytes, not a caller-supplied name.
func isZipArchive(archivePath string) (bool, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return false, fmt.Errorf("open downloaded archive: %w", err)
	}
	defer f.Close()
	var magic [4]byte
	n, err := io.ReadFull(f, magic[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read downloaded archive header: %w", err)
	}
	if n < 2 {
		return false, nil
	}
	return magic[0] == 'P' && magic[1] == 'K' &&
		(n >= 4 && (magic[2] == 3 && magic[3] == 4 || magic[2] == 5 && magic[3] == 6 || magic[2] == 7 && magic[3] == 8)), nil
}

func extractTarArchive(archivePath, dst string, flat bool) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open downloaded archive: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(io.LimitReader(f, maxArtifactBytes))
	if err != nil {
		return fmt.Errorf("decompress downloaded archive: %w (the official distributions are gzipped tar archives)", err)
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return fmt.Errorf("anchor extraction root at %s: %w", dst, err)
	}
	defer root.Close()
	tr := tar.NewReader(gz)
	prefix := ""
	files := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive entry: %w", err)
		}
		name := filepath.ToSlash(filepath.Clean(hdr.Name))
		// filepath.Clean strips a trailing slash, but the wrapper directory
		// entry itself arrives as "go/" in real archives and must still be
		// recognised as carrying (and being) the prefix.
		if hdr.Typeflag == tar.TypeDir && strings.HasSuffix(hdr.Name, "/") {
			name += "/"
		}
		if !flat {
			if prefix == "" {
				slash := strings.Index(name, "/")
				if slash <= 0 || name[:slash] == ".." {
					return fmt.Errorf("archive entry %q has no distribution directory prefix, refusing", hdr.Name)
				}
				prefix = name[:slash+1]
			} else if !strings.HasPrefix(name, prefix) {
				// Root-level entries, entries of another wrapper directory and
				// textual-prefix siblings all land here: none of them belongs to
				// the single top-level distribution directory, and stripping a
				// prefix that is not there would scatter content at the staged
				// root where the launcher probe would not find it either.
				return fmt.Errorf("archive entry %q is outside the distribution directory %q, refusing", hdr.Name, strings.TrimSuffix(prefix, "/"))
			}
			name = strings.TrimPrefix(name, prefix)
		}
		if name == "" {
			continue // the wrapper directory itself
		}
		hdr.Name = name
		if err := extractEntry(root, tr, hdr); err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeDir {
			files++
		}
	}
	if files == 0 {
		return errors.New("downloaded archive is empty, refusing to publish")
	}
	return nil
}

// extractZipArchive extracts an official zip with the same containment
// contract as the tarball path. Zip symlinks are refused (none of the
// official Node.js, MinGit or gh Windows/macOS zips use them), every entry
// path is checked for traversal/absolute/volume syntax, and the total
// extracted bytes are bounded by maxArtifactBytes.
func extractZipArchive(archivePath, dst string, flat bool) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open downloaded zip archive: %w", err)
	}
	defer zr.Close()
	root, err := os.OpenRoot(dst)
	if err != nil {
		return fmt.Errorf("anchor extraction root at %s: %w", dst, err)
	}
	defer root.Close()
	prefix := ""
	files := 0
	var total int64
	for _, zf := range zr.File {
		raw := zf.Name
		if strings.Contains(raw, "\\") {
			return fmt.Errorf("archive entry %q uses a backslash path, refusing", raw)
		}
		clean := path.Clean(raw)
		if path.IsAbs(raw) || strings.HasPrefix(clean, "../") || clean == ".." || clean == "." ||
			(len(clean) >= 2 && clean[1] == ':') {
			return fmt.Errorf("archive entry %q escapes the distribution directory, refusing", raw)
		}
		mode := zf.FileInfo().Mode()
		isDir := strings.HasSuffix(raw, "/") || mode.IsDir()
		nameWithSlash := clean
		if isDir {
			nameWithSlash += "/"
		}
		if !flat {
			if prefix == "" {
				slash := strings.Index(nameWithSlash, "/")
				if slash <= 0 || nameWithSlash[:slash] == ".." {
					return fmt.Errorf("archive entry %q has no distribution directory prefix, refusing", raw)
				}
				prefix = nameWithSlash[:slash+1]
			} else if !strings.HasPrefix(nameWithSlash, prefix) {
				return fmt.Errorf("archive entry %q is outside the distribution directory %q, refusing", raw, strings.TrimSuffix(prefix, "/"))
			}
			clean = strings.TrimPrefix(nameWithSlash, prefix)
			clean = strings.TrimSuffix(clean, "/")
		}
		if clean == "" || clean == "." {
			continue // the wrapper directory itself
		}
		target := filepath.FromSlash(clean)
		if isDir {
			if err := root.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("extract directory %q: %w", raw, err)
			}
			continue
		}
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("archive entry %q is a symlink, refusing", raw)
		}
		if !mode.IsRegular() && mode != 0 {
			return fmt.Errorf("archive entry %q has unsupported mode %s, refusing", raw, mode)
		}
		if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("prepare parent of %q: %w", raw, err)
		}
		perm := mode.Perm()
		if perm&0o111 != 0 {
			perm = 0o755
		} else {
			perm = 0o644
		}
		if zf.UncompressedSize64 > uint64(maxArtifactBytes-total) {
			return fmt.Errorf("archive entry %q is larger than the remaining %d byte bound, refusing", raw, maxArtifactBytes-total)
		}
		rc, err := zf.Open()
		if err != nil {
			return fmt.Errorf("open archive entry %q: %w", raw, err)
		}
		out, err := root.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
		if err != nil {
			rc.Close()
			return fmt.Errorf("extract file %q: %w", raw, err)
		}
		remaining := maxArtifactBytes - total
		n, copyErr := io.Copy(out, io.LimitReader(rc, remaining+1))
		closeErr := out.Close()
		rc.Close()
		if copyErr != nil {
			return fmt.Errorf("extract file %q: %w", raw, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("finish %q: %w", raw, closeErr)
		}
		if n > remaining {
			return fmt.Errorf("archive entry %q exceeds the total %d byte extraction bound, refusing", raw, maxArtifactBytes)
		}
		total += n
		files++
	}
	if files == 0 {
		return errors.New("downloaded archive is empty, refusing to publish")
	}
	return nil
}

// extractEntry writes one archive entry safely through root. Symlinks are
// re-checked by resolution, so a link whose target leaves dst fails the
// extraction; legal internal links are preserved as links.
func extractEntry(root *os.Root, r io.Reader, hdr *tar.Header) error {
	name := hdr.Name
	clean := filepath.Clean(name)
	if filepath.IsAbs(name) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || clean == ".." {
		return fmt.Errorf("archive entry %q escapes the distribution directory, refusing", name)
	}
	target := clean
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := root.MkdirAll(target, 0o755); err != nil {
			return fmt.Errorf("extract directory %q: %w", name, err)
		}
	case tar.TypeReg:
		if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("prepare parent of %q: %w", name, err)
		}
		mode := os.FileMode(hdr.Mode) & 0o777
		if mode&0o0111 == 0 {
			mode = 0o644
		} else {
			mode = 0o755
		}
		out, err := root.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			return fmt.Errorf("extract file %q: %w", name, err)
		}
		if _, err := io.Copy(out, io.LimitReader(r, maxArtifactBytes)); err != nil {
			out.Close()
			return fmt.Errorf("extract file %q: %w", name, err)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("extract file %q: %w", name, err)
		}
	case tar.TypeSymlink:
		// The python-build-standalone install_only tarball carries no
		// directory entries at all and lists the bin/ symlinks (idle3,
		// 2to3, pydoc3, ...) ahead of their regular-file targets, so the
		// link parent may not exist yet. Create it like the file case.
		if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("prepare parent of symlink %q: %w", name, err)
		}
		link := hdr.Linkname
		if filepath.IsAbs(link) {
			return fmt.Errorf("archive entry %q is an absolute symlink to %q, refusing", name, link)
		}
		resolved := filepath.Join(filepath.Dir(filepath.Join(root.Name(), target)), link)
		inside := root.Name()
		if resolved != inside && !strings.HasPrefix(resolved, inside+string(filepath.Separator)) {
			return fmt.Errorf("archive entry %q is a symlink leaving the distribution directory (%q), refusing", name, link)
		}
		if err := root.Symlink(link, target); err != nil {
			return fmt.Errorf("extract symlink %q: %w", name, err)
		}
	case tar.TypeLink:
		// Hard links inside official archives point at a sibling file;
		// materialise them as a copy so the published tree stays plain.
		src := filepath.Clean(hdr.Linkname)
		if filepath.IsAbs(src) || strings.HasPrefix(src, ".."+string(filepath.Separator)) || src == ".." {
			return fmt.Errorf("archive entry %q hard-links outside the distribution directory (%q), refusing", name, hdr.Linkname)
		}
		data, err := root.ReadFile(src)
		if err != nil {
			return fmt.Errorf("extract hard link %q: %w", name, err)
		}
		if err := root.WriteFile(target, data, 0o755); err != nil {
			return fmt.Errorf("extract hard link %q: %w", name, err)
		}
	default:
		return fmt.Errorf("archive entry %q has unsupported type %q, refusing", name, string(rune(hdr.Typeflag)))
	}
	return nil
}

// tightenModes makes a fully verified release tree read-only: files 0444
// (0555 when executable), directories 0555. Published toolchains are
// never writable by tasks.
func tightenModes(root string) error {
	// The release directory itself stays 0755: reclaim removes whole
	// releases by unlinking their entries, which needs write permission
	// on this directory; the read-only hardening covers every entry
	// inside it.
	if err := os.Chmod(root, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if d.IsDir() {
			return os.Chmod(path, 0o555)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil // symlinks carry no own mode
		}
		if fi.Mode()&0o0111 != 0 {
			return os.Chmod(path, 0o555)
		}
		return os.Chmod(path, 0o444)
	})
}
