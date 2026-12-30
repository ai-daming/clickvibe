package team

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Model CLIs, their fallback shell and the project's own checks all launch
// inside the same write boundary. Endpoint variables never grant paths.
func runIsolated(ctx context.Context, argv []string, dir, input string, env, endpoint []string) (string, error) {
	return runIsolatedNotify(ctx, argv, dir, input, env, endpoint, nil, nil)
}

func runIsolatedNotify(ctx context.Context, argv []string, dir, input string, env, endpoint []string, notify func(pid int), onOutput func()) (string, error) {
	return runIsolatedWithStdout(ctx, argv, dir, input, env, endpoint, nil, notify, onOutput)
}

func runIsolatedWithStdout(ctx context.Context, argv []string, dir, input string, env, endpoint []string, stdoutW io.Writer, notify func(pid int), onOutput func()) (string, error) {
	return runIsolatedModelWithStdout(ctx, argv, nil, dir, input, env, endpoint, stdoutW, nil, notify, onOutput)
}

func runIsolatedModelWithStdout(ctx context.Context, argv, rawArgv []string, dir, input string, env, endpoint []string, stdoutW io.Writer, capture *launchCapture, notify func(pid int), onOutput func()) (string, error) {
	return runModelIsolated(ctx, argv, rawArgv, dir, input, env, endpoint, stdoutW, capture, notify, onOutput, nil)
}

// runModelIsolated is the shared body behind the one-shot and duplex model
// launches: the writable set and the temporary-directory environment are
// derived once, and the platform boundary constructs the isolated command
// from the authorized argv, working directory and the complete filtered
// environment — the tool endpoint travels in that environment but never
// joins the writable set, and a duplex launch is exactly send != nil. The
// trusted model dispatch is the only identity source: this call site marks
// the launch as a native model CLI launch, the single path that may carry
// identity configuration read grants (#1016). A construction failure is
// reported as the boundary built it and the command is never run unwrapped.
func runModelIsolated(ctx context.Context, argv, rawArgv []string, dir, input string, env, endpoint []string, stdoutW io.Writer, capture *launchCapture, notify func(pid int), onOutput func(), send func(context.Context, io.Writer) error) (string, error) {
	return runModelIsolatedMode(ctx, argv, rawArgv, dir, input, env, endpoint, stdoutW, capture, notify, onOutput, send, false)
}

func runModelIsolatedMode(ctx context.Context, argv, rawArgv []string, dir, input string, env, endpoint []string, stdoutW io.Writer, capture *launchCapture, notify func(pid int), onOutput func(), send func(context.Context, io.Writer) error, readOnlyDir bool) (string, error) {
	return runModelIsolatedModeWithBase(ctx, procBaseEnv(), argv, rawArgv, dir, input, env, endpoint, stdoutW, capture, notify, onOutput, send, readOnlyDir)
}

// runModelIsolatedModeWithBase is the same production isolated model launch
// with an explicit allowlisted base environment, so the init role probe can
// prepend the verified service PATH directories without duplicating the
// sandbox, private-state or launch rules.
func runModelIsolatedModeWithBase(ctx context.Context, baseEnv []string, argv, rawArgv []string, dir, input string, env, endpoint []string, stdoutW io.Writer, capture *launchCapture, notify func(pid int), onOutput func(), send func(context.Context, io.Writer) error, readOnlyDir bool) (string, error) {
	writable := writableDirs(env)
	scratch, err := claudeScratch(rawArgv)
	if err != nil {
		return "", fmt.Errorf("prepare Claude temporary directory: %w", err)
	}
	if scratch != "" {
		defer os.RemoveAll(scratch)
		env = append(env, "CLAUDE_CODE_TMPDIR="+scratch)
		writable = append(writable, scratch)
	}
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fullEnv := append(append([]string(nil), baseEnv...), endpoint...)
	fullEnv = append(fullEnv, env...)
	cmd, waitStarted, err := sandboxCommandReadOnly(dctx, argv, dir, writable, fullEnv, send != nil, readOnlyDir, true)
	if err != nil {
		return "", err
	}
	return runDuplexCmd(dctx, cancel, cmd, waitStarted, argv, rawArgv, input, stdoutW, capture, notify, onOutput, send)
}

// runIsolatedModelDuplex launches a model CLI with the same isolation,
// process group, temporary-environment and failure classification as the
// one-shot path, but hands stdin to the caller's send goroutine for
// streaming, multi-batch input. The raw stdout and stderr stay attributed
// to the launch capture before any parsing; onOutput stays nil here so
// raw-output heartbeats never mask the watchdog — the adapter taps the
// non-blocking parser itself.
func runIsolatedModelDuplex(ctx context.Context, argv, rawArgv []string, dir string, env, endpoint []string, stdoutW io.Writer, capture *launchCapture, notify func(int), send func(context.Context, io.Writer) error) (string, error) {
	return runModelIsolated(ctx, argv, rawArgv, dir, "", env, endpoint, stdoutW, capture, notify, nil, send)
}

