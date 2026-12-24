package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const storageInventoryEntriesPerGroup = 20

type inventoryRoot struct {
	path      string
	source    string
	project   string
	kind      string
	retention string
	reason    string
	required  bool
	file      bool
}

type inventoryKey struct {
	scope     storageScopeRef
	kind      string
	retention string
	reason    string
	expires   time.Time
}

type inventorySize struct {
	logical, stored, allocated int64
	logicalUnknown, incomplete bool
}

type inventoryMeter struct {
	server         *Server
	seen           map[[2]uint64]bool
	excluded       map[string]bool
	entries        map[inventoryKey]*inventorySize
	groups         map[storageInventoryGroupKey]*inventorySize
	failures       map[inventoryFailureKey]storageFailureView
	pending        map[inventoryKey]int64
	pendingUnknown map[string]bool
	budgetUnknown  bool
	metadata       inventoryMetadata
}

type storageInventoryGroupKey struct {
	scope storageScopeRef
	kind  string
}

type inventoryFailureKey struct {
	scope        storageScopeRef
	kind, reason string
}

func logInventoryKind(kind string) bool {
	switch kind {
	case storageKindOnlineEvents, storageKindIssueArchive, storageKindNativeSessions, storageKindSystemEvidence:
		return true
	default:
		return false
	}
}

func (s *Server) collectDetailedStorage(ctx context.Context, install string) *serverStorageScope {
	legacyRoots := s.storageRoots(install)
	snapshot := collectServerStorage(legacyRoots)
	m := inventoryMeter{
		server: s, seen: map[[2]uint64]bool{}, excluded: map[string]bool{},
		entries: map[inventoryKey]*inventorySize{}, groups: map[storageInventoryGroupKey]*inventorySize{},
		failures: map[inventoryFailureKey]storageFailureView{}, pending: map[inventoryKey]int64{}, pendingUnknown: map[string]bool{},
		metadata: newInventoryMetadata(),
	}
	logs := []inventoryRoot{
		{path: filepath.Join(s.root, "events"), kind: storageKindOnlineEvents, retention: storageRetentionPermanent, reason: "issue_event_evidence"},
		{path: filepath.Join(s.root, "issuearchive"), kind: storageKindIssueArchive, retention: storageRetentionPermanent, reason: "archived_issue_evidence"},
		{path: filepath.Join(s.root, intakeArchiveRoot, "conversations"), kind: storageKindIssueArchive, retention: storageRetentionPermanent, reason: "private_intake_evidence"},
		{path: s.auditLogDir(), kind: storageKindSystemEvidence, retention: storageRetentionPermanent, reason: "system_audit_evidence"},
		{path: s.auditSpoolDir(), kind: storageKindSystemEvidence, retention: storageRetentionPermanent, reason: "audit_pending_supplement"},
		{path: filepath.Join(s.root, "storage-history"), kind: storageKindSystemEvidence, retention: storageRetentionPermanent, reason: "storage_history"},
		{path: filepath.Join(s.root, "runner-diagnostics"), kind: storageKindSystemEvidence, retention: storageRetentionPermanent, reason: "runner_diagnostic_evidence"},
		{path: filepath.Join(s.root, artifactCleanupDir), kind: storageKindSystemEvidence, retention: storageRetentionPermanent, reason: "reclaim_evidence"},
		{path: s.copyCleanupPath(), kind: storageKindSystemEvidence, retention: storageRetentionPermanent, reason: "reclaim_evidence", file: true},
		{path: filepath.Join(s.root, "storage", "deploy.json"), kind: storageKindSystemEvidence, retention: storageRetentionPermanent, reason: "deployment_evidence", file: true},
		{path: filepath.Join(s.root, "storage", "git.json"), kind: storageKindSystemEvidence, retention: storageRetentionPermanent, reason: "git_maintenance_evidence", file: true},
	}
	for _, r := range logs {
		m.walk(ctx, r)
	}
	for _, r := range m.metadata.nativeRoots() {
		m.walk(ctx, r)
	}
	m.metadata.loadArtifactPolicies(ctx, s, &m)
	copies := []inventoryRoot{
		{path: filepath.Join(s.root, "artifacts"), kind: storageKindArtifacts, retention: storageRetentionUnknown, reason: "artifact_retention_unconfirmed"},
		{path: intakeAttachmentsDir(s.root), kind: storageKindArtifacts, retention: storageRetentionPermanent, reason: "private_intake_original"},
		{path: filepath.Join(s.root, logIndexDirName), kind: storageKindIndex, retention: storageRetentionRebuildable, reason: "derived_log_index"},
		{path: filepath.Join(s.root, monitorExportRoot), kind: storageKindTemporaryCopy, retention: storageRetentionRebuildable, reason: "derived_session_export"},
		{path: filepath.Join(s.root, "tmp"), kind: storageKindTemporaryCopy, retention: storageRetentionUnknown, reason: "managed_staging"},
		{path: s.copyTrendPath(), kind: storageKindTemporaryCopy, retention: storageRetentionExpiring, reason: "rolling_storage_samples", file: true},
		{path: s.copyTrendRestorePath(), kind: storageKindTemporaryCopy, retention: storageRetentionUnknown, reason: "recovery_copy", file: true},
	}
	for _, r := range copies {
		m.walk(ctx, r)
	}
	var workspaces []inventoryRoot
	for name, project := range s.projects {
		workspaces = append(workspaces, inventoryRoot{path: project.Path, project: name, kind: storageKindWorkspace, retention: storageRetentionUnknown, reason: "managed_project_checkout", required: true})
	}
	workspaces = append(workspaces, m.localRunnerRoots(install)...)
	sort.SliceStable(workspaces, func(i, j int) bool {
		a, b := workspaces[i], workspaces[j]
		if depthOf(a.path) != depthOf(b.path) {
			return depthOf(a.path) > depthOf(b.path)
		}
		if a.kind != b.kind {
			return a.kind == storageKindCache
		}
		return a.project < b.project
	})
	for _, r := range workspaces {
		m.walk(ctx, r)
	}
	snapshot.At = s.now().UTC()
	m.finish(snapshot)
	return snapshot
}

