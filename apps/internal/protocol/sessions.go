package protocol

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Session records let a Runner reclaim a crashed team's stray model
// processes. The Team appends one record per spawned member process to the
// claim directory's process session log: the process group id (Setpgid makes
// the spawned pid its own group leader) plus the process's start marker.
// After the team is certainly gone — its spool lock is free and its claim
// directory is past the grace bound — the Runner kills only the recorded
// groups whose start marker still matches, so a reused pid is never
// mistaken for the stray session.
const SessionsFile = "process-sessions"

const legacySessionsFile = "sessions"

// LstatSessionLog locates the recovery log without following symlinks.
// Older claims used "sessions", now the directory for native CLI state.
func LstatSessionLog(dir string) (string, os.FileInfo, error) {
	path := filepath.Join(dir, SessionsFile)
	info, err := os.Lstat(path)
	if !os.IsNotExist(err) {
		return path, info, err
	}
	legacy := filepath.Join(dir, legacySessionsFile)
	info, legacyErr := os.Lstat(legacy)
	if legacyErr == nil && info.IsDir() {
		return path, nil, err
	}
	return legacy, info, legacyErr
}

// MigrateSessionLog is called by the claim writer before creating its
// process log or native session root. An existing log is moved whole so
// crash recovery can still identify processes recorded by an older Runner.
func MigrateSessionLog(dir string) error {
	path := filepath.Join(dir, legacySessionsFile)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || err == nil && info.IsDir() {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("legacy process session log is not a regular file")
	}
	dest := filepath.Join(dir, SessionsFile)
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("both legacy and current process session logs exist")
	}
	return os.Rename(path, dest)
}

type SessionRecord struct {
	Pgid    int
	Started string
}

func FormatSessionRecord(pgid int, started string) string {
	return fmt.Sprintf("pgid %d %s\n", pgid, started)
}

// ParseSessionRecords reads the record file: one "pgid <id> <started>"
// line per spawned session. Malformed lines are skipped — the file is
// best-effort crash-recovery data, never authoritative state.
func ParseSessionRecords(data []byte) []SessionRecord {
	var recs []SessionRecord
	for _, line := range strings.Split(string(data), "\n") {
		rest, ok := strings.CutPrefix(line, "pgid ")
		if !ok {
			continue
		}
		id, started, ok := strings.Cut(rest, " ")
		if !ok {
			continue
		}
		pgid, err := strconv.Atoi(id)
		if err != nil || pgid <= 1 {
			continue
		}
		recs = append(recs, SessionRecord{Pgid: pgid, Started: strings.TrimSpace(started)})
	}
	return recs
}
