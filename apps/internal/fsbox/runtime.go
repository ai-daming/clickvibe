//go:build linux

package fsbox

// internalHides lists the paths masked automatically inside the system
// runtime, so callers never need a manual hide list for them (Issue #1017).
// Both are authority minimization of a bound parent, not new grants:
//
//   - /usr/local holds host-installed tools and data outside the
//     distribution runtime that /usr exists to provide;
//   - /etc/ssl/private holds the host's TLS private keys; certificate
//     trust (the rest of /etc/ssl) stays readable.
//
// /usr is kept as one broad bind plus this single mask rather than split
// into per-subdirectory binds: the distribution-owned subtree of /usr is
// variable across layouts, and a hand-maintained allowlist would break
// silently on a distribution this list did not anticipate. The mask, like
// every mount-boundary mask, is computed against the bound destination
// (Issue #1017).
//
// A mask is applied only when its parent is actually bound and the path is
// not itself covered by an explicit writable grant (an explicit grant wins
// over the mask).
var internalHides = []string{
	"/usr/local",
	"/etc/ssl/private",
}
