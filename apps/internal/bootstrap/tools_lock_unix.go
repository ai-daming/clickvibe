//go:build !windows

package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// bootstrapFileLock is one held exclusive flock for managed model-cli
// preparation.
type bootstrapFileLock struct{ f *os.File }

func acquireFileLock(ctx context.Context, path string, wait time.Duration) (*bootstrapFileLock, error) {
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open model-cli lock %s: %w", path, err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &bootstrapFileLock{f: f}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("lock model-cli %s: %w", path, err)
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("model-cli lock %s is still held by another run after %s", path, wait)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("waiting for model-cli lock: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (l *bootstrapFileLock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
