// Create-if-absent publication of configuration documents for the
// authorization configuration step (authorization_config.go, Issue #1026).
// A shared fixed '.tmp' name plus rename can clobber a configuration file
// another preparation created between the existence check and the publish,
// and rename would also silently replace a symlink planted at the target
// path. The publish here therefore uses a unique temporary file per writer
// and an exclusive link: the target name is only ever created, never
// replaced, so an existing configuration file — however it appeared — is
// kept and the loser of a race recognizes it instead.
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// errConfigAlreadyExists reports that the target configuration file appeared
// (from another run or setup) between the existence check and the publish.
// The existing file is untouched; callers recognize it and keep it.
var errConfigAlreadyExists = errors.New("configuration file already exists")

// writeConfigJSON publishes one configuration document at path only when the
// name does not exist yet. The context is checked before anything is
// written, so an interrupted run leaves no partial file; the temporary file
// is unique per writer and removed on every failure path. A target name that
// already exists — including a symlink — is never replaced.
func writeConfigJSON(ctx context.Context, path string, doc any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	publish := func() error {
		// The mode is set explicitly: CreateTemp keeps only the creator's
		// umask-derived bits and a published configuration is world-readable
		// like every file the entry writes.
		if err := f.Chmod(0o644); err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			return err
		}
		return f.Close()
	}
	if err := publish(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	// Link fails with ErrExist when the name is taken (a symlink counts as
	// taken), so the target is created if absent and never replaced.
	if err := os.Link(tmp, path); err != nil {
		_ = os.Remove(tmp)
		if errors.Is(err, os.ErrExist) {
			return errConfigAlreadyExists
		}
		return err
	}
	_ = os.Remove(tmp)
	return nil
}
