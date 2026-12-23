package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestStorageProcessRetriesOnCollection(t *testing.T) {
	t.Parallel()
	for _, directory := range []string{storageHistoryDirName, "tmp"} {
		t.Run(directory, func(t *testing.T) {
			first, clock, _, root, project := storageServer(t)
			first.beginStorageProcess("v1.2.0", storageProcessConfig{})
			s := restartStorageProcessTestServer(t, first, project, clock.Now)
			handler := s.Handler("test-token", "admin", "pass", nil)
			block := filepath.Join(root, directory)
			parked := block + "-parked"
			if err := os.Rename(block, parked); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(block, []byte("blocked"), 0600); err != nil {
				t.Fatal(err)
			}

			clock.Add(time.Minute)
			started := clock.Now()
			cfg := storageProcessConfig{Board: true}
			s.beginStorageProcess("v1.3.0", cfg)
			wantFailure := storageFailureWriteFailed
			if directory == storageHistoryDirName {
				wantFailure = storageFailureHistoryRead
			}
			v := timelineView(t, handler)
			if !timelineHasFailure(v, wantFailure) || timelineHasHistory(v, storageHistoryConfigChange, "completed") {
				t.Fatalf("blocked process history: %+v %+v", v.Failures, v.History)
			}

			if err := os.Remove(block); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(parked, block); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.storageHistoryDir(), "process.json")
			clock.Add(time.Minute)
			collectStorageProcessTest(t, s, path, started)
			state := readStorageProcessTestState(t, path)
			if state.Version != "v1.3.0" || state.Stopped || !state.StartedAt.Equal(started) {
				t.Fatalf("collection did not restore running marker: %+v", state)
			}
			v = timelineView(t, handler)
			if timelineHasFailure(v, wantFailure) || !timelineHasHistory(v, storageHistoryConfigChange, "completed") ||
				!hasStorageProcessTestEvent(v, storageHistoryProcessFault, "interrupted", "v1.2.0") ||
				!hasStorageProcessTestEvent(v, storageHistoryVersionChange, "completed", "v1.3.0") ||
				!hasStorageProcessTestRecovery(v, "v1.3.0") {
				t.Fatalf("recovered process history: %+v %+v", v.Failures, v.History)
			}

			// A process killed before its exit callback leaves the recovered marker.
			clock.Add(time.Minute)
			restarted := restartStorageProcessTestServer(t, s, project, clock.Now)
			restarted.beginStorageProcess("v1.3.0", cfg)(nil)
			restarted.recordStorageTrend()
			if state := readStorageProcessTestState(t, path); !state.Stopped || state.Failed {
				t.Fatalf("clean exit marker lost: %+v", state)
			}
			v = timelineView(t, handler)
			if !hasStorageProcessTestEvent(v, storageHistoryProcessFault, "interrupted", "v1.3.0") {
				t.Fatalf("recovered process interruption missing: %+v", v.History)
			}
			clock.Add(time.Minute)
			restarted.beginStorageProcess("v1.3.0", cfg)(nil)
			if after := timelineView(t, handler); len(after.History.Events) != len(v.History.Events) {
				t.Fatalf("clean restart added events: %+v", after.History)
			}
		})
	}
}

func collectStorageProcessTest(t *testing.T, s *Server, path string, started time.Time) {
	t.Helper()
	s.storageCollectFirstWait = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunStorageCollector(ctx, filepath.Join(s.root, "server.json"))
	}()
	waitFor(t, "the collector to persist the current Server marker", func() bool {
		data, err := os.ReadFile(path)
		var state storageProcessState
		return err == nil && json.Unmarshal(data, &state) == nil && state.StartedAt.Equal(started)
	})
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("storage collector did not stop")
	}
}

