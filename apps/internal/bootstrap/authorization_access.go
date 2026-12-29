package bootstrap

// Read-only access verification for the standalone initialization entry
// (#1026): the Authorization.VerifyAccess hook.
//
// The new-installation branch verifies read and pull against the selected
// hosting under the actual service identity, using the resolved verified
// tools only. The first repository comes from exactly one place: the
// existing server.json projects when one is configured, otherwise one
// in-round question on the flow terminal (never written into server.json,
// never an automatic project registration). For GitHub hosting the hosted
// API read and the Git read/fetch are proven separately; neither result is
// ever inferred from the other. Repository inputs never carry credentials:
// URLs with a userinfo part are rejected. A skipped or absent input leaves
// per-repository read and pull explicitly unverified; no sample repository
// is ever created, so sample proof cannot stand in for authorization. No
// push, merge, close or import is ever attempted, so write permission is
// reported as unknown, never usable.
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
// Probe output is never echoed: failures reduce to bounded fixed
// categories.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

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

// accessCommand runs one probe with the resolved verified binary only — a
// missing binary is a failure, never a silent PATH fallback — with prompts
// disabled and unrelated service credentials and Git context overrides
// scrubbed from the environment. The command always runs under its own
// bounded timeout; a shorter parent deadline still wins because the parent
// context governs the derived one. Raw output stays inside the returned
// error, captured only up to the bounded limit; callers never echo it.
func accessCommand(ctx context.Context, binDir, name string, args ...string) (string, error) {
	if binDir == "" {
		return "", errMissingTool
	}
	ctx, cancel := context.WithTimeout(ctx, accessCommandTimeout)
	defer cancel()
	argv0 := filepath.Join(binDir, toolExeName(name, hostGOOS))
	if _, e := os.Stat(argv0); e != nil {
		return "", errMissingTool
	}
	cmd := probeCommand(ctx, argv0, args...)
	cmd.Env = accessEnv()
	var out, errOut limitBuffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if e := cmd.Run(); e != nil {
		cause := strings.TrimSpace(errOut.String())
		if cause == "" {
			cause = e.Error()
		}
		if errOut.truncated {
			cause += " …"
		}
		return "", fmt.Errorf("%s probe failed: %w: %s", name, e, cause)
	}
	return strings.TrimSpace(out.String()), nil
}

// accessCaptureLimit bounds one probe's captured output per pipe, so a
// chatty probe cannot grow memory without bound.
const accessCaptureLimit = 8 << 10

// limitBuffer is a controlled bounded capture: it keeps at most limit bytes
// and records truncation instead of failing the probe on excess output.
type limitBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (l *limitBuffer) Write(b []byte) (int, error) {
	limit := l.limit
	if limit == 0 {
		limit = accessCaptureLimit
	}
	if room := limit - l.buf.Len(); len(b) > room {
		if room > 0 {
			l.buf.Write(b[:room])
		}
		l.truncated = true
		return len(b), nil
	}
	l.buf.Write(b)
	return len(b), nil
}

func (l *limitBuffer) String() string { return l.buf.String() }

