package team

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestDuplexRoundTrip(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	cap := newLaunchCapture(nil, LaunchIdent{})
	send := func(ctx context.Context, w io.Writer) error {
		if _, err := w.Write([]byte("hello\n")); err != nil {
			return err
		}
		if _, err := w.Write([]byte("world\n")); err != nil {
			return err
		}
		return nil
	}
	got, err := runIsolatedModelDuplex(ctx, []string{"cat"}, nil, t.TempDir(), nil, nil, &out, cap, nil, send)
	if err != nil {
		t.Fatalf("runIsolatedModelDuplex: %v", err)
	}
	if s := out.String(); s != "hello\nworld\n" {
		t.Fatalf("stdout = %q, want %q", s, "hello\nworld\n")
	}
	if s := cap.in.String(); s != "hello\nworld\n" {
		t.Fatalf("stdin capture = %q, want %q", s, "hello\nworld\n")
	}
	if s := cap.out.String(); s != "hello\nworld\n" {
		t.Fatalf("raw stdout capture = %q, want %q", s, "hello\nworld\n")
	}
	if got != "hello\nworld\n" {
		t.Fatalf("tail buffer = %q, want %q", got, "hello\nworld\n")
	}
}

func TestDuplexSendRejection(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	send := func(ctx context.Context, w io.Writer) error {
		if _, err := w.Write([]byte("hello\n")); err != nil {
			return err
		}
		return fmt.Errorf("rejected frame")
	}
	_, err := runDuplex(ctx, []string{"sh", "-c", "sleep 30; cat"}, nil, t.TempDir(), "", nil, io.Discard, nil, nil, nil, send)
	if err == nil {
		t.Fatal("runDuplex succeeded, want stdin write failure")
	}
	if !strings.Contains(err.Error(), "stdin write") {
		t.Fatalf("failure phase not named: %v", err)
	}
	if !strings.Contains(err.Error(), "rejected frame") {
		t.Fatalf("write cause lost: %v", err)
	}
}

func TestDuplexTailKept(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	send := func(ctx context.Context, w io.Writer) error { return nil }
	got, err := runDuplex(ctx, []string{"sh", "-c", "echo before; cat; echo after"}, nil, t.TempDir(), "", nil, &out, nil, nil, nil, send)
	if err != nil {
		t.Fatalf("runDuplex: %v", err)
	}
	if !strings.Contains(out.String(), "after\n") {
		t.Fatalf("stdout tail lost: %q", out.String())
	}
	if !strings.Contains(got, "after\n") {
		t.Fatalf("returned tail lost: %q", got)
	}
}

func TestDuplexBackpressureCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	send := func(ctx context.Context, w io.Writer) error {
		payload := bytes.Repeat([]byte("x"), 4<<20)
		for {
			if _, err := w.Write(payload); err != nil {
				return err
			}
		}
	}
	start := time.Now()
	_, err := runDuplex(ctx, []string{"sh", "-c", "sleep 30"}, nil, t.TempDir(), "", nil, io.Discard, nil, nil, nil, send)
	if err == nil {
		t.Fatal("runDuplex succeeded, want context/cancel failure")
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("cancel did not bound the run: %v", time.Since(start))
	}
}

func TestDuplexEarlyExitFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	send := func(ctx context.Context, w io.Writer) error {
		_, err := w.Write([]byte("ignored\n"))
		return err
	}
	_, err := runDuplex(ctx, []string{"sh", "-c", "echo boom >&2; exit 3"}, nil, t.TempDir(), "", nil, io.Discard, nil, nil, nil, send)
	if err == nil {
		t.Fatal("runDuplex succeeded, want child failure")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("failure cause lost: %v", err)
	}
}

func TestDuplexWriteFailureAfterCleanExit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	send := func(ctx context.Context, w io.Writer) error {
		payload := bytes.Repeat([]byte("x"), 1<<20)
		for {
			if _, err := w.Write(payload); err != nil {
				return err
			}
		}
	}
	_, err := runDuplex(ctx, []string{"sh", "-c", "exit 0"}, nil, t.TempDir(), "", nil, io.Discard, nil, nil, nil, send)
	if err == nil {
		t.Fatal("runDuplex succeeded, want stdin write failure")
	}
	if !strings.Contains(err.Error(), "stdin write") {
		t.Fatalf("failure phase not named: %v", err)
	}
}

func TestDuplexStdinCaptureAttribution(t *testing.T) {
	t.Parallel()
	cap := newLaunchCapture(nil, LaunchIdent{})
	rec := &stdinRecorder{w: io.Discard, cap: cap}
	if _, err := rec.Write([]byte("abc")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if cap.in.String() != "abc" {
		t.Fatalf("stdin capture = %q, want %q", cap.in.String(), "abc")
	}
	if cap.out.String() != "" || cap.err.String() != "" {
		t.Fatalf("stdin leaked into stdout/stderr capture: %q / %q", cap.out.String(), cap.err.String())
	}
	var stdinFile string
	for _, b := range bodyFiles {
		if b.rel == "bodies/stdin.raw" {
			stdinFile = b.rel
		}
	}
	if stdinFile == "" {
		t.Fatal("bodyFiles lacks bodies/stdin.raw")
	}
}

func TestDuplexOneshotUnchanged(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := runCommandWithStdout(ctx, []string{"cat"}, t.TempDir(), "ping\n", nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("runCommandWithStdout: %v", err)
	}
	if got != "ping\n" {
		t.Fatalf("stdout = %q", got)
	}
}
