package team

import (
	"bytes"
	"os"
	"os/exec"
	"testing"
)

// publishScript atomically publishes an executable script: the content is
// written and closed by a short-lived sh child under a non-executable
// temporary name, then renamed onto the final path.
//
// Why a child writer: a fork in this test process inherits every open
// descriptor, so a script written by this process itself (os.WriteFile) can
// stay write-locked in a concurrently forking child past close and rename —
// an exec of the file inside that window fails with ETXTBSY ("text file
// busy"), a flake observed under load. The write descriptor of a child
// writer never exists in this process's descriptor table, so no concurrent
// fork can inherit and hold it; after the child exits, the inode can no
// longer be write-locked anywhere, and the rename publishes a script that
// is safe to exec.
func publishScript(t *testing.T, path string, body []byte) {
	t.Helper()
	tmp := path + ".tmp"
	w := exec.Command("sh", "-c", `umask 022; cat > "$1" && chmod 755 "$1"`, "sh", tmp)
	w.Stdin = bytes.NewReader(body)
	if out, err := w.CombinedOutput(); err != nil {
		t.Fatalf("publish %s: %v: %s", tmp, err, out)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}
