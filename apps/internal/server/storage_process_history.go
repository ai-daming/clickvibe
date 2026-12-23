package server

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
)

// StorageProcessConfig carries effective, non-credential startup settings.
// Values are compared privately. History includes only the changed areas.
type StorageProcessConfig struct {
	Listen          string
	FeishuMode      string
	IntakeEndpoint  string // validated endpoint without user info or query parameters
	IntakeTimeout   int
	TierDestination string
	TierRelease     bool
}

type storageProcessState struct {
	StartedAt time.Time            `json:"started_at"`
	Version   string               `json:"version"`
	Config    storageProcessConfig `json:"config"`
	Stopped   bool                 `json:"stopped"`
	Failed    bool                 `json:"failed,omitempty"`
}

type storageProcessUpdate struct {
	state  storageProcessState
	exitAt time.Time
}

type storageProcessConfig struct {
	Board    bool   `json:"board"`
	Projects string `json:"projects"`
	Listen   string `json:"listen"`
	Channels string `json:"channels"`
	Tiering  string `json:"tiering"`
}

var storageVCSVersionPattern = regexp.MustCompile(`^[0-9a-f]{7,40}(?:-dirty)?$`)

func validStorageVersion(v string) bool {
	return (runnerVersionPattern.MatchString(v) || storageVCSVersionPattern.MatchString(v)) && !claimKeyPattern.MatchString(v)
}

func installedStorageVersion() string {
	if v := buildinfo.Version; v != "dev" && validStorageVersion(v) {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; validStorageVersion(v) {
			return v
		}
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && len(setting.Value) >= 12 {
				if v := setting.Value[:12]; validStorageVersion(v) {
					return v
				}
			}
		}
	}
	return "dev"
}

func storageConfigDigest(v any) string {
	data, _ := json.Marshal(v)
	return hash(string(data))
}

// BeginStorageProcess records the running binary and effective config after
// startup succeeds. The returned callback records a clean or failed exit.
// A process killed before the callback can run leaves the startup marker
// for the next successful start to observe.
func (s *Server) BeginStorageProcess(config StorageProcessConfig) func(error) {
	channels := struct {
		Feishu  string
		Intake  string
		Timeout int
	}{config.FeishuMode, config.IntakeEndpoint, config.IntakeTimeout}
	tier := struct {
		Destination string
		Release     bool
	}{config.TierDestination, config.TierRelease}
	return s.beginStorageProcess(installedStorageVersion(), storageProcessConfig{
		Board: s.board, Projects: storageConfigDigest(s.projects), Listen: hash(config.Listen),
		Channels: storageConfigDigest(channels), Tiering: storageConfigDigest(tier),
	})
}

func (s *Server) beginStorageProcess(version string, cfg storageProcessConfig) func(error) {
	s.storageHistoryMu.Lock()
	update := &storageProcessUpdate{
		state: storageProcessState{StartedAt: s.now().UTC(), Version: version, Config: cfg},
	}
	s.storageHistoryState.processUpdate = update
	s.saveStorageProcessLocked(update)
	s.storageHistoryMu.Unlock()
	return func(err error) {
		s.storageHistoryMu.Lock()
		defer s.storageHistoryMu.Unlock()
		if s.storageHistoryState.processUpdate != update || update.state.Stopped {
			return
		}
		update.state.Stopped = true
		update.state.Failed = err != nil
		update.exitAt = s.now().UTC()
		s.saveStorageProcessLocked(update)
	}
}

