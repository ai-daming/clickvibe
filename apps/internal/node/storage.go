package node

// Storage fact collection (#597). The collector walks the runtime root
// once with lstat semantics — symlinks are never followed — dedupes hard
// links by (device, inode), and classifies each claim workspace with the
// sweep's own facts: a held spool lock means a live team, the grace bound,
// the pending-events listing, the residue proof and the recorded-session
// check mean a team is still starting, still owed its log upload, or has
// unverified strays, and only the full conjunction proves a claim dead.
// mtime alone never decides anything, and the collector never creates
// anything: a lock check opens the existing lock file without O_CREATE.
// The report goes out asynchronously on its own exec route with the
// heartbeat's failure discipline: one bounded attempt per interval,
// failures logged once per episode, and no effect whatsoever on claiming,
// renewal or delivery.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	storageInterval  = 10 * time.Minute // matches the sweep cadence with headroom
	storageFirstWait = 30 * time.Second // let the first sweep finish before reporting
	storageTimeout   = 5 * time.Second  // each attempt's own bound

	// storageMaxEntries bounds the report's entry list: a runaway runtime
	// root must not turn one report into an unbounded document. The flag
	// Truncated says when the bound bit, and the build cache entry always
	// survives so its own threshold is never dropped.
	storageMaxEntries = 128

	// storageAlarmFailures is the consecutive-failed-rounds threshold: a
	// round crossing it is material in itself and wakes the reporter even
	// inside one ten-minute interval, so a recovery can never erase the
	// fact that the alarm fired.
	storageAlarmFailures = 3
)

// walkOf returns the collector's directory walker: the injected hook in
// tests, the real WalkDir in production.
func (c Config) walkOf() func(string, fs.WalkDirFunc) error {
	if c.walkOverride != nil {
		return c.walkOverride
	}
	return filepath.WalkDir
}

// startOf returns the collector's session-verification probe: the injected
// hook in tests, the real probe in production.
func (c Config) startOf() func(int) (string, error) {
	if c.startOverride != nil {
		return c.startOverride
	}
	return p.ProcessStart
}

// sweepFacts is the snapshot of one sweep round's structured outcome as it
// travels into the report: consecutive failed rounds, the last round's
// redacted failure line, and the bytes the most recent reclaiming round
// actually removed (HasFreed false means nothing was reclaimed yet, so
// freed_bytes stays null instead of inventing a zero).
type sweepFacts struct {
	Failures      int64
	LastFailure   string
	FreedBytes    int64
	HasFreed      bool
	LastReclaimAt *time.Time
}

// roundReclaim is one round's reclaim fact. Happened says the round
// reclaimed something; Known says its freed byte count was fully
// measurable — a tree still sharing an inode with a kept directory frees
// an unknowable amount, and that stays unknown, never a guess.
type roundReclaim struct {
	Happened bool
	Bytes    int64
	Known    bool
}

// storageFacts carries what the sweep loop knows and the collector cannot
// see from the filesystem alone. Accounting is per round: one sweep in
// which any reclamation failed is exactly one failed round — however many
// failure notes it produced — three consecutive failed rounds raise the
// alarm, and one clean round resets the count and clears the line.
type storageFacts struct {
	mu          sync.Mutex
	failures    int64
	lastFailure string
	freed       int64
	hasFreed    bool
	lastReclaim time.Time
	changed     chan struct{}
}

func (f *storageFacts) Changed() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changed == nil {
		f.changed = make(chan struct{}, 1)
	}
	return f.changed
}

// signal delivers one pending wake-up without ever blocking the sweep.
func (f *storageFacts) signal() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changed == nil {
		f.changed = make(chan struct{}, 1)
	}
	select {
	case f.changed <- struct{}{}:
	default:
	}
}

func newStorageFacts() *storageFacts {
	f := &storageFacts{}
	f.Changed() // the wake-up channel exists from the start
	return f
}

