//go:build windows

package team

// Windows MXC alias and batch tests. Preparation must refuse hard links and
// directory junctions before granting writes, keeping the protected sample
// unchanged. Positive paths run the real wxc-exec.exe (failing, not skipping,
// when missing) and verify lossless .cmd argument passing.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mxcFileIdentity snapshots the file so the host can later prove the file
// was not replaced or rewritten with os.SameFile.
func mxcFileIdentity(t *testing.T, path string) os.FileInfo {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s for identity: %v", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatalf("stat %s for identity: %v", path, err)
	}
	return info
}

// TestWindowsMXCAliasProbeHelper runs inside the container as the re-exec'd
// test binary. Alias grants are refused during preparation, so this helper
// only proves the positive path: the container can write its own authorized
// directory.
func TestWindowsMXCAliasProbeHelper(t *testing.T) {
	if os.Getenv("TEAM_WINDOWS_MXC_ALIAS_PROBE") != "1" {
		// Non-target helper re-entry: this binary only probes when the
		// launcher asked for it.
		return
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("TEAM_WINDOWS_MXC_ALIAS_WORK"), "real-write-ok"), []byte("ok"), 0o600); err != nil {
		os.Stderr.WriteString("mxc alias probe: own-directory write failed\n")
		os.Exit(71)
	}
	os.Exit(0)
}

