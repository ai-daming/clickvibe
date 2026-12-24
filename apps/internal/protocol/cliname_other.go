//go:build !windows

package protocol

// commandEntryName keeps the exact basename outside Windows.
func commandEntryName(base string) string {
	return base
}