// endRound settles one sweep round's structured outcome. failed is the
// round's own fact from the sweep (never derived from note text): a clean
// round resets the consecutive count — a recovered sweep must clear the
// alarm — while a failed round carries the accumulated count onward.
// freed/reclaimed are the round's actual reclaim facts; unknown stays
// unknown.
func (f *storageFacts) endRound(failed bool, lastMsg string, rec roundReclaim) {
	f.mu.Lock()
	changed := false
	if failed {
		f.failures++
		if f.failures == 1 || f.failures == storageAlarmFailures {
			// The alarm starting and the round that reaches the alarm
			// threshold are both material: the third consecutive failure
			// can land inside one report interval and must not be
			// swallowed by a later recovery.
			changed = true
		}
		if lastMsg != "" && lastMsg != f.lastFailure {
			f.lastFailure = lastMsg
		}
	} else {
		if f.failures > 0 {
			changed = true // the recovery is material
		}
		f.failures = 0
		f.lastFailure = ""
	}
	if rec.Happened {
		f.lastReclaim = time.Now().UTC()
		if rec.Known {
			f.freed = rec.Bytes
			f.hasFreed = true
		} else {
			f.hasFreed = false // unknowable stays null, never a guess
		}
		changed = true
	}
	f.mu.Unlock()
	if changed {
		f.signal()
	}
}

// snapshot renders the facts the report carries right now, consistent as
// of one instant.
func (f *storageFacts) snapshot() sweepFacts {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := sweepFacts{
		Failures:    f.failures,
		LastFailure: f.lastFailure,
		FreedBytes:  f.freed,
		HasFreed:    f.hasFreed,
	}
	if !f.lastReclaim.IsZero() {
		at := f.lastReclaim
		s.LastReclaimAt = &at
	}
	return s
}

