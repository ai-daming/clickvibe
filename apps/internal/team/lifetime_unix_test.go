//go:build !windows

package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestTimeoutCancelsModelProcessAndDescendants(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	repo, bin, dir := launchFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"worker hung"}}`,
	})
	hang := filepath.Join(bin, "worker")
	// Linux isolates process IDs. Both platforms can observe the same
	// pipe closing when the last descendant drops its write end.
	pipe := filepath.Join(bin, "lifetime")
	if err := mkFifo(pipe); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(pipe, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if err := os.WriteFile(hang, []byte(fmt.Sprintf(`#!/bin/sh
(printf x; exec sleep 60) > %q &
wait
`, pipe)), 0755); err != nil {
		t.Fatal(err)
	}
	sink := &memSink{repo: repo}
	// Both roles share the round timeout. Allow time for the Lead's script
	// and MCP call under load while the worker sleeps past the entire test.
	const roundTimeoutSeconds = 10
	models := protocol.Models{Lead: lead, Worker: []string{hang}, TimeoutSeconds: roundTimeoutSeconds}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/to"
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	assertAsked(t, sink, res, err, "worker hung")
	timeoutCause := fmt.Sprintf("timed out after %ds", roundTimeoutSeconds)
	if !slices.ContainsFunc(sink.events, func(event protocol.Event) bool {
		return event.Agent == "api" && event.Kind == "failure" && strings.Contains(event.Text, timeoutCause)
	}) {
		t.Fatalf("worker api did not report its round timeout: %v", sink.kinds())
	}
	var b [1]byte
	if n, err := syscall.Read(fd, b[:]); n != 1 || err != nil || b[0] != 'x' {
		t.Fatalf("worker child did not start: n=%d err=%v", n, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		n, err := syscall.Read(fd, b[:])
		if n == 0 && err == nil {
			break
		}
		if !errors.Is(err, syscall.EAGAIN) || time.Now().After(deadline) {
			t.Fatalf("worker child did not close pipe: n=%d err=%v", n, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
