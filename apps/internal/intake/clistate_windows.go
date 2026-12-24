//go:build windows

package intake

import (
	"github.com/ai-daming/clickvibe/apps/internal/fileopen"
)

// installCLIState copies one privateCLI manifest entry into the private
// state directory as an independent copy. Normal Windows accounts cannot
// create symlinks, and a copy keeps every private edit from reaching the
// host original. Untrusted state links are never followed; the credential
// semantics and the configuration allowlist stay unchanged.
func installCLIState(name, file, path, dest string) error {
	return fileopen.CopyCLIState(file, path, dest)
}
