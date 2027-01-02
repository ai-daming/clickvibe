//go:build darwin

package procenv

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPreparePinsJVMTempDirToManagedTmpDarwin(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	tmp := filepath.Join(root, `task "scratch"`)
	env, err := Prepare(home, tmp)
	if err != nil {
		t.Fatal(err)
	}
	want := `JAVA_TOOL_OPTIONS=-Duser.home="` + home + `" -Djava.io.tmpdir="` +
		root + `/task "'"'"scratch"'"'""`
	var options []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "JAVA_TOOL_OPTIONS=") {
			options = append(options, kv)
		}
	}
	if len(options) != 1 || options[0] != want {
		t.Fatalf("JVM options = %q, want exactly %q", options, want)
	}
}
