package node

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestStartJobHandoffRejectsEarlyExit(t *testing.T) {
	dir := t.TempDir()
	lock, err := lockTask(filepath.Join(dir, "team.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	job := p.Job{
		Claim: strings.Repeat("ab", 24),
		Issue: p.Issue{Body: strings.Repeat("x", 2<<20)},
	}
	report := make(chan error, 1)
	err = start(
		t.Context(),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		filepath.Join(dir, "missing.json"),
		job,
		lock,
		Config{Runtime: dir},
		func(err error) { report <- err },
	)
	if err == nil {
		select {
		case <-report:
		case <-time.After(5 * time.Second):
		}
		t.Fatal("start reported success when the team exited before taking the job")
	}
	if err.Error() == "" {
		t.Fatal("start returned an empty job handoff error")
	}
	if msg := err.Error(); strings.Contains(msg, job.Claim) || strings.Contains(msg, job.Issue.Body) {
		t.Fatal("start error leaked the claim or issue body")
	}
}
