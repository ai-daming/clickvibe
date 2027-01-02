//go:build darwin || linux

package team

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/taskservices"
)

func TestLiveServiceCheckFromFormalEntry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := taskservices.Probe(ctx); err != nil {
		t.Skipf("live Docker unavailable: %v", err)
	}
	if err := exec.CommandContext(ctx, "docker", "image", "inspect", "redis:7-alpine").Run(); err != nil {
		t.Skip("live check requires the local redis:7-alpine image")
	}
	tm, sink, journal, repo, _ := serviceCheckFixture(t)
	tm.launch = journal
	tm.job.Project.Services = map[string]protocol.Service{
		"cache": {Image: "redis:7-alpine", Healthcheck: []string{"redis-cli", "ping"}},
	}
	tm.job.Project.Checks = [][]string{{protocol.ServiceCheckMarker, "redis:7-alpine", "sh", "-ec", `
test "$(cat tracked.txt)" = candidate
test ! -e .git
test ! -e untracked.txt
test ! -S /var/run/docker.sock
test -z "${CV_SERVER_TOKEN:-}"
test "$(redis-cli -h cache PING)" = PONG
printf 'service verified from %s\n' "$PWD"
`}}
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("candidate\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("local only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{{"add", "tracked.txt"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "candidate"}} {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, argv...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("prepare candidate: %v\n%s", err, out)
		}
	}
	t.Setenv("CV_SERVER_TOKEN", "service-check-test-token")
	state := filepath.Join(t.TempDir(), "task-services")
	if err := tm.checks(WithServiceState(ctx, state), repo, "review"); err != nil {
		t.Fatal(err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Outcome != CheckPassed || report.ExitCode == nil || *report.ExitCode != 0 ||
		report.Commit != headSHA(t, repo) || report.Started == nil || !*report.Started {
		t.Fatalf("formal check report: %+v", report)
	}
	if body := checkEvidenceBody(t, tm, js, "bodies/stdout.raw"); !strings.Contains(string(body), "service verified from /clickvibe-source") {
		t.Fatalf("missing actual check output: %s", body)
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 0 {
		t.Fatalf("service state not cleared: %v (%v)", entries, err)
	}
}
