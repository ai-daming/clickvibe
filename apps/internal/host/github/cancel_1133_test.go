package github

// #1133: the process boundary. A caller canceling its context while a gh
// command runs kills the real process; the adapter must surface the typed
// cancellation — never a flattened refusal-looking failure — while a
// deterministic refusal the remote printed before the kill stays a
// refusal: the verdict wins the race over the cancellation that merely
// coincided with it.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeGH installs a real executable as the gh binary for one test and
// restores the real setting afterwards. The script runs as a real child
// process, so cancellation kills it exactly as production would.
func fakeGH(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "gh")
	script := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := ghBin
	ghBin = path
	t.Cleanup(func() { ghBin = old })
}

func h(t *testing.T) *Host { return &Host{project: testProject(t)} }

func TestCanceledGhCommandSurfacesTypedCancellation(t *testing.T) {
	fakeGH(t, "echo retry later >&2\ni=0\nwhile [ $i -lt 2000000 ]; do i=$((i+1)); done")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h(t).gh(ctx, "lookup pr", "pr", "view", "1")
		done <- err
	}()
	time.Sleep(200 * time.Millisecond) // the child process is running
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a canceled gh command must unwrap to context.Canceled: %v", err)
		}
		var tf *transientFailure
		if errors.As(err, &tf) {
			t.Fatalf("a cancellation is never a transient wording match: %v", err)
		}
		if !strings.Contains(err.Error(), "github lookup pr") {
			t.Fatalf("the bounded phase must survive the typed cancellation: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the canceled command never returned")
	}
}

func TestRefusalRacingCancellationStaysARefusal(t *testing.T) {
	fakeGH(t, "echo 'gh: HTTP 401: Bad credentials' >&2\ni=0\nwhile [ $i -lt 2000000 ]; do i=$((i+1)); done")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h(t).gh(ctx, "lookup pr", "pr", "view", "1")
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if errors.Is(err, context.Canceled) {
			t.Fatalf("a deterministic refusal must not be conflated with the racing cancellation: %v", err)
		}
		if !strings.Contains(err.Error(), "Bad credentials") {
			t.Fatalf("the refusal cause must survive verbatim: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the canceled command never returned")
	}
}

func TestKilledCommandWithoutStderrStillTypesCancellation(t *testing.T) {
	// gh dies silently — the "signal: killed" wording lastMeaningful
	// filters, leaving no cause at all. The typed cancellation must still
	// surface, not a plain "command failed" refusal look-alike.
	fakeGH(t, "i=0\nwhile [ $i -lt 2000000 ]; do i=$((i+1)); done")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := h(t).gh(ctx, "merge pr", "pr", "merge", "1")
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a silently killed command must unwrap to context.Canceled: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the canceled command never returned")
	}
}
