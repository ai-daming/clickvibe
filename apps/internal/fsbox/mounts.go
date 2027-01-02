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
	// maxMountinfoBytes bounds the accepted mount table: a table of
	// maxMountinfoBytes+1 bytes or more is refused, including when the
	// truncation of the read lands exactly on a newline.
	maxMountinfoBytes = 1 << 20
	maxMountMasks     = 256
	// maxDiagnosticLine bounds a malformed line quoted in an error.
	maxDiagnosticLine = 160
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
	var total int
	r := bufio.NewReader(io.LimitReader(f, maxMountinfoBytes+1))
	for {
		line, err := r.ReadString('\n')
		total += len(line)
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
	// The read is bounded at maxMountinfoBytes+1: reaching the bound means
	// the table (or the read of it) was truncated — including the case
	// where the cut lands exactly on a newline, which would otherwise look
	// like a clean EOF. Truncation fails closed.
	if total > maxMountinfoBytes {
		return nil, fmt.Errorf("fsbox: mount table exceeds %d bytes; refusing to guess the isolation set from a truncated read", maxMountinfoBytes)
	}
	return out, nil
}

// parseMountPoint extracts field 5 (mount point) from one mountinfo line.
// ok is false for lines without a mount point (none expected, but a
// malformed line fails closed via err). Diagnostics quote a bounded,
// redacted prefix of the line, never the whole table.
func parseMountPoint(line string) (string, bool, error) {
	head, _, ok := strings.Cut(line, " - ")
	if !ok {
		return "", false, fmt.Errorf("fsbox: malformed mountinfo line %q", redactLine(line))
	}
	fields := strings.Fields(head)
	if len(fields) < 5 {
		return "", false, fmt.Errorf("fsbox: malformed mountinfo line %q", redactLine(line))
	}
	return unescapeMount(fields[4]), true, nil
}

// redactLine bounds quoted diagnostics.
func redactLine(line string) string {
	s := strings.TrimSpace(line)
	if len(s) > maxDiagnosticLine {
		s = s[:maxDiagnosticLine] + "…"
	}
	return s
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

// mountMasks computes how trees mounted under a bound directory are kept
// out of the sandbox: bubblewrap binds are recursive (rbind), so a submount
// — a recursive bind alias or any unrelated mounted tree — would otherwise
// enter through the bound parent (Issue #1017). Cover is computed against
// each projected sandbox mount destination: for a bind whose source covers
// a mount point, the mask targets the bind's sandbox path plus the suffix
// of the mount point inside the source, so an aliased bind masks at the
// aliased destination.
//
// Only a bind whose source is exactly the mount point authorizes the whole
// mounted tree at its destination. A bind strictly inside a mounted tree
// must not expose its mounted parent or the mount's other content: the
// projected parent destination is masked and every authorized child bind
// whose destination the mask covers is re-applied after it (bubblewrap
// applies mounts in argv order, so a re-applied bind survives the mask).
// Caller Hide entries are not duplicated.
// dedupeMountMasks drops the duplicate masks mountMasks emits for nested
// mount points: when a mount and its submount are both projected under one
// bind, the submount mask lands strictly inside the already-masked parent
// destination, and bubblewrap — which creates the destination directory of
// every later mount inside the earlier mount — re-creates an empty
// directory inside a tree that the parent mask must show as completely
// empty. Shadowing is judged against each projected sandbox destination,
// never against the host ancestors: the same mount under two binds with
// different destinations is masked independently at each of them, and an
// aliased projection keeps its own mask even when the canonical one is
// dropped.
//
// A masked destination covered by a re-applied child grant stays: the
// grant's recursive bind re-exposes that subtree, so the submounts inside
// it still need their masks. Masks under a caller Hide entry are dropped
// the same way when no re-applied grant covers them.
//
// The internal runtime masks (hideInternal) are the same class of
// already-masked destination, one argv position earlier: a tmpfs bubblewrap
// applies before every grant and every mount mask, so a mount under one
// needs no mask of its own — the parent mask hides it completely, and an
// extra mask would only make bubblewrap create its mountpoint directories
// on the covering mask, polluting it with entries the boundary must keep
// empty (observed live on a host mounting trees under /usr/local: the
// nested mount masks grew a lib/ tree and a bin sibling onto the /usr/local
// mask, Issue #1017). A grant at or above the mount is bound after the
// internal mask and re-exposes the subtree, so mounts under such a grant
// keep their dedicated masks alongside the re-applied child grants.
// The rebinds are returned unchanged: their deduplication against
// host/box pairs is independent of which mask emitted them.
func dedupeMountMasks(masks []string, rebinds []bind, hidden, internal map[string]bool, grants, priorRO, priorRW []bind) ([]string, []bind) {
	covered := func(p string) bool {
		for _, r := range priorRO {
			if containsPath(r.box, p) {
				return true
			}
		}
		for _, r := range priorRW {
			if containsPath(r.box, p) {
				return true
			}
		}
		for _, r := range rebinds {
			if containsPath(r.box, p) {
				return true
			}
		}
		return false
	}
	granted := func(p string) bool {
		// g.box is p itself or an ancestor: bound after the internal mask,
		// so the mount enters through the grant's own recursive bind and
		// keeps a dedicated mask.
		for _, g := range grants {
			if containsPath(g.box, p) {
				return true
			}
		}
		return false
	}
	shadowed := func(p string) (masked, byInternal bool) {
		for h := range hidden {
			if containsPath(h, p) {
				masked = true
				break
			}
		}
		for h := range internal {
			if containsPath(h, p) {
				masked, byInternal = true, true
				break
			}
		}
		for _, a := range masks {
			if a != p && containsPath(a, p) {
				masked = true
				break
			}
		}
		return masked, byInternal
	}
	var out []string
	for _, m := range masks {
		sh, underInternal := shadowed(m)
		if sh && !covered(m) && !(underInternal && granted(m)) {
			continue
		}
		out = append(out, m)
	}
	return out, rebinds
}

func mountMasks(mounts []string, binds []bind, tmpfs, hidden map[string]bool) ([]string, []bind) {
	var out []string
	var rebinds []bind
	seen := func(p string) bool { return tmpfs[p] || hidden[p] }
	for _, mp := range mounts {
		mp = filepath.Clean(mp)
		if seen(mp) {
			continue
		}
		for _, b := range binds {
			if b.host == mp || !containsPath(b.host, mp) {
				continue // an exact bind of the mount authorizes it; otherwise a different tree
			}
			box := b.box + mp[len(b.host):]
			if seen(box) {
				continue
			}
			// A mount-root bind whose destination coincides with this
			// projection keeps the tree here; masking it would destroy
			// that explicit grant.
			rooted := false
			for _, r := range binds {
				if r.host == mp && r.box == box {
					rooted = true
					break
				}
			}
			if rooted {
				continue
			}
			out = append(out, box)
			// True nested child grants: re-apply each authorized bind
			// inside the mounted tree whose destination this mask covers.
			for _, c := range binds {
				if c.host == mp || !containsPath(mp, c.host) {
					continue // not a grant strictly inside the mounted tree
				}
				if !containsPath(box, c.box) {
					continue // the mask does not cover this grant's destination
				}
				dup := false
				for _, r := range rebinds {
					if r.host == c.host && r.box == c.box {
						dup = true
						break
					}
				}
				if !dup {
					rebinds = append(rebinds, c)
				}
			}
		}
	}
	return out, rebinds
}
