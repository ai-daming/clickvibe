package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/board"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/boardipc"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
)

func boardSession(service *board.Service, files *boardipc.Server, executable string) func(context.Context, string, runner.BoardIdentity) (runner.BoardSession, error) {
	return func(ctx context.Context, dir string, identity runner.BoardIdentity) (runner.BoardSession, error) {
		token, release, err := service.Register(ctx, board.Identity{
			TaskID: identity.TaskID, Role: identity.Role, ActorID: identity.ActorID, RunID: identity.RunID,
		})
		if err != nil {
			return runner.BoardSession{}, fmt.Errorf("register board session: %w", err)
		}
		endpoint, closeEndpoint, err := files.Open(dir, token, service.Handle)
		if err != nil {
			release()
			return runner.BoardSession{}, fmt.Errorf("open board session: %w", err)
		}
		closeSession := func() {
			release()
			closeEndpoint()
		}
		command := filepath.Join(endpoint, "cv-board")
		if err := os.Symlink(executable, command); err != nil {
			closeSession()
			return runner.BoardSession{}, fmt.Errorf("expose board command: %w", err)
		}
		return runner.BoardSession{
			Command: command,
			Env: map[string]string{
				boardipc.EnvEndpoint: endpoint,
				boardipc.EnvToken:    token,
			},
			Close: closeSession,
		}, nil
	}
}

func withBoardHTTP(control, board http.Handler) http.Handler {
	if board == nil {
		return control
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/board/posts" {
			board.ServeHTTP(w, r)
			return
		}
		control.ServeHTTP(w, r)
	})
}
