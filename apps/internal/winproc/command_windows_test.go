//go:build windows

package winproc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// helperEnv marks the test binary when it runs as a single-shot helper
// subprocess under its own -test.run invocation.
const helperEnv = "GO_WINPROC_HELPER_PROCESS"

func TestHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		os.Exit(77)
	}
	switch args[0] {
	case "exit":
		code, err := strconv.Atoi(args[1])
		if err != nil {
			os.Exit(77)
		}
		os.Exit(code)
	case "echo":
		var buf bytes.Buffer
		for _, a := range args[1:] {
			buf.WriteString(a)
			buf.WriteByte('\n')
		}
		buf.WriteString("\x00STDIN\x00")
		os.Stdout.Write(buf.Bytes())
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			os.Exit(76)
		}
		os.Exit(0)
	case "cwdenv":
		wd, err := os.Getwd()
		if err != nil {
			os.Exit(76)
		}
		os.Stdout.WriteString(wd + "\n" + os.Getenv("WINPROC_TEST_MARK") + "\n")
		os.Exit(0)
	}
	os.Exit(77)
}

func helperCommand(t *testing.T, ctx context.Context, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := CommandContext(ctx, exe, append([]string{"-test.run=TestHelperProcess", "--"}, args...)...)
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	return cmd
}

// TestLaunchInvalidArgs verifies that the launcher setup stage rejects
// unparseable parent pid or creation time arguments with the setup-failed
// exit code and a fixed diagnostic that never echoes the raw arguments.
// launch is called directly because with these arguments it returns
// before any code path that could call os.Exit.
func TestLaunchInvalidArgs(t *testing.T) {
	for _, argv := range [][]string{
		{"not-a-pid-7e21", "1", "tool"},
		{"999999", "not-a-time-8c33", "tool"},
	} {
		fake := argv[0] + " " + argv[1]
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		saved := os.Stderr
		os.Stderr = w
		code := launch(argv)
		os.Stderr = saved
		w.Close()
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, r); err != nil {
			t.Fatalf("read launcher stderr: %v", err)
		}
		r.Close()
		if code != exitSetupFailed {
			t.Fatalf("launch(%q) exit code %d, want %d", fake, code, exitSetupFailed)
		}
		if out := buf.String(); strings.Contains(out, argv[0]) || strings.Contains(out, argv[1]) {
			t.Fatalf("launcher stderr leaked launch arguments: %q", out)
		}
	}
}

func TestCommandContextMissingTool(t *testing.T) {
	cmd := CommandContext(context.Background(), "no-such-winproc-tool-9d81")
	if cmd.Err == nil {
		t.Fatal("CommandContext left Err nil for a missing tool")
	}
	err := cmd.Start()
	if err == nil {
		t.Fatal("Start succeeded for a missing tool")
	}
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("Start error: %v, want exec.ErrNotFound", err)
	}
}

func TestCommandContextExitCodes(t *testing.T) {
	for _, code := range []int{1, 73} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			cmd := helperCommand(t, context.Background(), "exit", strconv.Itoa(code))
			err := cmd.Run()
			if cmd.ProcessState == nil {
				t.Fatalf("Run: %v, no process state", err)
			}
			if got := cmd.ProcessState.ExitCode(); got != code {
				t.Fatalf("exit code %d, want %d (err %v)", got, code, err)
			}
		})
	}
}

func TestCommandContextDirAndEnv(t *testing.T) {
	dir := t.TempDir()
	cmd := helperCommand(t, context.Background(), "cwdenv")
	cmd.Dir = dir
	cmd.Env = []string{helperEnv + "=1", "WINPROC_TEST_MARK=mark value with spaces"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("Output: %v (%s)", err, out)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("helper printed %d lines: %q", len(lines), out)
	}
	if filepath.Clean(strings.ToLower(lines[0])) != filepath.Clean(strings.ToLower(dir)) {
		t.Fatalf("working directory %q, want %q", lines[0], dir)
	}
	if lines[1] != "mark value with spaces" {
		t.Fatalf("env value %q, want %q", lines[1], "mark value with spaces")
	}
}

func TestCommandContextArgsAndBinaryIO(t *testing.T) {
	args := []string{`中文 参数`, `引号"混"合'单`, "a b c", `tail"quote`}
	cmd := helperCommand(t, context.Background(), append([]string{"echo"}, args...)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	payload := []byte{0x00, 0x01, 0x02, 0xff, '\n', 'x', 0x80, 0xfe}
	go func() {
		stdin.Write(payload)
		stdin.Close()
	}()
	got, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	var want bytes.Buffer
	for _, a := range args {
		want.WriteString(a)
		want.WriteByte('\n')
	}
	want.WriteString("\x00STDIN\x00")
	want.Write(payload)
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("helper output mismatch:\n got %q\nwant %q", got, want.Bytes())
	}
}

func TestCommandContextCanceledStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd := helperCommand(t, ctx, "echo", "secret-arg-4f2a")
	if cmd.Path == "" || cmd.Args == nil {
		t.Fatal("CommandContext returned incomplete Cmd")
	}
	err := cmd.Start()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Start with canceled context: %v, want context.Canceled", err)
	}
	// A command that never started must not leak its argv through the
	// diagnostic path.
	if strings.Contains(err.Error(), "secret-arg-4f2a") {
		t.Fatalf("Start error leaked argv: %v", err)
	}
}

func TestCommandContextReturnsCmdFields(t *testing.T) {
	cmd := CommandContext(context.Background(), "whatever")
	if cmd.Path == "" || cmd.Args == nil {
		t.Fatalf("CommandContext returned incomplete Cmd: path %q args %q", cmd.Path, cmd.Args)
	}
	// The caller must be able to override these completely.
	cmd.Dir = "override"
	cmd.Env = []string{"K=V"}
	cmd.WaitDelay = 1
	if cmd.Dir != "override" || len(cmd.Env) != 1 || cmd.WaitDelay != 1 {
		t.Fatal("caller-provided fields were rejected")
	}
	if cmd.Cancel == nil {
		t.Fatal("Cancel was not set")
	}
}
