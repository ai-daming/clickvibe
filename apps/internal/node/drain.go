package node

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func cleanFailure(msg, token string) string {
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[redacted]")
	}
	return p.Diagnostic(msg)
}

// validClaimName reports whether a runtime directory name is a claim this
// system created: 48 hex characters, the same format the Server mints and
// the drain recovers. Anything else in the runtime root is foreign state
// and is never touched by recovery paths.
func validClaimName(name string) bool {
	if len(name) != 48 {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

// drain sends unacknowledged event IDs only. An interrupted result is never
// resubmitted by a replacement runner. The Server decides who owns the work.
func (c *Client) drain(ctx context.Context) error {
	dirs, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	var failed error
	for _, entry := range dirs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !entry.IsDir() || !validClaimName(entry.Name()) {
			continue
		}
		dir := filepath.Join(c.dir, entry.Name())
		pending, e := filepath.Glob(filepath.Join(filepath.Dir(dir), entry.Name(), "pending-*.json"))
		if e != nil {
			return e
		}
		if len(pending) == 0 {
			continue
		}
		guard, e := Lock(filepath.Join(dir, "spool.lock"))
		if errors.Is(e, syscall.EWOULDBLOCK) {
			continue
		}
		if e != nil {
			return e
		}
		e = NewClient(c.server, c.token, entry.Name(), dir).flush(ctx)
		guard.Close()
		failed = errors.Join(failed, e)
	}
	return failed
}
