//go:build windows

package node

import (
	"errors"
	"os"
)

// dupTestWriter has no windows implementation: fd 3 acknowledgement and its
// pipe-writer dup are unix-only, and the tests that need a retained writer
// skip on windows at runtime.
func dupTestWriter(*os.File) (*os.File, error) {
	return nil, errors.New("pipe writer dup is unix-only")
}
