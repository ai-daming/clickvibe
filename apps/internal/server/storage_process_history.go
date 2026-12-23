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
	state := storageProcessState{StartedAt: s.now().UTC(), Version: version, Config: cfg}
	path := filepath.Join(s.storageHistoryDir(), "process.json")
	var previous storageProcessState
	available := false
	if data, ok := readFactFile(path); ok {
		available = json.Unmarshal(data, &previous) == nil && !previous.StartedAt.IsZero()
	}
	if !available {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			slog.Warn("storage history: previous Server process record unavailable")
			s.setStorageProcessFailure(storageFailureHistoryRead, "上次 Server 进程状态不可读")
			return func(error) {}
		}
	}
	key := state.StartedAt.Format(time.RFC3339Nano)
	record := func(kind, outcome, detail, effectiveVersion string) {
		s.recordStorageEvent(key, storageHistoryEvent{At: state.StartedAt, Scope: storageScopeRef{Source: "server"},
			Kind: kind, Outcome: outcome, Detail: detail, Version: effectiveVersion})
	}
	if !available || version != previous.Version {
		record(storageHistoryVersionChange, "completed", "Server 生效版本", version)
	}
	if detail := storageProcessConfigChanges(previous.Config, cfg); available && detail != "" {
		record(storageHistoryConfigChange, "completed", detail, version)
	}
	if available && !previous.Stopped {
		record(storageHistoryProcessFault, "interrupted", "上次 Server 进程未留下退出确认", previous.Version)
	}
	if available && (!previous.Stopped || previous.Failed) {
		record(storageHistoryRecovery, "completed", "Server 已重新启动并监听", version)
	}
	s.saveStorageProcessState(path, state)
	return func(err error) {
		state.Stopped = true
		state.Failed = err != nil
		if state.Failed {
			s.recordStorageEvent(key, storageHistoryEvent{At: s.now().UTC(), Scope: storageScopeRef{Source: "server"},
				Kind: storageHistoryProcessFault, Outcome: "failed", Detail: "Server 服务异常退出", Version: version})
		}
		s.saveStorageProcessState(path, state)
	}
}

func (s *Server) saveStorageProcessState(path string, state storageProcessState) {
	if err := s.storageHistoryWrite(path, state); err != nil {
		slog.Warn("storage history: Server process state write unconfirmed")
		s.setStorageProcessFailure(storageFailureWriteFailed, "Server 进程状态写入未确认")
		return
	}
	s.storageHistoryMu.Lock()
	s.storageHistoryState.process = nil
	s.storageHistoryMu.Unlock()
}

func (s *Server) setStorageProcessFailure(kind, reason string) {
	s.storageHistoryMu.Lock()
	defer s.storageHistoryMu.Unlock()
	s.storageHistoryState.process = &storageFailureView{At: s.now().UTC(), Scope: storageScopeRef{Source: "server"},
		Kind: kind, Reason: reason, SafeAction: "核对系统留证目录与磁盘空间"}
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
