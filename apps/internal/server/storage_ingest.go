package server

// Ingest validation for the Runner storage report (#597): every field
// is re-checked here so nothing unbounded, out-of-order, future-dated,
// mislabelled or credential-shaped reaches the view or the trend.

import (
	"errors"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ingestStorage validates and records one Runner report. Unknown fields
// are refused by the exec decoder before this runs; here the shapes are
// re-checked so nothing unbounded, out-of-order, future-dated or
// credential-shaped reaches the view.
func (s *Server) ingestStorage(rep p.StorageReport) error {
	if !runnerIDPattern.MatchString(rep.ID) {
		return errors.New("runner id must be 16 lowercase hex characters")
	}
	if rep.At.IsZero() {
		return errors.New("report time must be present")
	}
	if rep.At.After(s.now().Add(storageClockSkew)) {
		return errors.New("report time is too far in the future")
	}
	if rep.AdminBytes < 0 || !storageStatePattern.MatchString(rep.AdminState) {
		return errors.New("admin bytes or state out of range")
	}
	if rep.ConsecutiveFailures < 0 {
		return errors.New("consecutive failures must not be negative")
	}
	if rep.FreedBytes != nil && *rep.FreedBytes < 0 {
		return errors.New("freed bytes must not be negative")
	}
	// The last reclaim time is a fact about the past: it may not sit in
	// the future relative to the report's own clock.
	if rep.LastReclaimAt != nil && (rep.LastReclaimAt.IsZero() || rep.LastReclaimAt.After(rep.At.Add(storageClockSkew))) {
		return errors.New("last reclaim time is zero or in the future")
	}
	// Causes are mapped onto the fixed enum, never rejected: a real
	// report whose redacted diagnostic carries separators must not fail
	// the whole collection.
	rep.LastFailure = storageCause(rep.LastFailure)
	if len(rep.Entries) > storageMaxEntries {
		return errors.New("too many entries")
	}
	seenCache := false
	for i, e := range rep.Entries {
		switch e.Kind {
		case p.StorageWorkspace, p.StorageTeamDiagnostics, p.StorageRuntimeOther:
		case p.StorageGoBuildCache:
			if seenCache {
				return errors.New("duplicate build cache entry")
			}
			seenCache = true
		default:
			return errors.New("unknown entry kind")
		}
		if !storageStatePattern.MatchString(e.State) {
			return errors.New("unknown entry state")
		}
		if e.Bytes < 0 || e.AgeSeconds < 0 {
			return errors.New("entry numbers must not be negative")
		}
		if e.EligibleAt != nil && e.EligibleAt.IsZero() {
			return errors.New("eligible_at must be a real time")
		}
		if e.EstimatedBytes != nil && *e.EstimatedBytes < 0 {
			return errors.New("estimated bytes must not be negative")
		}
		if !storageLabelOK(e.Kind, e.Label) {
			return errors.New("entry label does not match its kind's grammar")
		}
		// The cache id is an anonymous runner-shaped id or empty; a path,
		// a host name or any other text is refused.
		if e.CacheID != "" && !runnerIDPattern.MatchString(e.CacheID) {
			return errors.New("cache id must be a runner-shaped anonymous id or empty")
		}
		e.Reason = storageCause(e.Reason)
		rep.Entries[i] = e
	}
	if rep.Disk.State != p.StorageMeasured && rep.Disk.State != p.StorageUnknown {
		return errors.New("unknown disk state")
	}
	rep.Disk.Reason = storageCause(rep.Disk.Reason)
	if rep.Disk.State == p.StorageMeasured {
		if rep.Disk.TotalBytes > 0 && rep.Disk.FreeBytes > rep.Disk.TotalBytes {
			return errors.New("disk free exceeds total")
		}
		if rep.Disk.InodesTotal > 0 && rep.Disk.InodesFree > rep.Disk.InodesTotal {
			return errors.New("inodes free exceed total")
		}
	}

	now := s.now()
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	if prev, seen := s.storageReports[rep.ID]; seen && prev.At.After(rep.At) {
		return errors.New("report is older than the stored one")
	}
	if _, seen := s.storageReports[rep.ID]; !seen && len(s.storageReports) >= storageMaxRunners {
		// The registry is bounded, but a bounded registry must also
		// release expired facts: the stalest stale report makes room for
		// the new runner instead of wedging the registry shut.
		if victim := stalestExpiredLocked(s.storageReports, now); victim != "" {
			delete(s.storageReports, victim)
		} else {
			return errors.New("too many runners")
		}
	}
	s.storageReports[rep.ID] = rep
	return s.recordStorageTrendLocked(now)
}

// stalestExpiredLocked finds the oldest report that is past the stale
// bound; "" when none is expired. Called with storageMu held.
func stalestExpiredLocked(reports map[string]p.StorageReport, now time.Time) string {
	victim, oldest := "", time.Time{}
	for id, r := range reports {
		if now.Sub(r.At) <= storageStaleAfter {
			continue
		}
		if victim == "" || r.At.Before(oldest) {
			victim, oldest = id, r.At
		}
	}
	return victim
}

// storageLabelOK checks the per-kind label grammar. Labels are fixed
// display facts, never free text: workspaces are claim or session marks,
// the build cache and runtime-other labels are fixed names.
func storageLabelOK(kind, label string) bool {
	switch kind {
	case p.StorageWorkspace, p.StorageTeamDiagnostics:
		return storageWorkspaceLabelPattern.MatchString(label)
	case p.StorageGoBuildCache:
		return label == storageCacheLabel
	case p.StorageRuntimeOther:
		return label == storageRuntimeOtherLabel
	default:
		return storageOtherLabelPattern.MatchString(label)
	}
}
