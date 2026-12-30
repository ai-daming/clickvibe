package server

// Issue #1082: the Server's per-Runner custom-path configuration (§4.1 of
// docs/design/team-identities-and-capabilities.zh-CN.md) — persistence of
// the two pushed-path kinds (`toolchain` and `cli`), the downlink decision
// behind the dedicated "heartbeat-paths" exec operation, and the save-time
// wait for the target Runner's retest report.
//
// One durable JSON file under the Server root holds every Runner's pushed
// configuration and the strictly increasing revision counter; a save for an
// offline Runner still commits, so the configuration is delivered on the
// Runner's first heartbeat-paths contact after it comes back. The latest
// retest report per Runner is memory only: it is an observation, not a
// configuration, and the registry heartbeat already keeps the Runner's
// liveness facts.
//
// Every accepted report is matched to the Server's current expected revision
// through the shared protocol matcher (p.CurrentRemotePaths): a stale or
// foreign revision, a missing support marker or a missing report is never a
// result. A report also has to cover every expected (kind, index) of its
// revision before a save counts as probed — omitted results are never a
// pass.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// runnerPathsFile is the on-disk form: the global revision counter plus one
// configuration per Runner. Revision 0 means "no pushed configuration".
type runnerPathsFile struct {
	Revision int64                       `json:"revision"`
	Runners  map[string]runnerPathConfig `json:"runners"`
}

// runnerPathConfig is one Runner's pushed configuration. The paths are the
// administrator's own configuration input; they travel only in the downlink
// to that Runner and are redacted against credentials in the admin read.
type runnerPathConfig struct {
	Revision int64            `json:"revision"`
	Paths    []p.ExpectedPath `json:"paths"`
}

// runnerPathReport is the latest accepted uplink retest report of one
// Runner, memory only.
type runnerPathReport struct {
	Report p.RemotePathReport
	At     time.Time
}

// pathLibrary is the in-memory state behind the durable file and the report
// observations, protected by one lock.
type pathLibrary struct {
	mu      sync.Mutex
	loaded  bool
	file    runnerPathsFile
	reports map[string]runnerPathReport
}

// Write-result statuses of a path save. "probed" carries the complete
// retest results; "offline" and "timeout" carry a diagnostic instead and
// never claim a probe that did not happen.
const (
	pathStatusProbed  = "probed"
	pathStatusOffline = "offline"
	pathStatusTimeout = "timeout"
)

func (s *Server) runnerPathsPath() string { return filepath.Join(s.root, "runner_paths.json") }

// loadPathsLocked reads the durable file lazily. A missing file is a fresh
// state; a corrupt or unreadable file is an error, never silently reset.
func (s *Server) loadPathsLocked() error {
	if s.runnerPaths.loaded {
		return nil
	}
	data, err := os.ReadFile(s.runnerPathsPath())
	if errors.Is(err, os.ErrNotExist) {
		s.runnerPaths.file = runnerPathsFile{Runners: map[string]runnerPathConfig{}}
		s.runnerPaths.reports = map[string]runnerPathReport{}
		s.runnerPaths.loaded = true
		return nil
	}
	if err != nil {
		return err
	}
	var file runnerPathsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return errors.New("runner path configuration is unreadable: " + err.Error())
	}
	if file.Runners == nil {
		file.Runners = map[string]runnerPathConfig{}
	}
	s.runnerPaths.file = file
	s.runnerPaths.reports = map[string]runnerPathReport{}
	s.runnerPaths.loaded = true
	return nil
}

// RunnerPathInput is one administrator-supplied path of a save request.
type RunnerPathInput struct {
	Kind string
	Path string
}

// RunnerPathWriteResult is the outcome of one admin save: the saved
// revision, the probe status, and either the complete retest results or a
// diagnostic that names what did not happen.
type RunnerPathWriteResult struct {
	RunnerID   string              `json:"runner_id"`
	Revision   int64               `json:"revision"`
	Status     string              `json:"status"`
	Results    []p.PathObservation `json:"results,omitempty"`
	Diagnostic string              `json:"diagnostic,omitempty"`
}