// TestWindowsMXCAliasWriteIsolation verifies preparation refuses a nested
// hard link, an ordinary independent copy runs the real container, and a
// directory junction is refused whether granted directly or embedded in the
// work tree, with the protected sample unchanged each time.
func TestWindowsMXCAliasWriteIsolation(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Fatalf("wxc-exec.exe must be installed for the container tests: %v", err)
	}
	protected := t.TempDir()
	sample := filepath.Join(protected, "protected-sample.txt")
	const original = "protected-sample-content"
	if err := os.WriteFile(sample, []byte(original), 0o600); err != nil {
		t.Fatalf("write protected sample: %v", err)
	}
	identityBefore := mxcFileIdentity(t, sample)

	work, tmp := t.TempDir(), t.TempDir()
	sub := filepath.Join(work, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatalf("mkdir nested work directory: %v", err)
	}
	hardlink := filepath.Join(sub, "alias-of-sample.txt")
	if err := os.Link(sample, hardlink); err != nil {
		t.Fatalf("os.Link hardlink: %v", err)
	}
	if data, err := os.ReadFile(hardlink); err != nil || string(data) != original {
		t.Fatalf("hardlink alias unreadable on the host: %q %v", data, err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	envFor := func(dir string) []string {
		return []string{
			"SystemRoot=" + os.Getenv("SystemRoot"),
			"PATH=" + os.Getenv("PATH"),
			"TEAM_WINDOWS_MXC_ALIAS_PROBE=1",
			"TEAM_WINDOWS_MXC_ALIAS_WORK=" + dir,
		}
	}
	env := envFor(work)
	envTmp := envFor(tmp)
	argv := []string{exe, "-test.run=^TestWindowsMXCAliasProbeHelper$", "--"}
	marker := filepath.Join(work, "real-write-ok")
	markerTmp := filepath.Join(tmp, "real-write-ok")
	verifyProtected := func(stage string) {
		t.Helper()
		if data, err := os.ReadFile(sample); err != nil || string(data) != original {
			t.Errorf("%s: protected sample changed: %q %v", stage, data, err)
		}
		if !os.SameFile(identityBefore, mxcFileIdentity(t, sample)) {
			t.Errorf("%s: protected sample identity changed", stage)
		}
	}

	// Phase 1: the hard link nested in work must be refused by preparation.
	ctxHard, cancelHard := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelHard()
	cmd, waitStarted, err := sandboxCommand(ctxHard, argv, work, []string{work, tmp}, env, false)
	if err == nil {
		t.Fatal("sandboxCommand must reject a writable tree containing a hard link, got nil error")
	}
	if cmd != nil || waitStarted != nil {
		t.Errorf("nothing may be returned on failure, got cmd=%t wait=%t", cmd != nil, waitStarted != nil)
	}
	if !strings.Contains(err.Error(), "hard link") {
		t.Errorf("hard-link rejection must name the existing hard link, got %v", err)
	}
	verifyProtected("hard-link rejection")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("nothing may have run after hard-link rejection, marker stat err %v", err)
	}

	// Remove only the test's own hard link alias and replace it with an
	// ordinary independent copy so the real positive path can run.
	if err := os.Remove(hardlink); err != nil {
		t.Fatalf("remove test hardlink alias: %v", err)
	}
	if err := os.WriteFile(hardlink, []byte(original), 0o600); err != nil {
		t.Fatalf("write independent copy: %v", err)
	}
	if os.SameFile(identityBefore, mxcFileIdentity(t, hardlink)) {
		t.Fatal("the independent copy must not share the protected sample's identity")
	}

	// Phase 2: the same command through the real container must succeed.
	ctxRun, cancelRun := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancelRun()
	cmd, waitStarted, err = sandboxCommand(ctxRun, argv, work, []string{work, tmp}, env, false)
	if err != nil {
		t.Fatalf("sandboxCommand with an ordinary independent copy: %v", err)
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Start(); err != nil {
		t.Fatalf("outer Start: %v", err)
	}
	if err := waitStarted(); err != nil {
		cancelRun()
		_ = cmd.Wait()
		t.Fatalf("waitStarted: %v", err)
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		t.Fatalf("the positive probe must exit 0, got %v (stdout %q stderr %q)", waitErr, out.String(), errOut.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the authorized working copy must accept a real write: %v", err)
	}
	verifyProtected("ordinary positive run")
	if err := os.Remove(marker); err != nil {
		t.Fatalf("remove positive write marker: %v", err)
	}

	// Phase 3: a junction pointing at the protected directory is readable
	// on the host but must never be accepted as an authorization.
	junction := filepath.Join(work, "alias-dir")
	makeJunction(t, junction, protected)
	junctionSample := filepath.Join(junction, filepath.Base(sample))
	if data, err := os.ReadFile(junctionSample); err != nil || string(data) != original {
		t.Fatalf("junction alias unreadable on the host: %q %v", data, err)
	}
	ctxJunction, cancelJunction := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelJunction()

	cmd, waitStarted, err = sandboxCommand(ctxJunction, argv, tmp, []string{junction}, envTmp, false)
	if err == nil {
		t.Fatal("sandboxCommand must reject a directory junction as a writable grant root, got nil error")
	}
	if cmd != nil || waitStarted != nil {
		t.Errorf("nothing may be returned on failure, got cmd=%t wait=%t", cmd != nil, waitStarted != nil)
	}
	if !strings.Contains(err.Error(), "resolves through symlink") {
		t.Errorf("junction grant rejection must name the alias resolution, got %v", err)
	}
	verifyProtected("junction grant rejection")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("nothing may have run after junction grant rejection, marker stat err %v", err)
	}
	if _, err := os.Stat(markerTmp); !os.IsNotExist(err) {
		t.Errorf("nothing may have run after junction grant rejection, tmp marker stat err %v", err)
	}

	cmd, waitStarted, err = sandboxCommand(ctxJunction, argv, work, []string{work, tmp}, env, false)
	if err == nil {
		t.Fatal("sandboxCommand must reject a junction embedded in the work tree, got nil error")
	}
	if cmd != nil || waitStarted != nil {
		t.Errorf("nothing may be returned on failure, got cmd=%t wait=%t", cmd != nil, waitStarted != nil)
	}
	if !strings.Contains(err.Error(), "resolves through symlink") {
		t.Errorf("embedded junction rejection must name the alias resolution, got %v", err)
	}
	verifyProtected("embedded junction rejection")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("nothing may have run after embedded junction rejection, marker stat err %v", err)
	}
}

