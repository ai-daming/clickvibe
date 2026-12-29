package node

// Focused follow-up evidence/deadline tests (#1021): one absolute bound
// starts at the beginning of preparation and covers requirement resolution,
// acquisition, the locked restore and the original command together; a
// sandbox process that actually started keeps its real failure window even
// when the runner is cancelled; the selected toolchain facts and the real
// locked-restore outcome ride in the per-command receipt as optional
// evidence.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// A thin bound created at the start of preparation covers acquisition: the
// acquisition seam observes a context whose absolute deadline is already the
// command's start-plus-bound, and an acquisition that outlives the bound
// leaves the command explicitly untested with the bounded deadline cause —
// never a started process and never a fresh per-stage window.
func TestVerifyCommandDeadlineCoversPreparationAcquisition(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, ".node-version"), []byte("22.14.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(work, "started")
	scratch, env, toolPath := verifyTestEnv(t, work)
	prefixVerifyHostNode(t, "v20.0.0", "")
	cache, closeCache := verifyToolCache(filepath.Join(t.TempDir(), "go-build"), work, scratch)
	defer closeCache()
	const bound = 400 * time.Millisecond
	var acquireDeadline time.Time
	var acquireCalls int
	stubVerifyProvision(t, func(acq context.Context, _ gocache.Layout, _ toolenv.Spec) (*provision.Installation, error) {
		acquireCalls++
		d, ok := acq.Deadline()
		acquireDeadline = d
		if !ok {
			return nil, errors.New("acquisition ran without the preparation deadline")
		}
		<-acq.Done()
		return nil, acq.Err()
	})
	start := time.Now()
	res := runVerifyCommand(context.Background(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "thin-bound",
		Argv: []string{"node", "probe.js"},
	}, cache, bound)
	elapsed := time.Since(start)
	if res.Outcome != p.PlatformVerifyUntested || !res.StartedAt.IsZero() || !res.EndedAt.IsZero() || res.ExitCode != nil {
		t.Fatalf("a command whose acquisition outlived the bound must stay unstarted untested: %+v", res)
	}
	for _, want := range []string{verifyMissingPrefix, "provision stage", "deadline"} {
		if !strings.Contains(res.Cause, want) {
			t.Fatalf("deadline cause %q misses %q", res.Cause, want)
		}
	}
	if acquireCalls != 1 {
		t.Fatalf("acquire calls = %d, want 1", acquireCalls)
	}
	if acquireDeadline.Before(start.Add(bound-time.Millisecond)) || acquireDeadline.After(start.Add(bound+50*time.Millisecond)) {
		t.Fatalf("acquisition deadline %v is not the single preparation-start bound (start %v, bound %v)", acquireDeadline, start, bound)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("the thin bound did not stop preparation: took %v", elapsed)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the acceptance command started despite the thin bound: %v", err)
	}
}

// A sandbox process that actually started keeps its real failure window and
// output even when the caller is cancelled mid-run; the cancellation is
// proven by a real marker the command wrote inside the candidate checkout.
// A started command is never downgraded to untested.
func TestVerifyCommandCancellationKeepsStartedFailure(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, ".node-version"), []byte("22.14.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(work, "started")
	scratch, env, toolPath := verifyTestEnv(t, work)
	prefixVerifyHostNode(t, "v20.0.0", "")
	cache, closeCache := verifyToolCache(filepath.Join(t.TempDir(), "go-build"), work, scratch)
	defer closeCache()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo v22.14.0; exit 0; fi\n" +
		"printf started > " + shQuoted(marker) + "\n" +
		"echo 'partial output before cancellation' >&2\n" +
		"sleep 30\n" +
		"exit 0\n"
	stubVerifyProvision(t, func(_ context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return &provision.Installation{Dir: writeVerifyFakeRelease(t, layout.Path, spec, script, verifyFakeNPMVersionOnly)}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan p.PlatformVerifyCommandResult, 1)
	go func() {
		done <- runVerifyCommand(ctx, work, scratch, env, toolPath, p.PlatformVerifyCommand{
			Name: "cancelled",
			Argv: []string{"node", "probe.js"},
		}, cache, time.Minute)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never wrote its start marker")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	res := <-done
	if res.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("a cancelled mid-run command must keep its executed failure, got %s: %+v", res.Outcome, res)
	}
	if res.StartedAt.IsZero() || res.EndedAt.Before(res.StartedAt) {
		t.Fatalf("cancelled command lost its real execution window: %+v", res)
	}
	if !strings.Contains(res.Cause, "shutting down") || !strings.Contains(res.Cause, "partial output before cancellation") {
		t.Fatalf("cancelled cause lost shutdown reason/output: %q", res.Cause)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "started" {
		t.Fatalf("the real marker proves the sandbox process ran: %v %q", err, data)
	}
}

// The selected toolchain facts ride in the command result as optional
// evidence: target and probed actual versions, the managed source, the
// absolute entry that really launched, and the companion npm actual — the
// target is never presented as the actual.
func TestVerifyCommandRecordsSelectedToolEvidence(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, ".node-version"), []byte("22.14.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scratch, env, toolPath := verifyTestEnv(t, work)
	prefixVerifyHostNode(t, "v20.0.0", "")
	cache, closeCache := verifyToolCache(filepath.Join(t.TempDir(), "go-build"), work, scratch)
	defer closeCache()
	stubVerifyProvision(t, func(_ context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"--version\" ]; then echo v22.14.0; exit 0; fi\n" +
			"exit 0\n"
		return &provision.Installation{Dir: writeVerifyFakeRelease(t, layout.Path, spec, script, verifyFakeNPMVersionOnly)}, nil
	})
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "evidence",
		Argv: []string{"node", "probe.js"},
	}, cache, 30*time.Second)
	if res.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("probe failed: %+v", res)
	}
	if len(res.Tools) != 1 {
		t.Fatalf("tools evidence = %+v, want exactly the selected node family", res.Tools)
	}
	tool := res.Tools[0]
	if tool.Tool != "node" || tool.Source != "managed" || tool.Version != "22.14.0" {
		t.Fatalf("tool evidence lost family/target/source: %+v", tool)
	}
	if !strings.Contains(tool.Actual, "22.14.0") || !strings.Contains(tool.NPM, "11.20.0") {
		t.Fatalf("tool evidence lost the probed actual versions: %+v", tool)
	}
	if !filepath.IsAbs(tool.Entry) || !strings.Contains(tool.Entry, filepath.Join("bin", "node")) {
		t.Fatalf("tool evidence entry is not the absolute selected executable: %q", tool.Entry)
	}
	if err := (p.PlatformVerifyReceipt{Commands: []p.PlatformVerifyCommandResult{res}, Outcome: p.PlatformVerifyPassed}).Validate(); err == nil {
		t.Fatal("incomplete receipt must still fail validation; construction check only")
	}
}

