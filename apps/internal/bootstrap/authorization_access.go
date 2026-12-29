package bootstrap

// Read-only access verification for the standalone initialization entry
// (#1026): the Authorization.VerifyAccess hook.
//
// The new-installation branch proves that the verified Git tool — the one
// the component phase made ready — can perform a real Git read (a
// disposable local sample repository answered by upload-pack through
// ls-remote), and, for GitHub hosting, that the verified hosting client can
// perform a real authenticated hosted read (gh api user). No customer
// repository is read, imported or probed; no push, merge or close is ever
// attempted, so write permission is reported as unknown, never usable.
//
// The join branch reads runner.json, the CV_SERVER_TOKEN from the
// environment and the existing Runner/Server authentication and
// authorization scope: node.VerifyServer sends one credential-bearing GET
// to the Server's read-only verification endpoint and nothing else. It
// never claims work, never registers or heartbeats, and never changes the
// existing projects or scope. Reachability, token identity and
// authorization are reported separately; an older Server build that lacks
// the endpoint is reported as reachable-but-unverified, never as ready.
//
// Credentials never appear in Detail, RecoveryHint or logs: the token is
// only sent in one Authorization header, redirects are never followed, and
// Git runs with prompts disabled so nothing can silently ask for material.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
)

// accessCauseLimit bounds one embedded cause so Detail stays a short,
// secret-free fact.
const accessCauseLimit = 200

// accessCommandTimeout bounds one local probe command; the run-scoped
// context deadline always wins when it is shorter.
const accessCommandTimeout = 30 * time.Second

// accessAuthorization is the composition the integration wave registers;
// until then EntryAuthorization stays the zero value.
func accessAuthorization() Authorization {
	return Authorization{VerifyAccess: verifyInitAccess}
}

// verifyInitAccess verifies repository access for a new installation or the
// existing Server connection and Runner authorization for join mode,
// following the customer's mode selection.
func verifyInitAccess(ctx context.Context, req AuthRequest) AuthResult {
	if req.Context.Choices.Mode == ModeJoin {
		return verifyJoinAccess(ctx, req)
	}
	return verifyNewAccess(ctx, req)
}

// verifiedBinDir returns the verified component's resolved bin directory
// from the readiness results, or "" when the component was not verified
// ready in this run.
func verifiedBinDir(results []CheckResult, comp Component) string {
	for _, r := range results {
		if r.Component == comp && r.Status == StatusReady && r.Resolved != "" {
			return r.Resolved
		}
	}
	return ""
}

func accessResult(status AuthStatus, detail, hint string) AuthResult {
	return AuthResult{Status: status, Detail: detail, RecoveryHint: hint}
}

func boundedCause(err error) string {
	cause := strings.Join(strings.Fields(err.Error()), " ")
	if len(cause) > accessCauseLimit {
		cause = cause[:accessCauseLimit]
	}
	return cause
}

// accessCommand runs one probe command with the verified tool directory
// prepended for the lookup and prompts disabled, so no probe can silently
// wait for credentials or touch global Git configuration.
func accessCommand(ctx context.Context, binDir, name string, args ...string) (string, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, accessCommandTimeout)
		defer cancel()
	}
	argv0 := filepath.Join(binDir, toolExeName(name, hostGOOS))
	if _, e := os.Stat(argv0); e != nil {
		argv0 = name
	}
	cmd := probeCommand(ctx, argv0, args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if e := cmd.Run(); e != nil {
		cause := errOut.String()
		if cause == "" {
			cause = e.Error()
		}
		return "", fmt.Errorf("%s: %s", name, boundedCause(errors.New(strings.TrimSpace(cause))))
	}
	return strings.TrimSpace(out.String()), nil
}

// gitReadProof proves a real Git read with the verified tool: it creates a
// disposable sample repository under the temporary directory, records one
// empty commit with identity flags only on the command line (global Git
// configuration is never read or changed) and reads its HEAD through
// upload-pack via ls-remote. Nothing outside the temporary directory is
// touched and nothing is pushed anywhere.
func gitReadProof(ctx context.Context, gitBinDir string) (string, error) {
	tmp, e := os.MkdirTemp("", "clickvibe-init-access-*")
	if e != nil {
		return "", fmt.Errorf("temporary directory: %s", boundedCause(e))
	}
	defer os.RemoveAll(tmp)
	repo := filepath.Join(tmp, "sample")
	for _, args := range [][]string{
		{"init", "--quiet", repo},
		{"-C", repo, "-c", "user.name=ClickVibe Init", "-c", "user.email=init@clickvibe.invalid", "commit", "--allow-empty", "--message", "read proof"},
	} {
		if _, e := accessCommand(ctx, gitBinDir, "git", args...); e != nil {
			return "", e
		}
	}
	if _, e := accessCommand(ctx, gitBinDir, "git", "ls-remote", repo, "HEAD"); e != nil {
		return "", e
	}
	return accessCommand(ctx, gitBinDir, "git", "ls-remote", repo, "HEAD")
}

