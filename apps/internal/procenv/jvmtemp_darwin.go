//go:build darwin

package procenv

import "strings"

// HotSpot on macOS defaults to the host's per-user temporary directory.
// Point it at the task temp because the sandbox denies the host directory.
func jvmTempOption(tmp string) string {
	return `-Djava.io.tmpdir="` + strings.ReplaceAll(tmp, `"`, `"'"'"`) + `"`
}
