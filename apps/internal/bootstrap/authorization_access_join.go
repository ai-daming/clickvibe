package bootstrap

// Join-mode access verification for the standalone initialization entry
// (#1026), split from the new-installation access proof in
// authorization_access.go: this file owns only the existing-Server path —
// runner.json reuse through the Runner entry's own loader, the single
// read-only credential-bearing check, and the bounded result wording.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/node"
)

// joinConfig is runner.json: the real Runner configuration the join path
// must reuse, validated by node's own rules — no duplicate JSON contract.
type joinConfig = node.Config

// readJoinConfig reads and validates runner.json under the install root
// through the Runner entry's own loader (node.LoadConfig) — no second JSON
// contract. Failures reduce to two bounded categories; validation values
// are never echoed.
func readJoinConfig(root string) (joinConfig, error) {
	var cfg joinConfig
	path := filepath.Join(root, "runner.json")
	if _, e := os.Stat(path); errors.Is(e, os.ErrNotExist) {
		return cfg, errors.New("runner.json is missing under the install root")
	}
	cfg, e := node.LoadConfig(path)
	if e != nil {
		return cfg, errors.New("runner.json is not valid")
	}
	if e := cfg.Validate(); e != nil {
		return cfg, errors.New("runner.json is not valid")
	}
	return cfg, nil
}

// verifyJoinAccess verifies the existing Server path: connection, execution
// token identity and authorization scope, reusing runner.json and the
// environment's CV_SERVER_TOKEN. It never claims work, registers, or
// changes the existing projects or scope.
func verifyJoinAccess(ctx context.Context, req AuthRequest) AuthResult {
	cfg, e := readJoinConfig(req.Context.Root)
	if e != nil {
		return accessResult(AuthNeedsAction, e.Error(),
			"re-run clickvibe-init; the configuration step prepares or keeps runner.json and the access step resumes from it")
	}
	token := os.Getenv("CV_SERVER_TOKEN")
	if strings.TrimSpace(token) == "" {
		return accessResult(AuthNeedsAction, "CV_SERVER_TOKEN is not set in this environment",
			"set the shared CV_SERVER_TOKEN of the existing installation, then re-run clickvibe-init")
	}
	view, e := node.VerifyServer(ctx, cfg.Server, token)
	switch {
	case e == nil:
		scope := fmt.Sprintf("%d project(s)", view.Projects)
		if view.Issues != nil {
			scope += fmt.Sprintf(" and %d issue(s)", *view.Issues)
		} else {
			scope += "; issue count unknown right now"
		}
		return accessResult(AuthReady,
			"existing Server verified: reachable, CV_SERVER_TOKEN identity accepted, execution scope covers "+scope+
				"; the Runner keeps the existing projects and scope (no claim, no registration, no scope change)", "")
	case errors.Is(e, node.ErrVerifyInterrupted):
		return accessResult(AuthNeedsAction, "the existing Server check was interrupted before an answer; identity and authorization stay unverified",
			"re-run clickvibe-init to complete the check")
	case errors.Is(e, node.ErrVerifyUnreachable):
		return accessResult(AuthNeedsAction, "existing Server is not reachable",
			"start the existing Server or correct runner.json's server address, then re-run clickvibe-init")
	case errors.Is(e, node.ErrVerifyUnauthorized):
		return accessResult(AuthNeedsAction, "existing Server rejected the CV_SERVER_TOKEN identity",
			"set the same CV_SERVER_TOKEN on the Server and this Runner, then re-run clickvibe-init")
	case errors.Is(e, node.ErrVerifyUnsupported):
		return accessResult(AuthNeedsAction, "existing Server is reachable but answered without the read-only verification answer; identity and authorization stay unknown",
			"verify the identity and authorization with the Server operator or upgrade the Server, then re-run clickvibe-init")
	default:
		return accessResult(AuthNeedsAction, "existing Server verification failed",
			"check the Server address and its health, then re-run clickvibe-init")
	}
}
