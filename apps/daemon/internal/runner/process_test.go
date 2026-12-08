//go:build linux || darwin

package runner

import (
	"bufio"
	"errors"
	"strings"
	"testing"
)

func TestRunProcessStdoutLineLimit(t *testing.T) {
	const limit = 32 << 20
	const marker = "secret-payload-marker"
	payload := marker + strings.Repeat("x", limit-len(marker))
	for _, tc := range []struct {
		name, suffix string
		overflow     bool
	}{
		{name: "CRLF", suffix: "\r\n"},
		{name: "EOF"},
		{name: "overflow with newline", suffix: "x\n", overflow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deliveries := 0
			err := runProcess(t.Context(), execSpec{Path: "/bin/cat", Input: payload + tc.suffix}, Hooks{}, func(line []byte) error {
				deliveries++
				if !tc.overflow && string(line) != payload {
					t.Errorf("stdout delivered %d bytes, want %d", len(line), len(payload))
				}
				return nil
			}, func(line []byte) error {
				t.Errorf("unexpected stderr chunk (%d bytes)", len(line))
				return nil
			})
			if tc.overflow {
				if deliveries != 0 || !errors.Is(err, bufio.ErrTooLong) {
					t.Fatalf("overflow caused %d deliveries and scanner error = %v", deliveries, errors.Is(err, bufio.ErrTooLong))
				}
				message := err.Error()
				if !strings.Contains(message, "read agent output: stdout line reached 33554433 bytes") ||
					!strings.Contains(message, "limit 33554432") || strings.Contains(message, marker) ||
					strings.ContainsAny(message, "\r\n") || len(message) > 128 {
					t.Fatalf("unexpected overflow diagnostic (length %d)", len(message))
				}
				return
			}
			if err != nil || deliveries != 1 {
				t.Fatalf("stdout caused %d deliveries and error %v, want 1 delivery and no error", deliveries, err)
			}
		})
	}
}
