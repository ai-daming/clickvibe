//go:build linux

package fsbox

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// mountinfoPath is the kernel mount table of the current mount namespace;
// a variable so tests can inject a synthetic table.
var mountinfoPath = "/proc/self/mountinfo"

// maxMountinfo bounds the mount table read and the derived mask set, so a
// pathological host cannot produce an unbounded argv (fail closed instead).
const (
	maxMountinfoBytes = 1 << 20
	maxMountMasks     = 256
)

// mountPoints returns the mount points of the current mount namespace in
// mountinfo order. Entries the kernel escaped (\040 space, \011 tab,
// \012 newline, \134 backslash) are decoded. A malformed or over-bound
// table is an error, not a silent partial result: the caller must refuse
// the launch rather than isolate against an unknown mount state.
func mountPoints() ([]string, error) {
	f, err := os.Open(mountinfoPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	r := bufio.NewReader(io.LimitReader(f, maxMountinfoBytes+1))
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			mp, ok, perr := parseMountPoint(line)
			if perr != nil {
				return nil, perr
			}
			if ok {
				out = append(out, mp)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if len(out) > maxMountMasks*16 { // coarse read bound before parse cost matters
			return nil, fmt.Errorf("fsbox: mount table exceeds %d entries; refusing to guess the isolation set", maxMountMasks*16)
		}
	}
	return out, nil
}

// parseMountPoint extracts field 5 (mount point) from one mountinfo line.
// ok is false for lines without a mount point (none expected, but a
// malformed line fails closed via err).
func parseMountPoint(line string) (string, bool, error) {
	head, _, ok := strings.Cut(line, " - ")
	if !ok {
		return "", false, fmt.Errorf("fsbox: malformed mountinfo line %q", strings.TrimSpace(line))
	}
	fields := strings.Fields(head)
	if len(fields) < 5 {
		return "", false, fmt.Errorf("fsbox: malformed mountinfo line %q", strings.TrimSpace(line))
	}
	return unescapeMount(fields[4]), true, nil
}

func unescapeMount(p string) string {
	if !strings.Contains(p, "\\") {
		return p
	}
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' && i+4 <= len(p) {
			switch p[i+1 : i+4] {
			case "040":
				b.WriteByte(' ')
				i += 3
				continue
			case "011":
				b.WriteByte('\t')
				i += 3
				continue
			case "012":
				b.WriteByte('\n')
				i += 3
				continue
			case "134":
				b.WriteByte('\\')
				i += 3
				continue
			}
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

// mountMasks returns the sandbox paths that must be masked with an empty
// tmpfs so that trees mounted under a bound directory do not enter the
// sandbox: bubblewrap binds are recursive (rbind), so a submount — a
// recursive bind alias or any unrelated mounted tree — would otherwise
// enter through the bound parent (Issue #1017). A mount point at the bind
// path itself is the granted tree and stays; a path an explicit grant
// covers is honored, not masked; caller Hide entries are not duplicated.
func mountMasks(mounts []string, binds []bind, tmpfs, hidden map[string]bool) []string {
	var out []string
	seen := func(p string) bool { return tmpfs[p] || hidden[p] }
	for _, mp := range mounts {
		mp = filepath.Clean(mp)
		if seen(mp) {
			continue
		}
		// Explicit grants inside the mounted tree win over the mask.
		granted := false
		for _, b := range binds {
			if containsPath(mp, b.box) {
				granted = true
				break
			}
		}
		if granted {
			continue
		}
		for _, b := range binds {
			if b.host == mp || !containsPath(b.host, mp) {
				continue // the bind path itself, or a different tree
			}
			box := b.box + mp[len(b.host):]
			if seen(box) {
				continue
			}
			out = append(out, box)
		}
	}
	return out
}
