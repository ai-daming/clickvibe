//go:build darwin

package intake

// Native darwin tests (#1016): the intake model launch wrapper produces the
// shared team sandbox argv shape and refuses (fail closed) when the
// boundary cannot be established. These run only on macOS — cross
// compilation proves shape/compile, not sandbox behaviour.

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSandboxModelArgvDarwinShape1016(t *testing.T) {
	dir := t.TempDir()
	grant := t.TempDir()
	extra := t.TempDir()
	boxed, err := sandboxModelArgvDarwin([]string{"/bin/echo", "hi"}, dir, []string{grant}, []string{extra})
	if err != nil {
		t.Fatalf("sandboxModelArgvDarwin: %v", err)
	}
	if boxed[0] != "/usr/bin/sandbox-exec" {
		t.Fatalf("wrapper head = %q, want sandbox-exec", boxed[0])
	}
	sep := 0
	params := map[string]string{}
	for i := 1; i < len(boxed); i++ {
		if boxed[i] == "--" {
			sep = i
			break
		}
		if boxed[i] == "-D" && i+1 < len(boxed) {
			kv := strings.SplitN(boxed[i+1], "=", 2)
			params[kv[0]] = kv[1]
			i++
			continue
		}
		if boxed[i] == "-p" && i+1 < len(boxed) {
			if !strings.Contains(boxed[i+1], `(deny file-read* (subpath (param "PH")))`) {
				t.Fatalf("profile lacks the personal-home read deny: %q", boxed[i+1])
			}
			i++
		}
	}
	if sep == 0 {
		t.Fatalf("wrapper has no -- separator: %v", boxed)
	}
	if params["D0"] != dir {
		t.Fatalf("D0 = %q, want work dir %q", params["D0"], dir)
	}
	if params["W0"] != grant {
		t.Fatalf("W0 = %q, want writable grant %q", params["W0"], grant)
	}
	if params["R0"] != extra {
		t.Fatalf("R0 = %q, want read grant %q", params["R0"], extra)
	}
	if _, ok := params["PH"]; !ok {
		t.Fatalf("the personal-home parameter PH is missing: %v", params)
	}
	if tail := boxed[sep+1:]; !reflect.DeepEqual(tail, []string{"/bin/echo", "hi"}) {
		t.Fatalf("wrapped argv tail = %v, want the original argv verbatim", tail)
	}
}

// A boundary that cannot be established returns an error that names the
// isolation failure and its recovery path; no argv is produced, so the
// caller cannot start an unprotected model.
func TestSandboxModelArgvDarwinFailClosed1016(t *testing.T) {
	boxed, err := sandboxModelArgvDarwin([]string{"/bin/echo"}, t.TempDir(), []string{filepath.Join(t.TempDir(), "missing")}, nil)
	if err == nil || boxed != nil {
		t.Fatalf("missing writable grant: boxed=%v err=%v, want refusal", boxed, err)
	}
	if !strings.Contains(err.Error(), "文件系统隔离不可用") || !strings.Contains(err.Error(), "未启动") {
		t.Fatalf("refusal does not name the isolation and non-start: %v", err)
	}
}

// The init wiring replaced the platform hook on darwin, so every model
// launch goes through the shared profile.
func TestSandboxModelHookDarwinWiring1016(t *testing.T) {
	if reflect.ValueOf(sandboxModelArgv).Pointer() != reflect.ValueOf(sandboxModelArgvDarwin).Pointer() {
		t.Fatal("darwin launch hook is not wired to sandboxModelArgvDarwin")
	}
}