// collectStorage measures everything the report carries. now is injectable
// for tests; facts are the sweep round's structured outcome.
func collectStorage(cfg Config, now time.Time, facts sweepFacts) p.StorageReport {
	rep := p.StorageReport{
		ID:                  RunnerID(cfg.Runtime),
		At:                  now.UTC(),
		AdminState:          p.StorageMeasured,
		Disk:                p.StorageDisk{State: p.StorageUnknown},
		ConsecutiveFailures: int(facts.Failures),
		LastFailure:         facts.LastFailure,
	}
	if facts.HasFreed {
		freed := facts.FreedBytes
		rep.FreedBytes = &freed
	}
	rep.LastReclaimAt = facts.LastReclaimAt
	entries, err := os.ReadDir(cfg.Runtime)
	if err != nil {
		rep.AdminState = p.StorageUnknown
		rep.Entries = nil
		rep.AdminBytes = 0
		if rep.LastFailure == "" {
			rep.LastFailure = redact(cfg.Runtime, err)
		}
		rep.Disk = diskFacts(cfg.Runtime)
		return rep
	}
	grace := sweepGrace(cfg)
	seen := map[string]bool{}                 // "dev/ino" of every counted file
	inodeTops := map[string]map[string]bool{} // inode -> top-level dirs holding it
	claimSizes := map[string]int64{}
	walkedClaims := map[string]bool{} // claims whose subtree the walk fully covered
	var total int64
	var hardFail error                 // a failure outside any claim poisons the whole report
	failedClaims := map[string]error{} // every claim whose subtree could not be fully read
	var degraded bool                  // a claim subtree was skipped: the total undercounts

	// nonClaimHolder marks inodes held by runtime top-level payload
	// outside any claim, so a claim sharing such an inode is detected
	// without ever writing into a nil map.
	const nonClaimHolder = "\x00runtime-top"

	add := func(fi os.FileInfo, claim string) {
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			total += fi.Size()
			claimSizes[claim] += fi.Size()
			return
		}
		id := fileKey(st)
		holder := claim
		if holder == "" {
			holder = nonClaimHolder
		}
		// Only nlink>1 inodes are recorded: a unique inode cannot be
		// shared, and keeping the map tiny avoids any per-claim scan over
		// every file of the tree.
		if st.Nlink > 1 {
			if tops, dup := inodeTops[id]; dup {
				// Show the whole cache even when a claim hard-links its
				// objects. The administrative total counts the inode once.
				if holder == gitCacheDir && !tops[holder] {
					claimSizes[holder] += fi.Size()
				}
				tops[holder] = true
				return
			}
			inodeTops[id] = map[string]bool{holder: true}
		}
		if seen[id] {
			return
		}
		seen[id] = true
		total += fi.Size()
		claimSizes[claim] += fi.Size()
	}
	walkErr := cfg.walkOf()(cfg.Runtime, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Degrade only what could not be read: a claim's unreadable
			// subtree makes that one claim unknown, anything outside every
			// claim invalidates the whole measured total.
			rel, rerr := filepath.Rel(cfg.Runtime, path)
			top := path
			if rerr == nil {
				top = rel
			}
			if i := strings.IndexByte(top, filepath.Separator); i >= 0 {
				top = top[:i]
			}
			if validClaimName(top) {
				failedClaims[top] = fmt.Errorf("walk failed: %w", err)
				degraded = true
				return fs.SkipDir
			}
			hardFail = err
			return err
		}
		if !d.Type().IsRegular() {
			return nil // symlinks, sockets and the like are never followed
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(cfg.Runtime, path)
		if err != nil {
			return err
		}
		top := rel
		if i := strings.IndexByte(rel, filepath.Separator); i >= 0 {
			top = rel[:i]
			if !validClaimName(top) && top != gitCacheDir {
				top = ""
			}
		} else if !validClaimName(top) {
			top = ""
		}
		if top != "" {
			walkedClaims[top] = true
		}
		add(fi, top)
		return nil
	})
	// The walk's own return value is a fact too: a walk that gives up
	// outside the callback invalidates the total like any other failure.
	if walkErr != nil && hardFail == nil {
		hardFail = walkErr
	}

	switch {
	case hardFail != nil:
		rep.AdminState = p.StorageUnknown
		rep.AdminBytes = 0
		if rep.LastFailure == "" {
			// The fixed collection-fault category stays readable while the
			// redacted IO original rides along in the report JSON.
			rep.LastFailure = "walk failed: " + redact(cfg.Runtime, hardFail)
		}
		rep.Entries = claimEntries(cfg, cfg.Runtime, entries, nil, nil, now, grace, nil)
	case degraded:
		rep.AdminState = p.StorageEstimated // the walk is partial: the total undercounts
		rep.AdminBytes = total
		rep.Entries = claimEntries(cfg, cfg.Runtime, entries, claimSizes, inodeTops, now, grace, failedClaims)
	default:
		rep.AdminBytes = total
		rep.Entries = claimEntries(cfg, cfg.Runtime, entries, claimSizes, inodeTops, now, grace, nil)
	}
	rep.Entries = append(rep.Entries, diagnosticsEntries(cfg, now)...)
	for _, dir := range entries {
		if dir.Name() != gitCacheDir || !dir.IsDir() {
			continue
		}
		cache := p.StorageEntry{
			Label: p.StorageGitCacheLabel, Kind: p.StorageGitCache,
			State: p.StorageMeasured, Bytes: claimSizes[gitCacheDir], CountedInAdmin: true,
		}
		if hardFail != nil {
			cache.State, cache.Bytes = p.StorageUnknown, 0
		} else if claimsSharing(gitCacheDir, inodeTops) {
			cache.State = p.StorageEstimated
		}
		rep.Entries = append([]p.StorageEntry{cache}, rep.Entries...)
		break
	}

	// The managed Go build cache, when configured and owned. It is put in
	// front of the workspaces so the truncation bound below can never
	// drop it: its own threshold must always survive.
	cacheEntry := managedCacheEntry(cfg, rep.ID)
	if cacheEntry.Kind != "" {
		rep.Entries = append([]p.StorageEntry{cacheEntry}, rep.Entries...)
	}

	// Cap the entry list. The flag says when the bound bit.
	if len(rep.Entries) > storageMaxEntries {
		rep.Entries = rep.Entries[:storageMaxEntries]
		rep.Truncated = true
	}

	// Disk facts come from the runtime root's own filesystem.
	rep.Disk = diskFacts(cfg.Runtime)
	return rep
}

// sharesInodes is unused directly; per-claim sharing is decided by
// claimsSharing. Kept out.

// redact renders one bounded diagnostic without disclosing absolute paths:
// every occurrence of the runtime root in the cause is replaced by a fixed
// label before the single-line redaction.
func redact(runtime string, err error) string {
	return p.Diagnostic(strings.ReplaceAll(err.Error(), runtime, "[runtime]"))
}

