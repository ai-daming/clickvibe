//go:build windows

package node

import (
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestPlatformTransportErrorWindows(t *testing.T) {
	dial := &net.OpError{Op: "dial", Err: windows.WSAECONNREFUSED}
	read := &net.OpError{Op: "read", Err: os.NewSyscallError("read", windows.WSAECONNRESET)}
	readPlain := &net.OpError{Op: "read", Err: windows.ERROR_BROKEN_PIPE}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"refused", windows.WSAECONNREFUSED, true},
		{"reset", windows.WSAECONNRESET, true},
		{"broken pipe", windows.ERROR_BROKEN_PIPE, true},
		{"dial refused wrapped", dial, true},
		{"read reset wrapped", read, true},
		{"read broken pipe wrapped", readPlain, true},
		{"refused via syscall errno", &net.OpError{Err: syscall.Errno(windows.WSAECONNREFUSED)}, true},
		{"other errno", windows.WSAENOTSOCK, false},
		{"plain timeout", os.ErrDeadlineExceeded, false},
		{"io EOF", io.EOF, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := platformTransportError(tc.err); got != tc.want {
				t.Fatalf("platformTransportError = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCanRetryWindowsTransport(t *testing.T) {
	// Reads, tick, and event may be replayed under a Windows transport error.
	if !canRetry("base?claim=x", &net.OpError{Op: "read", Err: os.NewSyscallError("read", windows.WSAECONNRESET)}) {
		t.Fatal("read with WSAECONNRESET should retry")
	}
	if !canRetry("tick", &net.OpError{Op: "read", Err: windows.ERROR_BROKEN_PIPE}) {
		t.Fatal("tick with broken pipe should retry")
	}
	if !canRetry("event", &net.OpError{Op: "read", Err: windows.WSAECONNREFUSED}) {
		t.Fatal("event with refused should retry")
	}
	// A dial failure retries for every operation.
	if !canRetry("result", dialRefusedWrap()) {
		t.Fatal("dial refused should retry")
	}
	// Ambiguous writes must never be replayed.
	for _, op := range []string{"result", "spec", "propose", "review"} {
		if canRetry(op, &net.OpError{Op: "read", Err: windows.WSAECONNRESET}) {
			t.Fatalf("%s must not retry on transport error", op)
		}
	}
	// Non-transport errors are unchanged.
	if canRetry("base", errors.New("boom")) {
		t.Fatal("plain error should not retry")
	}
}

func dialRefusedWrap() error {
	return &net.OpError{Op: "dial", Err: os.NewSyscallError("dial", windows.WSAECONNREFUSED)}
}
