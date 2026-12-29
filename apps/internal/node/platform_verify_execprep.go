package node

// Platform-verify managed tool cache (#1021): the acceptance commands may
// name a managed tool family (go, node, npm, ...), and preparation then
// provisions a compatible release through this installation's shared
// managed tool cache. The cache is validated, owned and leased once per
// attempt — the same shared-lease semantics the team uses (shared/read
// lock; a refused or unconfigured cache never downloads) — and the lease
// lives for the attempt, released when every command of the attempt has
// ended.

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// verifyToolCache validates the runner's managed shared tool cache once per
// verification attempt and leases it shared for the attempt's lifetime.
// The returned CacheSource serves the validated layout to execprep and
// reports a bounded, redacted refusal reason instead when validation,
// ownership or lease acquisition failed — a refused cache never downloads.
// close releases the lease; it is always non-nil.
func verifyToolCache(cachePath, work, scratch string) (execprep.CacheSource, func()) {
	if cachePath == "" {
		return nil, func() {}
	}
	layout := gocache.ToolsLayout(cachePath)
	var issue string
	fail := func(err error) {
		if issue == "" {
			issue = strings.ReplaceAll(err.Error(), layout.Path, "[tool-cache]")
		}
	}
	if real, err := team.NormalizeSandboxDir(layout.Path); err != nil {
		fail(err)
	} else if overlapsVerifyDir(real, work) || overlapsVerifyDir(real, scratch) {
		fail(fmt.Errorf("managed shared tool cache %s overlaps the attempt workspace or scratch root; refusing", layout.Path))
	} else if err := layout.Ensure(); err != nil {
		fail(err)
	} else if lease, lerr := layout.SharedLease(); lerr != nil {
		fail(lerr)
	} else {
		root := layout.Path
		return func() (path, validatedRoot, reason string) {
			return cachePath, root, ""
		}, func() { _ = lease.Close() }
	}
	return func() (path, validatedRoot, reason string) {
		return cachePath, "", issue
	}, func() {}
}

// overlapsVerifyDir reports whether dir lies inside or covers otherDir,
// after canonicalization through the sandbox normalization (an
// uncanonicalizable dir overlaps nothing: normalization already refused it
// upstream).
func overlapsVerifyDir(dir, otherDir string) bool {
	real, err := team.NormalizeSandboxDir(dir)
	if err != nil {
		return false
	}
	realOther, err := team.NormalizeSandboxDir(otherDir)
	if err != nil {
		return false
	}
	return containsRelPath(real, realOther) || containsRelPath(realOther, real)
}

// containsRelPath reports whether path lies inside root (or equals it).
func containsRelPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}
