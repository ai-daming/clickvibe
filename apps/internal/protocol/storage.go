package protocol

// Storage observation (#597): one Runner-side collection, posted
// asynchronously to /api/v1/exec/storage. The report carries measured
// sizes, bounded redacted labels (never paths, never claim keys), the
// sweep's own death facts and the disk state. Every size is non-negative
// and every free-form field is validated by the Server before display.

import "time"

// StorageEntry states. measured: a real walk succeeded and the number
// counts inodes this directory does not share with a sibling, so it is
// authoritative for thresholds. estimated: the per-directory number may
// share inodes with a sibling (hard links), so only the report's
// admin_bytes total is authoritative. excluded: the directory is counted
// elsewhere (nested under another reported root). missing: a configured
// root does not exist. unknown: collection failed, and reason carries one
// bounded redacted cause.
const (
	StorageMeasured  = "measured"
	StorageEstimated = "estimated"
	StorageExcluded  = "excluded"
	StorageMissing   = "missing"
	StorageUnknown   = "unknown"
)

// StorageEntry kinds.
const (
	StorageWorkspace       = "workspace"
	StorageTeamDiagnostics = "team_diagnostics"
	StorageGoBuildCache    = "go_build_cache"
	StorageToolCache       = "tool_cache"
	StorageToolCacheLabel  = "Shared tool cache"
	StorageRuntimeOther    = "runtime_other"
	StorageGitCache        = "git_cache"
	StorageGitCacheLabel   = "Git repository cache"
)

// A StorageEntry is one bounded fact about one directory class. The label
// is a display-safe rendering (claim#ab12…), never a path and never the
// claim key itself; age is the directory's own mtime age and only feeds
// the dead-residue threshold when ConfirmedDead is true. For a
// go_build_cache entry, CacheID is a stable anonymous id for the same
// cache on the same host (never the path), and CountedInAdmin is true
// when the cache lives inside the runtime root: it is reported here with
// its own measured size — its own threshold still applies — while its
// bytes are already inside admin_bytes and must not be added again.
type StorageEntry struct {
	Label          string `json:"label"`
	Kind           string `json:"kind"`
	Bytes          int64  `json:"bytes"`
	State          string `json:"state"`
	AgeSeconds     int64  `json:"age_seconds"`
	ConfirmedDead  bool   `json:"confirmed_dead"`
	CacheID        string `json:"cache_id,omitempty"`
	CountedInAdmin bool   `json:"counted_in_admin,omitempty"`
	Reason         string `json:"reason,omitempty"`
	// EligibleAt is the earliest reliably derived reclaim time for the
	// cleanable independent copy this entry names; omitted when no
	// reliable time exists (a live team, an unarchived pending event, an
	// unreadable object or a record without trustworthy time). It is a
	// preview fact: the actual reclaim still verifies ownership, terminal
	// state and pending protection again at execution time.
	EligibleAt *time.Time `json:"eligible_at,omitempty"`
	// EstimatedBytes is the amount this entry is expected to release when
	// reclaimed; omitted when the amount is unknown (an unreadable walk or
	// a record without a reliable reclaim time). It is an estimate only:
	// the execution record's released bytes come from the measured
	// removal in StorageReport.FreedBytes.
	EstimatedBytes *int64 `json:"estimated_bytes,omitempty"`
}

// StorageDisk is one statfs sample of the runtime's filesystem. A failed
// sample stays unknown with its cause instead of inventing zeros.
type StorageDisk struct {
	State       string `json:"state"`
	TotalBytes  uint64 `json:"total_bytes"`
	FreeBytes   uint64 `json:"free_bytes"`
	InodesTotal uint64 `json:"inodes_total"`
	InodesFree  uint64 `json:"inodes_free"`
	Reason      string `json:"reason,omitempty"`
}

// StorageReport is the whole Runner-side collection: the deduplicated
// measured total of the admin (runtime) tree, the per-directory entries,
// the disk sample and the sweep's consecutive failure facts.
type StorageReport struct {
	ID                  string         `json:"id"`
	At                  time.Time      `json:"at"`
	AdminBytes          int64          `json:"admin_bytes"`
	AdminState          string         `json:"admin_state"`
	Entries             []StorageEntry `json:"entries"`
	Truncated           bool           `json:"truncated,omitempty"`
	Disk                StorageDisk    `json:"disk"`
	ConsecutiveFailures int            `json:"consecutive_failures"`
	LastFailure         string         `json:"last_failure,omitempty"`
	// FreedBytes is what the most recent reclaiming sweep round actually
	// removed, measured from the trees it reclaimed. Null until a round
	// has reclaimed something measurable: a number is never invented.
	FreedBytes *int64 `json:"freed_bytes"`
	// LastReclaimAt is when the most recent reclaiming sweep round ran,
	// null until one did. The Server validates it against the report's
	// own clock before it reaches any view.
	LastReclaimAt *time.Time `json:"last_reclaim_at,omitempty"`
}
