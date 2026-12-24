package server

// Storage & reclaim observation (#597). The Runner posts one bounded
// StorageReport per collection to POST /api/v1/exec/storage; the Server
// validates every field, keeps the latest report per runner in memory
// (bounded runner count, bounded entries) and a bounded seven-day trend
// of the global managed total under its own data dir. The Server also
// collects its own install scope asynchronously (storage_collect.go) —
// never during a GET. GET /api/storage, behind the console's existing
// Basic authentication, assembles the read-only view: per-runner facts,
// the server-side scope, the #598 single deploy fact, the #598
// per-project git facts filtered to still-managed projects, the
// persisted trend filtered to the real last seven days, and threshold
// alerts. A GET never writes and never scans; an ingest failure or an
// unreadable fact file degrades the view, never delivery.

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// The Runner reports every ten minutes; three missed collections make
	// the facts stale, exactly like the heartbeat's three missed beats.
	storageStaleAfter = 35 * time.Minute
	// The trend keeps today and the previous six calendar days, at most
	// one sample per report. 2016 points bound a pathological reporting
	// rate (7 days at 10-minute cadence from both sources); the calendar
	// window prunes the rest.
	trendMaxPoints = 2016
	// The weekly maintenance writes the reclaim facts; a silent week and
	// a bit makes them stale.
	reclaimStaleAfter = 8 * 24 * time.Hour
	// Allow a small skew in reclaim facts, independently of report freshness.
	storageClockSkew = 5 * time.Minute
	// The Runner truncates its entries at this bound; the Server refuses
	// anything larger instead of truncating silently.
	storageMaxEntries = 128
	// The in-memory runner report map is bounded; a flood of identities
	// cannot grow the process.
	storageMaxRunners = 32
	// One fact file is read at most this far; a larger file is refused,
	// never slurped.
	storageMaxFactBytes = 1 << 20
)

// Alert thresholds from the issue contract.
const (
	thresholdAdminTotal  = 30 << 30 // 30 GiB full managed scope total
	thresholdBuildCache  = 10 << 30 // 10 GiB dedicated build cache
	thresholdWorkspace   = 5 << 30  // 5 GiB single task workspace
	thresholdDeadSeconds = 2 * 3600 // confirmed-dead residue older than 2h
	thresholdFailures    = 3        // consecutive reclaim failures
	thresholdDiskPct     = 80       // disk or inode usage percent
)

// storageStatePattern is fully anchored: the alternation is grouped so
// that no superstring of a state name can pass.
var storageStatePattern = regexp.MustCompile(`^(` + p.StorageMeasured + `|` + p.StorageEstimated + `|` + p.StorageExcluded + `|` + p.StorageMissing + `|` + p.StorageUnknown + `)$`)

// The label grammar is per kind and strict: a workspace is a claim or a
// session mark, the build cache label is fixed, any other entry keeps a
// bounded single-line display name. No path, no separator, no free text.
var (
	storageWorkspaceLabelPattern = regexp.MustCompile(`^(claim#[0-9a-f]{4}…|session#[0-9a-f]{32})$`)
	storageCacheLabel            = "go build cache"
	// runtime_other entries carry one fixed display name: no arbitrary
	// free text ever rides in as a directory label.
	storageRuntimeOtherLabel = "runtime other"
	storageOtherLabelPattern = regexp.MustCompile(`^[A-Za-z0-9_. ()-]{1,40}$`)
)

