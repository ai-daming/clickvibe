//go:build windows

package node

import (
	"errors"

	"golang.org/x/sys/windows"
)

// platformTransportError reports whether err is a Windows transport
// error that matches the retryable Unix set: connection refused,
// connection reset, or a broken pipe on the socket or pipe.
func platformTransportError(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED) ||
		errors.Is(err, windows.WSAECONNRESET) ||
		errors.Is(err, windows.ERROR_BROKEN_PIPE)
}
