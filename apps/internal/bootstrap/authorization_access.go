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
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// accessCommandTimeout bounds one local probe command; the run-scoped
// context deadline always wins when it is shorter.
const accessCommandTimeout = 30 * time.Second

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
	// Bounded HTTP status extraction: only the three status digits Git's
	// own transport wording reports are read; no other output is echoed.
	if m := gitHTTPStatusPattern.FindStringSubmatch(msg); m != nil {
		switch m[1] {
		case "401", "403":
			return failAuth
		case "404":
			return failUnreadable
		}
	}
	switch {
	case strings.Contains(msg, "authentication"), strings.Contains(msg, "terminal prompts disabled"),
		strings.Contains(msg, "http 401"), strings.Contains(msg, "http 403"), strings.Contains(msg, "exit status 4"):
		return failAuth
	case strings.Contains(msg, "not found"), strings.Contains(msg, "http 404"),
		strings.Contains(msg, "could not read"):
		return failUnreadable
	case strings.Contains(msg, "connection"), strings.Contains(msg, "resolve host"),
		strings.Contains(msg, "unreachable"), strings.Contains(msg, "timed out"),
		strings.Contains(msg, "failed to connect"):
		return failTransport
	case strings.Contains(msg, "does not appear to be a git repository"),
		strings.Contains(msg, "couldn't find remote ref"):
		return failUnreadable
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
// firstRepoSource is the single reader of the first-repository locator.
// The configured source wins; otherwise the collection wave's confirmed
// AuthRequest.FirstRepoPath applies. Nothing is ever written back into
// server.json.
type firstRepoSource struct {
	project  p.Project // empty when the locator came from input
	input    bool      // the locator came from the collected FirstRepoPath
	supplied bool      // a locator exists at all
}

// firstRepository resolves the first-repository locator from exactly one
// place: the existing server.json projects when configured, otherwise the
// collection wave's confirmed AuthRequest.FirstRepoPath. The access step
// never asks its own question; an absent locator leaves supplied false and
// the caller reports per-repository checks as unverified. An existing but
// invalid configured entry is refused with a safe diagnostic instead of
// falling back to the collected input.
func firstRepository(req AuthRequest) (firstRepoSource, error) {
	proj, e := configuredFirstRepo(req.Context.Root)
	if e != nil {
		return firstRepoSource{}, e
	}
	if proj != nil {
		return firstRepoSource{project: *proj, supplied: true}, nil
	}
	loc := strings.TrimSpace(req.FirstRepoPath)
	if loc == "" {
		return firstRepoSource{}, nil
	}
	if req.Context.Choices.Hosting == HostingGitHub && ownerNamePattern.MatchString(loc) {
		owner, name, _ := strings.Cut(loc, "/")
		return firstRepoSource{input: true, supplied: true,
			project: p.Project{Name: "first-repository", Kind: "github", Repo: owner + "/" + name}}, nil
	}
	if strings.Contains(loc, "://") || !filepath.IsAbs(loc) {
		return firstRepoSource{}, errors.New("the repository input must be an absolute local path without a URL scheme")
	}
	return firstRepoSource{input: true, supplied: true,
		project: p.Project{Name: "first-repository", Kind: "local", Path: loc}}, nil
}

// configuredFirstRepo reads the first project from the existing server.json
// under the install root through the Server entry's own loader
// (servercfg.Load) — no second JSON contract. No projects (or no usable
// file) yields (nil, nil): the collected input then applies. An existing
// entry that is unusable for the access proof yields a bounded error
// without echoing the configured values: an unknown kind, a non-absolute
// local path, or a malformed owner/name. A GitHub entry without a local
// checkout stays usable: the hosted API read runs and the Git fetch is
// reported unverified.
func configuredFirstRepo(root string) (*p.Project, error) {
	cfg, e := servercfg.Load(filepath.Join(root, "server.json"))
	if e != nil || len(cfg.Projects) == 0 {
		return nil, nil // no usable server.json means no configured locator, not a failure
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
	default:
		return nil, errors.New("the first repository entry in server.json is not usable: unknown hosting kind")
	}
	return &proj, nil
}

var ownerNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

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

// firstConfiguredOrigin reads the checkout's first configured fetch URL
// for the `origin` remote, without applying insteadOf rewrites. Git's
// `config --get` returns the last value when remote.origin.url is
// multi-valued, while `remote get-url` — and therefore the Server's real
// delivery fetch — select the first fetch URL; consuming the first record
// of `config --null --get-all` keeps validation aligned with what the
// Server actually fetches.
func firstConfiguredOrigin(ctx context.Context, gitDir, checkout string) (string, error) {
	out, e := accessCommand(ctx, gitDir, "git", "-C", checkout,
		"config", "--null", "--get-all", "remote.origin.url")
	if e != nil {
		return "", e
	}
	for _, rec := range strings.Split(out, "\x00") {
		if rec = strings.TrimSpace(rec); rec != "" {
			return rec, nil
		}
	}
	return "", errors.New("the checkout has no configured origin URL")
}

// gitFetchOriginProof proves the configured checkout can really read its
// remote by running the same fetch the Server's delivery entry runs — by
// the remote name `origin`, inside the checkout itself — in Git's dry-run
// form. The dry-run form was verified to contact the remote for real (a
// refused, unreachable or authentication-rejecting remote fails the probe)
// and to resolve credentials, insteadOf rewrites, per-repository
// credential helpers and every other override from the checkout's own
// repository-local configuration exactly as a real fetch would. Exactly
// what is proven: reachability, credential resolution and identity
// acceptance under the checkout's own configuration. What is not proven:
// object transfer — the dry-run negotiates but moves no pack data — and no
// claim is made about what a configured helper may store or write; helpers
// run under their own configuration, unmodified. The probe itself writes
// nothing: no ref is updated, no FETCH_HEAD is written, and no remote or
// global Git configuration is touched. No push is ever attempted.
func gitFetchOriginProof(ctx context.Context, gitBinDir, checkout, ref string) error {
	if strings.HasPrefix(strings.TrimSpace(ref), "-") {
		return errors.New("the fetch refspec is refused: it does not name a ref")
	}
	_, e := accessCommand(ctx, gitBinDir, "git",
		"-C", checkout, "fetch", "--dry-run", "--quiet", "--no-tags", "origin", ref)
	return e
}

// gitHTTPStatusPattern matches only the bounded HTTP status digits Git
// reports on a failed HTTP transport; the capture is exactly three digits
// and nothing else from the child's output ever reaches a diagnostic.
var gitHTTPStatusPattern = regexp.MustCompile(`(?:returned error|HTTP code)[^0-9]{0,4}(\d{3})`)

// gitExitStatusPattern matches only the child process's own exit code as
// reported by the probe wrapper — a safe, concrete fact for failures whose
// output carries no allowlisted HTTP status.
var gitExitStatusPattern = regexp.MustCompile(`exit status (\d+)`)

// originHost derives the bounded host component of a validated
// credential-free origin URL; an unparseable origin yields "".
func originHost(raw string) string {
	u, e := normalizeOrigin(raw)
	if e != nil {
		return ""
	}
	return u.Host
}

// fetchFailureDetail renders one bounded, secret-free diagnostic for a
// failed in-checkout fetch: the fixed category plus, when verified from
// the probe's bounded capture, allowlisted facts only — the three-digit
// HTTP status Git reported, and the host component derived from the
// checkout's own validated origin URL. Raw probe output is never echoed,
// so arbitrary child stderr (which may carry multiline secrets) can never
// reach the detail, and the result stays a single line by construction.
func fetchFailureDetail(f accessFailure, err error, originRaw string) string {
	var detail string
	if f == failOther && gitHTTPStatusPattern.FindStringSubmatch(err.Error()) == nil {
		// An uncategorized non-HTTP failure: instead of a naked "another
		// reason", render the safe concrete fact — Git's own exit code.
		// Raw stderr is still never echoed.
		detail = "the Git fetch failed"
		if m := gitExitStatusPattern.FindStringSubmatch(err.Error()); m != nil {
			detail += " (git exit code " + m[1] + ")"
		}
	} else {
		detail = categoryText(f, "the Git fetch")
		if f == failTransport {
			if host := originHost(originRaw); host != "" {
				detail += " (remote host " + host + ")"
			}
		}
		if m := gitHTTPStatusPattern.FindStringSubmatch(err.Error()); m != nil {
			detail += " (HTTP status " + m[1] + ")"
		}
	}
	return strings.ReplaceAll(detail, "\n", " ")
}

// fetchRecoveryHint returns a category-specific, actionable recovery for a
// failed in-checkout fetch. The unknown-failure direction tells how to
// reproduce the fetch locally, where Git's own unbounded message — which
// the diagnostic deliberately never echoes — can be read.
func fetchRecoveryHint(f accessFailure) string {
	switch f {
	case failAuth:
		return "renew the checkout's Git credentials (for GitHub, sign in again with the hosting client), then re-run clickvibe-init"
	case failTransport:
		return "check the network path to the remote host named in the refusal, then re-run clickvibe-init"
	case failMissingTool:
		return "re-run clickvibe-init so the Git component is verified, then the access step can run"
	case failOther:
		return "re-run the same fetch by hand inside the checkout to read Git's full message, fix what it reports, then re-run clickvibe-init"
	default:
		return "check the repository's Git readability as the refusal says, then re-run clickvibe-init"
	}
}

// errNotRepositoryRoot marks a locator refusal (not a probe failure): the
// named path exists but is not itself a repository root.
var errNotRepositoryRoot = errors.New("the given path is not the repository root; give the repository root itself")

// verifyRepoRoot confirms the given directory is itself a Git repository
// root, not merely a descendant of one: a work-tree checkout must resolve
// its own top level, a bare repository must say so. Without this check a
// subdirectory would silently inherit the enclosing repository's origin
// and the proof would verify the wrong repository. Git reports the
// physical root (symlinks resolved), so the comparison is directory-aware:
// a symlinked alias of the root itself is accepted.
func verifyRepoRoot(ctx context.Context, gitBinDir, dir string) error {
	if top, e := accessCommand(ctx, gitBinDir, "git", "-C", dir, "rev-parse", "--show-toplevel"); e == nil {
		if !sameDirPath(strings.TrimSpace(top), dir) {
			return errNotRepositoryRoot
		}
		return nil
	}
	bare, e := accessCommand(ctx, gitBinDir, "git", "-C", dir, "rev-parse", "--is-bare-repository")
	if e != nil {
		return e // carries errMissingTool and the raw git refusal for bounded classification only
	}
	if strings.TrimSpace(bare) != "true" {
		return errNotRepositoryRoot
	}
	return nil
}

// gitFetchProof fetches one ref from the given source under the actual
// service Git into disposable temporary storage and verifies the fetched
// head locally. Git resolves credentials itself from the ambient
// environment exactly as a delivery fetch would; no helper is injected and
// none is cleared, so SSH and explicitly supported configured hosts are
// preserved. Exactly what is proven: a real fetch from the named source
// under those ambient credentials. What is not proven: checkout-local Git
// configuration (per-repository credential helpers, insteadOf rewrites,
// other repo-local overrides) — the disposable store is a fresh repository
// and deliberately does not reproduce them, so this is never claimed.
// Nothing is written outside the temporary directory and nothing is pushed
// anywhere.
func gitFetchProof(ctx context.Context, gitBinDir, from, ref string) error {
	if strings.HasPrefix(from, "-") || strings.HasPrefix(strings.TrimSpace(ref), "-") {
		return errors.New("the fetch source is refused: it does not name a repository")
	}
	if !strings.Contains(from, "://") && !strings.HasPrefix(from, "git@") {
		from = filepath.Clean(from)
	}
	if !filepath.IsAbs(from) && !strings.Contains(from, "://") && !strings.HasPrefix(from, "git@") {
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
	src, e := firstRepository(req)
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
			"configure the first repository in server.json or name it in this run's repository input, then re-run clickvibe-init")
	}
	writeFact := "write permission is intentionally not probed and stays unknown (no push, merge or close probe)"
	proj := src.project
	switch proj.Kind {
	case "local":
		what := "the local repository read"
		checkout := filepath.Clean(proj.Path)
		if !filepath.IsAbs(checkout) || strings.HasPrefix(checkout, "-") {
			return accessResult(AuthNeedsAction,
				"the repository locator must be an absolute local path", "")
		}
		if e := verifyRepoRoot(ctx, gitDir, checkout); e != nil {
			if errors.Is(e, errNotRepositoryRoot) {
				return accessResult(AuthNeedsAction,
					"repository read and pull are unverified: the first repository must be the repository root itself — "+e.Error(),
					"give the repository root itself as the repository input, then re-run clickvibe-init")
			}
			f := classifyAccessFailure(ctx, e)
			return accessResult(AuthNeedsAction,
				"repository read and pull are unverified: "+categoryText(f, what),
				recoveryFor(f, "give the repository root itself as the repository input, then re-run clickvibe-init"))
		}
		// The local proof fetches the named repository itself — never its
		// configured origin — so a checkout pointing anywhere else cannot
		// stand in for the actual repository's readability.
		if e := gitFetchProof(ctx, gitDir, checkout, refOf(proj)); e != nil {
			f := classifyAccessFailure(ctx, e)
			return accessResult(AuthNeedsAction,
				"repository read and pull are unverified: "+categoryText(f, what),
				recoveryFor(f, "check the repository path and its readability as the refusal says, then re-run clickvibe-init"))
		}
		return accessResult(AuthReady,
			"repository read and pull verified with the actual service Git: a real fetch of the first repository itself (its configured origin is never contacted) into disposable temporary storage succeeded; "+writeFact, "")
	case "github":
		{
			ghDir := verifiedBinDir(req.Results, CompHostingTool)
			if ghDir == "" {
				return accessResult(AuthNeedsAction,
					"repository read and pull are unverified: no verified hosting client (gh) exists in this run for the GitHub API read",
					"prepare and verify the hosting client for GitHub hosting, then re-run clickvibe-init")
			}
			repo := proj.Repo
			checkout := strings.TrimSpace(proj.Path)
			if checkout == "" {
				// Owner/name only: the authenticated hosted API read still runs,
				// but there is no checkout whose configured origin the Git fetch
				// could replay, so the Git read stays honestly unverified.
				if _, e := accessCommand(ctx, ghDir, "gh", "api", "repos/"+repo); e != nil {
					f := classifyAccessFailure(ctx, e)
					return accessResult(AuthNeedsAction,
						"repository read and pull are unverified: the hosted API read failed — "+categoryText(f, "the hosted API read"),
						recoveryFor(f, "sign in the hosting client or check its access as the refusal says, then re-run clickvibe-init"))
				}
				return accessResult(AuthNeedsAction,
					"the hosted API read for "+repo+" succeeded under the hosting client's identity, but the actual Git fetch is unverified: no local checkout with a configured origin was supplied",
					"name this run's first repository as the local checkout whose origin points at "+repo+" (or set the checkout path on the server.json github entry), then re-run clickvibe-init")
			}
			// The configured checkout must be the intended repository: its origin
			// must name the owner/name the entry configures, when it names one.
			checkout = filepath.Clean(checkout)
			if !filepath.IsAbs(checkout) || strings.HasPrefix(checkout, "-") {
				return accessResult(AuthNeedsAction,
					"the repository locator must be an absolute local path", "")
			}
			if e := verifyRepoRoot(ctx, gitDir, checkout); e != nil {
				if errors.Is(e, errNotRepositoryRoot) {
					return accessResult(AuthNeedsAction,
						"repository read and pull are unverified: the configured checkout must be the repository root itself — "+e.Error(),
						"give the checkout's repository root itself, then re-run clickvibe-init")
				}
				f := classifyAccessFailure(ctx, e)
				return accessResult(AuthNeedsAction,
					"repository read and pull are unverified: the configured checkout could not be used — "+categoryText(f, "the configured checkout"),
					recoveryFor(f, "give the checkout's repository root itself, then re-run clickvibe-init"))
			}
			// The first configured fetch URL — the one `remote get-url` and the
			// Server's fetch select — read without applying the checkout's own
			// insteadOf rewrites: validation reads what the entry declares,
			// while the fetch below resolves the remote — rewrites included —
			// exactly as the Server's real fetch does. `config --get` alone
			// returns the last value of a multi-valued remote.origin.url and
			// would validate a URL the Server never fetches.
			raw, e := firstConfiguredOrigin(ctx, gitDir, checkout)
			if e != nil {
				return accessResult(AuthNeedsAction,
					"repository read and pull are unverified: the configured checkout could not be used — could not read the origin of the given checkout",
					"check the checkout's origin remote, then re-run clickvibe-init")
			}
			owner, name, e := hostedOriginOwnerName(raw)
			if e != nil {
				return accessResult(AuthNeedsAction,
					"repository read and pull are unverified: the configured checkout could not be used — "+e.Error(),
					"check the checkout's origin remote, then re-run clickvibe-init")
			}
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
			// inferred from the API read. Only the GitHub hosted path proves the
			// checkout's own read: the fetch runs inside the configured checkout,
			// by its remote name `origin`, so the checkout's repository-local
			// Git configuration (insteadOf rewrites, per-repository credential
			// helpers) resolves exactly as the Server's real delivery fetch would.
			// The origin URL has already been validated credential-free above.
			if e := gitFetchOriginProof(ctx, gitDir, checkout, refOf(proj)); e != nil {
				f := classifyAccessFailure(ctx, e)
				return accessResult(AuthNeedsAction,
					"the hosted API read succeeded but the Git read is unverified: "+fetchFailureDetail(f, e, raw),
					fetchRecoveryHint(f))
			}
			return accessResult(AuthReady,
				"repository read and pull verified for "+repo+" under the actual service identity: the hosted API read and an independent Git dry-run fetch of the checkout's own origin (honoring the checkout's repository-local Git configuration, changing no checkout state) both succeeded; "+writeFact, "")
		}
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
