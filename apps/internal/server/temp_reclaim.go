package server

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// Recovery of interrupted writes. atomicWrite leaves a marked .tmpwrite-*
// directory in the dedicated temp root, and an interrupted team archive
// leaves one in the artifacts root, only when the writer dies between
// Create and Rename; a live writer holds the marker's flock. Reclamation
// therefore only removes marked directories of this user that are
// strictly past 24 hours, match their marker, hold nothing unknown and
// are unlocked — legacy .write-* files, .artifact-* files and finished
// archive payloads carry no such evidence and are never touched. The
// artifacts root is scanned one level deep, so finished archives under
// their hash directories are never traversed. A failed reclamation keeps
// the residue for a later retry and reports phase, category and redacted
// cause in one bounded line, without blocking startup.

func tempNote(note string) {
	fmt.Fprintln(os.Stderr, "server temp:", note)
}

// reclaimTemp runs one reclamation round over the temp root and the
// artifacts root and reports the actual reclaimed count.
func (s *Server) reclaimTemp(now time.Time) int {
	n := tempwrite.Reclaim(filepath.Join(s.root, "tmp"), now, tempNote)
	n += tempwrite.Reclaim(filepath.Join(s.root, "artifacts"), now, tempNote)
	if n > 0 {
		fmt.Fprintf(os.Stderr, "server temp: reclaimed %d\n", n)
	}
	return n
}

// sweepTemp re-runs reclamation at most once an hour, so a long-running
// server that never restarts still reclaims residue that was younger
// than the window at startup. The hour reservation happens under tempMu;
// the lock is released before the filesystem scan so a slow reclamation
// never blocks the next round's reservation decision.
func (s *Server) sweepTemp() {
	s.tempMu.Lock()
	now := s.now()
	if !s.lastTemp.IsZero() && now.Sub(s.lastTemp) < time.Hour {
		s.tempMu.Unlock()
		return
	}
	s.lastTemp = now
	s.tempMu.Unlock()
	s.reclaimTemp(now)
}
