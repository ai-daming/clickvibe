package server

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Valid member IDs include the reserved participants (lead, review, team).
// Event metadata shares the same short, single-token display boundary.
var snapshotWord = regexp.MustCompile(`^[0-9A-Za-z._-]{1,64}$`)

func snapshotText(text, token, password string) string {
	if !snapshotWord.MatchString(text) || claimKeyPattern.MatchString(text) ||
		p.Diagnostic(text) != text || carriesCredential(text, token, password) {
		return "[redacted]"
	}
	return text
}

func carriesCredential(text, token, password string) bool {
	for _, cred := range []string{token, password} {
		if cred != "" && (text == cred || len(cred) >= 4 && strings.Contains(text, cred)) {
			return true
		}
	}
	return false
}

// Keep every counter representable by Number.isSafeInteger in the console.
func displayCount(n int) int { return min(max(n, 0), 1<<53-1) }

// The snapshot is private to this request until its lease pointer is swapped.
// Only display metadata survives, never free-form command text or output.
func sanitizeSnapshot(snap *p.TeamSnapshot, token, password string) {
	snap.UsedSeconds = displayCount(snap.UsedSeconds)
	snap.LimitSeconds = displayCount(snap.LimitSeconds)
	snap.WatchdogSeconds = displayCount(snap.WatchdogSeconds)
	snap.RotateBytes = displayCount(snap.RotateBytes)
	members := snap.Members[:0]
	for _, m := range snap.Members {
		if m.ID == "" {
			continue
		}
		m.ID = snapshotText(m.ID, token, password)
		switch m.Role {
		case "lead", "worker", "reviewer":
		default:
			m.Role = ""
		}
		switch m.State {
		case "queued", "running", "idle", "stopped":
		default:
			m.State = ""
		}
		m.Activity = p.SafeActivity(p.Diagnostic(m.Activity))
		if carriesCredential(m.Activity, token, password) {
			m.Activity = ""
		}
		m.ElapsedSeconds = displayCount(m.ElapsedSeconds)
		m.IdleSeconds = displayCount(m.IdleSeconds)
		m.ContextBytes = displayCount(m.ContextBytes)
		m.Rotations = displayCount(m.Rotations)
		members = append(members, m)
	}
	snap.Members = members
}

// Renewal has already succeeded. Empty, legacy null, malformed or oversized
// bodies leave the last valid snapshot alone. Never hold the lease lock for I/O.
func (s *Server) setSnapshot(key string, body io.Reader, token, password string) {
	b, err := io.ReadAll(io.LimitReader(body, p.MaxSnapshotBytes+1))
	if err != nil || len(b) == 0 || len(b) > p.MaxSnapshotBytes {
		return
	}
	var snap p.TeamSnapshot
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if dec.Decode(&snap) != nil || snap.Members == nil || dec.Decode(new(any)) != io.EOF {
		return
	}
	sanitizeSnapshot(&snap, token, password)
	s.leases.Lock()
	l := s.active[key]
	if l == nil || !s.now().Before(l.Until) {
		s.leases.Unlock()
		return
	}
	l.snapshot, l.observed = &snap, s.now()
	if l.Started {
		s.progressChanged(l.Job.Project.Name, l.Job.Issue, true)
	} else {
		s.notifyEvents(l.Job.Project.Name, l.Job.Issue.ID)
	}
	s.leases.Unlock()
}