// More specific roots are walked first. The same canonical path is skipped
// even for a single-link file, while file identities deduplicate hard links
// across distinct roots. Budget sources take precedence over derived copies.
func (m *inventoryMeter) walk(ctx context.Context, root inventoryRoot) {
	root.path = resolveHostAlias(filepath.Clean(root.path))
	if m.excluded[root.path] {
		return
	}
	base := inventoryKey{
		scope: storageScopeRef{Source: root.source, Project: root.project},
		kind:  root.kind, retention: root.retention, reason: root.reason,
	}
	if base.scope.Source == "" {
		base.scope.Source = "server"
	}
	base = m.metadata.scopeForPath(root.path, base)
	// A missing optional root is a legitimate zero. Permission and unsafe
	// configured parents are observable failures, including a root symlink.
	if err := checkInventoryParents(filepath.Dir(root.path)); err != nil {
		if !errors.Is(err, fs.ErrNotExist) || root.required {
			m.fail(base, err, true)
		}
		return
	}
	err := filepath.WalkDir(root.path, func(path string, ent fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			if path != root.path || root.required || !errors.Is(walkErr, fs.ErrNotExist) {
				key := m.metadata.scopeForPath(path, base)
				m.fail(key, walkErr, true)
				if root.reason == "audit_pending_supplement" || (root.kind == storageKindArtifacts && filepath.Base(path) == artifactPending) {
					m.pendingUnknown[root.kind] = true
				}
			}
			return nil
		}
		if m.excluded[path] || (ent.Name() == "proxy" && filepath.Base(filepath.Dir(path)) == "state") {
			if ent.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if ent.Name() == "clickvibe-proxy.yaml" && filepath.Base(filepath.Dir(path)) == "etc" {
			return nil
		}
		if path == root.path && ((root.file && !ent.Type().IsRegular()) || (!root.file && !ent.IsDir())) {
			m.fail(base, errors.New("unsafe managed root"), true)
			if ent.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !ent.Type().IsRegular() {
			if (root.kind == storageKindArtifacts && filepath.Base(path) == artifactPending && !ent.IsDir()) ||
				(root.reason == "audit_pending_supplement" && !ent.IsDir()) {
				m.fail(base, errors.New("unsafe pending record"), true)
				m.pendingUnknown[root.kind] = true
			}
			return nil
		}
		info, err := ent.Info()
		if err != nil {
			m.fail(m.metadata.scopeForPath(path, base), err, true)
			return nil
		}
		key, logical, metadataErr := m.classifyFile(path, info, base)
		if metadataErr != nil {
			m.fail(key, metadataErr, false)
		}
		group, entry := m.tally(key)
		entry.stored += info.Size()
		if logical == nil {
			entry.logicalUnknown = true
		} else {
			entry.logical += *logical
		}
		a, ok := allocationFor(path, info)
		if ok && a.links > 1 && m.seen[a.key] {
			return nil
		}
		if !ok {
			m.fail(key, errors.New("file allocation unavailable"), true)
		} else {
			if a.links > 1 {
				m.seen[a.key] = true
			}
			group.allocated += a.bytes
			entry.allocated += a.bytes
		}
		return nil
	})
	if err != nil {
		m.fail(base, err, true)
	}
	m.excluded[root.path] = true
}

func checkInventoryParents(dir string) error {
	for {
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("unsafe managed parent")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func (m *inventoryMeter) tally(key inventoryKey) (*inventorySize, *inventorySize) {
	scope := key.scope
	scope.Issue = ""
	gk := storageInventoryGroupKey{scope, key.kind}
	group, entry := m.groups[gk], m.entries[key]
	if group == nil {
		group = &inventorySize{}
		m.groups[gk] = group
	}
	if entry == nil {
		entry = &inventorySize{}
		m.entries[key] = entry
	}
	return group, entry
}

func (m *inventoryMeter) fail(key inventoryKey, err error, incomplete bool) {
	if incomplete {
		group, entry := m.tally(key)
		group.incomplete = true
		entry.incomplete = true
		if logInventoryKind(key.kind) {
			m.budgetUnknown = true
		}
	}
	kind := storageFailureCollectionFailed
	reason := "未能完整读取此范围的存储记录（" + key.kind + "）。"
	if errors.Is(err, fs.ErrPermission) {
		kind = storageFailurePermissionDenied
		reason = "读取此范围时权限不足（" + key.kind + "）。"
	}
	f := inventoryFailureKey{key.scope, kind, reason}
	m.failures[f] = storageFailureView{
		Scope: key.scope, Kind: kind, Reason: reason,
		SafeAction: "检查对应目录的访问权限，采集会自动重试。",
	}
}

func (m *inventoryMeter) finish(snapshot *serverStorageScope) {
	inv := &storageInventoryView{At: snapshot.At, Groups: []storageInventoryGroup{}, Entries: []storageInventoryEntry{}}
	var budget int64
	for key, size := range m.groups {
		group := storageInventoryGroup{Scope: key.scope, Kind: key.kind}
		if !size.incomplete {
			group.AllocatedBytes = &size.allocated
			if logInventoryKind(key.kind) {
				budget += size.allocated
			}
		}
		inv.Groups = append(inv.Groups, group)
	}
	sort.Slice(inv.Groups, func(i, j int) bool {
		a, b := inv.Groups[i], inv.Groups[j]
		return inventoryOrder(a.Scope, a.Kind) < inventoryOrder(b.Scope, b.Kind)
	})
	for key, size := range m.entries {
		entry := storageInventoryEntry{Scope: key.scope, Kind: key.kind, Retention: key.retention, Reason: key.reason}
		if !size.incomplete {
			entry.AllocatedBytes = &size.allocated
			entry.StoredBytes = &size.stored
			if !size.logicalUnknown {
				entry.LogicalBytes = &size.logical
			}
		}
		if !key.expires.IsZero() {
			expiry := key.expires
			entry.ExpiresAt = &expiry
		}
		if n, ok := m.pending[key]; ok && !m.pendingUnknown[key.kind] {
			entry.PendingSupplement = &n
			// Audit write incidents are already supplied by the audit
			// preservation source in the API's current-failure projection.
			if key.kind == storageKindArtifacts {
				m.addPendingFailure(key.scope, key.reason, "保全证据正在等待补送。", &n)
			}
		}
		inv.Entries = append(inv.Entries, entry)
	}
	sort.Slice(inv.Entries, func(i, j int) bool {
		a, b := inv.Entries[i], inv.Entries[j]
		ak, bk := inventoryOrder(a.Scope, a.Kind), inventoryOrder(b.Scope, b.Kind)
		if ak != bk {
			return ak < bk
		}
		if a.AllocatedBytes != nil && b.AllocatedBytes != nil && *a.AllocatedBytes != *b.AllocatedBytes {
			return *a.AllocatedBytes > *b.AllocatedBytes
		}
		if (a.AllocatedBytes == nil) != (b.AllocatedBytes == nil) {
			return b.AllocatedBytes == nil
		}
		if a.Scope.Issue != b.Scope.Issue {
			return a.Scope.Issue < b.Scope.Issue
		}
		if a.Retention != b.Retention {
			return a.Retention < b.Retention
		}
		if a.Reason != b.Reason {
			return a.Reason < b.Reason
		}
		if a.ExpiresAt == nil || b.ExpiresAt == nil {
			return a.ExpiresAt == nil && b.ExpiresAt != nil
		}
		return a.ExpiresAt.Before(*b.ExpiresAt)
	})
	perGroup := map[string]int{}
	entries := inv.Entries[:0]
	for _, entry := range inv.Entries {
		key := inventoryOrder(entry.Scope, entry.Kind)
		if perGroup[key] == storageInventoryEntriesPerGroup {
			inv.Truncated = true
			continue
		}
		perGroup[key]++
		entries = append(entries, entry)
	}
	inv.Entries = entries
	if !m.budgetUnknown {
		snapshot.LocalLogAllocatedBytes = &budget
	}
	snapshot.Inventory = inv
	for _, f := range m.failures {
		f.At = snapshot.At
		snapshot.Failures = append(snapshot.Failures, f)
	}
	sort.Slice(snapshot.Failures, func(i, j int) bool {
		a, b := snapshot.Failures[i], snapshot.Failures[j]
		if a.Scope != b.Scope {
			return inventoryOrder(a.Scope, "")+a.Scope.Issue < inventoryOrder(b.Scope, "")+b.Scope.Issue
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Reason < b.Reason
	})
}

func (m *inventoryMeter) addPendingFailure(scope storageScopeRef, key, reason string, count *int64) {
	m.failures[inventoryFailureKey{scope, storageFailureWriteFailed, key}] = storageFailureView{
		Scope: scope, Kind: storageFailureWriteFailed, Reason: reason, PendingSupplement: count,
		SafeAction: "保留待补送副本，恢复归档目录的写入权限和可用空间。",
	}
}

func inventoryOrder(scope storageScopeRef, kind string) string {
	return scope.Source + "\x00" + scope.Project + "\x00" + kind
}
