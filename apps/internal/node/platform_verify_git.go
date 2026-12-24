package node

// Platform-verify candidate fetch (#828): the pinned candidate comes through
// the existing Git Smart HTTP channel under the verification lease. The
// lease-scoped channel on the Server answers one read-only upload-pack
// conversation whose every want line must name the binding's exact Head, so
// this side fetches exactly one object name over protocol v0 — the wire
// flavour whose first upload-pack request already carries the wants — and
// never asks for the base, a ref advertisement walk or any other object.

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fetchVerifyCandidate materializes the candidate checkout at the exact
// Head SHA through the existing Git Smart HTTP channel under the
// verification lease. The lease credential lives only in the fetch
// subprocess environment, never in argv, config or the checkout.
func (c *Client) fetchVerifyCandidate(ctx context.Context, dir string, claim *p.PlatformVerifyClaim) (string, error) {
	binding := claim.Request.Binding
	if err := binding.Validate(); err != nil {
		return "", fmt.Errorf("platform verify: invalid binding: %w", err)
	}
	format := "sha1"
	if len(binding.Head) == 64 {
		format = "sha256"
	}
	repo := filepath.Join(dir, "repo.git")
	for _, step := range [][]string{
		{"init", "-q", "--bare", "--template=", "--object-format=" + format, repo},
		// One want: the Server's lease-scoped upload-pack rejects any want
		// beside the pinned candidate head, so the base is never fetched.
		{"-C", repo, "fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--",
			c.verifyRemoteURL(), binding.Head + ":refs/clickvibe/verify/" + binding.Head},
	} {
		ctx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
		cmd := gitexec.Command(ctx, step...)
		cmd.Env = append(cmd.Env, c.verifyGitEnv(claim.Lease)...)
		var diag gitDiagnostic
		cmd.Stderr = &diag
		err := cmd.Run()
		cancel()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", step[0], err, p.Diagnostic(diag.String()))
		}
	}
	work := filepath.Join(dir, "work")
	for _, step := range [][]string{
		{"clone", "-q", "--local", "--no-tags", "--no-hardlinks", "--template=", repo, work},
		{"-C", work, "checkout", "-q", "--detach", binding.Head},
	} {
		ctx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
		cmd := gitexec.Command(ctx, step...)
		var diag gitDiagnostic
		cmd.Stderr = &diag
		err := cmd.Run()
		cancel()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", step[0], err, p.Diagnostic(diag.String()))
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	cmd := gitexec.Command(ctx, "-C", work, "rev-parse", "HEAD")
	var out bytes.Buffer
	cmd.Stdout = &out
	var diag gitDiagnostic
	cmd.Stderr = &diag
	err := cmd.Run()
	cancel()
	if err != nil {
		return "", fmt.Errorf("git rev-parse: %w: %s", err, p.Diagnostic(diag.String()))
	}
	if got := strings.TrimSpace(out.String()); got != binding.Head {
		return "", fmt.Errorf("platform verify: fetched head %s is not the pinned candidate", got)
	}
	return work, nil
}

// verifyRemoteURL is the Server's read-only Git Smart HTTP endpoint.
func (c *Client) verifyRemoteURL() string {
	return c.server + "/api/v1/exec/" + strings.TrimSuffix(p.ExecGitPath, "/")
}

// verifyGitEnv scopes the transport credentials (Bearer token plus the
// verification lease) to one fetch subprocess. They never enter argv, the
// repository config, clone remotes or any acceptance command's environment.
// Protocol v0 is forced because the lease-scoped channel answers exactly one
// want-carrying upload-pack request; a version-2 negotiation opens with a
// want-less ls-refs exchange the channel rejects.
func (c *Client) verifyGitEnv(lease string) []string {
	return []string{"GIT_CONFIG_COUNT=8",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer " + c.token,
		"GIT_CONFIG_KEY_1=http.extraHeader", "GIT_CONFIG_VALUE_1=" + p.PlatformVerifyLeaseHeader + ": " + lease,
		"GIT_CONFIG_KEY_2=http.followRedirects", "GIT_CONFIG_VALUE_2=false",
		"GIT_CONFIG_KEY_3=protocol.allow", "GIT_CONFIG_VALUE_3=never",
		"GIT_CONFIG_KEY_4=protocol.http.allow", "GIT_CONFIG_VALUE_4=always",
		"GIT_CONFIG_KEY_5=protocol.https.allow", "GIT_CONFIG_VALUE_5=always",
		"GIT_CONFIG_KEY_6=protocol.version", "GIT_CONFIG_VALUE_6=0",
		"GIT_CONFIG_KEY_7=fetch.negotiationAlgorithm", "GIT_CONFIG_VALUE_7=noop"}
}
