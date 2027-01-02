// Shared Server project validation. Lifted verbatim from
// apps/cmd/clickvibe-server/config.go so the server entry and the
// bootstrap first-import registration apply the same rules — base branch,
// checks, GitHub origin fetch/push match — instead of a second copy.
package servercfg

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gh selects the repository by name. Git pushes to origin. Reject an
// accidental split between the two, including additional push URLs.
func ValidateProject(ctx context.Context, pr p.Project) error {
	if err := pr.ValidateServices(); err != nil {
		return err
	}
	if err := pr.ValidateCheckEvidence(); err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	git := func(args ...string) (string, error) {
		start := time.Now()
		data, e := exec.CommandContext(ctx, "git", append([]string{"-C", pr.Path}, args...)...).Output()
		obs.External(ctx, "git "+args[0], pr.Name, start, e)
		return strings.TrimSpace(string(data)), e
	}
	if _, err := git("check-ref-format", "refs/heads/"+pr.Base); err != nil || pr.Base == "" || strings.HasPrefix(pr.Base, "-") {
		return errors.New("invalid project base branch")
	}
	for _, argv := range pr.Checks {
		if len(argv) == 0 || argv[0] == "" {
			return errors.New("empty check command")
		}
	}
	if pr.Kind != "github" {
		return nil
	}
	host := os.Getenv("GH_HOST")
	if host == "" {
		host = "github.com"
	}
	if strings.Count(pr.Repo, "/") != 1 || strings.HasPrefix(pr.Repo, "-") {
		return errors.New("expected GitHub owner/repository")
	}
	for _, opt := range [][]string{{"--all", "origin"}, {"--push", "--all", "origin"}} {
		raw, e := git(append([]string{"remote", "get-url"}, opt...)...)
		if e != nil {
			return errors.New("cannot read GitHub origin")
		}
		for _, remote := range strings.Split(raw, "\n") {
			if strings.HasPrefix(remote, "git@") {
				remote = "ssh://" + strings.Replace(remote, ":", "/", 1)
			}
			u, e := url.Parse(remote)
			if e != nil || !strings.EqualFold(u.Hostname(), host) || !strings.EqualFold(strings.TrimSuffix(strings.Trim(strings.TrimSpace(u.Path), "/"), ".git"), pr.Repo) {
				return errors.New("GitHub origin does not match the configured host and repository")
			}
		}
	}
	return nil
}
