package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// The claim branch wires the snapshot into the dispatch: whichever way one
// claim reaches a Team — the resident child handoff and the -once
// in-process run share one decoration point — the job the Team build entry
// receives carries the effective toolchain directories frozen at dispatch
// time, resolved against the Runner's home.
func TestServeClaimDecoratesToolchainDirs(t *testing.T) {
	runtime := t.TempDir()
	claim := hexClaim("1198")
	c := Config{
		Server: "http://unused", Runtime: runtime, Capacity: 1,
		ToolchainPaths: []string{"~/tools/local-jdk/bin", "/opt/local/bin"},
		Models:         p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}},
	}
	j := p.Job{Claim: claim, Project: p.Project{Name: "dirs", Path: t.TempDir()}, Issue: p.Issue{ID: "1"}}
	claimCalls := 0
	var decorated *p.ToolchainDirs
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/claim" {
			claimCalls++
			if claimCalls == 1 {
				_ = json.NewEncoder(w).Encode(j)
				return
			}
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	c.Server = srv.URL
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Serve(ctx, c, "tok", "unused-config-path", true, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		if j.ToolchainDirs != nil {
			decorated = j.ToolchainDirs
		}
		return p.Result{Status: "no_changes"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if claimCalls != 1 {
		t.Fatalf("claim calls = %d, want exactly one claim", claimCalls)
	}
	if decorated == nil {
		t.Fatal("the dispatch job carries no toolchain snapshot")
	}
	home, _ := os.UserHomeDir()
	want := []string{filepath.Join(home, "tools", "local-jdk", "bin"), "/opt/local/bin"}
	if decorated.Revision != 0 || !reflect.DeepEqual(decorated.Dirs, want) {
		t.Fatalf("dispatch snapshot = %+v, want revision 0 dirs %q", decorated, want)
	}
}
