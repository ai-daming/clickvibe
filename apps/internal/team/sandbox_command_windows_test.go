//go:build windows

package team

// Windows sandboxCommand tests for issue A (MXC isolation): the policy is
// built from the authorized argv, working directory and final filtered
// environment; the outer wrapper starts through winproc and receives only
// its base environment plus the policy; the inner start is confirmed
// through the random status file in an authorized directory that survives
// a fast tool exit until the outer side consumes it; the duplex streams,
// binary stdout, separate stderr and the tool's own non-zero exit code all
// survive the wrapper chain. Every path here is deterministic or runs the
// real wxc-exec.exe; a machine without the tool fails the positive tests
// instead of skipping them.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The inner probe runs inside the container as the re-exec'd test binary.
func TestWindowsMXCInnerProbe(t *testing.T) {
	if os.Getenv("TEAM_WINDOWS_MXC_PROBE") != "1" {
		// Non-target helper re-entry: this binary only probes when the
		// launcher asked for it.
		return
	}
	// The container temporaries must stay inside the authorized directory
	// wherever they are observed (names compare case-insensitively); the
	// values themselves are never printed.
	if want := os.Getenv("TEAM_WINDOWS_MXC_EXPECT_TEMP"); want != "" {
		for _, name := range []string{"TEMP", "TMP", "LOCALAPPDATA", "TMPDIR"} {
			if !strings.EqualFold(os.Getenv(name), want) {
				os.Stderr.WriteString("mxc probe: container temporary " + name + " is outside the authorized directory\n")
				os.Exit(72)
			}
		}
	}
	// Stream stdin back byte for byte as it arrives; buffering the whole
	// input first would not prove the duplex path works.
	if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
		os.Stderr.WriteString("mxc probe: echo stdin failed\n")
		os.Exit(71)
	}
	os.Stderr.WriteString("mxc-probe-stderr-marker\n")
	if dir := os.Getenv("TEAM_WINDOWS_MXC_PROBE_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "inner-ok"), []byte("ok"), 0o600); err != nil {
			os.Stderr.WriteString("mxc probe: write marker failed\n")
			os.Exit(70)
		}
	}
	if peer := os.Getenv("TEAM_WINDOWS_MXC_PROBE_PEER"); peer != "" {
		if err := os.WriteFile(filepath.Join(peer, "intrude"), []byte("x"), 0o600); err == nil {
			os.Stdout.WriteString("intrude=ok\n")
		} else {
			os.Stdout.WriteString("intrude=denied\n")
		}
	}
	code := 0
	if v := os.Getenv("TEAM_WINDOWS_MXC_PROBE_EXIT"); v != "" {
		code = int(v[0]-'0') % 10
	}
	os.Exit(code)
}

// The container command line keeps the approved argv as its tail and the
// shared managedCodex rewrite applies on the verified isolated path only.
func TestWindowsMXCInnerCommandKeepsArgvAndManagedCodex(t *testing.T) {
	work, tmp := t.TempDir(), t.TempDir()
	if _, err := sandboxPaths([]string{"codex", "--sandbox", "runner", "exec"}, work, []string{tmp}); err != nil {
		t.Fatalf("sandboxPaths: %v", err)
	}
	argv := []string{"codex", "--sandbox", "runner", "exec"}
	inner := append([]string{`C:\runner.exe`, mxcInnerArgv0, "status", tmp}, argv...)
	if tail := inner[len(inner)-len(argv):]; !slices.Equal(tail, argv) {
		t.Fatalf("inner tail must keep the authorized argv, got %v", tail)
	}
	managedCodex(inner, argv)
	if !slices.Equal(inner[len(inner)-len(argv):], []string{"codex", "--sandbox", "danger-full-access", "exec"}) {
		t.Errorf("managed Codex rewrite missing: %v", inner)
	}
	// A command whose tail is not the authorized argv is never rewritten.
	other := []string{`C:\runner.exe`, mxcInnerArgv0, "status", tmp, "codex", "--sandbox", "runner"}
	managedCodex(other, argv)
	if slices.Equal(other[len(other)-3:], []string{"codex", "--sandbox", "danger-full-access"}) {
		t.Errorf("rewrote a command whose tail is not the authorized argv: %v", other)
	}
	// Plain commands pass through untouched.
	plain := append([]string{`C:\runner.exe`, mxcInnerArgv0, "status", tmp}, "git", "status")
	managedCodex(plain, plain[4:])
	if !slices.Equal(plain[4:], []string{"git", "status"}) {
		t.Errorf("plain command was modified: %v", plain)
	}
}