// accessEnv builds the probe environment: prompts disabled so no probe can
// silently wait for credentials, unrelated service credentials removed so a
// probe can never authenticate as another service, and Git context
// overrides removed so no ambient variable can redirect the disposable
// store or its writes.
func accessEnv() []string {
	scrub := map[string]bool{
		"CV_SERVER_TOKEN": true, "CV_INTAKE_TOKEN": true, "CV_ADMIN_PASSWORD": true,
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
		"GIT_OBJECT_DIRECTORY": true, "GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_NAMESPACE": true, "GIT_COMMON_DIR": true, "GIT_GRAFT_FILE": true,
		"GIT_CONFIG": true, "GIT_CONFIG_PARAMETERS": true, "GIT_CONFIG_COUNT": true,
	}
	env := []string{"GIT_TERMINAL_PROMPT=0", "GH_NO_UPDATE_NOTIFIER=1"}
	for _, kv := range os.Environ() {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || scrub[name] || strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// Bounded, secret-free probe failure categories. Probe output and JSON
// values are reduced to one of these and never echoed.
var (
	errMissingTool = errors.New("probe tool is missing")
)

// accessFailure is one bounded, secret-free category for a failed probe.
type accessFailure int

const (
	failInterrupted accessFailure = iota // the run was cancelled before an answer
	failMissingTool                      // the resolved verified binary is absent
	failAuth                             // the service identity was rejected
	failUnreadable                       // the repository is missing or unreadable
	failTransport                        // the repository could not be reached
	failOther                            // any other failure
)

// classify reduces one failed probe to a fixed category. The probe's error
// carries raw output; this function is the only place that reads it and it
// returns no text from it.
func classifyAccessFailure(ctx context.Context, err error) accessFailure {
	if err == nil {
		return failOther
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return failInterrupted
	}
	if errors.Is(err, errMissingTool) {
		return failMissingTool
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "authentication"), strings.Contains(msg, "terminal prompts disabled"),
		strings.Contains(msg, "http 401"), strings.Contains(msg, "http 403"), strings.Contains(msg, "exit status 4"):
		return failAuth
	case strings.Contains(msg, "not found"), strings.Contains(msg, "http 404"),
		strings.Contains(msg, "could not read"):
		return failUnreadable
	case strings.Contains(msg, "connection"), strings.Contains(msg, "resolve host"),
		strings.Contains(msg, "unreachable"), strings.Contains(msg, "timed out"):
		return failTransport
	}
	return failOther
}

// categoryText renders one category as a fixed, secret-free sentence.
func categoryText(f accessFailure, what string) string {
	switch f {
	case failInterrupted:
		return what + " was interrupted before an answer arrived"
	case failMissingTool:
		return "the verified tool for " + what + " is missing from this run's resolved location"
	case failAuth:
		return what + " was rejected: the service identity was not accepted"
	case failUnreadable:
		return what + " was refused: the repository is missing or not readable"
	case failTransport:
		return what + " failed: the repository could not be reached"
	default:
		return what + " failed for another reason"
	}
}

// bytesBuffer abstracts the probe's two output pipes (a *bytes.Buffer in
// production; tests may substitute recorder types).
type byteBuffer = bytes.Buffer

// firstRepoSource is the single reader of the first-repository locator.
// The configured source wins; otherwise the flow terminal asks once and
// nothing is ever written back into server.json.
type firstRepoSource struct {
	project  p.Project // empty when the locator came from input
	asked    bool      // the locator came from an in-round answer
	supplied bool      // a locator exists at all
}

// firstRepository resolves the first-repository locator from exactly one
// place: the existing server.json projects when configured, otherwise one
// terminal question. An empty answer or an unavailable terminal leaves
// supplied false; the caller reports per-repository checks as unverified.
// An existing but invalid or unsupported configured entry is refused with a
// safe diagnostic instead of falling back to the question. The collected-
// input carrier (the config wave's AuthRequest.FirstRepoPath) replaces the
// in-round question once integrated: the same question is then answered by
// the collection step, never twice.
func firstRepository(ctx context.Context, req AuthRequest) (firstRepoSource, error) {
	proj, e := configuredFirstRepo(req.Context.Root)
	if e != nil {
		return firstRepoSource{}, e
	}
	if proj != nil {
		return firstRepoSource{project: *proj, supplied: true}, nil
	}
	if req.Term == nil {
		return firstRepoSource{}, nil
	}
	ans, e := req.Term.ask(firstRepoQuestion(req.Context.Choices.Hosting))
	if e != nil {
		return firstRepoSource{}, e // terminal EOF/exit is the flow's own cancellation
	}
	if ans == "" {
		return firstRepoSource{}, nil
	}
	if req.Context.Choices.Hosting == HostingGitHub {
		owner, name, e := githubLocator(ctx, req, ans)
		if e != nil {
			return firstRepoSource{}, e
		}
		return firstRepoSource{asked: true, supplied: true,
			project: p.Project{Name: "first-repository", Kind: "github", Repo: owner + "/" + name}}, nil
	}
	if strings.Contains(ans, "://") || !filepath.IsAbs(ans) {
		return firstRepoSource{}, errors.New("the repository input must be an absolute local path without a URL scheme")
	}
	return firstRepoSource{asked: true, supplied: true,
		project: p.Project{Name: "first-repository", Kind: "local", Path: ans}}, nil
}

func firstRepoQuestion(h Hosting) string {
	if h == HostingGitHub {
		return "First GitHub repository for the read-only access check: owner/name, or the local checkout path whose origin names it (empty to skip): "
	}
	return "First repository for the read-only access check: local path (empty to skip): "
}

// configuredFirstRepo reads the first project from the existing server.json
// under the install root. No projects (or no file) yields (nil, nil): the
// in-round question then applies. An existing entry that is unusable for the
// access proof yields a bounded error without echoing the configured
// values: an unknown kind, a non-absolute local path, a GitHub entry
// without a local checkout to replay its fetch origin from, or a malformed
// owner/name.
func configuredFirstRepo(root string) (*p.Project, error) {
	f, e := os.Open(filepath.Join(root, "server.json"))
	if e != nil {
		return nil, nil
	}
	defer f.Close()
	var cfg struct {
		Projects []p.Project `json:"projects"`
	}
	if e := json.NewDecoder(io.LimitReader(f, 4<<20)).Decode(&cfg); e != nil || len(cfg.Projects) == 0 {
		return nil, nil
	}
	proj := cfg.Projects[0]
	switch proj.Kind {
	case "local":
		if !filepath.IsAbs(strings.TrimSpace(proj.Path)) {
			return nil, errors.New("the first repository entry in server.json is not usable: the local path must be absolute")
		}
	case "github":
		if proj.Repo != "" && !ownerNamePattern.MatchString(proj.Repo) {
			return nil, errors.New("the first repository entry in server.json is not usable: the GitHub repository is not owner/name")
		}
		if !filepath.IsAbs(strings.TrimSpace(proj.Path)) {
			return nil, errors.New("the first repository entry in server.json is not usable: a GitHub project needs its local checkout to replay the fetch origin from")
		}
	default:
		return nil, errors.New("the first repository entry in server.json is not usable: unknown hosting kind")
	}
	return &proj, nil
}

var ownerNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

// githubLocator turns one answer into an owner/name pair. A direct
// owner/name is taken as-is; anything else must be an absolute local
// checkout path (drives, UNC and @ included — filesystem paths are handled
// with filepath APIs only) whose origin remote must name a hosted
// repository over a credential-free URL.
func githubLocator(ctx context.Context, req AuthRequest, input string) (string, string, error) {
	if ownerNamePattern.MatchString(input) {
		owner, name, _ := strings.Cut(input, "/")
		return owner, name, nil
	}
	if strings.Contains(input, "://") || !filepath.IsAbs(input) {
		return "", "", errors.New("give owner/name or an absolute local checkout path")
	}
	gitDir := verifiedBinDir(req.Results, CompGit)
	return checkoutOwnerName(ctx, gitDir, input)
}

// checkoutOwnerName reads the given checkout's origin remote and derives the
// hosted owner/name it names. Any explicitly supported host is accepted —
// the hosted API read stays independent of this derivation.
func checkoutOwnerName(ctx context.Context, gitBinDir, checkout string) (string, string, error) {
	raw, e := accessCommand(ctx, gitBinDir, "git", "-C", checkout, "remote", "get-url", "origin")
	if e != nil {
		return "", "", errors.New("could not read the origin of the given checkout")
	}
	return hostedOriginOwnerName(raw)
}

// normalizeOrigin rewrites the two credential-free SSH spellings into a
// parseable URL and returns it. A URL that carries a userinfo part outside
// the ssh scheme (credentials) is refused; the ssh login name is not a
// credential and stays allowed, so SSH origins are preserved verbatim.
func normalizeOrigin(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "git@") {
		raw = "ssh://" + strings.Replace(raw, ":", "/", 1)
	}
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" {
		return nil, errors.New("the checkout origin is not a hosted repository URL")
	}
	if u.User != nil && u.Scheme != "ssh" {
		return nil, errors.New("the checkout origin carries credentials and is refused; use a credential-free https or ssh origin")
	}
	return u, nil
}

