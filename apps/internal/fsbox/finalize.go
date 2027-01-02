//go:build linux

package fsbox

// finalizeReadOnly appends the read-only finalization of the synthetic
// mount tree: the destinations that were left default-mode on purpose while
// bubblewrap set the mounts up, remounted read-only once every mount is in
// place.
//
// The synthetic root (`--tmpfs /`) and every empty mask (internal runtime
// masks such as /usr/local, user Hide entries and the automatic mount
// masks of mounts.go) are tmpfs mounts. Mounting them read-only up front
// is impossible: bubblewrap itself creates the destination directories of
// later binds — mountpoint ancestors like /deep of a bound /deep/hosts, or
// the parent directory of an authorized child grant re-applied inside a
// masked tree — inside these tmpfs mounts, and a read-only mount would
// fail that creation ("Can't mkdir: Read-only file system"). A default-mode
// tmpfs, however, stays writable: without the final remount, `touch /x`
// and writes into synthetic mountpoint ancestors or empty masks succeed,
// expanding write scope beyond the explicit grants (found live, Issue
// #1017).
//
// The fix mounts everything first and remounts the synthetic root and each
// mask read-only at the very end of the argv, before `--`. `--remount-ro`
// is non-recursive, so only the mount itself flips:
//
//   - writable binds and granted tmpfs mounts (Spec.Tmpfs, /dev/shm) keep
//     their own mount flags — the write scope is exactly the explicit grant
//     list plus the task-private /tmp;
//   - the implicit ancestor directories bubblewrap created on the root
//     tmpfs become read-only with the root;
//   - the directories bubblewrap created inside a mask for a re-applied
//     child grant become read-only with the mask, while the child bind
//     itself is a separate mount and keeps its granted mode.
//
// /tmp is never remounted: it is the writable task-private tmpfs (Issue
// #1217) — write authority like every granted tmpfs mount, provided fresh
// per launch and isolated from the host /tmp and from other concurrent
// tasks. It stays its own mount, so the root remount above never covers it.
func finalizeReadOnly(out []string, l layout) []string {
	out = append(out, "--remount-ro", "/")
	seen := map[string]bool{"/": true}
	for _, d := range append(append([]string{}, l.hideInternal...), l.hide...) {
		if seen[d] {
			continue
		}
		seen[d] = true
		// Never remount a caller-granted tmpfs read-only: the grant is
		// write authority. (Validation already rejects a Hide at the same
		// path as a bind; a Tmpfs at the same path as a Hide would shadow
		// it — keep the grant writable here regardless.)
		if tmpfsGranted(l.tmpfs, d) {
			continue
		}
		out = append(out, "--remount-ro", d)
	}
	return out
}

// tmpfsGranted reports whether p is a caller-granted tmpfs mount.
func tmpfsGranted(granted []string, p string) bool {
	for _, t := range granted {
		if t == p {
			return true
		}
	}
	return false
}