// The container temporaries come from the authorized directories, never
// from the host: work/.git wins whenever it is a real directory (so a
// private Git working copy without any writable grant keeps the status out
// of `git add -A`), then an authorized TMPDIR outside the work dir, then
// the first authorized directory outside the work dir, and only a non-Git
// run with no other authorized directory falls back to the work dir itself.
func TestWindowsMXCTmpRootStaysInsideAuthorizedDirectories(t *testing.T) {
	work, tmp, art := t.TempDir(), t.TempDir(), t.TempDir()
	paths, err := sandboxPaths([]string{"tool"}, work, []string{tmp, art})
	if err != nil {
		t.Fatalf("sandboxPaths: %v", err)
	}
	got, err := mxcTmpRoot(paths, []string{"TMPDIR=" + tmp, "TEMP=" + work})
	if err != nil {
		t.Fatalf("mxcTmpRoot: %v", err)
	}
	if !strings.EqualFold(got, tmp) {
		t.Errorf("authorized TMPDIR must win: got %q want %q", got, tmp)
	}
	got, err = mxcTmpRoot(paths, nil)
	if err != nil {
		t.Fatalf("mxcTmpRoot: %v", err)
	}
	if !strings.EqualFold(got, tmp) {
		t.Errorf("without TMPDIR the first authorized directory outside the work dir must win: got %q want %q", got, tmp)
	}
	onlyWork, err := sandboxPaths([]string{"tool"}, work, nil)
	if err != nil {
		t.Fatalf("sandboxPaths: %v", err)
	}
	got, err = mxcTmpRoot(onlyWork, nil)
	if err != nil {
		t.Fatalf("mxcTmpRoot: %v", err)
	}
	if !strings.EqualFold(got, work) {
		t.Errorf("with no separate authorized directory the work dir serves: got %q want %q", got, work)
	}
	// A TMPDIR outside the authorized set must not be adopted.
	outside := filepath.Dir(tmp)
	got, err = mxcTmpRoot(paths, []string{"TMPDIR=" + outside})
	if err != nil {
		t.Fatalf("mxcTmpRoot: %v", err)
	}
	if strings.EqualFold(got, outside) {
		t.Errorf("an unauthorized TMPDIR must be ignored, got %q", got)
	}
}