// diskFacts samples the filesystem holding path; a failed sample stays
// unknown with its cause instead of inventing zeros.
func diskFacts(path string) p.StorageDisk {
	st, err := statfsOf(path)
	if err != nil {
		// The fixed collection-fault category stays readable while the
		// redacted IO original rides along in the report JSON.
		return p.StorageDisk{State: p.StorageUnknown, Reason: "statfs failed: " + redact(path, err)}
	}
	return st
}

// statfsOf samples the filesystem holding path; a Go type so the report's
// JSON stays uint-exact on both platforms.
func statfsOf(path string) (p.StorageDisk, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return p.StorageDisk{}, err
	}
	return p.StorageDisk{
		State:       p.StorageMeasured,
		TotalBytes:  uint64(st.Blocks) * uint64(st.Bsize),
		FreeBytes:   uint64(st.Bavail) * uint64(st.Bsize),
		InodesTotal: uint64(st.Files),
		InodesFree:  uint64(st.Ffree),
	}, nil
}

// claimEntries renders one workspace entry per claim directory. A claim's
// own size is measured when its subtree was fully walked and none of its
// inodes is shared with another top-level directory; shared inodes make
// the per-claim sum estimated, while the report's deduplicated admin total
// stays the authoritative measured number. Death is decided with the
// sweep's own facts only. failedClaims, when set, degrades each named claim
// to unknown with the walk's cause.
func claimEntries(cfg Config, runtime string, entries []os.DirEntry, sizes map[string]int64, inodeTops map[string]map[string]bool, now time.Time, grace time.Duration, failedClaims map[string]error) []p.StorageEntry {
	out := []p.StorageEntry{}
	for _, e := range entries {
		if !e.IsDir() || !validClaimName(e.Name()) {
			continue
		}
		dir := filepath.Join(runtime, e.Name())
		entry := p.StorageEntry{
			// The label is the run's session marker, never a claim
			// prefix: the claim name is a credential, RunSession is its
			// one-way bounded derivation.
			Label: "session#" + p.RunSession(e.Name()),
			Kind:  p.StorageWorkspace,
			State: p.StorageMeasured,
			Bytes: sizes[e.Name()],
		}
		if info, err := e.Info(); err == nil {
			entry.AgeSeconds = int64(now.Sub(info.ModTime()) / time.Second)
			if entry.AgeSeconds < 0 {
				entry.AgeSeconds = 0
			}
		}
		if cause, ok := failedClaims[e.Name()]; ok {
			entry.State = p.StorageUnknown
			entry.Reason = redact(runtime, cause)
			entry.ConfirmedDead = false
			out = append(out, entry)
			continue
		}
		// Cross-claim inode sharing makes only the shared per-claim sums
		// estimated; a claim with no sharing keeps its measured size.
		if claimsSharing(e.Name(), inodeTops) {
			entry.State = p.StorageEstimated
		}
		facts := classifyClaimDetailed(cfg, dir, now, grace)
		entry.ConfirmedDead = facts.dead
		if facts.reason != "" {
			entry.Reason = facts.reason
		}
		if facts.eligibleAt != nil && entry.State != p.StorageUnknown {
			eligible := *facts.eligibleAt
			entry.EligibleAt = &eligible
			est := entry.Bytes
			if facts.dead && facts.logBytes > 0 {
				// The diagnostics are preserved out of the workspace, not
				// released: the preview estimates only what removal frees.
				if est > facts.logBytes {
					est -= facts.logBytes
				} else {
					est = 0
				}
			}
			entry.EstimatedBytes = &est
		}
		out = append(out, entry)
	}
	return out
}

// claimsSharing reports whether this top-level directory holds any inode
// that another top-level directory also holds.
func claimsSharing(top string, inodeTops map[string]map[string]bool) bool {
	for _, tops := range inodeTops {
		if len(tops) > 1 && tops[top] {
			return true
		}
	}
	return false
}