// The fixed cause enum (#597 round 3): every diagnostic the view can
// show is one of these categories. A real Runner report whose redacted
// diagnostic does not map onto an enum entry is accepted — the whole
// collection never fails over a cause — but the view shows the fixed
// safe fallback instead of the raw text, so no path, host, hex blob or
// credential can ever ride in through a cause field.
var storageKnownCauses = map[string]bool{
	"ok":                         true,
	"missing":                    true,
	"walk failed":                true,
	"statfs failed":              true,
	"reclaim failed":             true,
	"reclaim failed: lock held":  true,
	"prune failed":               true,
	"gc failed":                  true,
	"collection failed":          true,
	"counted in enclosing scope": true,
	// The node collector's fixed protection and classification phrases
	// (#597 round 4): a live team, a starting team, an owed drain or an
	// unproven residue is a protection, never a reclaim failure, and the
	// exact fixed wording is safe to show.
	"spool lock held: live team (active or waiting)":          true,
	"inside the startup grace bound":                          true,
	"unarchived pending events":                               true,
	"recorded session groups are live or unverifiable":        true,
	"lockless pure module-cache residue past the grace bound": true,
	"lockless directory is not proven read-only residue":      true,
	"directory unreadable":                                    true,
	"spool lock unreadable":                                   true,
	"spool lock is not a regular file":                        true,
	"spool lock unusable":                                     true,
	"the configured build cache path does not exist":          true,
	"the configured tool cache path does not exist":           true,
	// The node's #640 retention preview and temporary diagnostics
	// reasons: all fixed, safe phrases carrying no path or claim key.
	"confirmed dead claim: workspace reclaimable":       true,
	"claim directory has no reliable time":              true,
	"temporary team diagnostics within retention":       true,
	"temporary team diagnostics past retention":         true,
	"temporary team diagnostics have no reliable time":  true,
	"team diagnostics root is not a managed directory":  true,
	"team diagnostics entry is not a managed directory": true,
	"team diagnostics entry is unverifiable":            true,
	"team diagnostics copy is unverifiable":             true,
	"key failure facts have no confirmed durable copy":  true,
	"team diagnostics content is unverifiable":          true,
	"local artifact copies are not confirmed archived":  true,
	"local artifact archived copy is corrupt":           true,
}

const storageFallbackCause = "reclaim failed"

// Fixed safe categories for the #598 git and deploy fact reasons. The
// maintenance side's own fixed phrases pass through; anything else — a
// path, a token, a claim key, a host — degrades to the fixed unknown so
// no raw external text ever reaches the view.
const (
	factCauseUnknown          = "unknown"
	factCauseLockConflict     = "reclaim failed: lock held"
	factCauseBranchAdvanced   = "branch advanced"
	factCauseOwnershipUnclear = "reference ownership unclear"
	factCauseWorktreeKept     = "kept worktree registration"
	factCauseDeployBlocked    = "deploy blocked"
	factCauseActiveLease      = "active lease: mutations deferred"
	// Fixed safe categories for the weekly Git and release maintenance's
	// protection and refusal phrases (#597): the branch keeps are
	// protections, an aborted or failed release-scope round is a reclaim
	// failure, and a maintenance that stopped for an untrusted layout is
	// a collection fault. No path, token or project name rides along.
	factCauseBranchKeptNoRecord = "保留：无已确认交付记录"
	factCauseBranchKeptHeld     = "保留：其他记录仍引用分支"
)

// storageSummary is the one unified global aggregation: every consumer
// (trend, alerts, view) reads the same numbers from it.
type storageSummary struct {
	TotalBytes      int64
	TotalState      string
	AdminBytes      int64
	BuildCacheBytes int64
	// CacheState and DiskState summarise the fresh cache and disk facts
	// behind the sample: measured only when a fresh measured fact
	// exists, unknown otherwise — a trend point never dresses an
	// unknown fact as a measured zero.
	CacheState string
	DiskState  string
}

// storageCause maps one reported cause onto the enum. Empty stays empty.
// A walk or statfs fault is a collection fault, never a reclaim failure;
// the node keeps the redacted IO original in its report JSON while the
// view shows only the fixed safe category.
func storageCause(raw string) string {
	if raw == "" || storageKnownCauses[raw] {
		return raw
	}
	switch {
	case strings.Contains(raw, "walk failed"):
		return "walk failed"
	case strings.Contains(raw, "statfs"):
		return "statfs failed"
	case strings.Contains(raw, "reclaim"):
		return storageFallbackCause
	default:
		// An unrecognised diagnostic is a collection fault of some kind:
		// a single fault must never be classified as a reclaim failure.
		return "collection failed"
	}
}