// hostedOriginOwnerName derives owner/name from a credential-free https or
// ssh origin URL of any explicitly supported host.
func hostedOriginOwnerName(raw string) (string, string, error) {
	u, e := normalizeOrigin(raw)
	if e != nil {
		return "", "", e
	}
	owner, name, _ := strings.Cut(strings.Trim(u.Path, "/"), "/")
	name = strings.TrimSuffix(name, ".git")
	if owner == "" || name == "" || strings.Contains(owner, "/") {
		return "", "", errors.New("the checkout origin does not name an owner/name repository")
	}
	return owner, name, nil
}

// fetchSource resolves what the disposable store actually fetches from: the
// checkout's configured fetch origin verbatim — preserving SSH and any
// explicitly supported configured host — or, when the origin is itself a
// local path, that path resolved against the checkout. Origins carrying
// credentials are refused. Git fetch accepts no `--` option delimiter, so
// the returned value is guaranteed to never begin with "-": it can never be
// parsed as an option or swallowed as an argument.
func fetchSource(checkout, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "://") || strings.HasPrefix(raw, "git@") {
		u, e := normalizeOrigin(raw)
		if e != nil {
			return "", e
		}
		if u.Scheme == "file" {
			return u.Path, nil
		}
		return raw, nil
	}
	if strings.HasPrefix(raw, "-") {
		return "", errors.New("the fetch source is refused: it does not name a repository")
	}
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(checkout, raw)
	}
	return raw, nil
}

