package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// request IDs are stable UUIDs generated once per CLI operation and
// replayed across transport switches and retries.
func isRequestID(id string) bool {
	if id == "" {
		return false
	}
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

// hashRequest binds a request ID to its exact payload so a replayed or
// reused ID for a different command can never alias a previous outcome.
func hashRequest(req Request) string {
	stable := req
	stable.RequestID = ""
	data, err := json.Marshal(stable)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func taskHash(taskID string) string {
	sum := sha256.Sum256([]byte(taskID))
	return hex.EncodeToString(sum[:])[:16]
}

const (
	pendingPrefix = "pending-"
	donePrefix    = "done-"
)

// taskJournal is the durable at-most-once record for one task's mutating
// commands. An empty dir means memory-only mode (legacy temp endpoints).
type taskJournal struct {
	dir string
}

type pendingRecord struct {
	RequestID string `json:"request_id"`
	Payload   string `json:"payload"`
	Op        string `json:"op"`
}

type doneRecord struct {
	Payload  string   `json:"payload"`
	Response Response `json:"response"`
}

func (j taskJournal) pendingPath(id string) string {
	return filepath.Join(j.dir, pendingPrefix+id+".json")
}

func (j taskJournal) donePath(id string) string {
	return filepath.Join(j.dir, donePrefix+id+".json")
}

func (j taskJournal) readPending(id string) (pendingRecord, bool, error) {
	data, err := os.ReadFile(j.pendingPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return pendingRecord{}, false, nil
	}
	if err != nil {
		return pendingRecord{}, false, err
	}
	var rec pendingRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return pendingRecord{}, false, fmt.Errorf("worker: unreadable pending record: %w", err)
	}
	return rec, true, nil
}

func (j taskJournal) readDone(id string) (doneRecord, bool, error) {
	data, err := os.ReadFile(j.donePath(id))
	if errors.Is(err, os.ErrNotExist) {
		return doneRecord{}, false, nil
	}
	if err != nil {
		return doneRecord{}, false, err
	}
	var rec doneRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return doneRecord{}, false, fmt.Errorf("worker: unreadable completed record: %w", err)
	}
	return rec, true, nil
}

// writePending durably records the intent before any side effect. It
// fsyncs the file and its directory so a crash cannot lose the record.
func (j taskJournal) writePending(rec pendingRecord) error {
	if err := os.MkdirAll(j.dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	path := j.pendingPath(rec.RequestID)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	return syncDir(j.dir)
}

// finishPending atomically replaces the pending record with the complete
// response. On any write error the original pending record is preserved so
// the request stays in the explicit uncertainty state.
func (j taskJournal) finishPending(id string, rec doneRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := filepath.Join(j.dir, ".done-"+id+".tmp")
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, j.donePath(id)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := syncDir(j.dir); err != nil {
		return err
	}
	// Only drop the pending marker after the completed record is durable.
	if err := os.Remove(j.pendingPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(j.dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	return errors.Join(err, d.Close())
}

// redactToken keeps the worker context token out of any user-visible
// message, including dispatch errors echoed back to the Lead.
func redactToken(message, token string) string {
	if token == "" {
		return message
	}
	return replaceAll(message, token, "[redacted]")
}

func replaceAll(s, old, replacement string) string {
	return strings.ReplaceAll(s, old, replacement)
}
