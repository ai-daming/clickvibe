//go:build windows

package bootstrap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowsIsolationMissingExecutorNamesSessionAndAction(t *testing.T) {
	withOverride(t, &mxcLookPath, func(string) (string, error) { return "", errors.New("executable file not found in %PATH%") })
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(t.TempDir())})
	if res.Status != StatusMissing || res.RecoveryHint == "" {
		t.Fatalf("missing MXC = %+v, want missing with hint", res)
	}
	session := windowsSessionReport()
	if !strings.Contains(res.Detail, "wxc-exec.exe") || !strings.Contains(res.Detail, "session: "+session) {
		t.Fatalf("missing detail must name the executor and session %q: %q", session, res.Detail)
	}
	for _, want := range []string{"MXC", "PATH", "re-run", "never skipped"} {
		if !strings.Contains(res.RecoveryHint, want) {
			t.Fatalf("missing hint lacks %q: %q", want, res.RecoveryHint)
		}
	}
}

func TestWindowsIsolationProbeSuccessReportsDesktopOrBackgroundSession(t *testing.T) {
	root := t.TempDir()
	executor := filepath.Join(t.TempDir(), "wxc-exec.exe")
	if err := os.WriteFile(executor, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	withOverride(t, &mxcLookPath, func(string) (string, error) { return executor, nil })
	var probeWork string
	var probeHadDeadline bool
	withOverride(t, &probeMXCContainer, func(ctx context.Context, work string) error {
		probeWork = work
		_, probeHadDeadline = ctx.Deadline()
		if info, err := os.Stat(work); err != nil || !info.IsDir() {
			t.Errorf("probe work directory %q is not an existing directory: info=%v err=%v", work, info, err)
		}
		if work == root {
			t.Errorf("probe must not use the customer root as its temporary work directory")
		}
		return nil
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(root)})
	if res.Status != StatusReady || res.RecoveryHint != "" {
		t.Fatalf("successful MXC probe = %+v, want ready", res)
	}
	if !probeHadDeadline {
		t.Fatal("MXC probe was not bounded by a deadline")
	}
	if probeWork == "" {
		t.Fatal("MXC probe did not receive a work directory")
	}
	if _, err := os.Stat(probeWork); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MXC probe temporary work directory was not removed: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("isolation check wrote into the customer root: entries=%v err=%v", entries, err)
	}
	session := windowsSessionReport()
	if !strings.Contains(res.Detail, executor) || !strings.Contains(res.Detail, "ProcessContainer") || !strings.Contains(res.Detail, session) {
		t.Fatalf("ready detail must name executor, boundary and session %q: %q", session, res.Detail)
	}
}

func TestWindowsIsolationProbeFailureGivesSessionRecovery(t *testing.T) {
	executor := filepath.Join(t.TempDir(), "wxc-exec.exe")
	if err := os.WriteFile(executor, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	withOverride(t, &mxcLookPath, func(string) (string, error) { return executor, nil })
	withOverride(t, &probeMXCContainer, func(context.Context, string) error {
		return errors.New("sandbox: inner start not confirmed: container exited without the start confirmation")
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(t.TempDir())})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("failed MXC probe = %+v, want failed with hint", res)
	}
	session := windowsSessionReport()
	if !strings.Contains(res.Detail, "inner start not confirmed") || !strings.Contains(res.Detail, "session: "+session) {
		t.Fatalf("failure detail must preserve cause and session: %q", res.Detail)
	}
	if res.RecoveryHint != windowsSessionGuidance(session) {
		t.Fatalf("recovery hint = %q, want session guidance %q", res.RecoveryHint, windowsSessionGuidance(session))
	}
	if !strings.Contains(res.RecoveryHint, "never downgraded") {
		t.Fatalf("recovery hint must forbid downgrading isolation: %q", res.RecoveryHint)
	}
}

func TestWindowsIsolationRealProbeMatchesHost(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout+5*time.Second)
	defer cancel()
	res := checkIsolation(ctx, Request{Component: CompIsolation, Context: serverOnlyContext(root)})
	if _, err := exec.LookPath(mxcExecutorName); err != nil {
		if res.Status != StatusMissing {
			t.Fatalf("%s absent but check = %+v, want missing", mxcExecutorName, res)
		}
		return
	}
	switch res.Status {
	case StatusReady:
		if !strings.Contains(res.Detail, "ProcessContainer") || !strings.Contains(res.Detail, "session:") {
			t.Fatalf("ready detail must name the boundary and session: %q", res.Detail)
		}
	case StatusFailed:
		if res.RecoveryHint == "" || !strings.Contains(res.RecoveryHint, "never downgraded") {
			t.Fatalf("failed hook must carry actionable no-downgrade recovery: %+v", res)
		}
	default:
		t.Fatalf("executor present but check = %+v, want ready or failed", res)
	}
}