// SetRunnerPaths replaces one Runner's entire pushed configuration with in
// (both kinds in one call, so an add and a delete are the same operation),
// assigns the next strictly increasing revision, persists the change, and —
// when the Runner is online and supports the contract — waits for the
// matching retest report. The configured paths are validated before anything
// is written, so an invalid path never reaches storage or the Runner.
func (s *Server) SetRunnerPaths(id string, in []RunnerPathInput) (RunnerPathWriteResult, error) {
	out := RunnerPathWriteResult{RunnerID: id}
	// Validate first: kind, length and character rules are the wire rules
	// the Runner's probe echoes back against.
	paths := buildExpectedPaths(in)
	for _, e := range paths {
		if err := e.Validate(); err != nil {
			return out, errors.New("invalid path: " + err.Error())
		}
	}

	s.runnerPaths.mu.Lock()
	if err := s.loadPathsLocked(); err != nil {
		s.runnerPaths.mu.Unlock()
		return out, err
	}
	// Every save issues a fresh, strictly increasing revision: a report can
	// only ever match the revision it actually probed under.
	previous, hadPrevious := s.runnerPaths.file.Runners[id]
	s.runnerPaths.file.Revision++
	rev := s.runnerPaths.file.Revision
	if len(paths) == 0 {
		delete(s.runnerPaths.file.Runners, id)
	} else {
		s.runnerPaths.file.Runners[id] = runnerPathConfig{Revision: rev, Paths: paths}
	}
	if err := s.atomicWrite(s.runnerPathsPath(), s.runnerPaths.file); err != nil {
		// Roll the in-memory state back with the failed write: the file on
		// disk is untouched, so an unknown-outcome save never silently skips
		// a revision or replaces a configuration it did not commit.
		s.runnerPaths.file.Revision--
		if hadPrevious {
			s.runnerPaths.file.Runners[id] = previous
		} else {
			delete(s.runnerPaths.file.Runners, id)
		}
		s.runnerPaths.mu.Unlock()
		return out, err
	}
	config := runnerPathConfig{Revision: rev, Paths: cloneExpectedPaths(paths)}
	s.runnerPaths.mu.Unlock()

	out.Revision = rev
	online, supports := s.runnerContract(id)
	switch {
	case !online:
		out.Status = pathStatusOffline
		out.Diagnostic = "Runner 离线：配置已保存，待其上线后通过路径心跳下发并探测"
	case !supports:
		out.Status = pathStatusTimeout
		out.Diagnostic = "Runner 在线但未声明路径探测支持（paths-v1）：配置已保存，需升级 Runner 后探测"
	default:
		return s.waitForPathReport(out, config)
	}
	return out, nil
}

