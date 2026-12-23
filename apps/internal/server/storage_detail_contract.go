package server

import "time"

// The local log budget is for capacity planning. Existing disk and cache
// thresholds, evidence preservation and reclaim authorization are independent.
const (
	storageLogBudgetBytes       int64 = 100 << 30
	storageLogBudgetWarningPct        = 80
	storageLogBudgetWarningDays       = 30
)

// storageScopeRef is a display-safe selector shared by inventory, alerts
// and history. Source names a managed scope (never a filesystem path).
type storageScopeRef struct {
	Source  string `json:"source"`
	Project string `json:"project,omitempty"`
	Issue   string `json:"issue,omitempty"`
}

// Inventory kinds distinguish the four log-budget sources from separately
// accounted storage.
const (
	storageKindOnlineEvents   = "online_events"
	storageKindIssueArchive   = "issue_archive"
	storageKindNativeSessions = "native_sessions"
	storageKindSystemEvidence = "system_evidence"
	storageKindIndex          = "index"
	storageKindArtifacts      = "artifacts"
	storageKindWorkspace      = "workspace"
	storageKindCache          = "cache"
	storageKindTemporaryCopy  = "temporary_copy"
)

type storageInventoryView struct {
	At        time.Time               `json:"at"`
	Stale     bool                    `json:"stale"`
	Truncated bool                    `json:"truncated"`
	Groups    []storageInventoryGroup `json:"groups"`
	Entries   []storageInventoryEntry `json:"entries"`
}

// Groups report attributed totals for one project and kind. Group totals
// come from the complete scope, independent of the number of detail rows.
type storageInventoryGroup struct {
	Scope          storageScopeRef `json:"scope"`
	Kind           string          `json:"kind"`
	AllocatedBytes *int64          `json:"allocated_bytes"`
	Growth         *storageGrowth  `json:"growth,omitempty"`
}

const (
	storageRetentionPermanent   = "permanent"
	storageRetentionExpiring    = "expiring"
	storageRetentionRebuildable = "rebuildable"
	storageRetentionUnknown     = "unknown"
)

// Entries break down a group by issue and retention. Null byte counts are
// unknown. LogicalBytes is uncompressed size, StoredBytes is the current
// file length and AllocatedBytes is the deduplicated physical allocation.
type storageInventoryEntry struct {
	Scope             storageScopeRef `json:"scope"`
	Kind              string          `json:"kind"`
	Retention         string          `json:"retention"`
	Reason            string          `json:"reason"`
	LogicalBytes      *int64          `json:"logical_bytes"`
	StoredBytes       *int64          `json:"stored_bytes"`
	AllocatedBytes    *int64          `json:"allocated_bytes"`
	PendingSupplement *int64          `json:"pending_supplement,omitempty"`
	ExpiresAt         *time.Time      `json:"expires_at,omitempty"`
}

type storageGrowth struct {
	Days7  storageGrowthWindow `json:"days_7"`
	Days30 storageGrowthWindow `json:"days_30"`
}

type storageGrowthWindow struct {
	MeasuredDays int      `json:"measured_days"`
	BytesPerDay  *float64 `json:"bytes_per_day"`
}

type storageLogBudgetView struct {
	LimitBytes       int64          `json:"limit_bytes"`
	WarningPct       int            `json:"warning_pct"`
	WarningDays      int            `json:"warning_days"`
	At               *time.Time     `json:"at,omitempty"`
	AllocatedBytes   *int64         `json:"allocated_bytes"`
	Growth           *storageGrowth `json:"growth,omitempty"`
	ProjectedLimitAt *time.Time     `json:"projected_limit_at,omitempty"`
}

const (
	storageFailureCollectionStale  = "collection_stale"
	storageFailureCollectionFailed = "collection_failed"
	storageFailurePermissionDenied = "permission_denied"
	storageFailureDiskPressure     = "disk_pressure"
	storageFailureInodePressure    = "inode_pressure"
	storageFailureWriteFailed      = "write_failed"
	storageFailureReclaimFailed    = "reclaim_failed"
	storageFailureHistoryRead      = "history_unavailable"
)

// Failures describe current observations, including observations awaiting
// supplement. Only the durable history source can publish history events.
type storageFailureView struct {
	At                time.Time       `json:"at"`
	Scope             storageScopeRef `json:"scope"`
	Kind              string          `json:"kind"`
	Reason            string          `json:"reason"`
	SafeAction        string          `json:"safe_action,omitempty"`
	PendingSupplement *int64          `json:"pending_supplement,omitempty"`
}

type storageHistoryView struct {
	Events    []storageHistoryEvent `json:"events"`
	Truncated bool                  `json:"truncated"`
}

const (
	storageHistoryVersionChange = "version_change"
	storageHistoryConfigChange  = "config_change"
	storageHistoryProcessFault  = "process_fault"
	storageHistoryArchiveGap    = "archive_gap"
	storageHistorySupplement    = "supplement"
	storageHistoryRecovery      = "recovery"
	storageHistoryReclaim       = "reclaim"
)

type storageHistoryEvent struct {
	ID           string          `json:"id"`
	At           time.Time       `json:"at"`
	Scope        storageScopeRef `json:"scope"`
	Kind         string          `json:"kind"`
	Outcome      string          `json:"outcome,omitempty"`
	Detail       string          `json:"detail,omitempty"`
	Version      string          `json:"version,omitempty"`
	CleanupBatch string          `json:"cleanup_batch,omitempty"`
}