// gitFetchProof replays the selected checkout's own configured fetch under
// the actual service Git: it verifies the checkout is a real Git
// repository, reads its configured origin remote, and fetches one ref from
// that actual origin — or from the checkout itself when it has no origin —
// into disposable temporary storage, then verifies the fetched head
// locally. Git resolves credentials itself exactly as a delivery fetch
// would; no helper is injected and none is cleared, so SSH and explicitly
// supported configured hosts are preserved. Nothing is written outside the
// temporary directory and nothing is pushed anywhere.
func gitFetchProof(ctx context.Context, gitBinDir, checkout, ref string) error {
	checkout = filepath.Clean(checkout)
	if !filepath.IsAbs(checkout) || strings.HasPrefix(checkout, "-") {
		return errors.New("the repository locator must be an absolute local path")
	}
	if _, e := accessCommand(ctx, gitBinDir, "git", "-C", checkout, "rev-parse", "--git-dir"); e != nil {
		return e // carries errMissingTool and the raw git refusal for bounded classification only
	}
	from := checkout
	if raw, e := accessCommand(ctx, gitBinDir, "git", "-C", checkout, "remote", "get-url", "origin"); e == nil {
		resolved, e := fetchSource(checkout, raw)
		if e != nil {
			return e
		}
		from = resolved
	}
	if strings.HasPrefix(from, "-") {
		return errors.New("the fetch source is refused: it does not name a repository")
	}
	tmp, e := os.MkdirTemp("", "clickvibe-init-access-*")
	if e != nil {
		return fmt.Errorf("temporary directory: %w", e)
	}
	defer os.RemoveAll(tmp)
	store := filepath.Join(tmp, "read")
	for _, a := range [][]string{
		{"init", "--quiet", store},
		{"-C", store, "fetch", "--quiet", "--depth", "1", from, ref},
		{"-C", store, "rev-parse", "--verify", "FETCH_HEAD"},
	} {
		if _, e := accessCommand(ctx, gitBinDir, "git", a...); e != nil {
			return e
		}
	}
	return nil
}

