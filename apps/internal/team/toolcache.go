package team

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// resolveSharedToolCache ensures and leases the managed shared tool cache
// once per team, returning "" when no managed cache is configured or when
// validation, ownership, or lease acquisition failed.
func (t *team) resolveSharedToolCache() string {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	if t.cachePath == "" || t.toolCacheIssue != "" {
		return ""
	}
	layout := gocache.ToolsLayout(t.cachePath)
	real, err := expectedSandboxPath(layout.Path)
	if err != nil {
		t.recordToolCacheIssueLocked(layout.Path, err)
		return ""
	}
	if t.overlapsWorkspace(real) {
		t.recordToolCacheIssueLocked(layout.Path, fmt.Errorf("tool cache %s overlaps the repo or team directory", layout.Path))
		return ""
	}
	if err := layout.Ensure(); err != nil {
		t.recordToolCacheIssueLocked(layout.Path, err)
		return ""
	}
	if t.toolCacheLease == nil {
		lease, lerr := layout.SharedLease()
		if lerr != nil {
			t.recordToolCacheIssueLocked(layout.Path, lerr)
			return ""
		}
		t.toolCacheLease = lease
	}
	return layout.Path
}

func (t *team) recordToolCacheIssueLocked(root string, err error) {
	if t.toolCacheIssue != "" {
		return
	}
	msg := err.Error()
	if root != "" {
		msg = strings.ReplaceAll(msg, root, "[tool-cache]")
	}
	if t.cachePath != "" {
		msg = strings.ReplaceAll(msg, t.cachePath, "[go-build-cache]")
	}
	reason := protocol.Diagnostic(oneLine(msg))
	t.toolCacheIssue = reason
	if t.sink != nil {
		_ = t.logf(context.Background(), "system", "system", "note", "lead",
			"managed shared tool cache unavailable, using task-private caches: "+reason)
	}
}