// A locked restore that ran and failed carries its real outcome as separate
// restore evidence on the untested command result: argv, window, exit code
// and cause — distinct from the command's own (absent) execution.
func TestVerifyCommandRestoreFailureCarriesSeparateEvidence(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-restore-evidence", map[string]string{
		"package.json":      verifyNPMTestPackageJSON,
		"package-lock.json": verifyNPMTestLockJSON,
	})
	req.Commands = []p.PlatformVerifyCommand{{Name: "npm-test", Argv: []string{"npm", "test"}}}
	npmScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ] || [ \"$1\" = \"-v\" ]; then echo 11.20.0; exit 0; fi\n" +
		"if [ \"$1\" = \"ci\" ]; then echo 'lock source unavailable' >&2; exit 18; fi\n" +
		"exit 34\n"
	prefixVerifyHostNPM(t, npmScript)
	cachePath := filepath.Join(t.TempDir(), "go-build")
	r, _ := runVerifyAttemptDirect(t, f, req, cachePath)
	if r.Outcome != p.PlatformVerifyUntested {
		t.Fatalf("outcome = %s, want untested: %+v", r.Outcome, r)
	}
	res := r.Commands[0]
	if res.Restore == nil {
		t.Fatalf("a failed restore must carry separate restore evidence: %+v", res)
	}
	restore := res.Restore
	if strings.Join(restore.Argv, "\x00") != "npm\x00ci\x00--ignore-scripts" {
		t.Fatalf("restore evidence argv = %v", restore.Argv)
	}
	if restore.Outcome != p.PlatformVerifyFailed || restore.ExitCode == nil || *restore.ExitCode != 18 ||
		restore.StartedAt.IsZero() || restore.EndedAt.Before(restore.StartedAt) {
		t.Fatalf("restore evidence lost its real outcome/window: %+v", restore)
	}
	if !strings.Contains(restore.Cause, "lock source unavailable") {
		t.Fatalf("restore evidence lost its cause: %q", restore.Cause)
	}
	if !res.StartedAt.IsZero() || !res.EndedAt.IsZero() || res.ExitCode != nil || res.Outcome != p.PlatformVerifyUntested {
		t.Fatalf("the original command itself must stay unstarted: %+v", res)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("receipt with restore evidence does not validate: %v", err)
	}
}

// A successful restore also stays visible as separate evidence on the
// original command's passed result, so preparation and command outcomes are
// traceable independently.
func TestVerifyCommandRestoreSuccessCarriesEvidence(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-restore-evidence-ok", map[string]string{
		"package.json":      verifyNPMTestPackageJSON,
		"package-lock.json": verifyNPMTestLockJSON,
	})
	req.Commands = []p.PlatformVerifyCommand{{Name: "npm-test", Argv: []string{"npm", "test"}}}
	npmScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ] || [ \"$1\" = \"-v\" ]; then echo 11.20.0; exit 0; fi\n" +
		"if [ \"$1\" = \"ci\" ]; then mkdir -p node_modules/ms; exit 0; fi\n" +
		"if [ \"$1\" = \"test\" ]; then exit 0; fi\n" +
		"exit 34\n"
	prefixVerifyHostNPM(t, npmScript)
	cachePath := filepath.Join(t.TempDir(), "go-build")
	r, _ := runVerifyAttemptDirect(t, f, req, cachePath)
	if r.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("outcome = %s, want passed: %+v", r.Outcome, r)
	}
	res := r.Commands[0]
	if res.Restore == nil || res.Restore.Outcome != p.PlatformVerifyPassed ||
		res.Restore.ExitCode == nil || *res.Restore.ExitCode != 0 {
		t.Fatalf("passed result must carry the passed restore evidence: %+v", res)
	}
	if !res.Restore.StartedAt.Before(res.StartedAt) {
		t.Fatalf("restore evidence window is not before the command window: restore %v command %v", res.Restore.EndedAt, res.StartedAt)
	}
	if len(res.Tools) != 1 || res.Tools[0].Tool != "node" {
		t.Fatalf("npm command lost its selected toolchain evidence: %+v", res.Tools)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("receipt does not validate: %v", err)
	}
}