// waitForPathReport polls the accepted reports until one covers the saved
// revision completely, or the (injectable) wait elapses. The revision echo
// is the only correlation: revisions strictly increase per save, so a report
// from before this save can never match it, and the deadline runs on real
// time — a test shrinks s.pathProbeWait and s.pathProbePoll instead of
// driving the wait loop's clock.
func (s *Server) waitForPathReport(out RunnerPathWriteResult, config runnerPathConfig) (RunnerPathWriteResult, error) {
	deadline := time.Now().Add(s.pathProbeWait)
	for {
		s.runnerPaths.mu.Lock()
		rep, ok := s.runnerPaths.reports[out.RunnerID]
		s.runnerPaths.mu.Unlock()
		if ok {
			if obs := p.CurrentRemotePaths(currentPathSnapshot(rep.Report), config.Revision); obs != nil && coversExpectedPaths(obs, config.Paths) {
				out.Status = pathStatusProbed
				out.Results = obs
				return out, nil
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(s.pathProbePoll)
	}
	out.Status = pathStatusTimeout
	if rep, ok := func() (runnerPathReport, bool) {
		s.runnerPaths.mu.Lock()
		defer s.runnerPaths.mu.Unlock()
		rep, ok := s.runnerPaths.reports[out.RunnerID]
		return rep, ok
	}(); ok && rep.Report.Revision == config.Revision {
		out.Diagnostic = "重测超时：Runner 上报的该修订结果不完整，省略的结果不能当作通过"
	} else {
		out.Diagnostic = "重测超时：未在等待窗口内收到匹配修订的重测结果，配置已保存"
	}
	return out, nil
}

// currentPathSnapshot wraps a stored report in the snapshot shape the shared
// matcher consumes.
func currentPathSnapshot(rep p.RemotePathReport) p.RunnerSnapshot {
	return p.RunnerSnapshot{PathsSupport: p.PathPushSupportV1, RemotePaths: &rep}
}

// coversExpectedPaths demands one observation per expected (kind, index): a
// partial report is an incomplete probe, never a pass.
func coversExpectedPaths(obs []p.PathObservation, expected []p.ExpectedPath) bool {
	type obsKey struct {
		kind  string
		index int
	}
	seen := make(map[obsKey]bool, len(obs))
	for _, o := range obs {
		seen[obsKey{kind: o.Kind, index: o.Index}] = true
	}
	for _, e := range expected {
		if !seen[obsKey{kind: e.Kind, index: e.Index}] {
			return false
		}
	}
	return true
}

// runnerContract reports whether the Runner is online and whether its latest
// snapshot declares the path-push contract. A Runner never seen by the
// registry is offline.
func (s *Server) runnerContract(id string) (online, supports bool) {
	s.runnersMu.Lock()
	rec, ok := s.runners[id]
	s.runnersMu.Unlock()
	if !ok || !isRunnerOnline(rec, s.now()) {
		return false, false
	}
	return true, rec.snap.PathsSupport == p.PathPushSupportV1
}

// heartbeatPaths is the dedicated exec operation behind the path contract:
// it validates and records the Runner's optional retest report, refreshes
// the Runner's liveness, and answers with the current pushed configuration
// whenever the Runner has not yet reported under that revision. An omitted
// expected_paths field means "no update".
func (s *Server) heartbeatPaths(snap p.RunnerSnapshot, headerID, execToken, adminPassword string) (p.HeartbeatPathsResponse, error) {
	var resp p.HeartbeatPathsResponse
	if !runnerIDPattern.MatchString(headerID) || headerID != snap.ID {
		return resp, errors.New("runner id header and body must be the same valid runner id")
	}
	if err := snap.ValidatePathPush(); err != nil {
		return resp, errors.New("runner path report is invalid: " + err.Error())
	}
	if snap.RemotePaths != nil {
		for _, cred := range []string{execToken, adminPassword} {
			if remotePathsCarryCredential(snap.RemotePaths, cred) {
				return resp, errors.New("remote path results must not carry credentials")
			}
		}
	}
	// Liveness rides the same registry rules as any heartbeat; the support
	// marker survives (it is a declaration, heartbeatReport drops anything
	// else), the report never enters the registry snapshot, so the status
	// view never shows it.
	live := snap
	live.RemotePaths = nil
	if err := s.heartbeatReport(live, execToken, adminPassword, false); err != nil {
		return resp, err
	}
	if snap.RemotePaths != nil {
		s.runnerPaths.mu.Lock()
		if err := s.loadPathsLocked(); err != nil {
			s.runnerPaths.mu.Unlock()
			return resp, err
		}
		if s.runnerPaths.reports == nil {
			s.runnerPaths.reports = map[string]runnerPathReport{}
		}
		s.runnerPaths.reports[snap.ID] = runnerPathReport{Report: cloneRemotePathReport(*snap.RemotePaths), At: s.now()}
		cfg, ok := s.runnerPaths.file.Runners[snap.ID]
		if !ok {
			s.runnerPaths.mu.Unlock()
			return resp, nil
		}
		if s.runnerPaths.reports[snap.ID].Report.Revision == cfg.Revision {
			// Already probed under the current revision: no update.
			s.runnerPaths.mu.Unlock()
			return resp, nil
		}
		resp.ExpectedPaths = &p.ExpectedPathConfig{Revision: cfg.Revision, Paths: cloneExpectedPaths(cfg.Paths)}
		s.runnerPaths.mu.Unlock()
		return resp, nil
	}
	// No report on this beat: answer with the current configuration when the
	// Runner has not confirmed probing under it yet.
	s.runnerPaths.mu.Lock()
	defer s.runnerPaths.mu.Unlock()
	if err := s.loadPathsLocked(); err != nil {
		return resp, err
	}
	cfg, ok := s.runnerPaths.file.Runners[snap.ID]
	if !ok {
		return resp, nil
	}
	if rep, ok := s.runnerPaths.reports[snap.ID]; ok && rep.Report.Revision == cfg.Revision {
		// Already probed under the current revision: no update.
		return resp, nil
	}
	resp.ExpectedPaths = &p.ExpectedPathConfig{Revision: cfg.Revision, Paths: cloneExpectedPaths(cfg.Paths)}
	return resp, nil
}

// GetRunnerPaths reads one Runner's stored configuration and its latest
// accepted report. A Runner with no stored configuration answers an empty
// (revision 0) view, not an error: never-configured is a fact, not a failure.
func (s *Server) GetRunnerPaths(id string) (runnerPathConfig, *runnerPathReport, error) {
	s.runnerPaths.mu.Lock()
	defer s.runnerPaths.mu.Unlock()
	if err := s.loadPathsLocked(); err != nil {
		return runnerPathConfig{}, nil, err
	}
	cfg := s.runnerPaths.file.Runners[id]
	cfg.Paths = cloneExpectedPaths(cfg.Paths)
	var rep *runnerPathReport
	if r, ok := s.runnerPaths.reports[id]; ok {
		cp := r
		cp.Report = cloneRemotePathReport(r.Report)
		rep = &cp
	}
	return cfg, rep, nil
}

// ListRunnerPathIDs names every Runner that currently has a stored
// configuration.
func (s *Server) ListRunnerPathIDs() ([]string, error) {
	s.runnerPaths.mu.Lock()
	defer s.runnerPaths.mu.Unlock()
	if err := s.loadPathsLocked(); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(s.runnerPaths.file.Runners))
	for id := range s.runnerPaths.file.Runners {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// buildExpectedPaths assigns contiguous zero-based indexes per kind in input
// order, so the downlink's list order is itself the correlation contract.
func buildExpectedPaths(in []RunnerPathInput) []p.ExpectedPath {
	counts := map[string]int{}
	paths := make([]p.ExpectedPath, 0, len(in))
	for _, e := range in {
		idx := counts[e.Kind]
		counts[e.Kind]++
		paths = append(paths, p.ExpectedPath{Kind: e.Kind, Index: idx, Path: strings.TrimSpace(e.Path)})
	}
	return paths
}

func cloneExpectedPaths(in []p.ExpectedPath) []p.ExpectedPath {
	out := make([]p.ExpectedPath, len(in))
	copy(out, in)
	return out
}

// cloneRemotePathReport copies every nested slice so the stored report shares
// no mutable memory with the caller's snapshot.
func cloneRemotePathReport(in p.RemotePathReport) p.RemotePathReport {
	out := in
	if in.Results != nil {
		out.Results = make([]p.PathObservation, len(in.Results))
		for i, o := range in.Results {
			if o.Tools != nil {
				o.Tools = append(make([]p.PathTool, 0, len(o.Tools)), o.Tools...)
			}
			out.Results[i] = o
		}
	}
	return out
}

// remotePathsCarryCredential is the report-side twin of
// capabilitiesCarryCredential: fixed enums compare by equality, free-form
// tool names and versions by substring, so a result can never echo a
// credential to storage, the admin read or the logs.
func remotePathsCarryCredential(r *p.RemotePathReport, cred string) bool {
	if cred == "" {
		return false
	}
	eq := func(v string) bool { return v != "" && v == cred }
	has := func(v string) bool { return v != "" && strings.Contains(v, cred) }
	for _, o := range r.Results {
		if eq(o.Kind) || eq(o.State) || eq(o.Reason) {
			return true
		}
		for _, t := range o.Tools {
			if has(t.Name) || has(t.Version) {
				return true
			}
		}
	}
	return false
}