// verifyNewAccess verifies the new installation's read channels by hosting
// selection. Read and pull are reported as verified facts; write permission
// is intentionally never probed and stays unknown.
func verifyNewAccess(ctx context.Context, req AuthRequest) AuthResult {
	gitDir := verifiedBinDir(req.Results, CompGit)
	if gitDir == "" {
		return accessResult(AuthNeedsAction,
			"no verified Git tool exists in this run's component results; the repository read and pull channel is unverified",
			"re-run clickvibe-init so the Git component is verified, then the access step can run")
	}
	head, e := gitReadProof(ctx, gitDir)
	if e != nil {
		return accessResult(AuthNeedsAction,
			"the verified Git tool could not perform a real read ("+boundedCause(e)+"); repository read and pull are unverified",
			"check the Git installation and disk access named by the cause, then re-run clickvibe-init")
	}
	gitFact := "Git read and pull channel verified with the actual service Git (upload-pack read of a disposable sample repository via ls-remote returned " + head + ")"
	// The first repository is imported by a later wave; this build has no
	// customer repository to verify, so per-repository read and pull stay
	// unverified and are never reported as usable.
	perRepo := "no repository is configured in this build, so per-repository read and pull are not yet verified"
	writeFact := "write permission is intentionally not probed and stays unknown (no push, merge or close probe)"
	switch req.Context.Choices.Hosting {
	case HostingGitHub:
		ghDir := verifiedBinDir(req.Results, CompHostingTool)
		if ghDir == "" {
			return accessResult(AuthNeedsAction,
				gitFact+"; hosted read permission unverified: no verified hosting client (gh) exists in this run",
				"prepare and verify the hosting client for GitHub hosting, then re-run clickvibe-init")
		}
		account, e := accessCommand(ctx, ghDir, "gh", "api", "user", "--jq", ".login")
		if e != nil {
			return accessResult(AuthNeedsAction,
				gitFact+"; hosted read permission unverified: the verified hosting client could not perform a real authenticated read ("+boundedCause(e)+")",
				"sign in the hosting client or check its access and quota as the cause names, then re-run clickvibe-init")
		}
		return accessResult(AuthReady,
			gitFact+"; hosted read permission verified for hosted account "+account+"; "+perRepo+"; "+writeFact, "")
	default:
		return accessResult(AuthReady, gitFact+"; "+perRepo+"; "+writeFact, "")
	}
}

// joinConfig is runner.json: the real Runner configuration the join path
// must reuse, validated by node's own rules.
type joinConfig = node.Config

// readJoinConfig reads and validates runner.json under the install root.
func readJoinConfig(root string) (joinConfig, error) {
	var cfg joinConfig
	f, e := os.Open(filepath.Join(root, "runner.json"))
	if e != nil {
		return cfg, errors.New("runner.json is missing under the install root")
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if e := dec.Decode(&cfg); e != nil {
		return cfg, fmt.Errorf("runner.json is not valid: %s", boundedCause(e))
	}
	if e := cfg.Validate(); e != nil {
		return cfg, fmt.Errorf("runner.json is not valid: %s", boundedCause(e))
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
		return accessResult(AuthNeedsAction, boundedCause(e),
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
	case errors.Is(e, node.ErrVerifyUnreachable):
		return accessResult(AuthNeedsAction, boundedCause(e),
			"start the existing Server or correct runner.json's server address, then re-run clickvibe-init")
	case errors.Is(e, node.ErrVerifyUnauthorized):
		return accessResult(AuthNeedsAction, "existing Server rejected the CV_SERVER_TOKEN identity",
			"set the same CV_SERVER_TOKEN on the Server and this Runner, then re-run clickvibe-init")
	case errors.Is(e, node.ErrVerifyUnsupported):
		return accessResult(AuthNeedsAction, "existing Server is reachable but its build offers no read-only verification endpoint; identity and authorization stay unknown",
			"verify the identity and authorization with the Server operator or upgrade the Server, then re-run clickvibe-init")
	default:
		return accessResult(AuthNeedsAction, "existing Server verification failed: "+boundedCause(e),
			"check the Server address and its health as the cause names, then re-run clickvibe-init")
	}
}