// storageFactCause classifies one git/deploy fact reason onto the fixed
// safe categories. Fixed known phrases pass verbatim; the maintenance
// side's stable protection and refusal phrases map onto their categories;
// anything unrecognised — and therefore potentially carrying paths,
// credentials, claim keys or unauthorised project names — shows the fixed
// unknown, never the raw text.
func storageFactCause(raw string) string {
	raw = p.Diagnostic(raw)
	if raw == "" || storageKnownCauses[raw] {
		return raw
	}
	switch {
	case strings.Contains(raw, "active lease"):
		return factCauseActiveLease
	case strings.Contains(raw, "deploy blocked"), strings.Contains(raw, "release pinned"), strings.Contains(raw, "deploy deferred"):
		return factCauseDeployBlocked
	case strings.Contains(raw, "project busy"), strings.Contains(raw, "lock"):
		return factCauseLockConflict
	case strings.Contains(raw, "kept worktree"), strings.Contains(raw, "worktree registration"):
		return factCauseWorktreeKept
	case strings.Contains(raw, "branch moved forward"), strings.Contains(raw, "branch advanced"), strings.Contains(raw, "candidate re-queued"), strings.Contains(raw, "branch moved past the delivered tip"):
		return factCauseBranchAdvanced
	case strings.Contains(raw, "no confirmed delivered record"):
		return factCauseBranchKeptNoRecord
	case strings.Contains(raw, "another record still references the branch"):
		return factCauseBranchKeptHeld
	case strings.Contains(raw, "ownership unclear"), strings.Contains(raw, "unknown owner"), strings.Contains(raw, "unattributed"):
		return factCauseOwnershipUnclear
	case strings.Contains(raw, "aborted:"):
		// A release-gc round that could not prove its protection set is a
		// blocked reclaim round, never a success.
		return storageFallbackCause
	case strings.Contains(raw, "releases: "):
		// A per-scope release reclamation failure from the weekly
		// release-gc report: the scope label with its raw note and error
		// never reaches the view.
		return storageFallbackCause
	case strings.Contains(raw, "maintenance stopped"):
		// The maintenance refused to run on an untrusted or unreadable
		// repository shape: a collection fault, never a fake success.
		return "collection failed"
	default:
		return factCauseUnknown
	}
}

type trendPoint struct {
	At              time.Time `json:"at"`
	TotalBytes      int64     `json:"total_bytes"`
	AdminBytes      int64     `json:"admin_bytes"`
	BuildCacheBytes int64     `json:"build_cache_bytes"`
	DiskUsedPct     float64   `json:"disk_used_pct"`
	InodeUsedPct    float64   `json:"inode_used_pct"`
	// The fact states behind the numbers: absent on legacy points, so
	// the UI can tell an unknown disk or cache from a measured zero.
	// TotalState carries the sample's own global summary state — an
	// estimated total is stored as estimated, never read back as a
	// fake healthy zero.
	DiskState  string `json:"disk_state,omitempty"`
	CacheState string `json:"cache_state,omitempty"`
	TotalState string `json:"total_state,omitempty"`
}