func TestStorageProcessPreservesUnreadableRecordAndRetriesStoppedState(t *testing.T) {
	t.Parallel()
	s, clock, handler, _, _ := storageServer(t)
	s.beginStorageProcess("v1.2.0", storageProcessConfig{})(nil)
	path := filepath.Join(s.storageHistoryDir(), "process.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const unreadable = "{incomplete"
	if err := os.WriteFile(path, []byte(unreadable), 0600); err != nil {
		t.Fatal(err)
	}
	clock.Add(time.Minute)
	s.beginStorageProcess("v1.3.0", storageProcessConfig{})(nil)
	s.recordStorageTrend()
	if data, err := os.ReadFile(path); err != nil || string(data) != unreadable {
		t.Fatalf("unreadable prior record changed: %q, %v", data, err)
	}
	v := timelineView(t, handler)
	if !timelineHasFailure(v, storageFailureHistoryRead) || hasStorageProcessTestEvent(v, storageHistoryVersionChange, "completed", "v1.3.0") {
		t.Fatalf("unreadable prior record: %+v %+v", v.Failures, v.History)
	}

	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	s.recordStorageTrend()
	s.recordStorageTrend()
	if state := readStorageProcessTestState(t, path); state.Version != "v1.3.0" || !state.Stopped || state.Failed {
		t.Fatalf("stale retry lost the clean exit: %+v", state)
	}
	v = timelineView(t, handler)
	if timelineHasFailure(v, storageFailureHistoryRead) || !hasStorageProcessTestEvent(v, storageHistoryVersionChange, "completed", "v1.3.0") ||
		!hasStorageProcessTestRecovery(v, "v1.3.0") {
		t.Fatalf("restored prior record: %+v %+v", v.Failures, v.History)
	}
}

func TestStorageProcessRetriesMarkerWriteAndFailedExit(t *testing.T) {
	t.Parallel()
	s, clock, handler, root, _ := storageServer(t)
	cfg := storageProcessConfig{}
	s.beginStorageProcess("v1.2.0", cfg)(nil)
	path := filepath.Join(s.storageHistoryDir(), "process.json")
	prior := readStorageProcessTestState(t, path)
	temp := filepath.Join(root, "tmp")
	parked := temp + "-parked"
	if err := os.Rename(temp, parked); err != nil {
		t.Fatal(err)
	}

	// The clean, unchanged previous process needs no startup events. Only
	// writing the new marker fails here.
	clock.Add(time.Minute)
	finish := s.beginStorageProcess("v1.2.0", cfg)
	if state := readStorageProcessTestState(t, path); state != prior {
		t.Fatalf("failed marker write changed prior state: %+v", state)
	}
	v := timelineView(t, handler)
	if !timelineHasFailure(v, storageFailureWriteFailed) || hasStorageProcessTestRecovery(v, "v1.2.0") {
		t.Fatalf("unconfirmed marker write: %+v %+v", v.Failures, v.History)
	}
	clock.Add(time.Minute)
	finish(errors.New("test server failure"))
	if v := timelineView(t, handler); timelineHasHistory(v, storageHistoryProcessFault, "failed") {
		t.Fatalf("unconfirmed failed exit: %+v", v.History)
	}

	if err := os.Rename(parked, temp); err != nil {
		t.Fatal(err)
	}
	s.recordStorageTrend()
	if state := readStorageProcessTestState(t, path); state.StartedAt.Equal(prior.StartedAt) || !state.Stopped || !state.Failed {
		t.Fatalf("failed exit marker was not saved: %+v", state)
	}
	v = timelineView(t, handler)
	if timelineHasFailure(v, storageFailureWriteFailed) || !hasStorageProcessTestEvent(v, storageHistoryProcessFault, "failed", "v1.2.0") ||
		!hasStorageProcessTestRecovery(v, "v1.2.0") {
		t.Fatalf("recovered failed exit: %+v %+v", v.Failures, v.History)
	}
	s.recordStorageTrend()
	if after := timelineView(t, handler); len(after.History.Events) != len(v.History.Events) {
		t.Fatalf("repeated collection duplicated process events: %+v", after.History)
	}
}

func restartStorageProcessTestServer(t *testing.T, s *Server, project p.Project, now func() time.Time) *Server {
	t.Helper()
	restarted, err := New(s.root, []p.Project{project}, map[string]p.Host{project.Name: &fixture{base: seed.base}}, true)
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = now
	return restarted
}

func readStorageProcessTestState(t *testing.T, path string) storageProcessState {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state storageProcessState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func hasStorageProcessTestEvent(v storageView, kind, outcome, version string) bool {
	for _, e := range v.History.Events {
		if e.Kind == kind && e.Outcome == outcome && e.Version == version {
			return true
		}
	}
	return false
}

func hasStorageProcessTestRecovery(v storageView, version string) bool {
	for _, e := range v.History.Events {
		if e.Kind == storageHistoryRecovery && e.Outcome == "completed" && e.Version == version &&
			e.Detail == "Server 进程留证补写完成" {
			return true
		}
	}
	return false
}
