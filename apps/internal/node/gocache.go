// Runner-side wiring of the ClickVibe-managed Go build cache. The runner's
// periodic sweep trims the cache — configured absolute path or the install
// default — under its lease, after the claim sweep and never in front of
// claiming. The configured path reaches team children through the
// environment, so every process of one installation resolves the same cache.

package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// resolveCacheLayout resolves the runner's build cache layout: a configured
// path or the install default, always managed on the runner side.
func resolveCacheLayout(c Config) (gocache.Layout, error) {
	return gocache.Resolve("", c.GoBuildCache)
}

// withCacheContext carries the resolved cache path into the run context —
// the single funnel for resident claims, -once runs, hidden team children
// and merge-queue verifications — so every flow of one installation
// resolves the same cache without Serve touching the process environment.
func withCacheContext(ctx context.Context, c Config) context.Context {
	layout, err := resolveCacheLayout(c)
	if err != nil || !layout.Managed {
		return ctx
	}
	return gocache.WithCache(ctx, layout.Path)
}

// trimGoBuildCache reclaims the managed cache once: expired entries are
// removed under the exclusive lease, the actual reclaimed amount is
// reported redacted and bounded, and failures keep their retryable state for
// the next sweep. It resolves through the same rule as the team, so a cache
// the inherited GOCACHE claims is user property and never trimmed. A missing
// cache is skipped silently — the team side creates and marks it first; a
// cache that cannot even be stat'ed is reported redacted, never silently
// skipped. While any claim of this runner may still be using the cache — a
// held spool lock, a startup grace, or a stray session group a crashed team
// left behind — the trim is skipped: the sweep's own lock and session facts
// decide, and a trim never races a build that outlived its team.
func trimGoBuildCache(c Config, now time.Time, note func(string)) {
	trimGoBuildCacheFacts(c, now, note)
}

// trimGoBuildCacheFacts is trimGoBuildCache with the round's structured
// outcome: protective skips — an inherited GOCACHE, an unreachable cache,
// an active claim or lease — record nothing (they are not failures), a
// real trim failure returns failed with its redacted cause, and a
// successful reclaim returns its exact freed bytes: the trim never
// removes a hard-linked entry, so its byte counts are always complete.
func trimGoBuildCacheFacts(c Config, now time.Time, note func(string)) (rec roundReclaim, failed bool, lastFail string) {
	var inUseChecked, inUse bool
	checkInUse := func() bool {
		if !inUseChecked {
			inUseChecked = true
			inUse = cacheInUse(c, now, note)
		}
		return inUse
	}
	var o gocache.Options
	if c.GoCacheRetainDays > 0 {
		o.Retain = time.Duration(c.GoCacheRetainDays) * 24 * time.Hour
	}
	if c.GoCacheMaxMB > 0 {
		o.Capacity = int64(c.GoCacheMaxMB) << 20
	}

	layout, err := gocache.Resolve(os.Getenv("GOCACHE"), c.GoBuildCache)
	if err != nil || !layout.Managed {
		note("go build cache trim skipped: the inherited GOCACHE keeps its cache out of cleanup")
	} else if _, err := os.Stat(layout.Path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			note(cacheNote(layout, "go build cache unreachable, not trimming this round: %s", err))
			failed = true
			lastFail = cacheNote(layout, "go build cache unreachable: %s", err)
		}
	} else if checkInUse() {
		note("go build cache trim skipped: a claim or stray session may still be using the cache")
		return roundReclaim{}, false, ""
	} else {
		reclaimed, trimFailed, lastErr := gocache.Trim(layout, o, now, func(msg string) { note(cacheNote(layout, "%s", fmt.Errorf("%s", msg))) })
		if trimFailed {
			failed = true
			lastFail = cacheNote(layout, "go build cache trim failed: %s", lastErr)
		}
		if reclaimed > 0 {
			rec = roundReclaim{Happened: true, Bytes: reclaimed, Known: true}
		}
	}

	tRec, tFailed, tFail := trimToolCacheFacts(c, o, now, checkInUse, note)
	if tFailed {
		failed = true
		if tFail != "" {
			lastFail = tFail
		}
	}
	if tRec.Happened {
		if !rec.Happened {
			rec = tRec
		} else {
			rec.Known = rec.Known && tRec.Known
			rec.Bytes += tRec.Bytes
		}
	}
	return rec, failed, lastFail
}

// retainedToolCacheEnv is the legacy per-tool environment mapping still
// needed to protect user-owned caches during retention. It stays private to
// the runner sweep so gocache can drop the exported specification list.
type retainedToolCacheEnv struct {
	env    string
	subdir string
}