// classifyClaim mirrors the sweep's decision order exactly, and never
// creates anything: the lock check opens the existing lock file without
// O_CREATE, so an undecided lockless directory is left exactly as it was.
// A held spool lock means a live team (active or waiting); the grace bound
// means a team may still be starting; unarchived pending events mean the
// drain still owns the directory; and a lockless directory is only dead
// when the sweep's own residue proof confirms pure read-only module-cache
// residue — never from mtime alone. A recorded session group that is live
// or cannot be verified keeps the claim alive in every case.
type claimFacts struct {
	dead       bool
	reason     string
	eligibleAt *time.Time
	logBytes   int64
}

// classifyClaim mirrors the sweep's decision order and keeps its two-value
// form for callers that only need death and reason.
func classifyClaim(cfg Config, dir string, now time.Time, grace time.Duration) (dead bool, reason string) {
	f := classifyClaimDetailed(cfg, dir, now, grace)
	return f.dead, f.reason
}

// classifyClaimDetailed is the shared sweep/collector classification with
// the preview's reliable earliest reclaim time. A claim directory with no
// trustworthy timestamp is kept rather than aged out by a bogus old mtime.
// A dead workspace's recognized diagnostics are validated here because the
// sweep refuses to delete the claim when it cannot preserve them.
func classifyClaimDetailed(cfg Config, dir string, now time.Time, grace time.Duration) claimFacts {
	info, err := os.Lstat(dir)
	if err != nil {
		return claimFacts{reason: "directory unreadable"}
	}
	mt := info.ModTime()
	if !reliableRetentionTime(mt, now) {
		return claimFacts{reason: claimReasonNoTime}
	}
	graceAt := func() *time.Time {
		t := mt.Add(grace).UTC()
		return &t
	}
	inGrace := now.Sub(mt) < grace
	spool := filepath.Join(dir, "spool.lock")
	fi, err := os.Lstat(spool)
	if errors.Is(err, os.ErrNotExist) {
		if inGrace {
			return claimFacts{reason: "inside the startup grace bound", eligibleAt: graceAt()}
		}
		if !validateResidue(dir) {
			return claimFacts{reason: "lockless directory is not proven read-only residue"}
		}
		if straySessionsUnresolved(cfg, dir) {
			return claimFacts{reason: "recorded session groups are live or unverifiable"}
		}
		return claimFacts{dead: true, reason: "lockless pure module-cache residue past the grace bound", eligibleAt: graceAt()}
	}
	if err != nil {
		return claimFacts{reason: "spool lock unreadable"}
	}
	if !fi.Mode().IsRegular() {
		return claimFacts{reason: "spool lock is not a regular file"}
	}
	if inGrace {
		// A live holder inside the grace window still has no reliable
		// future end, so it gets no eligibility preview.
		if held, herr := lockHeld(spool); herr == nil && !held {
			return claimFacts{reason: "inside the startup grace bound", eligibleAt: graceAt()}
		}
		return claimFacts{reason: "inside the startup grace bound"}
	}
	held, err := lockHeld(spool)
	if err != nil {
		return claimFacts{reason: "spool lock unusable"}
	}
	if held {
		return claimFacts{reason: "spool lock held: live team (active or waiting)"}
	}
	inside, err := os.ReadDir(dir)
	if err != nil {
		return claimFacts{reason: "directory listing unreadable"}
	}
	for _, de := range inside {
		if pendingEntry(de.Name()) {
			return claimFacts{reason: "unarchived pending events"}
		}
	}
	if straySessionsUnresolved(cfg, dir) {
		return claimFacts{reason: "recorded session groups are live or unverifiable"}
	}
	artifactStatus, _ := confirmClaimArtifacts(dir)
	switch artifactStatus {
	case artifactCopyUnconfirmed:
		return claimFacts{reason: claimReasonArtifactsUnconfirmed}
	case artifactCopyCorrupt:
		return claimFacts{reason: claimReasonArtifactsCorrupt}
	}
	_, logBytes, diagErr := claimDiagnostics(dir)
	if diagErr != nil {
		return claimFacts{reason: diagReasonClaimUnusable}
	}
	return claimFacts{dead: true, reason: claimReasonDead, eligibleAt: graceAt(), logBytes: logBytes}
}

