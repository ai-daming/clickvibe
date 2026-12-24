//go:build !darwin

package team

// claudeScratchRoot is replaceable by managed macOS test fixtures; Linux
// never reaches the Claude scratch path.
var claudeScratchRoot = "/private/tmp"

func claudeScratch([]string) (string, error) { return "", nil }
