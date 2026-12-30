//go:build !windows

package team

import "os"

// installCLIState places one privateCLI manifest entry into the private
// state directory. Entries are symlinked to the host originals so the CLI
// reads through to its configuration. Pi's credential file is copied by
// content instead: Pi locks the real path next to its credential store, and
// a symlink would request a write in the read-only host configuration.
func installCLIState(name, file, path, dest string) error {
	if name == nativeCLIPi && file == "auth.json" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, data, 0600)
	}
	if err := os.Symlink(path, dest); err != nil {
		return err
	}
	registerCLIStateSource(dest, path)
	return nil
}

// captureStateAuthDigest is a no-op outside Windows: the Unix state auth
// entry stays a symlink, and the symlink itself is the non-rotation signal
// syncBackCodexOAuth already checks first.
func captureStateAuthDigest(argv []string, state string) string {
	return ""
}
