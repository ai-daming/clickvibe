package server

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const (
	storageHistoryDirName   = "storage-history"
	storageHistoryViewLimit = 100
	storageHistoryTimeName  = "20060102T150405.000000000"
)

var storageBatchID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

type storageHistoryState struct {
	pending       map[string]storageHistoryEvent
	reclaimWrites map[string]storageFailureView
	trendWrite    *storageFailureView
	process       *storageFailureView
	processUpdate *storageProcessUpdate
	disk          []storageFailureView
}

func (s *Server) storageHistoryDir() string {
	return filepath.Join(s.root, storageHistoryDirName)
}

func (s *Server) storageHistoryWrite(path string, value any) error {
	if !plainDirChain(s.root) {
		return errors.New("history directory unavailable")
	}
	root, dir := s.storageHistoryDir(), filepath.Dir(path)
	for _, part := range []string{root, dir} {
		if err := os.Mkdir(part, 0700); err != nil && !os.IsExist(err) {
			return err
		}
		if !plainDirChain(part) {
			return errors.New("history directory unavailable")
		}
	}
	return tempwrite.Save(path, filepath.Join(s.root, "tmp"), 0600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(value)
	})
}

func storageEventName(e storageHistoryEvent) string {
	return e.At.UTC().Format(storageHistoryTimeName) + "-" + e.ID + ".json"
}

func (s *Server) saveStorageEvent(e storageHistoryEvent) error {
	path := filepath.Join(s.storageHistoryDir(), "events", storageEventName(e))
	if data, ok := readFactFile(path); ok {
		var old storageHistoryEvent
		if json.Unmarshal(data, &old) == nil && old == e {
			return nil
		}
		return errors.New("history event conflicts with existing record")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("history record unavailable")
	}
	return s.storageHistoryWrite(path, e)
}

// Only successfully written events appear in history. A failed write keeps
// the exact event for replay and appears as a live failure in the meantime.
func (s *Server) recordStorageEvent(key string, e storageHistoryEvent) bool {
	s.storageHistoryMu.Lock()
	defer s.storageHistoryMu.Unlock()
	return s.recordStorageEventLocked(identifyStorageEvent(key, e))
}

func identifyStorageEvent(key string, e storageHistoryEvent) storageHistoryEvent {
	e.At = e.At.UTC()
	e.ID = hash(key, e.Kind, e.Outcome, e.Scope.Source, e.Scope.Project, e.Scope.Issue)
	return e
}

func (s *Server) recordStorageEventLocked(e storageHistoryEvent) bool {
	name := storageEventName(e)
	if err := s.saveStorageEvent(e); err != nil {
		if s.storageHistoryState.pending == nil {
			s.storageHistoryState.pending = map[string]storageHistoryEvent{}
		}
		s.storageHistoryState.pending[name] = e
		return false
	}
	if _, pending := s.storageHistoryState.pending[name]; pending {
		delete(s.storageHistoryState.pending, name)
		s.recordStorageHistoryRecoveryLocked(e)
	}
	return true
}

func (s *Server) recordStorageHistoryRecoveryLocked(e storageHistoryEvent) {
	if e.Kind == storageHistoryRecovery && e.Detail == "系统留证补写完成" {
		return
	}
	recovery := storageHistoryEvent{
		ID: hash("history retry", storageEventName(e)), At: s.now().UTC(), Scope: e.Scope,
		Kind: storageHistoryRecovery, Outcome: "completed", Detail: "系统留证补写完成",
		CleanupBatch: e.CleanupBatch,
	}
	s.recordStorageEventLocked(recovery)
}

func (s *Server) retryStorageHistory() {
	s.storageHistoryMu.Lock()
	defer s.storageHistoryMu.Unlock()
	for _, e := range s.storageHistoryState.pending {
		s.recordStorageEventLocked(e)
	}
	if s.storageHistoryState.process != nil {
		s.saveStorageProcessLocked(s.storageHistoryState.processUpdate)
	}
}

