//go:build windows

package team

// Windows isolated command construction: the approved command runs inside
// an MXC ProcessContainer started by the real wxc-exec.exe (itself launched
// through the winproc job-object launcher, so cancellation ends the whole
// tree). The container policy is built from the same authorized argv, working
// directory and final filtered environment the caller approved; it travels
// to the wrapper through one environment variable and never enters
// diagnostics, the working copy or the business streams.
//
// The outer wrapper only proves that the container was requested. The inner
// start — the actual tool start — is confirmed by a short-lived relaunch of
// the Runner executable that runs as the container's first process: it
// starts the approved command with the container's own stdio and only after
// that Start succeeds writes a random status file inside an authorized
// directory. The outer side — the only deleter of a confirmed status —
// removes the file once waitStarted has read it; the inner side never
// deletes it. The status and container temporaries live inside work/.git
// only when the writable set is exactly the working directory and .git is a
// real directory, so a Git working copy never sees them in `git add -A`.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// mxcInnerArgv0 marks the inner start relaunch. It rides as the first
// argument after the executable, because the container command line carries
// the real executable path first; the marker contains ':' and can never
// collide with a test flag or a runner subcommand.
const mxcInnerArgv0 = ":cv-team-mxc-inner:"

// Inner relaunch exit codes for the container's first process. They never
// collide with the winproc launcher's own codes (75, 76) and the status
// file tells the outer side that they are the relaunch's failures, not the
// tool's result.
const (
	mxcExitInnerStartFailed = 73
	mxcExitStatusFailed     = 74
)

const confirmationExit = uint32(windows.WAIT_OBJECT_0)

func init() {
	if len(os.Args) < 3 || os.Args[1] != mxcInnerArgv0 {
		return
	}
	os.Exit(runMXCInner(os.Args[2:]))
}

