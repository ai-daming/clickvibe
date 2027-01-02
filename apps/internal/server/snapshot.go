package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"regexp"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Valid member IDs include the reserved participants (lead, review, team).
// Event metadata shares the same short, single-token display boundary.
var snapshotWord = regexp.MustCompile(`^[0-9A-Za-z._-]{1,64}$`)

// Model/provider labels are also single tokens, but keep the provider/model
// and Ollama-style tag punctuation already present in modelLabel.
var snapshotLabel = regexp.MustCompile(`^[0-9A-Za-z._:/-]{1,128}$`)

func snapshotText(text, token, password string) string {
	if !snapshotWord.MatchString(text) || containsClaimKey(text) ||
		p.Diagnostic(text) != text || carriesCredential(text, token, password) {
		return "[redacted]"
	}
	return text
}

// cleanSnapshotWord keeps an optional snapshot identifier only when it is
// already a safe single token; an invalid or credential-shaped value is
// omitted instead of replaced with a redaction marker.
func cleanSnapshotWord(text, token, password string) string {
	if text == "" || snapshotText(text, token, password) != text {
		return ""
	}
	return text
}

// cleanSnapshotLabel keeps an optional model/provider observation only when
// it is already a bounded, credential-free label. Redaction is omission: a
// partially redacted model name would itself become a fabricated identity.
func cleanSnapshotLabel(text, token, password string) string {
	if text == "" || !snapshotLabel.MatchString(text) || containsClaimKey(text) ||
		p.Diagnostic(text) != text || carriesCredential(text, token, password) {
		return ""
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

// carriesCredentialExact is the write-side guard's form: any non-empty
// configured credential, however short, embedded in the text is refused.
// carriesCredential above keeps a 4-character floor because it gates whole
// free-form snapshot words, where a shorter substring match would over-
// redact unrelated content; a configured path guard has no such concern.
func carriesCredentialExact(text string, creds ...string) bool {
	for _, cred := range creds {
		if cred != "" && strings.Contains(text, cred) {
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
	snap.Session = cleanSnapshotWord(snap.Session, token, password)
	snap.Instance = cleanSnapshotWord(snap.Instance, token, password)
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
		m.Model = cleanSnapshotLabel(m.Model, token, password)
		m.Provider = cleanSnapshotLabel(m.Provider, token, password)
		m.ElapsedSeconds = displayCount(m.ElapsedSeconds)
		m.IdleSeconds = displayCount(m.IdleSeconds)
		m.ContextBytes = displayCount(m.ContextBytes)
		m.Rotations = displayCount(m.Rotations)
		members = append(members, m)
	}
	snap.Members = members
}

// decodeSnapshot reads the optional tick body best-effort: empty, legacy
// null, malformed or oversized bodies return nil and leave the last valid
// state alone. The caller never holds the lease lock during this read.
func decodeSnapshot(body io.Reader, token, password string) *p.TeamSnapshot {
	b, err := io.ReadAll(io.LimitReader(body, p.MaxSnapshotBytes+1))
	if err != nil || len(b) == 0 || len(b) > p.MaxSnapshotBytes {
		return nil
	}
	var snap p.TeamSnapshot
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if dec.Decode(&snap) != nil || snap.Members == nil || dec.Decode(new(any)) != io.EOF {
		return nil
	}
	sanitizeSnapshot(&snap, token, password)
	return &snap
}

// mergeBinding folds one accepted Runner snapshot into a lease candidate's
// ever-observed member identity binding. The caller clones the binding
// maps before handing the candidate over. The tick is
// the authenticated Runner's roster assertion; the request's board fields
// are never consulted here. A member id the sanitizer redacted carries no
// trustworthy shape, so it never binds, and the first registered role is
// canonical: a later snapshot can add new members but can never overwrite
// an already-bound member's role. It reports whether the binding changed.
func mergeBinding(l *lease, snap *p.TeamSnapshot) bool {
	changed := false
	for _, m := range snap.Members {
		if rememberMember(l, m.ID, m.Role) {
			changed = true
		}
	}
	return changed
}

// Renewal has already succeeded. Empty, legacy null, malformed or oversized
// bodies leave the last valid snapshot and binding alone. The body is read
// and decoded before acquiring the claim writer. If binding persistence
// fails, retain the previous snapshot and log the error. The renewal
// already succeeded.
func (s *Server) setSnapshot(key string, body io.Reader, token, password string) {
	snap := decodeSnapshot(body, token, password)
	if snap == nil {
		return
	}
	unlock := s.lockLeaseWrite(key)
	defer unlock()
	cur, ok := s.leaseSnapshot(key)
	if !ok || cur.Released || !s.now().Before(cur.Until) {
		return
	}
	n := cloneLeaseBindings(cur)
	n.snapshot, n.observed = snap, s.now()
	if mergeBinding(&n, snap) {
		if err := s.saveLease(&n); err != nil {
			slog.Error("board binding persist failed", "session", p.RunSession(key), "err", strings.ReplaceAll(Safe(err), key, "[claim]"))
			return
		}
	} else {
		// The snapshot is memory-only when no binding changed.
		s.publishLease(&n)
	}
	if n.Started {
		s.progressChanged(n.Job.Project.Name, n.Job.Issue, true)
	} else {
		s.notifyEvents(n.Job.Project.Name, n.Job.Issue.ID)
	}
}

// bindSnapshot folds one explicit registration push into the binding
// without replacing the displayed tick snapshot: the synchronous
// member-registration push exists to establish identity before a session
// starts, not to publish a pre-session observation as the live team status.
func (s *Server) bindSnapshot(key string, body io.Reader, token, password string) {
	snap := decodeSnapshot(body, token, password)
	if snap == nil {
		return
	}
	unlock := s.lockLeaseWrite(key)
	defer unlock()
	cur, ok := s.leaseSnapshot(key)
	if !ok || cur.Released || !s.now().Before(cur.Until) {
		return
	}
	n := cloneLeaseBindings(cur)
	if !mergeBinding(&n, snap) {
		return
	}
	// Another registration push can retry a failed binding write.
	if err := s.saveLease(&n); err != nil {
		slog.Error("board binding persist failed", "session", p.RunSession(key), "err", strings.ReplaceAll(Safe(err), key, "[claim]"))
	}
}