// reclaimFact mirrors the maintenance-side fact value ({at,
// freed_bytes, reclaimable_bytes, consecutive_failures, reason}) plus
// the staleness the view derives itself.
type reclaimFact struct {
	At                  time.Time `json:"at"`
	FreedBytes          *int64    `json:"freed_bytes"`
	ReclaimableBytes    *int64    `json:"reclaimable_bytes"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	Reason              string    `json:"reason"`
	Stale               bool      `json:"stale"`
}

type runnerStorageView struct {
	ID                  string           `json:"id"`
	At                  time.Time        `json:"at"`
	Stale               bool             `json:"stale"`
	AdminBytes          int64            `json:"admin_bytes"`
	AdminState          string           `json:"admin_state"`
	Workspaces          []p.StorageEntry `json:"workspaces"`
	BuildCache          *p.StorageEntry  `json:"build_cache,omitempty"`
	Other               []p.StorageEntry `json:"other,omitempty"`
	Disk                p.StorageDisk    `json:"disk"`
	ConsecutiveFailures int              `json:"consecutive_failures"`
	LastFailure         string           `json:"last_failure,omitempty"`
	// The reclaim facts pass through verbatim: when the last reclaiming
	// round ran, what it actually freed, and whether the report's entry
	// list was truncated at the bound.
	LastReclaimAt *time.Time `json:"last_reclaim_at"`
	FreedBytes    *int64     `json:"freed_bytes"`
	Truncated     bool       `json:"truncated"`
}

type storageAlert struct {
	Kind   string           `json:"kind"`
	Label  string           `json:"label"`
	Detail string           `json:"detail"`
	Scope  *storageScopeRef `json:"scope,omitempty"`
}

// retentionView is the unified read-only cleanup preview and execution
// history (#640): artifact batches from the artifact cleanup source plus
// the Server's own non-artifact copy batch, all on the shared CleanupBatch
// shape. It is derived on every GET and never written by the GET.
type retentionView struct {
	At      time.Time        `json:"at"`
	Batches []p.CleanupBatch `json:"batches"`
	Runs    []p.CleanupBatch `json:"runs"`
}

type storageView struct {
	GeneratedAt time.Time `json:"generated_at"`
	// TotalBytes/TotalState are the unified global summary: the fresh
	// server scope total plus every fresh runner's admin bytes plus the
	// ownership-confirmed dedicated caches, deduplicated. Unknown when
	// nothing valid was collected — never a fake zero.
	TotalBytes int64               `json:"total_bytes"`
	TotalState string              `json:"total_state"`
	Runners    []runnerStorageView `json:"runners"`
	Server     *serverStorageScope `json:"server,omitempty"`
	// Deploy is the #598 single top-level deployment cleanup fact: one
	// whole-installation result, not a per-project map. Null when the
	// file is absent, special or unusable — never fake zeros.
	Deploy *reclaimFact           `json:"deploy"`
	Git    map[string]reclaimFact `json:"git"`
	Trend  []trendPoint           `json:"trend"`
	Alerts []storageAlert         `json:"alerts"`
	Notes  []string               `json:"notes,omitempty"`
	// Retention is the shared cleanup preview and execution records
	// (#640), optional for older clients.
	Retention *retentionView        `json:"retention,omitempty"`
	Inventory *storageInventoryView `json:"inventory,omitempty"`
	LogBudget *storageLogBudgetView `json:"log_budget,omitempty"`
	Failures  []storageFailureView  `json:"failures,omitempty"`
	History   *storageHistoryView   `json:"history,omitempty"`
}

// artifactRetentionAPI is implemented by the artifact cleanup source in
// the integrated Server. Keeping the lookup optional lets this module
// build and carry the Server-copy preview on its own while sharing the
// one read-only preview once the artifact source is present.
type artifactRetentionAPI interface {
	ArtifactRetentionBatches(context.Context) []p.CleanupBatch
	ArtifactRetentionRunsAll() []p.CleanupBatch
}

// loadTrendLocked reads the persisted trend once per process. A missing
// or unreadable file is an empty history — the view says so honestly
// instead of inventing points.
func (s *Server) loadTrendLocked() {
	if s.storageTrendLoaded {
		return
	}
	s.storageTrendLoaded = true
	data, ok := readFactFile(filepath.Join(s.root, "storage", "trend.json"))
	if !ok {
		s.storageTrend = nil
		return
	}
	var trend []trendPoint
	if err := json.Unmarshal(data, &trend); err != nil {
		s.storageTrend = nil
		s.storageTrendCorrupt = true // a stated fault, never silence
		return
	}
	s.storageTrend = trend
}

// runnerStorageViews projects the ingested reports; stale marks a runner
// whose facts are older than three missed collections.
func (s *Server) runnerStorageViews(now time.Time) []runnerStorageView {
	s.storageMu.Lock()
	reports := make([]storageReportRecord, 0, len(s.storageReports))
	for _, r := range s.storageReports {
		reports = append(reports, r)
	}
	s.storageMu.Unlock()
	sort.Slice(reports, func(a, b int) bool { return reports[a].ID < reports[b].ID })
	out := make([]runnerStorageView, 0, len(reports))
	for _, rep := range reports {
		v := runnerStorageView{
			ID:                  rep.ID,
			At:                  rep.receivedAt.UTC(),
			Stale:               rep.staleAt(now),
			AdminBytes:          rep.AdminBytes,
			AdminState:          rep.AdminState,
			Disk:                rep.Disk,
			ConsecutiveFailures: rep.ConsecutiveFailures,
			LastFailure:         rep.LastFailure,
			LastReclaimAt:       rep.LastReclaimAt,
			FreedBytes:          rep.FreedBytes,
			Truncated:           rep.Truncated,
			Workspaces:          []p.StorageEntry{},
		}
		for _, e := range rep.Entries {
			e := e
			e.CacheID = "" // an anonymous join key, never echoed back
			switch e.Kind {
			case p.StorageWorkspace:
				v.Workspaces = append(v.Workspaces, e)
			case p.StorageGoBuildCache:
				cache := e
				v.BuildCache = &cache
			default:
				v.Other = append(v.Other, e)
			}
		}
		out = append(out, v)
	}
	return out
}

// storageAlerts computes the issue's thresholds over the current view.
// Only facts the Runner proved — a confirmed-dead residue per the sweep's
// own decision order, never a bare mtime — feed the dead-residue alert, so
// an active or human-waiting Team is never misreported. Stale facts of
// any source never alert: an expired number is not evidence.
func storageAlerts(runners []runnerStorageView, summary storageSummary, scope *serverStorageScope, deploy *reclaimFact, git map[string]reclaimFact, now time.Time) []storageAlert {
	alerts := []storageAlert{}
	adminTotal := summary.TotalBytes
	for _, r := range runners {
		if r.Stale {
			continue
		}
		if r.BuildCache != nil && r.BuildCache.State == p.StorageMeasured && r.BuildCache.Bytes > thresholdBuildCache {
			alerts = append(alerts, storageAlert{Kind: "build_cache", Label: r.BuildCache.Label,
				Detail: measuredDetail(r.BuildCache.Bytes, thresholdBuildCache)})
		}
		for _, w := range r.Workspaces {
			if w.State == p.StorageMeasured && w.Bytes > thresholdWorkspace {
				alerts = append(alerts, storageAlert{Kind: "workspace", Label: w.Label,
					Detail: measuredDetail(w.Bytes, thresholdWorkspace)})
			}
			if w.ConfirmedDead && w.AgeSeconds > thresholdDeadSeconds {
				alerts = append(alerts, storageAlert{Kind: "dead_residue", Label: w.Label,
					Detail: p.Diagnostic(w.Reason)})
			}
		}
		if r.ConsecutiveFailures >= thresholdFailures {
			alerts = append(alerts, storageAlert{Kind: "reclaim_failures", Label: "runner " + r.ID[:4] + "…",
				Detail: p.Diagnostic(r.LastFailure), Scope: &storageScopeRef{Source: r.ID}})
		}
		if r.Disk.State == p.StorageMeasured {
			if r.Disk.TotalBytes > 0 {
				used := 100 * float64(r.Disk.TotalBytes-r.Disk.FreeBytes) / float64(r.Disk.TotalBytes)
				if used > thresholdDiskPct {
					alerts = append(alerts, storageAlert{Kind: "disk", Label: "disk space",
						Detail: "实测 " + fmtPct(used) + "，超过 80%", Scope: &storageScopeRef{Source: r.ID}})
				}
			}
			if r.Disk.InodesTotal > 0 {
				used := 100 * float64(r.Disk.InodesTotal-r.Disk.InodesFree) / float64(r.Disk.InodesTotal)
				if used > thresholdDiskPct {
					alerts = append(alerts, storageAlert{Kind: "disk", Label: "inodes",
						Detail: "实测 " + fmtPct(used) + "，超过 80%", Scope: &storageScopeRef{Source: r.ID}})
				}
			}
		}
	}
	// The admin-total threshold is claimed only by a measured, complete
	// total: an estimated number has never proven the breach. The detail
	// names the largest measured directory so the alert points at a
	// concrete object.
	if summary.TotalState == p.StorageMeasured && adminTotal > thresholdAdminTotal {
		detail := measuredDetail(adminTotal, thresholdAdminTotal)
		if largest := largestMeasuredDir(scope); largest != "" {
			detail += "（最大实测目录：" + largest + "）"
		}
		alerts = append(alerts, storageAlert{Kind: "admin_total", Label: "admin directory",
			Detail: detail})
	}
	if deploy != nil && !deploy.Stale && deploy.ConsecutiveFailures >= thresholdFailures {
		alerts = append(alerts, storageAlert{Kind: "reclaim_failures", Label: "deploy",
			Detail: p.Diagnostic(deploy.Reason)})
	}
	for project, f := range git {
		if !f.Stale && f.ConsecutiveFailures >= thresholdFailures {
			alerts = append(alerts, storageAlert{Kind: "reclaim_failures", Label: "git " + project,
				Detail: p.Diagnostic(f.Reason)})
		}
	}
	sort.Slice(alerts, func(a, b int) bool {
		if alerts[a].Kind != alerts[b].Kind {
			return alerts[a].Kind < alerts[b].Kind
		}
		return alerts[a].Label < alerts[b].Label
	})
	return alerts
}

func measuredDetail(got, threshold int64) string {
	return p.Diagnostic("实测 " + fmtGiB(got) + "，超过 " + fmtGiB(threshold))
}

// largestMeasuredDir names the largest measured directory of the server
// scope, for alerts that must point at a concrete object.
func largestMeasuredDir(scope *serverStorageScope) string {
	if scope == nil {
		return ""
	}
	label, best := "", int64(0)
	for _, d := range scope.Dirs {
		if d.State == p.StorageMeasured && d.Bytes > best {
			label, best = d.Label, d.Bytes
		}
	}
	return label
}

func fmtGiB(b int64) string {
	return trimFloat(float64(b)/(1<<30)) + " GiB"
}

func fmtPct(v float64) string {
	return trimFloat(v) + "%"
}

func trimFloat(v float64) string {
	// FormatFloat with -1 precision gives the shortest faithful decimal
	// form: 30 stays "30", 100 stays "100", 85.5 stays "85.5". The old
	// zero-stripping form erased trailing zeros from whole numbers (30
	// GiB rendered "3", 100% rendered "1"), inventing wrong numbers.
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if s == "" || s == "-" || s == "-0" {
		return "0"
	}
	return s
}

func jsonFloat(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// storageSnapshot assembles the whole view at one instant. Every source
// that can fail degrades into an honest note instead of a fake healthy
// number. The retention preview and runs are read-only and require no
// write; both Server copies and (when present) the artifact cleanup source
// are scanned once here.
func (s *Server) storageSnapshot(ctx context.Context, now time.Time) storageView {
	if ctx == nil {
		ctx = context.Background()
	}
	var notes []string
	runners := s.runnerStorageViews(now)
	deploy := s.readDeployFact(now)
	git := s.readGitFacts(now)

	s.storageMu.Lock()
	summary := s.storageSummaryLocked(now)
	s.loadTrendLocked()
	windowStart := storageDayStart(now).AddDate(0, 0, -6)
	trend := make([]trendPoint, 0, len(s.storageTrend))
	for _, tp := range s.storageTrend {
		if tp.At.After(now) || tp.At.Before(windowStart) {
			continue // only today and the previous six days are history
		}
		trend = append(trend, tp)
	}
	var scope *serverStorageScope
	if s.serverStorage != nil {
		c := *s.serverStorage
		c.Stale = now.Sub(c.At) > storageStaleAfter
		// Directory shares are global percentages of the unified total.
		// The slice is deep-copied first: two concurrent GETs must never
		// write into the same backing array.
		dirs := make([]storageDirFact, len(s.serverStorage.Dirs))
		copy(dirs, s.serverStorage.Dirs)
		c.Dirs = dirs
		if summary.TotalBytes > 0 {
			for i := range c.Dirs {
				if c.Dirs[i].State == p.StorageMeasured {
					c.Dirs[i].SharePct = 100 * float64(c.Dirs[i].Bytes) / float64(summary.TotalBytes)
				}
			}
		}
		scope = &c
	}
	corrupt := s.storageTrendCorrupt
	s.storageMu.Unlock()

	allocated, allocatedErr := s.loadStorageAllocated()
	inventory := storageInventoryWithGrowth(scope, now, allocated)
	budget := storageBudgetView(scope, now, allocated)

	if corrupt {
		notes = append(notes, "趋势历史文件损坏，按无历史展示") // a stated fault, no path, no raw error
	}

	days := map[string]bool{}
	for _, tp := range trend {
		days[tp.At.Format("2006-01-02")] = true
	}
	if len(days) < 7 {
		notes = append(notes, fmtInt(len(days))+" 个日历日的趋势，7 天未满按实际采集展示")
	}
	if scope == nil {
		notes = append(notes, "服务器目录占用尚未采集")
	} else if scope.Stale {
		notes = append(notes, "服务器目录占用已过期，等待下一轮采集")
	}
	for _, r := range runners {
		if r.Stale {
			notes = append(notes, "采集数据已过期（超过 35 分钟未上报）：runner "+r.ID[:4]+"…")
		}
		if r.AdminState == p.StorageUnknown {
			notes = append(notes, "运行目录占用不可用：runner "+r.ID[:4]+"…")
		}
	}
	if deploy == nil && len(git) == 0 {
		notes = append(notes, "尚无回收事实记录：回收与 Git 维护尚未运行或事实文件不可读")
	}
	batches := []p.CleanupBatch{}
	runs := []p.CleanupBatch{}
	if artifacts, ok := any(s).(artifactRetentionAPI); ok {
		if b := artifacts.ArtifactRetentionBatches(ctx); len(b) > 0 {
			batches = append(batches, b...)
		}
		if r := artifacts.ArtifactRetentionRunsAll(); len(r) > 0 {
			runs = append(runs, r...)
		}
	}
	if b, ok := s.copyRetentionBatch(now); ok {
		batches = append(batches, b)
	}
	copyRuns, copyHistoryUnavailable := s.CopyRetentionRuns()
	if copyHistoryUnavailable {
		notes = append(notes, "非产物副本回收记录损坏，按无记录展示")
	} else {
		runs = append(runs, copyRuns...)
	}
	sort.SliceStable(runs, func(a, b int) bool { return runs[a].At.Before(runs[b].At) })
	retention := &retentionView{At: now.UTC(), Batches: batches, Runs: runs}
	history, historyUnavailable := s.readStorageHistory(now)
	alerts := storageAlerts(runners, summary, scope, deploy, git, now)
	if alert := storageBudgetAlert(budget, now); alert != nil {
		alerts = append(alerts, *alert)
	}
	failures := s.storageFailures(ctx, now, scope, runners, runs)
	for _, failure := range failures {
		if failure.Scope.Source == "server" && (failure.Kind == storageFailureDiskPressure || failure.Kind == storageFailureInodePressure) {
			alerts = append(alerts, storageAlert{Kind: "disk", Label: failure.Kind,
				Detail: failure.Reason, Scope: &failure.Scope})
		}
	}
	if historyUnavailable || copyHistoryUnavailable || allocatedErr != nil || corrupt {
		failures = append(failures, storageFailureView{
			At: now.UTC(), Scope: storageScopeRef{Source: "server"}, Kind: storageFailureHistoryRead,
			Reason: "部分存储历史无法读取", SafeAction: "核对存储历史文件与访问权限",
		})
	}
	return storageView{
		GeneratedAt: now.UTC(),
		TotalBytes:  summary.TotalBytes,
		TotalState:  summary.TotalState,
		Runners:     runners,
		Server:      scope,
		Deploy:      deploy,
		Git:         git,
		Trend:       trend,
		Alerts:      alerts,
		Notes:       notes,
		Retention:   retention,
		Inventory:   inventory,
		LogBudget:   budget,
		Failures:    failures,
		History:     history,
	}
}

func fmtInt(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// serveStorage answers the authenticated read-only storage view. It reads
// the fact files and the trend, never writes anything, and marks the
// answer no-store like every other observation.
func (s *Server) serveStorage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.storageSnapshot(r.Context(), s.now()))
}

// initStorageState prepares the observation state; called from New.
func (s *Server) initStorageState() {
	s.storageReports = map[string]storageReportRecord{}
	s.storageCollectFirstWait = 30 * time.Second
	s.storageCollectInterval = 10 * time.Minute
}