// sandboxCommand builds the isolated command for one Windows launch. argv,
// dir, writable and env are final: env is the complete filtered environment
// of this run, the endpoint variables it carries never grant paths, and the
// wrapper itself receives only the base environment it needs plus the
// policy — no ambient credential and no temporary override reaches it. On
// failure nothing has started and no command is returned.
func sandboxCommand(ctx context.Context, argv []string, dir string, writable, env []string, duplex bool) (*exec.Cmd, func() error, error) {
	_ = duplex // the container always isolates; no separate duplex gate exists here
	for _, raw := range append([]string{dir}, writable...) {
		if err := checkWritableRootComponents(ctx, raw); err != nil {
			return nil, nil, fmt.Errorf("filesystem isolation: %w", err)
		}
	}
	paths, err := sandboxPaths(argv, dir, writable)
	if err != nil {
		return nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}
	for _, p := range paths.writable {
		if vol := filepath.VolumeName(p); vol != "" && strings.Trim(strings.TrimPrefix(p, vol), `\`) == "" {
			return nil, nil, fmt.Errorf("filesystem isolation: refusing to grant the volume root %s", vol)
		}
	}
	if err := verifyWritableTrees(ctx, paths.writable); err != nil {
		return nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}
	executor, err := exec.LookPath("wxc-exec.exe")
	if err != nil {
		return nil, nil, fmt.Errorf("sandbox unavailable: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(executor)
	if err != nil {
		return nil, nil, fmt.Errorf("sandbox unavailable: resolve the wxc executor: %w", err)
	}
	executor = resolved
	for _, d := range paths.writable { // paths.writable already contains paths.dir first
		if mxcInsideDir(executor, d) {
			return nil, nil, fmt.Errorf("sandbox unavailable: refusing the wxc executor inside the authorized directory %s", d)
		}
	}
	tmp, err := mxcTmpRoot(paths, env)
	if err != nil {
		return nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}
	status, err := mxcStatusPath(tmp)
	if err != nil {
		return nil, nil, fmt.Errorf("sandbox unavailable: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("sandbox unavailable: resolve own executable: %w", err)
	}
	readonly := mxcReadonlyRoots(paths.dir, exe)
	inner := append([]string{exe, mxcInnerArgv0, status, tmp}, argv...)
	managedCodex(inner, argv)
	policy, err := mxcPolicyBytes(paths, inner, env, tmp, readonly)
	if err != nil {
		return nil, nil, fmt.Errorf("build container policy: %w", err)
	}
	cmd := newCommand(ctx, []string{executor, "--config-env"}, dir, nil)
	cmd.Env = mxcWrapperEnv(policy)
	return cmd, func() error { return mxcWaitStarted(cmd, status, ctx) }, nil
}

// mxcInsideDir reports whether p lives inside dir (case-insensitive, the
// Windows convention) so a tool resolved from the working copy is refused.
func mxcInsideDir(p, dir string) bool {
	if dir == "" {
		return false
	}
	p, dir = strings.ToLower(p), strings.ToLower(dir)
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// mxcReadonlyRoots derives the read-only volume roots the container needs
// to run real tools: the volume of the authorized working directory, the
// volume of the runner executable, and the volumes on PATH. Write isolation
// is unchanged — these grants are read-only and never writable, and a
// volume root is never accepted into the writable set. Candidates are
// resolved through reparse points before their volume is taken and the
// roots are deduplicated case-insensitively, so no path can escalate the
// grant beyond its own volume.
func mxcReadonlyRoots(dir, exe string) []string {
	candidates := []string{dir, exe}
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(p) {
			candidates = append(candidates, p)
		}
	}
	seen := map[string]bool{}
	var roots []string
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(c); err == nil {
			c = resolved
		}
		vol := filepath.VolumeName(c)
		if vol == "" {
			continue
		}
		key := strings.ToLower(vol)
		if seen[key] {
			continue
		}
		seen[key] = true
		roots = append(roots, vol+`\`)
	}
	return roots
}

// runMXCInner runs inside the container as its first process: argv is the
// status file, the authorized temporary directory and the approved command.
// It starts the command with the container's own stdio, confirms the start
// through the status file, and finishes with the command's real exit code so
// Git's non-zero results survive the wrapper unchanged.
func runMXCInner(argv []string) int {
	if len(argv) < 3 {
		fmt.Fprintln(os.Stderr, "team container: parse inner arguments")
		return mxcExitInnerStartFailed
	}
	statusFile, tmp, tool := argv[0], argv[1], argv[2:]
	// MXC resets the container temporaries on entry; the authorized run
	// directory stays authoritative wherever the value is observed.
	for _, name := range []string{"TEMP", "TMP", "LOCALAPPDATA"} {
		_ = os.Setenv(name, tmp)
	}
	cmd, err := mxcInnerCommand(tool)
	if err != nil {
		fmt.Fprintf(os.Stderr, "team container: %v\n", err)
		return mxcExitInnerStartFailed
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "team container: start inner command: %v\n", mxcSanitizeCause(err))
		return mxcExitInnerStartFailed
	}
	if err := mxcWriteStatus(statusFile, cmd.Process.Pid); err != nil {
		// The status file is the only start confirmation; without it the
		// outer side must see a failure, not a running orphaned tool.
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		fmt.Fprintf(os.Stderr, "team container: confirm inner start: %v\n", mxcSanitizeCause(err))
		return mxcExitStatusFailed
	}
	err = cmd.Wait()
	if cmd.ProcessState != nil {
		return cmd.ProcessState.ExitCode()
	}
	fmt.Fprintf(os.Stderr, "team container: wait for inner command: %v\n", mxcSanitizeCause(err))
	return mxcExitInnerStartFailed
}

// mxcCMDPath names the trusted Windows command interpreter; it is only ever
// started from the container environment, where SystemRoot is ensured.
func mxcCMDPath() string {
	return filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
}

// mxcInnerCommand resolves the approved tool — through PATH and PATHEXT for
// bare names and through PATHEXT suffixing for extension-less absolute paths
// — before classifying it by the resolved suffix, never by the raw argv[0].
// Resolution failures fail the inner start here, never early on the host.
// Ordinary tools keep the raw arguments and error handling; a resolved batch
// script runs through the trusted cmd.exe, and an argument the interpreter
// would consume fails the run instead of being mangled or leaked.
func mxcInnerCommand(tool []string) (*exec.Cmd, error) {
	resolved, err := exec.LookPath(tool[0])
	if err != nil {
		return nil, fmt.Errorf("resolve the approved command: %v", mxcSanitizeCause(err))
	}
	switch strings.ToLower(filepath.Ext(resolved)) {
	case ".cmd", ".bat":
		abs, err := filepath.Abs(resolved)
		if err != nil {
			return nil, fmt.Errorf("resolve the approved command: %v", mxcSanitizeCause(err))
		}
		for _, a := range append([]string{abs}, tool...) {
			if mxcCMDArgLossy(a) {
				return nil, errors.New("the cmd interpreter cannot pass the arguments losslessly")
			}
		}
		return mxcBatchCommand(abs, tool[1:]), nil
	default:
		cmd := exec.Command(resolved, tool[1:]...) //nolint:gosec // argv is authorized by the caller
		cmd.Args[0] = tool[0]
		return cmd, nil
	}
}

// mxcBatchCommand builds the cmd.exe launch for one resolved batch script:
// /d /v:off /s /c followed by one outer quoted string that wraps the fully
// quoted absolute script path and every argument — empty strings included,
// each manually double-quoted, no CRT backslash escaping — exactly as
// cmd.exe itself parses them.
func mxcBatchCommand(script string, args []string) *exec.Cmd {
	cmdPath := mxcCMDPath()
	cmd := exec.Command(cmdPath) //nolint:gosec // the trusted system interpreter
	line := windows.ComposeCommandLine([]string{cmdPath}) + ` /d /v:off /s /c ""` +
		strings.Join(append([]string{script}, args...), `" "`) + `""`
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
	return cmd
}

// mxcCMDArgLossy reports whether the cmd interpreter would consume part of
// the argument: metacharacters and newlines are refused, while backslashes
// and ordinary text (including a normal .cmd path and non-ASCII arguments)
// stay allowed.
func mxcCMDArgLossy(a string) bool {
	return strings.ContainsAny(a, "%\"^&|<>\r\n")
}

// mxcWriteStatus records the inner pid as the start confirmation. The file
// is created exclusively, so the outer side never mistakes a stale file for
// this launch's confirmation.
func mxcWriteStatus(path string, pid int) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(f, "%d\n", pid); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// mxcWaitStarted confirms that the real inner command started. The relaunch
// writes the random status file only after the approved command's Start
// succeeds, so the file is created only after confirmation became possible.
// The wrapper's own process handle — never a PID-based reopen — is watched
// alongside, so a container that dies before the tool started is reported
// instead of hanging the duplex handshake. This is the only place that
// deletes a confirmed status: it removes the file exactly once it has been
// read, and a failure or cancellation still attempts the removal as best
// effort. The wait is bounded by the caller's context; nothing is inferred
// from exit codes here — the caller's captured stderr carries the bounded
// stage lines.
func mxcWaitStarted(cmd *exec.Cmd, statusFile string, ctx context.Context) error {
	if cmd.Process == nil {
		return errors.New("sandbox: inner start not confirmed: command not started")
	}
	defer os.Remove(statusFile)
	var cause error
	cmd.Process.WithHandle(func(h uintptr) {
		for {
			if mxcStatusWritten(statusFile) {
				return
			}
			state, werr := windows.WaitForSingleObject(windows.Handle(h), 50)
			if werr != nil {
				// A broken handle can never become ready again; watching
				// it further would only spin.
				cause = fmt.Errorf("watch the wrapper handle: %v", werr)
				return
			}
			if state == confirmationExit {
				return
			}
			select {
			case <-ctx.Done():
				cause = context.Cause(ctx)
				return
			default:
			}
		}
	})
	if cause != nil {
		return fmt.Errorf("sandbox: waiting for inner start: %v", cause)
	}
	if mxcStatusWritten(statusFile) {
		return nil
	}
	return errors.New("sandbox: inner start not confirmed: container exited without the start confirmation")
}

// mxcStatusWritten reports whether the confirmation file exists with
// content: an empty file was not closed by the writer and proves nothing.
func mxcStatusWritten(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

// mxcTmpRoot picks the authorized directory that backs the container
// temporaries and the start confirmation. work/.git wins only when the
// writable set is exactly the working directory — a private Git working
// copy may have no other grant — and a run with separate authorized
// directories never lets .git replace its temporary directory. Otherwise
// the last authorized TMPDIR in the final environment wins (names compare
// case-insensitively, the later spelling overrides), then the first
// authorized directory outside the working copy, and only a run with no
// other authorized directory falls back to the working copy itself.
func mxcTmpRoot(paths sandboxLayout, env []string) (string, error) {
	if len(paths.writable) == 1 {
		if git := mxcGitStatusRoot(paths.dir); git != "" {
			return git, nil
		}
	}
	for i := len(env) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(env[i], "=")
		if !ok || v == "" || envKey(k) != "TMPDIR" {
			continue
		}
		if real, err := normalizeSandboxDir(v); err == nil {
			for _, p := range paths.writable {
				if strings.EqualFold(p, real) && !strings.EqualFold(p, paths.dir) {
					return p, nil
				}
			}
		}
	}
	for _, p := range paths.writable {
		if !strings.EqualFold(p, paths.dir) {
			return p, nil
		}
	}
	return paths.dir, nil
}

// mxcGitStatusRoot returns work/.git when it is a real, ordinary directory:
// a symlink or reparse point (EvalSymlinks must resolve it to itself) is
// refused so the status never lands behind an alias out of the authorized
// scope.
func mxcGitStatusRoot(work string) string {
	git := filepath.Join(work, ".git")
	fi, err := os.Stat(git)
	if err != nil || !fi.IsDir() {
		return ""
	}
	real, err := filepath.EvalSymlinks(git)
	if err != nil || !strings.EqualFold(filepath.Clean(real), git) {
		return ""
	}
	return git
}

// mxcPolicyBytes builds the container policy for one approved launch: the
// validated working directory, the writable directories, the derived
// read-only volume roots, the composed inner command line and the final
// filtered environment with only the container temporaries overridden from
// the authorized directory. No timeout is set: the caller's context and the
// winproc cancellation own the budget, as on the other platforms.
func mxcPolicyBytes(paths sandboxLayout, inner []string, env []string, tmp string, readonly []string) ([]byte, error) {
	if readonly == nil {
		readonly = []string{}
	}
	policy := map[string]any{
		"version":     "1.0.0",
		"containment": "processcontainer",
		"telemetry":   map[string]any{"enabled": false},
		"fallback":    map[string]any{"allowDaclMutation": false},
		"lifecycle":   map[string]any{"destroyOnExit": true, "preservePolicy": false},
		"process": map[string]any{
			"cwd":         paths.dir,
			"commandLine": windows.ComposeCommandLine(inner),
			"env":         mxcTempEnv(env, tmp),
		},
		"filesystem": map[string]any{
			"readonlyPaths":  readonly,
			"readwritePaths": paths.writable,
		},
		"network": map[string]any{
			"egress":  map[string]string{"default": "allow"},
			"ingress": map[string]string{"default": "deny", "hostLoopback": "allow"},
		},
		"processContainer": map[string]any{
			"capabilities": []string{"internetClient"},
			"ui":           map[string]any{"isolation": "container", "desktopSystemControl": false, "systemSettings": "none", "ime": false},
		},
		"ui": map[string]any{"disable": false, "clipboard": "none", "injection": false},
	}
	return json.Marshal(policy)
}

// mxcWrapperEnv builds the complete environment of the outer wxc-exec
// wrapper: the base variables it needs to start (PATH and SystemRoot) plus
// the policy itself. No ambient credential enters, and no temporary
// override is applied — the outer wrapper keeps the host temporaries.
func mxcWrapperEnv(policy []byte) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"MXC_CONFIG_BASE64=" + base64.StdEncoding.EncodeToString(policy),
	}
}

// mxcTempEnv composes the container environment from the final filtered
// environment: names are matched case-insensitively and the later spelling
// wins; an external MXC_CONFIG_BASE64 entry is filtered out so the policy
// can never nest itself; the container temporaries are overridden to the
// authorized directory; and the Windows-required SYSTEMROOT is ensured from
// the host when the filtered environment lacks it. LOCALAPPDATA is always
// the authorized directory, which the ProcessContainer requires.
func mxcTempEnv(env []string, tmp string) []string {
	out := make([]string, 0, len(env)+4)
	byName := map[string]int{}
	put := func(kv string) {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			return
		}
		name := envKey(kv[:i])
		if name == "" {
			return
		}
		if i, ok := byName[name]; ok {
			out[i] = kv
			return
		}
		byName[name] = len(out)
		out = append(out, kv)
	}
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || envKey(k) == "MXC_CONFIG_BASE64" || mxcIsTempName(k) {
			continue
		}
		put(kv)
	}
	for _, name := range []string{"TEMP", "TMP", "LOCALAPPDATA"} {
		put(name + "=" + tmp)
	}
	if _, ok := byName["SYSTEMROOT"]; !ok {
		if sr := os.Getenv("SYSTEMROOT"); sr != "" {
			put("SystemRoot=" + sr)
		}
	}
	return out
}

func mxcIsTempName(k string) bool {
	switch envKey(k) {
	case "TEMP", "TMP", "LOCALAPPDATA":
		return true
	}
	return false
}

// mxcStatusPath names the start confirmation file inside the authorized
// directory. A broken random source refuses the name — a predictable name
// could let one launch read another's confirmation — and the launch fails
// closed instead.
func mxcStatusPath(tmp string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("random start confirmation token: %w", err)
	}
	return filepath.Join(tmp, "cv-inner-start-"+hex.EncodeToString(b[:])+".tmp"), nil
}

// mxcSanitizeCause keeps only the underlying cause of an external-command
// error, so the relaunch diagnostics never echo the approved argv or paths
// from the launch spec.
func mxcSanitizeCause(err error) error {
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return execErr.Err
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}
