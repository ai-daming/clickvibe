package node

// Platform-verify managed tool cache and execution preparation seams (#1021):
// the acceptance commands may name a managed tool family (go, node, npm,
// ...), and preparation then resolves the current candidate's declared
// requirements and provisions a compatible release through this
// installation's shared managed tool cache. The cache is validated, owned
// and leased shared once per attempt when preparation actually needs it —
// the same ownership and shared/read lease semantics the team uses — and
// the lease lives for the attempt, released when every command of the
// attempt has ended. A refused or unconfigured cache never downloads.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// verifyProvisionAcquire is the supply entry. It is a variable only so tests
// can publish fixture releases without network access; production always
// uses provision.Acquire.
var verifyProvisionAcquire = provision.Acquire

// verifyToolCache validates the runner's managed shared tool cache once per
// verification attempt and leases it shared for the attempt's lifetime.
// Validation is lazy: a command served by a compatible host toolchain never
// needs a lease, while the first command that needs a managed release
// validates ownership and overlap before any directory or marker is written,
// then acquires the shared lease. The returned CacheSource serves the
// validated layout to execprep and reports a bounded, redacted refusal reason
// instead when validation, ownership or lease acquisition failed — a refused
// cache never downloads. close releases the lease; it is always non-nil.
func verifyToolCache(cachePath, work, scratch string) (execprep.CacheSource, func()) {
	if cachePath == "" {
		return nil, func() {}
	}
	var mu sync.Mutex
	initialized := false
	root, issue := "", ""
	var lease *gocache.Lease
	init := func() {
		layout := gocache.ToolsLayout(cachePath)
		fail := func(err error) {
			issue = verifyCacheIssue(cachePath, layout.Path, err)
		}
		real, err := canonicalVerifyPath(layout.Path)
		if err != nil {
			fail(err)
			return
		}
		for _, dir := range []string{work, scratch} {
			other, oerr := team.NormalizeSandboxDir(dir)
			if oerr != nil {
				fail(fmt.Errorf("attempt directory %s: %w", dir, oerr))
				return
			}
			if verifyPathsOverlap(real, other) {
				fail(fmt.Errorf("managed shared tool cache %s overlaps the attempt workspace or scratch root; refusing", layout.Path))
				return
			}
		}
		if err := layout.Ensure(); err != nil {
			fail(err)
			return
		}
		actual, err := team.NormalizeSandboxDir(layout.Path)
		if err != nil {
			fail(err)
			return
		}
		if actual != real {
			fail(fmt.Errorf("managed shared tool cache %s canonicalizes to %s; refusing", layout.Path, actual))
			return
		}
		l, err := layout.SharedLease()
		if err != nil {
			fail(err)
			return
		}
		lease = l
		root = layout.Path
	}
	source := func() (path, validatedRoot, reason string) {
		mu.Lock()
		defer mu.Unlock()
		if !initialized {
			initialized = true
			init()
		}
		return cachePath, root, issue
	}
	closeFn := func() {
		mu.Lock()
		defer mu.Unlock()
		if lease != nil {
			_ = lease.Close()
			lease = nil
		}
	}
	return source, closeFn
}

// verifyCacheIssue renders one bounded, single-line, redacted cache refusal
// cause: both the shared tool root and the configured Go build cache path are
// replaced by a fixed label, so a path under the personal home never reaches
// a receipt.
func verifyCacheIssue(cachePath, root string, err error) string {
	msg := err.Error()
	if root != "" {
		msg = strings.ReplaceAll(msg, root, "[tool-cache]")
	}
	if cachePath != "" {
		msg = strings.ReplaceAll(msg, cachePath, "[tool-cache]")
	}
	return p.ExecutionDiagnosticSummary(msg, 400)
}

// canonicalVerifyPath resolves a path that may not exist yet the way the
// sandbox normalizes an existing directory: the nearest existing ancestor is
// normalized through the Team sandbox rule (symlinks refused, standard root
// aliases resolved) and the missing suffix is reattached. This lets the
// cache-overlap guard run before Ensure writes anything at a fresh path.
func canonicalVerifyPath(p string) (string, error) {
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("path %q is not absolute", p)
	}
	cur := clean
	var tail []string
	for {
		fi, err := os.Lstat(cur)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return "", fmt.Errorf("%s is not a real directory", cur)
			}
			real, nerr := team.NormalizeSandboxDir(cur)
			if nerr != nil {
				return "", nerr
			}
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %s", p)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// verifyPathsOverlap reports whether either directory lies inside or equals
// the other (both already canonical).
func verifyPathsOverlap(a, b string) bool {
	return verifyContains(a, b) || verifyContains(b, a)
}

// verifyContains reports whether path is root itself or lies under root.
func verifyContains(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (!filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// prepareVerifyCommand prepares one command's managed toolchain through the
// shared execprep contract, using the candidate's freshly resolved
// requirement and the attempt-scoped shared cache. A managed release is
// behind the same sandbox write guard as the command's actual worktree and
// scratch writable set.
func prepareVerifyCommand(ctx context.Context, work, scratch string, env, argv []string, requirement execprep.Requirement, extra []toolenv.Tool, cache execprep.CacheSource) (execprep.Result, error) {
	return execprep.Prepare(ctx, execprep.Request{
		Argv:          append([]string(nil), argv...),
		Worktree:      work,
		Tmp:           scratch,
		Home:          filepath.Join(scratch, "home"),
		Env:           env,
		ExtraWritable: []string{scratch},
		ExtraFamilies: extra,
		Cache:         cache,
		Acquire:       verifyProvisionAcquire,
		Normalize:     team.NormalizeSandboxDir,
		Guard: func(additions []string, release string) error {
			return team.CheckReleaseWritable(argv, work, []string{scratch}, release)
		},
		Requirement: requirement,
	})
}

// verifyReadGrants grants read access to selected managed releases and
// the verified runtime files of selected macOS host tools.
func verifyReadGrants(prepared execprep.Result, work, scratch string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, sel := range prepared.Selections {
		var reads []string
		switch {
		case sel.Release != "":
			reads = []string{sel.Release}
		case runtime.GOOS == "darwin" && sel.Tool == toolenv.Go && sel.Source == execprep.SourceHost:
			if goRoot, ok := procenv.GoRootForExe(sel.Entry); ok {
				validated, err := procenv.TrustedToolDirs([]string{goRoot}, work, []string{scratch})
				if err != nil {
					return nil, fmt.Errorf("verify sandbox host Go root: %w", err)
				}
				reads = []string{sel.Entry, validated[0]}
			}
		default:
			reads = team.SandboxHostToolReads(sel)
		}
		for _, root := range reads {
			if root != "" && !seen[root] {
				seen[root] = true
				out = append(out, root)
			}
		}
	}
	return out, nil
}
