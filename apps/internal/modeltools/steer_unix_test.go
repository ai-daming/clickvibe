//go:build !windows

package modeltools

import (
	"slices"
	"testing"
)

// TestPiSteeringUnixForm pins the unchanged Unix gating: unusual case or
// suffix forms are not Pi, so the steering entry stays off. The Windows
// forms are covered by tools_windows_test.go.
func TestPiSteeringUnixForm(t *testing.T) {
	t.Parallel()
	h := Handler{Steer: func() (string, string) { return "", "" }}
	dir := t.TempDir()
	for _, argv := range [][]string{{"PI.CMD", "-p"}, {"pi.exe", "-p"}, {"Pi", "-p"}, {"wrapper.cmd", "-p"}} {
		_, env, _, cleanup, err := h.advertise(argv, dir, "http://127.0.0.1:1/mcp/t")
		cleanup()
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(env, "CLICKVIBE_STEER=1") {
			t.Fatalf("%v enabled steering on Unix", argv)
		}
	}
}