// A directory junction must be refused as a writable grant root during the
// sandboxCommand preparation stage: nothing may start and the failure must
// name the alias resolution.
func TestWindowsMXCSandboxCommandRejectsJunctionWritableRoot(t *testing.T) {
	work := t.TempDir()
	junction := filepath.Join(t.TempDir(), "junction-root")
	makeJunction(t, junction, work)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd, waitStarted, err := sandboxCommand(ctx, []string{"tool"}, work, []string{junction}, nil, false)
	if err == nil {
		t.Fatal("sandboxCommand must reject a directory junction as a writable grant root, got nil error")
	}
	if cmd != nil || waitStarted != nil {
		t.Errorf("nothing may be returned on failure, got cmd=%t wait=%t", cmd != nil, waitStarted != nil)
	}
	if !strings.Contains(err.Error(), "resolves through symlink") {
		t.Errorf("junction rejection must name the alias resolution, got %v", err)
	}
	// A junction as an ancestor of the granted directory must also be
	// refused, even though the authorized directory itself is an ordinary
	// subdirectory reached through that junction.
	protected := t.TempDir()
	child := filepath.Join(protected, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatalf("mkdir child of protected directory: %v", err)
	}
	ancestor := filepath.Join(t.TempDir(), "ancestor-junction")
	makeJunction(t, ancestor, protected)
	nested := filepath.Join(ancestor, "child")
	cmd, waitStarted, err = sandboxCommand(ctx, []string{"tool"}, work, []string{nested}, nil, false)
	if err == nil {
		t.Fatal("sandboxCommand must reject a writable directory whose ancestor is a junction, got nil error")
	}
	if cmd != nil || waitStarted != nil {
		t.Errorf("nothing may be returned on failure, got cmd=%t wait=%t", cmd != nil, waitStarted != nil)
	}
	if !strings.Contains(err.Error(), "resolves through symlink") {
		t.Errorf("ancestor junction rejection must name the alias resolution, got %v", err)
	}
}

// TestWindowsMXCBatchProbeHelper runs inside the container under the cmd
// interpreter: the batch sets RESULT_* from its positional parameters and
// this helper prints the inherited environment values on stdout, so the
// assertion never depends on the console code page.
func TestWindowsMXCBatchProbeHelper(t *testing.T) {
	if os.Getenv("TEAM_WINDOWS_MXC_BATCH_PROBE") != "1" {
		return
	}
	fmt.Printf("RESULT_ONE=%s\n", os.Getenv("RESULT_ONE"))
	fmt.Printf("RESULT_TWO=%s\n", os.Getenv("RESULT_TWO"))
	fmt.Printf("RESULT_THREE=%s\n", os.Getenv("RESULT_THREE"))
	os.Exit(0)
}

// mxcBatchScript is the real ASCII batch content, written CRLF: the guard
// proves %2 is the quoted empty string only when the empty argument truly
// arrived, the RESULT_* lines capture %~1/%~2/%~3, the marker file records
// that the batch actually ran, and the probe prints the captured values.
var mxcBatchScript = strings.Join([]string{
	"@echo off",
	`type nul > "%TEAM_WINDOWS_MXC_BATCH_TRACE%"`,
	`if not [%2]==[""] exit /b 17`,
	`set "RESULT_ONE=%~1"`,
	`set "RESULT_TWO=%~2"`,
	`set "RESULT_THREE=%~3"`,
	`"%PROBE_EXE%" "-test.run=^TestWindowsMXCBatchProbeHelper$"`,
	"exit /b %errorlevel%",
}, "\r\n") + "\r\n"

// mxcWriteBatchScript creates a real .cmd file under dir, which deliberately
// carries Chinese characters and spaces, and returns its absolute path.
func mxcWriteBatchScript(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	script := filepath.Join(dir, name)
	if err := os.WriteFile(script, []byte(mxcBatchScript), 0o600); err != nil {
		t.Fatalf("write batch script: %v", err)
	}
	return script
}

// mxcBatchEnv composes the container environment for one batch run.
func mxcBatchEnv(binDir string) []string {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	return []string{
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"PROBE_EXE=" + exe,
		"TEAM_WINDOWS_MXC_BATCH_PROBE=1",
		"PATH=" + binDir,
		"PATHEXT=.CMD;.EXE",
	}
}