// verifyNewAccess verifies the selected hosting's read and pull against the
// first repository under the actual service identity. Write permission is
// intentionally never probed and stays unknown; a missing first repository
// leaves per-repository verification explicitly unverified.
func verifyNewAccess(ctx context.Context, req AuthRequest) AuthResult {
	gitDir := verifiedBinDir(req.Results, CompGit)
	if gitDir == "" {
		return accessResult(AuthNeedsAction,
			"no verified Git tool exists in this run's component results; repository read and pull are unverified",
			"re-run clickvibe-init so the Git component is verified, then the access step can run")
	}
	if ctx.Err() != nil {
		return accessResult(AuthCancelled,
			"the repository access check was interrupted before an answer; read and pull stay unverified",
			"re-run clickvibe-init to complete the access check")
	}
	src, e := firstRepository(ctx, req)
	if e != nil {
		if errors.Is(e, ErrCancelled) || ctx.Err() != nil {
			return accessResult(AuthCancelled,
				"the repository access check was interrupted before an answer; read and pull stay unverified",
				"re-run clickvibe-init to complete the access check")
		}
		return accessResult(AuthNeedsAction, "the first repository could not be used: "+e.Error(),
			"give owner/name or an absolute local checkout path without credentials, then re-run clickvibe-init")
	}
	if !src.supplied {
		return accessResult(AuthNeedsAction,
			"no first repository was supplied, so repository read and pull are unverified for the selected hosting",
			"configure the first repository in server.json or answer the repository question, then re-run clickvibe-init")
	}
	writeFact := "write permission is intentionally not probed and stays unknown (no push, merge or close probe)"
	proj := src.project
	switch proj.Kind {
	case "local":
		what := "the local repository read"
		if e := gitFetchProof(ctx, gitDir, proj.Path, refOf(proj)); e != nil {
			f := classifyAccessFailure(ctx, e)
			return accessResult(AuthNeedsAction,
				"repository read and pull are unverified: "+categoryText(f, what),
				recoveryFor(f, "check the repository path and its readability as the refusal says, then re-run clickvibe-init"))
		}
		return accessResult(AuthReady,
			"repository read and pull verified with the actual service Git: a real fetch of the first repository from its configured fetch source into disposable temporary storage succeeded; "+writeFact, "")
	case "github":
		ghDir := verifiedBinDir(req.Results, CompHostingTool)
		if ghDir == "" {
			return accessResult(AuthNeedsAction,
				"repository read and pull are unverified: no verified hosting client (gh) exists in this run for the GitHub API read",
				"prepare and verify the hosting client for GitHub hosting, then re-run clickvibe-init")
		}
		// The configured checkout must be the intended repository: its origin
		// must name the owner/name the entry configures, when it names one.
		owner, name, e := checkoutOwnerName(ctx, gitDir, proj.Path)
		if e != nil {
			return accessResult(AuthNeedsAction,
				"repository read and pull are unverified: the configured checkout could not be used — "+e.Error(),
				"check the checkout's origin remote, then re-run clickvibe-init")
		}
		repo := proj.Repo
		if repo == "" {
			repo = owner + "/" + name
		} else if !strings.EqualFold(repo, owner+"/"+name) {
			return accessResult(AuthNeedsAction,
				"repository read and pull are unverified: the checkout's origin does not name the configured GitHub repository",
				"point the checkout's origin at the configured repository, then re-run clickvibe-init")
		}
		// Proof one, the hosted API read under the hosting client's identity —
		// independent of Git's own credential resolution below.
		if _, e := accessCommand(ctx, ghDir, "gh", "api", "repos/"+repo); e != nil {
			f := classifyAccessFailure(ctx, e)
			return accessResult(AuthNeedsAction,
				"repository read and pull are unverified: the hosted API read failed — "+categoryText(f, "the hosted API read"),
				recoveryFor(f, "sign in the hosting client or check its access as the refusal says, then re-run clickvibe-init"))
		}
		// Proof two, the Git read/fetch under its own Git identity; never
		// inferred from the API read. It replays the checkout's configured
		// fetch origin — preserving SSH and the explicitly supported host —
		// with Git's own credential resolution and no injected helper.
		if e := gitFetchProof(ctx, gitDir, proj.Path, refOf(proj)); e != nil {
			f := classifyAccessFailure(ctx, e)
			return accessResult(AuthNeedsAction,
				"the hosted API read succeeded but the Git read is unverified: "+categoryText(f, "the Git fetch of "+repo),
				recoveryFor(f, "check the repository's Git readability as the refusal says, then re-run clickvibe-init"))
		}
		return accessResult(AuthReady,
			"repository read and pull verified for "+repo+" under the actual service identity: the hosted API read and an independent Git fetch replaying the checkout's configured fetch origin both succeeded; "+writeFact, "")
	default:
		return accessResult(AuthNeedsAction,
			"the first repository entry names an unknown hosting kind, so repository read and pull are unverified",
			"correct the first repository's kind to local or github, then re-run clickvibe-init")
	}
}

func refOf(proj p.Project) string {
	if strings.TrimSpace(proj.Base) != "" {
		return proj.Base
	}
	return "HEAD"
}

// recoveryFor returns the fixed recovery hint for a category; the fallback
// wording names the bounded refusal, never raw probe output.
func recoveryFor(f accessFailure, fallback string) string {
	switch f {
	case failInterrupted:
		return "re-run clickvibe-init to complete the check"
	case failMissingTool:
		return "re-run clickvibe-init so the component is verified, then the access step can run"
	case failAuth:
		return "renew the service sign-in named by the refusal, then re-run clickvibe-init"
	default:
		return fallback
	}
}

// joinConfig is runner.json: the real Runner configuration the join path
// must reuse, validated by node's own rules — no duplicate JSON contract.
type joinConfig = node.Config

// readJoinConfig reads and validates runner.json under the install root.
// Failures reduce to two bounded categories; validation values are never
// echoed.
func readJoinConfig(root string) (joinConfig, error) {
	var cfg joinConfig
	f, e := os.Open(filepath.Join(root, "runner.json"))
	if e != nil {
		return cfg, errors.New("runner.json is missing under the install root")
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 4<<20))
	dec.DisallowUnknownFields()
	if e := dec.Decode(&cfg); e != nil {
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
