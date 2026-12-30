package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestRunnerPathsJoint1082 exercises the real both-sides contract: the
// Server's actual Handler answers an actual node.Serve heartbeat loop over
// real HTTP. The Runner's heartbeat-paths request must carry the runner id
// header the route binds to the body (a missing header is a definitive 422,
// not a fallback condition), receive the pushed configuration, probe it with
// the real toolchain/CLI probes against a real executable and an invalid
// path, publish the report (offline save first), and honour a clear
// (`{"paths":[]}`) with a newer, empty revision. The fixture's issue list is
// emptied so the Runner can never accidentally claim work while beating.
func TestRunnerPathsJoint1082(t *testing.T) {
	srv, fixture, _, _ := setup(t, false)
	fixture.issues = nil
	handler := srv.Handler("exec-secret", "admin", "pass", &deskProbe{})
	httpd := httptest.NewServer(handler)
	defer httpd.Close()
	runtimeDir := t.TempDir()
	id := node.RunnerID(runtimeDir)
	toolDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(toolDir, "go"), []byte("#!/bin/sh\nprintf 'go version go1.99.8 linux/amd64\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	inputs := []RunnerPathInput{
		{Kind: p.PathKindToolchain, Path: toolDir},
		{Kind: p.PathKindCLI, Path: filepath.Join(toolDir, "missing", "pi")},
	}
	body, err := json.Marshal(map[string]any{"paths": inputs})
	if err != nil {
		t.Fatal(err)
	}
	w := pathPut(t, handler, id, string(body))
	var offline RunnerPathWriteResult
	if err := json.Unmarshal(w.Body.Bytes(), &offline); err != nil || w.Code != 200 || offline.Status != "offline" {
		t.Fatalf("offline PUT: %d %s (%v)", w.Code, w.Body.String(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	done := make(chan error, 1)
	config := node.Config{Server: httpd.URL, Runtime: runtimeDir, Models: p.Models{
		Lead: []string{"true"}, Worker: []string{"true"}, Reviewer: []string{"true"},
	}}
	go func() { done <- node.Serve(ctx, config, "exec-secret", "", false, nil) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Runner did not stop")
		}
	}()
	wait := time.NewTicker(25 * time.Millisecond)
	defer wait.Stop()
	for {
		_, report, err := srv.GetRunnerPaths(id)
		if err != nil {
			t.Fatal(err)
		}
		if report != nil && report.Report.Revision == offline.Revision {
			results := map[string]p.PathObservation{}
			for _, v := range report.Report.Results {
				results[v.Kind] = v
			}
			tool, cli := results[p.PathKindToolchain], results[p.PathKindCLI]
			if len(results) != 2 || tool.State != p.ObservationAvailable || len(tool.Tools) == 0 ||
				cli.State != p.ObservationUnavailable || cli.Reason != p.CLIReasonPathInvalid {
				t.Fatalf("unexpected actual probe observations: %#v", results)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("no report from running node.Serve")
		case <-wait.C:
		}
	}
	w = pathPut(t, handler, id, `{"paths":[]}`)
	var cleared RunnerPathWriteResult
	if err := json.Unmarshal(w.Body.Bytes(), &cleared); err != nil || w.Code != 200 ||
		cleared.Status != "probed" || cleared.Revision <= offline.Revision || len(cleared.Results) != 0 {
		t.Fatalf("clear PUT: %d %s (%v)", w.Code, w.Body.String(), err)
	}
}
