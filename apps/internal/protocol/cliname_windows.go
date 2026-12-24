//go:build windows

package protocol

import "strings"

// commandEntryName normalizes a Windows command basename for CLI entry
// recognition: case-insensitive (NTFS comparisons) with at most one trailing
// .exe or .cmd entry suffix removed, so codex.cmd, CODEX.EXE and codex
// identify as one entry while a double-suffixed name such as codex.cmd.exe
// stays the distinct entry codex.cmd.
func commandEntryName(base string) string {
	low := strings.ToLower(base)
	if stem, ok := strings.CutSuffix(low, ".exe"); ok {
		return stem
	}
	if stem, ok := strings.CutSuffix(low, ".cmd"); ok {
		return stem
	}
	return low
}
