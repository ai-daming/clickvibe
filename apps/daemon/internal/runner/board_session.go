package runner

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// BoardIdentity names the agent session that requests a board service
// handle. Lead and worker actors carry their controller identity; the
// independent reviewer carries the persisted run ID instead of an actor.
type BoardIdentity struct {
	TaskID  string
	Role    string
	ActorID string
	RunID   int64
}

// BoardSession is one daemon-owned cv-board service handle bound to a
// single agent session. Env carries only the two board variables below;
// Close is idempotent and releases the service when the agent session
// ends, detaches, or fails to start.
type BoardSession struct {
	Command string
	Env     map[string]string
	Close   func()
}

const (
	boardEndpointEnv = "CLICKVIBE_BOARD_ENDPOINT"
	boardTokenEnv    = "CLICKVIBE_BOARD_TOKEN"
)

// boardHintLine is the one neutral instruction appended to the first
// actual successful prompt of a board-enabled session. It performs no
// load or delivery on its own.
const boardHintLine = "\n\n留言板可用。用 `cv-board read --help` 和 `cv-board post --help` 查看读写用法。"

// boardAcquireTimeout caps the wait for optional board setup at startup.
const boardAcquireTimeout = 225 * time.Millisecond

// acquireBoardSession falls back to startup without a board if setup fails
// or takes too long. The callback owns a late result until it hands it off.
func acquireBoardSession(ctx context.Context, cli CLI, cfg SessionConfig) *BoardSession {
	if cli.BoardSession == nil || cfg.BoardIdentity.TaskID == "" || cfg.managed.tempDir == "" || ctx.Err() != nil {
		return nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 2*boardAcquireTimeout {
		return nil
	}

	setupCtx, cancel := context.WithTimeout(ctx, boardAcquireTimeout)
	defer cancel()
	result := make(chan *BoardSession)
	go func() {
		session, err := cli.BoardSession(setupCtx, cfg.managed.tempDir, cfg.BoardIdentity)
		var acquired *BoardSession
		if err != nil {
			slog.Warn("runner: board session unavailable; continuing without board")
		} else if session.Command != "" {
			acquired = &session
		}
		select {
		case result <- acquired:
			if acquired != nil {
				return
			}
		case <-setupCtx.Done():
		}
		if session.Close != nil {
			session.Close()
		}
	}()

	select {
	case session := <-result:
		if setupCtx.Err() == nil {
			return session
		}
		if session != nil && session.Close != nil {
			go session.Close()
		}
	case <-setupCtx.Done():
	}
	return nil
}

// applyBoardEnv clones the board-specific child environment onto env:
// the board command's directory is prepended to the inherited role PATH
// (never replacing it), and only the two allowed board variables from
// the callback are appended. Any other key in BoardSession.Env is
// ignored; inherited board variables were already stripped as generic
// CLICKVIBE_* values by childEnv.
func applyBoardEnv(env []string, board *BoardSession) []string {
	if board == nil {
		return env
	}
	if dir := filepath.Dir(board.Command); dir != "" && dir != "." {
		prepended := false
		sep := string(os.PathListSeparator)
		for i, entry := range env {
			if key, value, ok := strings.Cut(entry, "="); ok && key == "PATH" && !prepended {
				env[i] = "PATH=" + dir + sep + value
				prepended = true
			}
		}
		if !prepended {
			if inherited := os.Getenv("PATH"); inherited != "" {
				env = append(env, "PATH="+dir+sep+inherited)
			} else {
				env = append(env, "PATH="+dir)
			}
		}
	}
	for _, key := range []string{boardEndpointEnv, boardTokenEnv} {
		if value := strings.TrimSpace(board.Env[key]); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}