func (s *Server) readStorageHistory(now time.Time) (*storageHistoryView, bool) {
	out := &storageHistoryView{Events: []storageHistoryEvent{}}
	dir := filepath.Join(s.storageHistoryDir(), "events")
	if info, err := os.Lstat(s.storageHistoryDir()); os.IsNotExist(err) {
		return out, false
	} else if err != nil || !info.IsDir() || !plainDirChain(s.storageHistoryDir()) {
		return out, true
	}
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return out, false
	}
	if !plainDirChain(dir) {
		return out, true
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return out, true
	}
	unavailable := false
	for i := len(files) - 1; i >= 0; i-- {
		name := files[i].Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		if len(out.Events) == storageHistoryViewLimit {
			out.Truncated = true
			break
		}
		data, ok := readFactFile(filepath.Join(dir, name))
		var e storageHistoryEvent
		if !ok || json.Unmarshal(data, &e) != nil || e.At.IsZero() || e.ID == "" || storageEventName(e) != name {
			unavailable = true
			continue
		}
		if e.At.After(now.Add(storageClockSkew)) {
			continue
		}
		if e.Scope.Source != "server" && !runnerIDPattern.MatchString(e.Scope.Source) {
			unavailable = true
			continue
		}
		e.Scope.Project, e.Scope.Issue = storageSafeFact(e.Scope.Project), storageSafeFact(e.Scope.Issue)
		e.Detail = storageSafeFact(e.Detail)
		if !validStorageVersion(e.Version) {
			e.Version = ""
		}
		if !storageBatchID.MatchString(e.CleanupBatch) {
			e.CleanupBatch = ""
		}
		out.Events = append(out.Events, e)
	}
	return out, unavailable
}

func storageSafeFact(value string) string {
	return clipRunes(p.Diagnostic(claimKeyPattern.ReplaceAllString(value, "[redacted]")), 160)
}

func (s *Server) storageFactScope(project, issue string) storageScopeRef {
	scope := storageScopeRef{Source: "server"}
	if _, managed := s.projects[project]; managed {
		scope.Project, scope.Issue = storageSafeFact(project), storageSafeFact(issue)
	}
	return scope
}

// Called by the retention writer after its authoritative record commits.
// A live started batch can still finish normally; an interruption is
// established by the persisted reconciliation result.
func (s *Server) recordStorageReclaim(run p.CleanupBatch) bool {
	if !storageBatchID.MatchString(run.Batch) || run.At.IsZero() {
		return false
	}
	e := storageHistoryEvent{
		At: run.At, Scope: s.storageFactScope(run.Project, run.Issue),
		Kind: storageHistoryReclaim, CleanupBatch: run.Batch,
	}
	failed := run.State == "failed" || run.Failure != ""
	saved := true
	if run.Reconciled || (run.State == "started" && failed) {
		e.Outcome, e.Detail = "interrupted", "回收批次在完成前中断"
		saved = s.recordStorageEvent(run.Batch, e)
		e.Kind, e.Outcome, e.Detail = storageHistoryRecovery, "completed", "已核对中断批次的实际结果"
		if failed {
			e.Outcome, e.Detail = "failed", "中断批次核对已结束，回收仍有故障"
		}
	} else if run.State == "completed" || run.State == "failed" {
		e.Outcome, e.Detail = "completed", "回收批次已完成"
		if failed {
			e.Outcome, e.Detail = "failed", "回收批次出现故障"
		}
	} else {
		return false
	}
	if run.ReleasedAllocatedBytes != nil && *run.ReleasedAllocatedBytes >= 0 {
		e.Detail += "，已核实物理释放 " + strconv.FormatInt(*run.ReleasedAllocatedBytes, 10) + " 字节"
	} else {
		e.Detail += "，物理释放量未核实"
	}
	saved = s.recordStorageEvent(run.Batch, e) && saved
	if !saved || run.State == "started" {
		return false
	}
	s.storageHistoryMu.Lock()
	delete(s.storageHistoryState.reclaimWrites, run.Batch)
	s.storageHistoryMu.Unlock()
	return true
}

// Import already saved batches on restart, including batches from before
// the history hook was installed and history writes interrupted by a fault.
func (s *Server) importStorageReclaimHistory() {
	if runs, corrupt := s.CopyRetentionRuns(); !corrupt {
		for _, run := range runs {
			s.recordStorageReclaim(run)
		}
	}
	for _, run := range s.ArtifactRetentionRunsAll() {
		s.recordStorageReclaim(run)
	}
}

func (s *Server) recordStorageReclaimWriteFailure(run p.CleanupBatch) {
	s.storageHistoryMu.Lock()
	defer s.storageHistoryMu.Unlock()
	if s.storageHistoryState.reclaimWrites == nil {
		s.storageHistoryState.reclaimWrites = map[string]storageFailureView{}
	}
	s.storageHistoryState.reclaimWrites[run.Batch] = storageFailureView{
		At: s.now().UTC(), Scope: s.storageFactScope(run.Project, run.Issue),
		Kind: storageFailureReclaimFailed, Reason: "回收执行记录写入未确认",
		SafeAction: "核对批次和原件，等待恢复确认实际释放量",
	}
}