func (t *team) runCheck(ctx context.Context, argv []string, wt string) (string, error) {
	// Single authoritative check implementation: runCheckEvidence with the
	// journal off is exactly the old isolated run — same sandbox, env,
	// process group, error wording and stdout return.
	return t.runCheckEvidence(ctx, argv, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
}

// buildCache resolves the cache one member environment is built around:
// an inherited GOCACHE keeps its original behaviour and is never adopted
// for cleanup; otherwise the managed cache from the run context is used
// only after its ownership is established and it is proven not to overlap
// the repo or the team directory — no marker or lease is ever written at
// an unvalidated path; otherwise the team-local fallback serves. The
// mutex keeps concurrent memberEnv calls from racing the lease and keeps
// the path stable for the whole team.
func (t *team) buildCache() (string, error) {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	// Once this run has already recorded why the managed cache was
	// refused, every later member serves the team-local fallback
	// directly: re-validating the same failed directory per member buys
	// nothing and repeats the same checks under the lock.
	if t.cacheIssue != "" {
		return t.prepareCache(filepath.Join(t.dir, "gocache"))
	}
	if cache := os.Getenv("GOCACHE"); cache != "" {
		return t.prepareCache(cache)
	}
	if t.cachePath != "" {
		if layout, err := gocache.Resolve("", t.cachePath); err == nil {
			if real, rerr := expectedSandboxPath(layout.Path); rerr == nil && !t.overlapsWorkspace(real) {
				if err := layout.Ensure(); err == nil {
					// A shared lease shields the cache from the runner's
					// trim while this team is alive; the fd keeps
					// close-on-exec and dies with the process tree. A
					// lease failure means the managed directory is used
					// unshielded — not allowed: the team-local fallback
					// serves instead.
					if t.cacheLease == nil {
						if lease, lerr := layout.SharedLease(); lerr == nil {
							t.cacheLease = lease
						} else {
							return t.cacheFallback(lerr)
						}
					}
					return layout.Path, nil
				} else {
					return t.cacheFallback(err)
				}
			}
		}
	}
	return t.prepareCache(filepath.Join(t.dir, "gocache"))
}

// cacheFallback serves the team-local cache and records why the managed
// one was refused: the cause stays, the cache path — which may sit under
// the user's home — never appears, and the note reaches the run log once
// per team — the same refusal later in the run is deduplicated by the
// recorded cacheIssue under the cache lock, so the log carries the cause
// exactly once while the fallback keeps serving.
func (t *team) cacheFallback(err error) (string, error) {
	if t.cacheIssue == "" {
		reason := protocol.Diagnostic(oneLine(strings.ReplaceAll(err.Error(), t.cachePath, "[go-build-cache]")))
		t.cacheIssue = reason
		if t.sink != nil {
			_ = t.logf(context.Background(), "system", "system", "note", "lead",
				"managed go build cache unavailable, using the team-local cache: "+reason)
		}
	}
	return t.prepareCache(filepath.Join(t.dir, "gocache"))
}

// releaseCacheLease drops the shared cache leases at the end of the run,
// so the runner's trim can proceed once no team is alive.
func (t *team) releaseCacheLease() {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	if t.cacheLease != nil {
		t.cacheLease.Close()
		t.cacheLease = nil
	}
	if t.toolCacheLease != nil {
		t.toolCacheLease.Close()
		t.toolCacheLease = nil
	}
}

// overlapsWorkspace reports whether real — an already sandbox-normalized
// cache path — overlaps the repo or the team directory, except the
// team-local gocache itself, which lives inside the team directory by
// design. An unresolvable workspace root counts as overlapping: an
// unproven path is never adopted.
func (t *team) overlapsWorkspace(real string) bool {
	for _, path := range []string{t.repo, t.dir} {
		if path == "" {
			continue
		}
		protected, err := filepath.EvalSymlinks(path)
		if err != nil {
			return true
		}
		if path == t.dir && real == filepath.Join(protected, "gocache") {
			continue
		}
		if containsPath(real, protected) || containsPath(protected, real) {
			return true
		}
	}
	return false
}

// Validate before MkdirAll: a bad inherited cache must not even create
// directories in the project. Only standard OS path aliases are allowed.
func (t *team) prepareCache(cache string) (string, error) {
	if !filepath.IsAbs(cache) {
		return "", fmt.Errorf("inherited GOCACHE %q is not an absolute path", cache)
	}
	cache = filepath.Clean(cache)
	real, err := expectedSandboxPath(cache)
	if err != nil {
		return "", err
	}
	for parent := cache; ; parent = filepath.Dir(parent) {
		if _, err := os.Lstat(parent); os.IsNotExist(err) && parent != filepath.Dir(parent) {
			continue
		}
		if parent != string(filepath.Separator) {
			if _, err := normalizeSandboxDir(parent); err != nil {
				return "", err
			}
		}
		break
	}
	if t.overlapsWorkspace(real) {
		return "", fmt.Errorf("GOCACHE %s overlaps the repo or team directory", cache)
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		return "", fmt.Errorf("create cache %s: %w", cache, err)
	}
	return cache, nil
}

func containsPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}
