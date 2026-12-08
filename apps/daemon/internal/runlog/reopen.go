package runlog

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"
)

type frameIdentity struct {
	Seq   uint64 `json:"source_seq"`
	Index uint32 `json:"source_index"`
}

// openRecoveredLog reads and appends through the same validated descriptor.
// The adopting owner is the sole writer by the time it opens the log.
func openRecoveredLog(ctx context.Context, scope *os.Root, name string) (*os.File, map[frameIdentity]struct{}, error) {
	info, err := scope.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("runlog: reopen trace %q: missing or not a regular file", name)
	}
	file, err := scope.OpenFile(name, os.O_RDWR|os.O_APPEND|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("runlog: open trace for recovery: %w", err)
	}
	framed, err := recoverFrames(ctx, file)
	if err != nil {
		_ = file.Close()
		return nil, nil, fmt.Errorf("runlog: recover trace: %w", err)
	}
	return file, framed, nil
}

func recoverFrames(ctx context.Context, file *os.File) (map[frameIdentity]struct{}, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}

	framed := make(map[frameIdentity]struct{})
	var completeBytes int64
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 0, 64*1024), maxRawLineBytes)
	scan.Split(completeLine)
	for scan.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := scan.Bytes()
		var identity frameIdentity
		if err := json.Unmarshal(line, &identity); err != nil {
			return nil, errors.New("invalid NDJSON trace record")
		}
		if identity.Seq != 0 {
			framed[identity] = struct{}{}
		}
		completeBytes += int64(len(line)) + 1
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if completeBytes < info.Size() {
		// A record is committed to the raw log only at its newline. Remove
		// the interrupted suffix so the next append starts a fresh record.
		if err := file.Truncate(completeBytes); err != nil {
			return nil, err
		}
	}
	return framed, nil
}
