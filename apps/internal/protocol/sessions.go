package protocol

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Session records let a Runner reclaim a crashed team's stray model
// processes. The Team appends one record per spawned member process to the
// claim directory's "sessions" file: the process group id (Setpgid makes
// the spawned pid its own group leader) plus the process's start marker.
// After the team is certainly gone — its spool lock is free and its claim
// directory is past the grace bound — the Runner kills only the recorded
// groups whose start marker still matches, so a reused pid is never
// mistaken for the stray session.
const SessionsFile = "sessions"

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

// ProcessStart renders the one start marker both sides compare: the ps
// lstart string, stable for a process's whole life on macOS and Linux and
// rendered identically by the same host. An error means the process is
// gone or unreadable; the caller then leaves the group alone.
func ProcessStart(pid int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