// Save startup evidence before replacing the prior marker. Until both are
// confirmed, collection retries the same update under the exit callback's lock.
func (s *Server) saveStorageProcessLocked(update *storageProcessUpdate) {
	state := update.state
	key := state.StartedAt.Format(time.RFC3339Nano)
	scope := storageScopeRef{Source: "server"}
	saved := true
	record := func(at time.Time, kind, outcome, detail, version string) {
		e := identifyStorageEvent(key, storageHistoryEvent{At: at, Scope: scope, Kind: kind,
			Outcome: outcome, Detail: detail, Version: version})
		if err := s.saveStorageEvent(e); err != nil {
			saved = false
		}
	}
	if state.Failed {
		record(update.exitAt, storageHistoryProcessFault, "failed", "Server 服务异常退出", state.Version)
	}
	path := filepath.Join(s.storageHistoryDir(), "process.json")
	previous, readable := s.readStorageProcessState(path)
	if !readable {
		s.setStorageProcessFailureLocked(storageFailureHistoryRead, "上次 Server 进程状态不可读，当前进程将重试")
		return
	}
	// The exit of a process whose running marker was saved needs no replay
	// of startup facts. A retry after a failed startup write uses the old marker.
	if !previous.StartedAt.Equal(state.StartedAt) {
		available := !previous.StartedAt.IsZero()
		if !available || state.Version != previous.Version {
			record(state.StartedAt, storageHistoryVersionChange, "completed", "Server 生效版本", state.Version)
		}
		if detail := storageProcessConfigChanges(previous.Config, state.Config); available && detail != "" {
			record(state.StartedAt, storageHistoryConfigChange, "completed", detail, state.Version)
		}
		if available && !previous.Stopped {
			record(state.StartedAt, storageHistoryProcessFault, "interrupted", "上次 Server 进程未留下退出确认", previous.Version)
		}
		if available && (!previous.Stopped || previous.Failed) {
			record(state.StartedAt, storageHistoryRecovery, "completed", "Server 已重新启动并监听", state.Version)
		}
	}
	if !saved || s.storageHistoryWrite(path, state) != nil {
		s.setStorageProcessFailureLocked(storageFailureWriteFailed, "Server 进程留证写入未确认，当前进程将重试")
		return
	}
	if s.storageHistoryState.process != nil {
		s.storageHistoryState.process = nil
		e := identifyStorageEvent(key, storageHistoryEvent{At: s.now().UTC(), Scope: scope,
			Kind: storageHistoryRecovery, Outcome: "completed", Detail: "Server 进程留证补写完成", Version: state.Version})
		s.recordStorageEventLocked(e)
	}
}

// Missing is a valid first start only under a verified directory chain.
// A corrupt, blocked or redirected marker must stay intact for recovery.
func (s *Server) readStorageProcessState(path string) (storageProcessState, bool) {
	var previous storageProcessState
	if data, ok := readFactFile(path); ok {
		if json.Unmarshal(data, &previous) == nil && !previous.StartedAt.IsZero() {
			return previous, true
		}
		return storageProcessState{}, false
	}
	dir := filepath.Dir(path)
	if plainDirChain(dir) {
		_, err := os.Lstat(path)
		return previous, os.IsNotExist(err)
	}
	_, err := os.Lstat(dir)
	return previous, os.IsNotExist(err) && plainDirChain(s.root)
}

func (s *Server) setStorageProcessFailureLocked(kind, reason string) {
	if failure := s.storageHistoryState.process; failure != nil && failure.Kind == kind {
		return
	}
	slog.Warn("storage history: Server process evidence unconfirmed", "kind", kind)
	pending := int64(1)
	s.storageHistoryState.process = &storageFailureView{At: s.now().UTC(), Scope: storageScopeRef{Source: "server"},
		Kind: kind, Reason: reason, SafeAction: "核对系统留证目录与磁盘空间", PendingSupplement: &pending}
}

func storageProcessConfigChanges(old, current storageProcessConfig) string {
	var changes []string
	if old.Board != current.Board {
		changes = append(changes, "公共广场开关")
	}
	if old.Projects != current.Projects {
		changes = append(changes, "项目配置")
	}
	if old.Listen != current.Listen {
		changes = append(changes, "监听配置")
	}
	if old.Channels != current.Channels {
		changes = append(changes, "渠道配置")
	}
	if old.Tiering != current.Tiering {
		changes = append(changes, "归档转存策略")
	}
	return strings.Join(changes, "、")
}
