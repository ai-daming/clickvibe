//go:build windows

package team

import (
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/fileopen"
)

// installCLIState places one privateCLI manifest entry into the private
// state directory as an independent copy of the Windows private
// configuration entry. Untrusted state links are never followed and the
// credential semantics stay unchanged.
func installCLIState(name, file, path, dest string) error {
	return fileopen.CopyCLIState(file, path, dest)
}

// captureStateAuthDigest records the content digest of the freshly prepared
// private state auth.json, after the state exists and before the model runs.
// Windows state entries are plain copies, so this baseline is the only way
// syncBackCodexOAuth can tell an untouched copy (nothing rotated: never
// write back) from a copy the CLI rewrote during the run. The read never
// follows a reparse point and stays within the auth.json size cap.
func captureStateAuthDigest(argv []string, state string) string {
	if state == "" || !isCodexCLI(argv) {
		return ""
	}
	data, err := readPrivateStateAuth(filepath.Join(state, "auth.json"))
	if err != nil {
		return ""
	}
	return stateAuthDigest(data)
}