var retainedToolCacheEnvs = []retainedToolCacheEnv{
	{env: "GOMODCACHE", subdir: "go-mod"},
	{env: "npm_config_cache", subdir: "npm"},
	{env: "npm_config_cache_dir", subdir: "pnpm-cache"},
	{env: "npm_config_store_dir", subdir: "pnpm"},
	{env: "PIP_CACHE_DIR", subdir: "pip"},
	{env: "PLAYWRIGHT_BROWSERS_PATH", subdir: "playwright"},
	{env: "PNPM_CONFIG_CACHE_DIR", subdir: "pnpm-cache"},
	{env: "PNPM_CONFIG_STORE_DIR", subdir: "pnpm"},
	{env: "YARN_GLOBAL_FOLDER", subdir: "yarn"},
	{env: "YARN_CACHE_FOLDER", subdir: "yarn"},
	{env: "GRADLE_USER_HOME", subdir: "gradle"},
	{env: "MAVEN_USER_HOME", subdir: "maven"},
}

const retainedMavenRepoSubdir = "maven-repo"

// protectedToolSubdirs returns the top-level tool cache subdirectories
// claimed by explicitly inherited host environment variables so TrimTools
// never touches user-owned caches.
func protectedToolSubdirs() map[string]bool {
	out := map[string]bool{}
	for _, spec := range retainedToolCacheEnvs {
		if os.Getenv(spec.env) != "" {
			out[spec.subdir] = true
		}
	}
	if strings.Contains(os.Getenv("MAVEN_OPTS"), "-Dmaven.repo.local=") {
		out[retainedMavenRepoSubdir] = true
	}
	return out
}

func trimToolCacheFacts(c Config, o gocache.Options, now time.Time, checkInUse func() bool, note func(string)) (rec roundReclaim, failed bool, lastFail string) {
	layout, err := gocache.ResolveTools(c.GoBuildCache)
	if err != nil || !layout.Managed {
		return
	}
	if _, err := os.Stat(layout.Path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			note(toolCacheNote(layout, "tool cache unreachable, not trimming this round: %s", err))
			return roundReclaim{}, true, toolCacheNote(layout, "tool cache unreachable: %s", err)
		}
		return
	}
	if checkInUse() {
		note("tool cache trim skipped: a claim or stray session may still be using the cache")
		return
	}
	reclaimed, trimFailed, lastErr := gocache.TrimTools(layout, o, now, protectedToolSubdirs(), func(msg string) {
		note(toolCacheNote(layout, "%s", fmt.Errorf("%s", msg)))
	})
	rec, tcFail, tcLast := trimToolchainReleases(layout, o, now, note)
	reclaimed += rec.Bytes
	if tcFail {
		trimFailed = true
		if tcLast != "" {
			lastErr = errors.New(tcLast)
		}
	}
	if trimFailed {
		fail := toolCacheNote(layout, "tool cache trim failed: %s", lastErr)
		if reclaimed > 0 {
			rec = roundReclaim{Happened: true, Bytes: reclaimed, Known: true}
		}
		return rec, true, fail
	}
	if reclaimed > 0 {
		rec = roundReclaim{Happened: true, Bytes: reclaimed, Known: true}
	}
	return rec, false, ""
}

// trimToolchainReleases reclaims published toolchain releases under the
// same round options after the regular tool-cache trim. The toolchain
// reclaim takes its own exclusive lease, so a round held up by an active
// user is a protective skip, never a failure.
func trimToolchainReleases(layout gocache.Layout, o gocache.Options, now time.Time, note func(string)) (roundReclaim, bool, string) {
	reclaimed, failed, lastErr := gocache.TrimToolchains(layout, o, now, func(msg string) {
		note(toolCacheNote(layout, "%s", fmt.Errorf("%s", msg)))
	})
	rec := roundReclaim{}
	if reclaimed > 0 {
		rec = roundReclaim{Happened: true, Bytes: reclaimed, Known: true}
	}
	if failed {
		return rec, true, toolCacheNote(layout, "toolchain reclaim failed: %s", lastErr)
	}
	return rec, false, ""
}

func toolCacheNote(l gocache.Layout, format string, args ...any) string {
	msg := fmt.Sprintf(format, args...)
	msg = strings.ReplaceAll(msg, l.Path, "[tool-cache]")
	return p.Diagnostic(msg)
}

// cacheNote renders one bounded, single-line, redacted cache diagnostic:
// every occurrence of the cache path — including the one a *PathError
// carries — is replaced by a fixed label, and p.Diagnostic collapses the
// rest onto one queryable line. The cache path may sit under the user's
// home and is never disclosed.
func cacheNote(l gocache.Layout, format string, args ...any) string {
	msg := fmt.Sprintf(format, args...)
	msg = strings.ReplaceAll(msg, l.Path, "[go-build-cache]")
	return p.Diagnostic(msg)
}

