package server

// Bounded, hardened fact-file reads for the storage view (#597): the
// #598 single deploy fact and the per-project git map, each read only
// through plain directories with O_NOFOLLOW|O_NONBLOCK and a size
// bound, and mapped onto the fixed cause enum before display.

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/fileopen"
)

// readFactFile reads one bounded fact file only if every parent
// component is a real directory (never a symlink) and the file itself is
// a plain regular file opened without following a final link. A planted
// FIFO, directory or symlink — anywhere on the path — can neither block
// the read nor redirect it, and the read stops at the size bound.
func readFactFile(path string) ([]byte, bool) {
	if !plainDirChain(filepath.Dir(path)) {
		return nil, false
	}
	f, err := fileopen.ReadNoFollow(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > storageMaxFactBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, storageMaxFactBytes+1))
	if err != nil || len(data) > storageMaxFactBytes {
		return nil, false
	}
	return data, true
}

// plainDirChain walks the directory chain up to the filesystem root,
// refusing any component that is not a real directory — Lstat, so a
// symlinked parent is never followed. The standard macOS host aliases
// /tmp→/private/tmp and /var→/private/var are resolved first (as in the
// managed-cache rules): a native host's own root symlink is legitimate,
// any other symlink stays refused.
func plainDirChain(dir string) bool {
	dir = resolveHostAlias(filepath.Clean(dir))
	for {
		fi, err := os.Lstat(dir)
		if err != nil || !fi.IsDir() {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return true
		}
		dir = parent
	}
}

// plainDirChainMissing is plainDirChain's absence-distinguishing variant:
// it walks the directory chain up to the filesystem root and reports
// (missing, nil) when a component does not exist — everything below it
// cannot exist either, so the leaf is genuinely absent — (false, nil)
// when every component is a real directory, and (false, err) when a
// component exists but is not a real directory (a symlink or special
// file — the same refusal plainDirChain applies) or cannot be stat-ed.
func plainDirChainMissing(dir string) (bool, error) {
	dir = resolveHostAlias(filepath.Clean(dir))
	for {
		fi, err := os.Lstat(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return true, nil
			}
			return false, err
		}
		if !fi.IsDir() {
			return false, errors.New("state path is not a real directory")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, nil
		}
		dir = parent
	}
}

// resolveHostAlias rewrites a path that goes through the standard system
// roots /tmp or /var onto their real host locations (/private/tmp,
// /private/var on macOS) when those roots really are symlinks. On a
// Linux host the roots are real directories and the path passes through
// unchanged; any other symlink is not resolved here.
func resolveHostAlias(dir string) string {
	for _, root := range []string{"/tmp", "/var"} {
		if dir != root && !strings.HasPrefix(dir, root+string(filepath.Separator)) {
			continue
		}
		real, err := filepath.EvalSymlinks(root)
		if err != nil || real == root {
			return dir
		}
		return filepath.Clean(real) + dir[len(root):]
	}
	return dir
}

// parseReclaimFact turns one raw fact value into a usable fact. Anything
// shape-broken, negative, zero-dated or future-dated is unusable: the
// caller shows absence instead of fake zeros.
func parseReclaimFact(data []byte, now time.Time) (reclaimFact, bool) {
	var f reclaimFact
	if err := json.Unmarshal(data, &f); err != nil {
		return reclaimFact{}, false
	}
	if f.At.IsZero() || f.At.After(now.Add(storageClockSkew)) {
		return reclaimFact{}, false
	}
	if f.ConsecutiveFailures < 0 {
		return reclaimFact{}, false
	}
	if (f.FreedBytes != nil && *f.FreedBytes < 0) || (f.ReclaimableBytes != nil && *f.ReclaimableBytes < 0) {
		return reclaimFact{}, false
	}
	if f.Reason != "" {
		// The git/deploy reason is classified onto the fixed safe
		// categories — never the raw text, never arbitrary external
		// content riding into the view.
		f.Reason = storageFactCause(f.Reason)
	}
	f.Stale = now.Sub(f.At) > reclaimStaleAfter
	f.At = f.At.UTC()
	return f, true
}

// readDeployFact reads the #598 single top-level deployment fact.
func (s *Server) readDeployFact(now time.Time) *reclaimFact {
	data, ok := readFactFile(filepath.Join(s.root, "storage", "deploy.json"))
	if !ok {
		return nil
	}
	f, ok := parseReclaimFact(data, now)
	if !ok {
		return nil
	}
	return &f
}

// readGitFacts reads the per-project git maintenance facts and keeps only
// the still-managed projects. Every value is re-checked: a torn file or
// a foreign key never reaches the wire.
func (s *Server) readGitFacts(now time.Time) map[string]reclaimFact {
	out := map[string]reclaimFact{}
	data, ok := readFactFile(filepath.Join(s.root, "storage", "git.json"))
	if !ok {
		return out
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return out
	}
	for project, v := range raw {
		if _, managed := s.projects[project]; !managed {
			continue
		}
		if f, ok := parseReclaimFact(v, now); ok {
			out[project] = f
		}
	}
	return out
}
