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
	layout, err := gocache.Resolve(os.Getenv("GOCACHE"), c.GoBuildCache)
	if err != nil || !layout.Managed {
		note("go build cache trim skipped: the inherited GOCACHE keeps its cache out of cleanup")
		return
	}
	if _, err := os.Stat(layout.Path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			note(cacheNote(layout, "go build cache unreachable, not trimming this round: %s", err))
		}
		return
	}
	if cacheInUse(c, now, note) {
		note("go build cache trim skipped: a claim or stray session may still be using the cache")
		return
	}
	var o gocache.Options
	if c.GoCacheRetainDays > 0 {
		o.Retain = time.Duration(c.GoCacheRetainDays) * 24 * time.Hour
	}
	if c.GoCacheMaxMB > 0 {
		o.Capacity = int64(c.GoCacheMaxMB) << 20
	}
	gocache.Trim(layout, o, now, func(msg string) { note(cacheNote(layout, "%s", fmt.Errorf("%s", msg))) })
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
	return cacheInUseWith(c, now, note, p.ProcessStart)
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
		lock, err := Lock(spool)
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

// straySessionsLive reports whether a dead claim's recorded session groups
// still hold live processes — the sweep's session facts, reused so a stray
// builder outliving its team keeps the cache shielded. An unreadable or
// torn record counts as live: the trim never runs on unverifiable facts.
func straySessionsLive(dir, label string, note func(string), start func(int) (string, error)) bool {
	data, err := os.ReadFile(filepath.Join(dir, p.SessionsFile))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		note(p.Diagnostic(fmt.Sprintf("go build cache skip: %s session log unreadable: %s", label, oneLineString(err.Error()))))
		return true
	}
	for _, rec := range p.ParseSessionRecords(data) {
		if !groupAlive(rec.Pgid) {
			continue
		}
		got, err := start(rec.Pgid)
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

func oneLineString(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", " ")
}