// Private Git uses .git for its own status while models keep their authorized TMPDIR.
func TestWindowsMXCTmpRootPrefersGitDir(t *testing.T) {
	work, tmp := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(work, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitOnly, err := sandboxPaths([]string{"git"}, work, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := mxcTmpRoot(gitOnly, []string{"TMPDIR=" + tmp})
	if err != nil || !strings.EqualFold(got, filepath.Join(work, ".git")) {
		t.Fatalf("private Git status root %q: %v", got, err)
	}
	paths, err := sandboxPaths([]string{"tool"}, work, []string{tmp})
	if err != nil {
		t.Fatal(err)
	}
	got, err = mxcTmpRoot(paths, []string{"TMPDIR=" + tmp})
	if err != nil || !strings.EqualFold(got, tmp) {
		t.Fatalf("model TMPDIR %q, want %q: %v", got, tmp, err)
	}
	// A .git file (the linked-worktree layout) is not a directory and is
	// refused; the ordinary rules take over.
	if err := os.Remove(filepath.Join(work, ".git")); err != nil {
		t.Fatalf("remove .git dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(work, ".git"), []byte("gitdir: elsewhere\n"), 0o600); err != nil {
		t.Fatalf("write .git file: %v", err)
	}
	got, err = mxcTmpRoot(paths, []string{"TMPDIR=" + tmp})
	if err != nil {
		t.Fatalf("mxcTmpRoot aliased: %v", err)
	}
	if !strings.EqualFold(got, tmp) {
		t.Errorf("an aliased .git must be refused and the authorized TMPDIR must win: got %q", got)
	}
}

// The read-only roots cover the volumes of the working directory, the
// runner executable and PATH — deduplicated case-insensitively — and stay
// read-only volumes: nothing here can escalate into the writable set.
func TestWindowsMXCReadonlyRoots(t *testing.T) {
	t.Setenv("PATH", `C:\Program Files\Git\cmd;D:\tools`)
	work := `C:\work\demo`
	exe := `c:\runner\cv-runner.exe`
	roots := mxcReadonlyRoots(work, exe)
	if len(roots) != 2 {
		t.Fatalf("readonly roots must dedupe to the distinct volumes, got %v", roots)
	}
	if !slices.ContainsFunc(roots, func(r string) bool { return strings.EqualFold(r, `C:\`) }) {
		t.Errorf("the work and exe volume must be granted read-only, got %v", roots)
	}
	if !slices.ContainsFunc(roots, func(r string) bool { return strings.EqualFold(r, `D:\`) }) {
		t.Errorf("the PATH volume must be granted read-only, got %v", roots)
	}
	// Relative PATH entries never widen the grant.
	t.Setenv("PATH", "relative\\bin")
	if roots := mxcReadonlyRoots(work, exe); len(roots) != 1 {
		t.Errorf("a relative PATH entry must not add a volume, got %v", roots)
	}
}

// The policy carries exactly the authorized scope and nothing else: the
// validated directories, the derived read-only roots, the composed inner
// command line, and the final filtered environment.
func TestWindowsMXCPolicyCarriesAuthorizedScopeOnly(t *testing.T) {
	t.Setenv("SYSTEMROOT", `C:\WINDOWS`)
	work, tmp := t.TempDir(), t.TempDir()
	paths, err := sandboxPaths([]string{"tool", "arg 中文 with space"}, work, []string{tmp})
	if err != nil {
		t.Fatalf("sandboxPaths: %v", err)
	}
	inner := []string{`C:\runner.exe`, mxcInnerArgv0, "status", tmp, "tool", "arg 中文 with space"}
	// The credential exists only in the ambient environment; the caller's
	// final filtered env never carries it, so it must not appear in the
	// policy either.
	t.Setenv("OPENAI_API_KEY", "sk-fake-not-a-real-key")
	env := []string{
		"TEAM_WINDOWS_MXC_MARKER=keep-me",
		"TEMP=" + filepath.Join(work, "host-temp"),
		"temp=" + filepath.Join(work, "host-temp-lower"),
		"TMPDIR=" + work,
		"MXC_CONFIG_BASE64=nested-must-be-filtered",
	}
	readonly := []string{`C:\`}
	raw, err := mxcPolicyBytes(paths, inner, env, tmp, readonly)
	if err != nil {
		t.Fatalf("mxcPolicyBytes: %v", err)
	}
	var policy struct {
		Version     string `json:"version"`
		Containment string `json:"containment"`
		Lifecycle   struct {
			DestroyOnExit bool `json:"destroyOnExit"`
		} `json:"lifecycle"`
		Fallback struct {
			AllowDaclMutation bool `json:"allowDaclMutation"`
		} `json:"fallback"`
		Telemetry struct {
			Enabled bool `json:"enabled"`
		} `json:"telemetry"`
		Process struct {
			Cwd         string   `json:"cwd"`
			CommandLine string   `json:"commandLine"`
			Env         []string `json:"env"`
		} `json:"process"`
		Filesystem struct {
			ReadonlyPaths  []string `json:"readonlyPaths"`
			ReadwritePaths []string `json:"readwritePaths"`
		} `json:"filesystem"`
	}
	if err := json.Unmarshal(raw, &policy); err != nil {
		t.Fatalf("policy is not valid JSON: %v", err)
	}
	if policy.Version == "" || policy.Containment != "processcontainer" || !policy.Lifecycle.DestroyOnExit || policy.Fallback.AllowDaclMutation || policy.Telemetry.Enabled {
		t.Errorf("policy header wrong: %+v", policy)
	}
	if !strings.EqualFold(policy.Process.Cwd, paths.dir) {
		t.Errorf("policy cwd = %q, want the authorized work dir %q", policy.Process.Cwd, paths.dir)
	}
	if !strings.Contains(policy.Process.CommandLine, "arg 中文 with space") || !strings.Contains(policy.Process.CommandLine, mxcInnerArgv0) {
		t.Errorf("policy command line lost the approved argv: %q", policy.Process.CommandLine)
	}
	found := map[string]string{}
	for _, kv := range policy.Process.Env {
		k, v, _ := strings.Cut(kv, "=")
		found[strings.ToUpper(k)] = v
	}
	if found["TEMP"] != tmp || found["TMP"] != tmp || found["LOCALAPPDATA"] != tmp {
		t.Errorf("container temporaries must be overridden to the authorized dir, got %v", found)
	}
	if found["TEAM_WINDOWS_MXC_MARKER"] != "keep-me" {
		t.Errorf("final environment entries must travel unchanged, got %v", found)
	}
	if found["TMPDIR"] != work {
		t.Errorf("TMPDIR must keep its original convention, got %q", found["TMPDIR"])
	}
	if found["SYSTEMROOT"] != `C:\WINDOWS` {
		t.Errorf("the Windows-required SYSTEMROOT must be ensured, got %q", found["SYSTEMROOT"])
	}
	if _, ok := found["MXC_CONFIG_BASE64"]; ok {
		t.Error("an external MXC_CONFIG_BASE64 must be filtered from the container environment")
	}
	if _, ok := found["OPENAI_API_KEY"]; ok {
		t.Error("the filtered environment is authoritative; the ambient credential must not be carried in")
	}
	// An explicitly authorized credential entry keeps its original value.
	kept := mxcTempEnv([]string{"OPENAI_API_KEY=sk-fake-not-a-real-key"}, tmp)
	if !slices.Contains(kept, "OPENAI_API_KEY=sk-fake-not-a-real-key") {
		t.Errorf("an authorized credential entry must travel unchanged, got %v", kept)
	}
	if len(policy.Filesystem.ReadonlyPaths) != 1 || !strings.EqualFold(policy.Filesystem.ReadonlyPaths[0], `C:\`) {
		t.Errorf("the derived read-only roots must travel, got %v", policy.Filesystem.ReadonlyPaths)
	}
	if len(policy.Filesystem.ReadwritePaths) != len(paths.writable) {
		t.Errorf("read-write paths = %v, want the validated writable set %v", policy.Filesystem.ReadwritePaths, paths.writable)
	}
}

// The container environment composes case-insensitively with the later
// spelling winning, filters the external config variable, and ensures the
// Windows-required variables.
func TestWindowsMXCTempEnvLastWinsCaseInsensitive(t *testing.T) {
	t.Setenv("SYSTEMROOT", `C:\WINDOWS`)
	got := mxcTempEnv([]string{"MARKER=first", "marker=last", "TEMP=A1", "temp=B2", "MXC_CONFIG_BASE64=x"}, `T:\tmp`)
	var marker string
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "MARKER":
			marker = v
		case "TEMP":
			if v != `T:\tmp` {
				t.Errorf("every temporary spelling must be overridden to the authorized dir, got %q", kv)
			}
		case "MXC_CONFIG_BASE64":
			t.Errorf("the external config variable must be filtered, got %q", kv)
		}
	}
	if marker != "last" {
		t.Errorf("the later spelling must win case-insensitively, got %q", marker)
	}
	joined := strings.Join(got, "\n")
	for _, name := range []string{"LOCALAPPDATA=T:\\tmp", "TMP=T:\\tmp", "SystemRoot=C:\\WINDOWS", "marker=last"} {
		if !strings.Contains(joined, name) {
			t.Errorf("missing required entry %q in %v", name, got)
		}
	}
	// Without SYSTEMROOT anywhere the composition fails the run instead of
	// launching a container the backend would reject.
	t.Setenv("SYSTEMROOT", "")
	got = mxcTempEnv(nil, `T:\tmp`)
	if slices.ContainsFunc(got, func(kv string) bool { return strings.HasPrefix(strings.ToUpper(kv), "SYSTEMROOT=") }) {
		t.Errorf("no SYSTEMROOT source must yield no entry rather than a fake one, got %v", got)
	}
}

// The outer wrapper receives only its base environment and the policy: no
// ambient credential, no host temporary override.
func TestWindowsMXCWrapperEnvCarriesBaseAndPolicyOnly(t *testing.T) {
	t.Setenv("PATH", `C:\tools`)
	t.Setenv("SystemRoot", `C:\WINDOWS`)
	t.Setenv("OPENAI_API_KEY", "sk-fake-not-a-real-key")
	t.Setenv("TEMP", `C:\host-temp`)
	env := mxcWrapperEnv([]byte("policy-bytes"))
	want := []string{"PATH=C:\\tools", "SystemRoot=C:\\WINDOWS", "MXC_CONFIG_BASE64=cG9saWN5LWJ5dGVz"}
	if !slices.Equal(env, want) {
		t.Fatalf("wrapper env must be exactly the base plus policy, got %v want %v", env, want)
	}
}

// A normal .cmd invocation — a backslashed path and non-ASCII arguments —
// must pass the losslessness gate, while every character the cmd
// interpreter would consume (percent, double quote, CR, LF, caret, ampersand,
// pipe, redirection) is refused.
func TestWindowsMXCCMDArgsLosslessCharacters(t *testing.T) {
	for _, a := range []string{`C:\runner\bin\example.cmd`, "arg 中文 with space", `-flag=值`, `/d /c`} {
		if mxcCMDArgLossy(a) {
			t.Errorf("ordinary argument %q must be allowed through the cmd gate", a)
		}
	}
	for _, a := range []string{"100%", `say "hi"`, "a\rb", "a\nb", "a^b", "a&b", "a|b", "a<b", "a>b"} {
		if !mxcCMDArgLossy(a) {
			t.Errorf("argument %q must be refused: the cmd interpreter would consume it", a)
		}
	}
}

// sandboxCommand must fail closed before any process starts when the volume
// root sneaks into the writable set: a whole volume is never a valid grant.
func TestWindowsMXCSandboxCommandRejectsVolumeRoot(t *testing.T) {
	work := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := sandboxCommand(ctx, []string{"tool"}, work, []string{work, `C:\`}, nil, false)
	if err == nil {
		t.Fatal("sandboxCommand must reject a volume root writable, got nil error")
	}
	if !strings.Contains(err.Error(), "volume root") {
		t.Errorf("volume-root rejection must be named, got %v", err)
	}
}

// sandboxCommand must fail closed when the isolation program is missing,
// and the failure must name the stage without starting anything.
func TestWindowsMXCSandboxCommandFailsClosedWithoutTool(t *testing.T) {
	t.Setenv("PATH", "")
	work := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd, waitStarted, err := sandboxCommand(ctx, []string{"tool"}, work, []string{work}, nil, false)
	if err == nil {
		t.Fatal("sandboxCommand must fail when wxc-exec.exe is missing, got nil error")
	}
	if cmd != nil || waitStarted != nil {
		t.Errorf("nothing may be returned on failure, got cmd=%t wait=%t", cmd != nil, waitStarted != nil)
	}
	if !strings.Contains(err.Error(), "sandbox unavailable") {
		t.Errorf("missing-tool failure must name the stage, got %v", err)
	}
}

// SandboxToolUsable probes wxc-exec.exe through the same resolution path
// sandboxCommand uses, reporting "sandbox unavailable" when it is missing.
func TestWindowsSandboxToolUsable(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Fatalf("wxc-exec.exe must be installed for the container tests: %v", err)
	}
	if err := SandboxToolUsable(); err != nil {
		t.Fatalf("a healthy Windows sandbox tool must pass: %v", err)
	}
	t.Setenv("PATH", "")
	err := SandboxToolUsable()
	if err == nil {
		t.Fatal("an unusable Windows sandbox tool must fail the probe")
	}
	if !strings.Contains(err.Error(), "sandbox unavailable") {
		t.Errorf("missing-tool failure must name the stage, got %v", err)
	}
}

// The full positive path through the real wrapper chain: waitStarted
// confirms the inner start through the status file, the duplex stream
// round-trips two batches byte for byte while it is live, stderr stays
// separate, the boundary denies a write outside the granted directories,
// the exit code survives, and no status residue is left behind.
func TestWindowsMXCSandboxCommandRunsInsideContainer(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Fatalf("wxc-exec.exe must be installed for the container tests: %v", err)
	}
	work, tmp, peer := t.TempDir(), t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	argv := []string{exe, "-test.run=^TestWindowsMXCInnerProbe$", "--"}
	env := []string{
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"PATH=" + os.Getenv("PATH"),
		"TEAM_WINDOWS_MXC_PROBE=1",
		"TEAM_WINDOWS_MXC_PROBE_DIR=" + work,
		"TEAM_WINDOWS_MXC_PROBE_PEER=" + peer,
		"TEAM_WINDOWS_MXC_PROBE_EXIT=3",
		"TEAM_WINDOWS_MXC_EXPECT_TEMP=" + tmp,
		"TMPDIR=" + tmp,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd, waitStarted, err := sandboxCommand(ctx, argv, work, []string{work, tmp}, env, true)
	if err != nil {
		t.Fatalf("sandboxCommand: %v", err)
	}
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("outer Start: %v", err)
	}
	// On any failure after Start, stop the whole tree and reap the command
	// so no orphan survives the test process.
	done := false
	defer func() {
		if done {
			return
		}
		cancel()
		_ = cmd.Wait()
	}()
	if err := waitStarted(); err != nil {
		t.Fatalf("waitStarted: %v", err)
	}
	// Prove the duplex path while it is live: each batch must come back in
	// full before the next one is sent, byte for byte.
	payload := []byte("duplex-payload\x00中文\x01tail")
	batches := [][]byte{payload[:len("duplex-payload")], payload[len("duplex-payload"):]}
	var out []byte
	for i, batch := range batches {
		if _, err := stdin.Write(batch); err != nil {
			t.Fatalf("stdin write batch %d: %v", i+1, err)
		}
		echo := make([]byte, len(batch))
		if _, err := io.ReadFull(stdout, echo); err != nil {
			t.Fatalf("echo batch %d: %v", i+1, err)
		}
		if !bytes.Equal(echo, batch) {
			t.Fatalf("echo batch %d must round-trip byte for byte, got %q want %q", i+1, echo, batch)
		}
		out = append(out, echo...)
	}
	// Only after both batches came back does the stream close; the probe
	// then reports the boundary result and exits.
	if err := stdin.Close(); err != nil {
		t.Fatalf("stdin close: %v", err)
	}
	tail, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatalf("read stdout to EOF: %v", err)
	}
	out = append(out, tail...)
	if err := stdout.Close(); err != nil {
		t.Fatalf("stdout close: %v", err)
	}
	done = true
	waitErr := cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(waitErr, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("the probe's own exit code 3 must survive, got %v (%q %q)", waitErr, string(out), errOut.String())
	}
	if !bytes.HasPrefix(out, payload) {
		t.Errorf("stdout must round-trip the payload byte for byte first, got %q", string(out))
	}
	if !strings.Contains(string(out), "intrude=denied") {
		t.Errorf("the write outside the granted directories must be denied, stdout %q", string(out))
	}
	if !strings.Contains(errOut.String(), "mxc-probe-stderr-marker") {
		t.Errorf("stderr must reach the outer capture separately, got %q", errOut.String())
	}
	if marker, err := os.ReadFile(filepath.Join(work, "inner-ok")); err != nil || string(marker) != "ok" {
		t.Errorf("the authorized working copy must receive the probe marker: %q %v", marker, err)
	}
	if _, err := os.Stat(filepath.Join(peer, "intrude")); !os.IsNotExist(err) {
		t.Errorf("the protected directory must not receive writes, stat err %v", err)
	}
	assertNoStartStatusResidue(t, work, filepath.Join(work, ".git"), tmp)
}

// A short command that exits before the outer side polls must still be
// confirmable: this test deliberately waits for the whole process to end
// before calling waitStarted, which must find the status the inner side
// kept readable, clean it up, and leave no residue.
func TestWindowsMXCShortCommandStatusSurvivesExit(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Fatalf("wxc-exec.exe must be installed for the container tests: %v", err)
	}
	work, tmp := t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	argv := []string{exe, "-test.run=^TestWindowsMXCInnerProbe$", "--"}
	env := []string{
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"PATH=" + os.Getenv("PATH"),
		"TEAM_WINDOWS_MXC_PROBE=1",
		"TEAM_WINDOWS_MXC_PROBE_EXIT=0",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd, waitStarted, err := sandboxCommand(ctx, argv, work, []string{work, tmp}, env, false)
	if err != nil {
		t.Fatalf("sandboxCommand: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("outer Start: %v", err)
	}
	// The deliberate race: let the short tool finish completely before the
	// outer side looks for the start confirmation.
	if waitErr := cmd.Wait(); waitErr != nil {
		t.Fatalf("the short command must exit 0, got %v", waitErr)
	}
	if err := waitStarted(); err != nil {
		t.Fatalf("waitStarted after the tool already exited must confirm via the kept status, got %v", err)
	}
	assertNoStartStatusResidue(t, work, filepath.Join(work, ".git"), tmp)
}

// The outer-started / inner-failed case must be distinguishable: a missing
// inner command makes the wrapper exit without any start confirmation, and
// waitStarted must report that instead of letting the caller read the exit
// code as the tool's own result.
func TestWindowsMXCWaitStartedReportsInnerStartFailure(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Fatalf("wxc-exec.exe must be installed for the container tests: %v", err)
	}
	work, tmp := t.TempDir(), t.TempDir()
	missing := filepath.Join(work, "missing-tool.exe")
	env := []string{"SystemRoot=" + os.Getenv("SystemRoot")}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd, waitStarted, err := sandboxCommand(ctx, []string{missing}, work, []string{work, tmp}, env, false)
	if err != nil {
		t.Fatalf("sandboxCommand: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("outer Start: %v", err)
	}
	err = waitStarted()
	if err == nil {
		t.Fatal("waitStarted must report the unconfirmed inner start")
	}
	if !strings.Contains(err.Error(), "inner start not confirmed") {
		t.Errorf("the failure must name the stage, got %v", err)
	}
	if waitErr := cmd.Wait(); waitErr == nil {
		t.Error("the container that lost its inner command must not exit 0")
	}
	assertNoStartStatusResidue(t, work, filepath.Join(work, ".git"), tmp)
}

// assertNoStartStatusResidue checks that the start confirmation leaves no
// residue in the working copy, its .git directory or the authorized
// temporaries once the outer side consumed it (the outer side is the only
// deleter, on success and on failure alike).
func assertNoStartStatusResidue(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "cv-inner-start-") {
				t.Errorf("start confirmation residue %s in %s", e.Name(), dir)
			}
		}
	}
}
