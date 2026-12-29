//go:build unix

package bootstrap

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestRunProbeArgvRejectsEmptyAndMissingWorkDir(t *testing.T) {
	dir := t.TempDir()
	if err := runProbeArgv(context.Background(), nil, dir); err == nil {
		t.Fatal("empty probe argv accepted")
	}
	if err := runProbeArgv(context.Background(), []string{"/bin/true"}, t.TempDir()+"/missing"); err == nil {
		t.Fatal("missing probe work dir accepted")
	}
}

func TestRunProbeArgvBoundedFailureOutput(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("x", 400)
	argv := []string{"/bin/sh", "-c", "echo 'probe-prefix " + long + " probe-tail' >&2; exit 7"}
	err := runProbeArgv(context.Background(), argv, dir)
	if err == nil {
		t.Fatal("failing probe returned nil error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "exit status 7") || !strings.Contains(msg, "probe-tail") {
		t.Fatalf("probe error lost exit or output tail: %q", msg)
	}
	if strings.Contains(msg, "probe-prefix") {
		t.Fatalf("probe output was not bounded to its tail: %d bytes", len(msg))
	}
	if len(msg) > 260 {
		t.Fatalf("probe error was not bounded: %d bytes", len(msg))
	}
}

func TestRunProbeArgvDoesNotExposeAmbientEnv(t *testing.T) {
	t.Setenv("CV_BOOTSTRAP_PROBE_SECRET", "must-not-leak")
	dir := t.TempDir()
	argv := []string{"/bin/sh", "-c", `if [ -n "${CV_BOOTSTRAP_PROBE_SECRET-}" ]; then exit 9; fi`}
	if err := runProbeArgv(context.Background(), argv, dir); err != nil {
		t.Fatalf("probe inherited ambient environment: %v", err)
	}
}

func TestRunProbeArgvRejectsFileAsWorkDir(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/file"
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runProbeArgv(context.Background(), []string{"/bin/true"}, file); err == nil {
		t.Fatal("file as probe work dir accepted")
	}
}
