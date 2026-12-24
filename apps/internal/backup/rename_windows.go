//go:build windows

package backup

import (
	"github.com/ai-daming/clickvibe/apps/internal/posixrename"
)

// renameReplace atomically replaces dst with src. Ordinary targets keep
// the plain os.Rename path; only when the rename fails while the
// destination is an existing read-only regular file does the NT replace
// path engage, through the shared posixrename helper. The readonly
// allowance exists only here: the helper never clears the flag.
func renameReplace(src, dst string) error {
	return posixrename.ReplaceIgnoreReadonly(src, dst)
}
