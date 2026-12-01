// Package github adapts the GitHub CLI to the daemon's repository-scoped calls.
package github

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

type Client struct {
	resolve func(context.Context, string) (config.Repo, error)
}

func New(resolve func(context.Context, string) (config.Repo, error)) *Client {
	return &Client{resolve: resolve}
}

type commandError struct {
	code     int
	noChecks bool
	notFound bool
}

func (e *commandError) Error() string {
	return fmt.Sprintf("GitHub CLI exited with status %d", e.code)
}

func (c *Client) Command(ctx context.Context, repo config.Repo, executable string, args ...string) ([]byte, error) {
	if !validRepo(repo.Repo) {
		return nil, fmt.Errorf("invalid GitHub repository identity")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = c.Environment(repo)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if exit, ok := err.(*exec.ExitError); ok {
			message := strings.TrimSpace(stderr.String())
			return stdout.Bytes(), &commandError{
				code: exit.ExitCode(),
				noChecks: strings.HasSuffix(message, "' branch") &&
					(strings.HasPrefix(message, "no checks reported on the '") ||
						strings.HasPrefix(message, "no required checks reported on the '")),
				notFound: strings.Contains(message, "(HTTP 404)"),
			}
		}
		return nil, fmt.Errorf("start GitHub CLI: %w", err)
	}
	return stdout.Bytes(), nil
}

func (c *Client) Environment(repo config.Repo) []string {
	out := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GH_HOST", "GH_REPO", "GH_PROMPT_DISABLED", "GH_NO_UPDATE_NOTIFIER", "LC_ALL", "GH_DEBUG":
			continue
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_CONFIG_DIR":
			if repo.GHConfigDir != "" {
				continue
			}
		}
		out = append(out, kv)
	}
	out = append(out, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "LC_ALL=C")
	if repo.GHConfigDir != "" {
		out = append(out, "GH_CONFIG_DIR="+repo.GHConfigDir)
	}
	return out
}

func (c *Client) run(ctx context.Context, repo config.Repo, args ...string) ([]byte, error) {
	return c.Command(ctx, repo, "gh", args...)
}

func (c *Client) api(ctx context.Context, repo config.Repo, args ...string) ([]byte, error) {
	return c.run(ctx, repo, append([]string{"api", "--hostname", "github.com"}, args...)...)
}

func repoSlug(repo config.Repo) string {
	return repo.Repo
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)

func validRepo(name string) bool {
	_, short, _ := strings.Cut(name, "/")
	return repoPattern.MatchString(name) && short != "." && short != ".."
}