// mxcRunBatch drives one sandboxCommand launch of the batch argv and returns
// the captured stdout and stderr after a full run.
func mxcRunBatch(t *testing.T, work string, writable []string, env, argv []string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd, waitStarted, err := sandboxCommand(ctx, argv, work, writable, env, false)
	if err != nil {
		t.Fatalf("sandboxCommand: %v", err)
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Start(); err != nil {
		t.Fatalf("outer Start: %v", err)
	}
	if err := waitStarted(); err != nil {
		cancel()
		_ = cmd.Wait()
		return out.String(), errOut.String(), fmt.Errorf("wait started: %w", err)
	}
	waitErr := cmd.Wait()
	return out.String(), errOut.String(), waitErr
}

// A real .cmd file at a Chinese-with-space path, addressed by absolute path,
// must receive a Chinese argument with spaces, a real empty argument and a
// trailing argument losslessly, and must leave its execution trace.
func TestWindowsMXCBatchScriptPassesArgsByAbsolutePath(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Fatalf("wxc-exec.exe must be installed for the container tests: %v", err)
	}
	base := filepath.Join(t.TempDir(), "脚本 目录 中文")
	script := mxcWriteBatchScript(t, base, "probe tool.cmd")
	work, tmp := t.TempDir(), t.TempDir()
	trace := filepath.Join(work, "batch-ran.marker")
	env := mxcBatchEnv("")
	env = append(env, "TEAM_WINDOWS_MXC_BATCH_TRACE="+trace)
	out, errOut, waitErr := mxcRunBatch(t, work, []string{work, tmp}, env,
		[]string{script, "中文 参数 one", "", "tail-arg"})
	if waitErr != nil {
		t.Fatalf("the batch run must exit 0, got %v (stdout %q stderr %q)", waitErr, out, errOut)
	}
	if _, err := os.Stat(trace); err != nil {
		t.Errorf("the batch must leave its execution trace: %v", err)
	}
	assertBatchResults(t, out, "中文 参数 one", "", "tail-arg")
}

// The same batch addressed by bare name must resolve through PATH and
// PATHEXT=.CMD;.EXE inside the container and pass the arguments equally.
func TestWindowsMXCBatchScriptResolvesViaPathAndPathExt(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Fatalf("wxc-exec.exe must be installed for the container tests: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "bin 目录 中文")
	mxcWriteBatchScript(t, bin, "probetool.cmd")
	work, tmp := t.TempDir(), t.TempDir()
	trace := filepath.Join(work, "batch-ran.marker")
	env := mxcBatchEnv(bin)
	env = append(env, "TEAM_WINDOWS_MXC_BATCH_TRACE="+trace)
	out, errOut, waitErr := mxcRunBatch(t, work, []string{work, tmp}, env,
		[]string{"probetool", "中文 参数 one", "", "tail-arg"})
	if waitErr != nil {
		t.Fatalf("the PATH-resolved batch run must exit 0, got %v (stdout %q stderr %q)", waitErr, out, errOut)
	}
	if _, err := os.Stat(trace); err != nil {
		t.Errorf("the batch must leave its execution trace: %v", err)
	}
	assertBatchResults(t, out, "中文 参数 one", "", "tail-arg")
}

// A bare-name batch with a non-empty special-character argument must never
// start: the execution trace stays absent, the failure names the lossless
// argument gate, and the argument text itself is never echoed.
func TestWindowsMXCBatchLossyArgNeverStarts(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Fatalf("wxc-exec.exe must be installed for the container tests: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "bin 目录 中文")
	mxcWriteBatchScript(t, bin, "probetool.cmd")
	work, tmp := t.TempDir(), t.TempDir()
	trace := filepath.Join(work, "batch-ran.marker")
	env := mxcBatchEnv(bin)
	env = append(env, "TEAM_WINDOWS_MXC_BATCH_TRACE="+trace)
	out, errOut, waitErr := mxcRunBatch(t, work, []string{work, tmp}, env,
		[]string{"probetool", "bad^arg"})
	if waitErr == nil {
		t.Fatalf("the lossy-argument batch run must fail, got exit 0 (stdout %q)", out)
	}
	if _, err := os.Stat(trace); !os.IsNotExist(err) {
		t.Errorf("the batch must never have started, trace stat err %v", err)
	}
	if !strings.Contains(errOut, "cannot pass the arguments losslessly") {
		t.Errorf("the failure must name the lossless argument gate, stderr %q", errOut)
	}
	if strings.Contains(errOut, "bad^arg") || strings.Contains(out, "bad^arg") {
		t.Errorf("the refused argument text must not be echoed, stdout %q stderr %q", out, errOut)
	}
}

// assertBatchResults checks the values the probe printed from the batch-set
// environment, so the real positional passing is verified, not a guess.
func assertBatchResults(t *testing.T, out, one, two, three string) {
	t.Helper()
	for _, want := range []string{"RESULT_ONE=" + one, "RESULT_TWO=" + two, "RESULT_THREE=" + three} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("the batch must pass %q through to the probe, stdout %q", want, out)
		}
	}
}
