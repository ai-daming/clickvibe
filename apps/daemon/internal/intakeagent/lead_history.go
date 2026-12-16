package intakeagent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

type leadJournal struct {
	owner           *leadTurn
	id, marker, sig string
}

func (l *leadTurn) journal(home, backend string, tools any) (*leadJournal, error) {
	if l == nil {
		return nil, nil
	}
	sub := "sessions"
	if backend == "claude" {
		sub = "projects"
	} else if backend != "codex" {
		return nil, os.ErrInvalid
	}
	raw, err := json.Marshal(tools)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	dir := filepath.Join(filepath.Dir(l.snap), backend)
	link := filepath.Join(home, sub)
	j := &leadJournal{owner: l, marker: filepath.Join(dir, "last"), sig: hex.EncodeToString(sum[:])}
	// An older ID may be bound to an admitted task. Only invalidate the
	// resume marker, never its native transcript.
	if b, e := os.ReadFile(j.marker); e == nil {
		_ = os.Remove(j.marker)
		if s, id, ok := strings.Cut(strings.TrimSuffix(string(b), "\n"), "\n"); ok && s == j.sig && id != "" && !strings.ContainsAny(id, "\r\n") {
			j.id = id
		}
	}
	target := filepath.Join(dir, sub)
	if err := os.MkdirAll(target, 0700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return nil, err
	}
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.Symlink(target, link); err != nil {
		return nil, err
	}
	return j, nil
}

func (j *leadJournal) save(id string) error {
	if j == nil {
		return nil
	}
	if id == "" || strings.ContainsAny(id, "\r\n") {
		return os.ErrInvalid
	}
	tmp := j.marker + ".tmp"
	if err := os.WriteFile(tmp, []byte(j.sig+"\n"+id+"\n"), 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, j.marker); err != nil {
		return err
	}
	j.id = id
	if j.owner != nil {
		j.owner.mu.Lock()
		j.owner.nativeID = id
		j.owner.mu.Unlock()
	}
	return nil
}