// lockHeld reports whether an existing spool lock file is currently flocked
// by a live team. The file is opened without O_CREATE: a missing or
// non-regular lock is an error for the caller to phrase, never a file this
// collector creates. The lock is released immediately by closing.
func lockHeld(spool string) (bool, error) {
	f, err := os.OpenFile(spool, os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// straySessionsUnresolved reports whether a claim's recorded session groups
// are live or cannot be verified — the sweep's own session facts, so a
// stray process outliving its team keeps the claim alive in the report.
// Anything unreadable, torn or special counts as unresolved.
func straySessionsUnresolved(cfg Config, dir string) bool {
	return straySessionsLive(dir, claimLabel(filepath.Base(dir)), func(string) {}, cfg.startOf())
}

// managedCacheEntry measures the managed Go build cache. Only a cache that
// resolves as managed — never an inherited GOCACHE, which is user property
// — and whose ownership the gocache rules prove read-only is reported; an
// unmanaged or unproven cache stays out of the report entirely. A cache
// nested under the runtime root is still reported with its own measured
// size — its own threshold applies — and explicitly marked as already
// counted inside admin_bytes.
func managedCacheEntry(cfg Config, runner string) p.StorageEntry {
	layout, err := gocache.Resolve(os.Getenv("GOCACHE"), cfg.GoBuildCache)
	if err != nil || !layout.Managed || layout.Path == "" {
		return p.StorageEntry{}
	}
	entry := p.StorageEntry{
		Label:   "go build cache",
		Kind:    p.StorageGoBuildCache,
		State:   p.StorageMeasured,
		CacheID: cacheID(layout.Path),
	}
	if under(layout.Path, cfg.Runtime) {
		entry.CountedInAdmin = true
	}
	if _, err := os.Lstat(layout.Path); err != nil {
		// A managed cache that does not exist yet is reported missing with
		// its cause, never invented.
		entry.State = p.StorageMissing
		entry.Reason = "the configured build cache path does not exist"
		return entry
	}
	if err := layout.Owned(); err != nil {
		// Ownership unproven (foreign, unmarked, or reachable only through
		// a link): the cache is never adopted into the report.
		return p.StorageEntry{}
	}
	var total int64
	err = cfg.walkOf()(layout.Path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		total += fi.Size()
		return nil
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			entry.State = p.StorageMissing
			entry.Reason = "the configured build cache path does not exist"
			return entry
		}
		entry.State = p.StorageUnknown
		entry.Reason = redact(layout.Path, err)
		return entry
	}
	entry.Bytes = total
	if info, err := os.Stat(layout.Path); err == nil {
		entry.AgeSeconds = int64(time.Now().Sub(info.ModTime()) / time.Second)
		if entry.AgeSeconds < 0 {
			entry.AgeSeconds = 0
		}
	}
	return entry
}

// cacheID is a stable anonymous id for one cache path on one host — the
// same derivation as the runner id, so the same path maps to the same id
// across restarts without ever disclosing the path.
func cacheID(path string) string { return RunnerID(path) }

// under reports whether path is the root itself or lives below it, without
// touching the filesystem and without following symlinks.
func under(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// fileKey identifies one inode across the walk so hard links are counted
// once. The decimal rendering keeps every bit: a rune conversion would
// collapse large inode numbers into one replacement character.
func fileKey(st *syscall.Stat_t) string {
	return strconv.FormatUint(uint64(st.Dev), 10) + ":" + strconv.FormatUint(uint64(st.Ino), 10)
}

// sendStorageReport collects once and posts the result on the storage
// route. The response body is ignored: acceptance is the Server's problem,
// a failure is one bounded line. Before the report leaves the node, every
// free-text reason is bound to its fixed safe classification: claim
// labels, redacted IO originals and paths stay on the node, and only the
// known protective categories travel in the report JSON.
func sendStorageReport(ctx context.Context, c *Client, cfg Config, facts sweepFacts) error {
	rep := collectStorage(cfg, time.Now(), facts)
	// One storage loop sends reports serially. A wall-clock correction
	// after wake must not make newer measurements look out of order.
	if !rep.At.After(c.storageAt) {
		rep.At = c.storageAt.Add(time.Nanosecond)
	}
	c.storageAt = rep.At
	rep.LastFailure = storageReasonClass(rep.LastFailure)
	rep.Disk.Reason = storageReasonClass(rep.Disk.Reason)
	for i := range rep.Entries {
		rep.Entries[i].Reason = storageReasonClass(rep.Entries[i].Reason)
	}
	return c.send(ctx, "storage", rep, nil, false)
}

// nodeFixedReasons are the collector's own fixed phrases: exactly these
// texts, with no variable part, are safe to send verbatim.
var nodeFixedReasons = map[string]bool{
	"directory unreadable":                                    true,
	"inside the startup grace bound":                          true,
	"lockless directory is not proven read-only residue":      true,
	"recorded session groups are live or unverifiable":        true,
	"lockless pure module-cache residue past the grace bound": true,
	"spool lock unreadable":                                   true,
	"spool lock is not a regular file":                        true,
	"spool lock unusable":                                     true,
	"spool lock held: live team (active or waiting)":          true,
	"directory listing unreadable":                            true,
	"unarchived pending events":                               true,
	"the configured build cache path does not exist":          true,
	"walk failed":                   true,
	"statfs failed":                 true,
	"reclaim failed":                true,
	claimReasonDead:                 true,
	claimReasonNoTime:               true,
	diagReasonWithin:                true,
	diagReasonPast:                  true,
	diagReasonNoTime:                true,
	diagReasonRootInvalid:           true,
	diagReasonEntryInvalid:          true,
	diagReasonUnverifiable:          true,
	diagReasonClaimUnusable:         true,
	diagReasonKeyFactsKept:          true,
	diagReasonContentUnknown:        true,
	claimReasonArtifactsUnconfirmed: true,
	claimReasonArtifactsCorrupt:     true,
}

// storageReasonClass binds one report reason onto its fixed safe
// classification. The known fixed phrases pass verbatim; the collection
// faults keep their classification while the redacted IO original after
// the colon stays on the node; a sweep failure line starting with the
// reclaim label becomes the fixed reclaim classification; anything else
// — text that could carry a claim, a path or a raw cause — degrades to
// the fixed collection fault.
func storageReasonClass(raw string) string {
	if raw == "" || nodeFixedReasons[raw] {
		return raw
	}
	for _, class := range []string{"walk failed", "statfs failed"} {
		if strings.HasPrefix(raw, class+":") {
			return class
		}
	}
	if strings.HasPrefix(raw, "reclaim claim#") {
		return "reclaim failed"
	}
	return "collection failed"
}

// storageLoop reports until ctx is done, on its own cadence and its own
// route, and immediately on a material fact change — a failed sweep
// round, a recovery, an actual reclaim — so a ten-minute cadence can
// never swallow the third consecutive failure or the recovery. It never
// touches the claim loop, the heartbeat or the spool.
func storageLoop(ctx context.Context, c *Client, cfg Config, facts *storageFacts, logger *slog.Logger) {
	storageLoopWith(ctx, c, cfg, facts, logger, storageFirstWait, storageInterval)
}

func storageLoopWith(ctx context.Context, c *Client, cfg Config, facts *storageFacts, logger *slog.Logger, firstWait, interval time.Duration) {
	timer := time.NewTimer(firstWait)
	defer timer.Stop()
	logged := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-facts.Changed():
		case <-timer.C:
		}
		attempt, cancel := context.WithTimeout(ctx, storageTimeout)
		err := sendStorageReport(attempt, c, cfg, facts.snapshot())
		cancel()
		if ctx.Err() != nil {
			return
		}
		if c.reportFault != nil {
			c.reportFault("storage report", err)
		}
		if err != nil {
			if !logged {
				logger.Warn("storage report", "err", err)
				logged = true
			}
		} else {
			logged = false
		}
		timer.Reset(interval)
	}
}

// CollectStorageSnapshot is the read-only storage collection entry
// point shared with the Server's end-to-end verification: it runs the
// same collection as the reporting loop, takes no injected hook and
// writes nothing.
func CollectStorageSnapshot(cfg Config, now time.Time, failures int64, lastFailure string) p.StorageReport {
	return collectStorage(cfg, now, sweepFacts{Failures: failures, LastFailure: lastFailure})
}
