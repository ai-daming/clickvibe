//go:build !windows

package backup

import "os"

// renameReplace atomically replaces dst with src. On Unix this is the
// plain rename that Store.Put and the restore writer have always used;
// behaviour is unchanged.
func renameReplace(src, dst string) error {
	return os.Rename(src, dst)
}