// cacheInUse reports whether any claim of this runner could still be
// building against the managed cache, using exactly the sweep's facts: the
// startup grace bound, the spool lock, and the recorded session groups of a
// team that died without cleanup. Anything unreadable or unverifiable
// counts as in use — the trim only runs on proven-quiet runtimes.
func cacheInUse(c Config, now time.Time, note func(string)) bool {
	if c.Runtime == "" {
		return false // no runtime facts to consult
	}
	return cacheInUseWith(c, now, note, nil)
}

func cacheInUseWith(c Config, now time.Time, note func(string), start func(int) (string, error)) bool {
	entries, err := os.ReadDir(c.Runtime)
	if err != nil {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: runtime unreadable: %s", oneLineString(err.Error()))))
		return true
	}
	grace := sweepGrace(c)
	for _, e := range entries {
		if !e.IsDir() || !validClaimName(e.Name()) {
			continue
		}
		dir := filepath.Join(c.Runtime, e.Name())
		label := claimLabel(e.Name())
		info, err := e.Info()
		if err != nil {
			note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s stat failed: %s", label, oneLineString(err.Error()))))
			return true
		}
		if now.Sub(info.ModTime()) < grace {
			return true // a team may still be starting up
		}
		spool := filepath.Join(dir, "spool.lock")
		fi, err := os.Lstat(spool)
		if errors.Is(err, os.ErrNotExist) {
			if straySessionsLive(dir, label, note, start) {
				return true
			}
			continue
		}
		if err != nil {
			note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s spool lock unreadable: %s", label, oneLineString(err.Error()))))
			return true
		}
		if !fi.Mode().IsRegular() {
			note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s spool lock is not a regular file", label)))
			return true
		}
		lock, err := lockSweepSpool(spool)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true // a live team holds the lock
		}
		if err != nil {
			note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s spool lock: %s", label, oneLineString(err.Error()))))
			return true
		}
		lock.Close()
		if straySessionsLive(dir, label, note, start) {
			return true
		}
	}
	return false
}

// sessionRecordLimit bounds how much of a sessions file is ever read: a
// runaway or foreign file never turns a skip decision into an unbounded read.
const sessionRecordLimit = 1 << 20

// straySessionsLive reports whether a dead claim's recorded session groups
// still hold live processes — the sweep's session facts, reused so a stray
// builder outliving its team keeps the cache shielded. The file is Lstat'ed
// first: a symlink is never followed, a FIFO or any other special file is
// never opened, and only a plain, complete, well-formed record file counts
// as a fact. Anything else — unreadable, torn, missing its trailing newline,
// carrying bad lines or records without a start marker — counts as live: the
// trim never runs on unverifiable facts. Only ENOENT proves quiet.
func straySessionsLive(dir, label string, note func(string), start func(int) (string, error)) bool {
	path, fi, err := p.LstatSessionLog(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s session log unreadable", label)))
		return true
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s session log is a symlink", label)))
		return true
	}
	if !fi.Mode().IsRegular() {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s session log is not a regular file", label)))
		return true
	}
	// The open itself refuses links and never blocks: O_NOFOLLOW fails a
	// swapped-in link outright, O_NONBLOCK fails a FIFO instead of
	// hanging. The descriptor is then checked against the Lstat: only the
	// same plain file counts as a fact.
	f, err := openNoFollow(path)
	if err != nil {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s session log unreadable", label)))
		return true
	}
	defer f.Close()
	fi2, err := f.Stat()
	if err != nil {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s session log unreadable", label)))
		return true
	}
	if !fi2.Mode().IsRegular() || !os.SameFile(fi, fi2) {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s session log is a symlink", label)))
		return true
	}
	data, err := io.ReadAll(io.LimitReader(f, sessionRecordLimit))
	if err != nil {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s session log unreadable", label)))
		return true
	}
	recs := p.ParseSessionRecords(data)
	if !sessionDataTrusted(data, recs) {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s session log is corrupt or torn", label)))
		return true
	}
	for _, rec := range recs {
		got, alive, err := probeSession(rec.Pgid, start)
		if !alive {
			continue
		}
		if err != nil {
			note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s holds unverifiable session group %d: %s", label, rec.Pgid, p.Diagnostic(err.Error()))))
			return true
		}
		if got == rec.Started {
			note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s holds a live stray session group", label)))
			return true
		}
	}
	return false
}

// sessionDataTrusted reports whether the parsed records faithfully represent
// the whole file: it must end with a newline, fit the read bound, carry no
// line the parser skipped, and every record needs a real group and a start
// marker. Anything less is not a fact a trim may act on.
func sessionDataTrusted(data []byte, recs []p.SessionRecord) bool {
	if len(data) == 0 || len(data) >= sessionRecordLimit || data[len(data)-1] != '\n' {
		return false
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != len(recs) {
		return false // a malformed or empty line was skipped: torn data
	}
	for _, rec := range recs {
		if rec.Pgid <= 1 || rec.Started == "" {
			return false
		}
	}
	return true
}

func oneLineString(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", " ")
}
