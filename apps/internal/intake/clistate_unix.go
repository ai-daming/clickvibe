//go:build !windows

package intake

import (
	"os"
	"path/filepath"
)

// installCLIState links one privateCLI manifest entry into the private
// state directory. Pi locks the real path beside its credential store, so
// its auth.json is copied instead of symlinked; a symlink would ask it to
// write in the read-only host config.
func installCLIState(name, file, path, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	if name == intakeNativePi && file == "auth.json" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, data, 0o600)
	}
	return os.Symlink(path, dest)
}
