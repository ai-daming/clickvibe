package runner

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// piCooldownTTL bounds how long one confirmed rate limit cools a physical
// model for every opted-in Pi Worker of this daemon. Later new turns prefer
// the recovered primary once the expiry passes. Tests shorten it to exercise
// expiry; the same value is handed to the managed launcher so shim-side
// entries stay consistent with the daemon-owned file.
var piCooldownTTL = 10 * time.Minute

// piCooldownMaxEntries and piCooldownCeiling bound the persisted state so a
// damaged or hostile file can neither grow unbounded nor extend a cooldown
// beyond one day.
const (
	piCooldownMaxEntries = 32
	piCooldownCeiling    = 24 * time.Hour
	piCooldownCauseLimit = 200
)

// piCooldownEntry records one rate-limit evidence: until when the physical
// model stays cooled and a bounded, redacted single-line cause.
type piCooldownEntry struct {
	Until int64  `json:"until"` // unix milliseconds
	Cause string `json:"cause,omitempty"`
}

// PiCooldown is daemon-owned runtime state shared by all opted-in Pi Worker
// sessions of one daemon across tasks, keyed by provider-qualified physical
// model. Detached Pi processes observe the same expiries through the
// persisted file; each daemon keeps its own file under its state directory,
// so independent daemon instances never share cooldowns.
type PiCooldown struct {
	mu      sync.Mutex
	entries map[string]piCooldownEntry
	file    string
}

func newPiCooldown(path string) *PiCooldown {
	// The daemon owns the location: detached Pi children run with their
	// Worker worktree as the current directory, so a relative state path
	// would make the launcher read and write a different file than the
	// daemon. Resolve once, relative to the daemon's own directory, and
	// share the single absolute location between the daemon-side reader
	// and every shim-side writer. Empty stays memory-only and already
	// absolute paths are kept as they are.
	if path != "" && !filepath.IsAbs(path) {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
	}
	c := &PiCooldown{entries: map[string]piCooldownEntry{}, file: path}
	c.load()
	return c
}

// path reports the persistence location, empty when memory-only.
func (c *PiCooldown) path() string {
	return c.file
}

// cool records rate-limit evidence until the requested expiry. A live entry
// is never shortened: only a strictly later expiry replaces one, so
// concurrent reports cannot race a cooldown down. It reports whether the
// model is cooled at least until the requested expiry afterwards, so stale
// replayed evidence that has no effect stays silent.
func (c *PiCooldown) cool(model string, until time.Time, cause string) bool {
	provider, id, qualified := strings.Cut(model, "/")
	if !qualified || strings.TrimSpace(provider) == "" || strings.TrimSpace(id) == "" || strings.ContainsFunc(model, unicode.IsControl) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !until.After(now) {
		return false
	}
	if existing, ok := c.entries[model]; ok && time.UnixMilli(existing.Until).After(until) && time.UnixMilli(existing.Until).After(now) {
		return true // fresher evidence already covers this request
	}
	c.entries[model] = piCooldownEntry{Until: until.UnixMilli(), Cause: piCooldownCause(cause)}
	c.prune(now)
	c.persist()
	return true
}

// prune drops expired entries and bounds storage to the latest-expiring
// evidence. Kept entries are never shortened; only whole expired or
// soonest-expiring entries are removed.
func (c *PiCooldown) prune(now time.Time) {
	for model, entry := range c.entries {
		if !time.UnixMilli(entry.Until).After(now) {
			delete(c.entries, model)
		}
	}
	if len(c.entries) <= piCooldownMaxEntries {
		return
	}
	models := make([]string, 0, len(c.entries))
	for model := range c.entries {
		models = append(models, model)
	}
	slices.SortFunc(models, func(i, j string) int {
		return cmp.Compare(c.entries[i].Until, c.entries[j].Until)
	})
	for _, model := range models[:len(models)-piCooldownMaxEntries] {
		delete(c.entries, model)
	}
}

// cooled reports the live cooldown for a model, if any. Expired entries are
// ignored, so new turns prefer the recovered primary immediately.
func (c *PiCooldown) cooled(model string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[model]
	if !ok || !time.UnixMilli(entry.Until).After(time.Now()) {
		return time.Time{}, false
	}
	return time.UnixMilli(entry.Until), true
}

// persist atomically rewrites the daemon-owned file. Best-effort: the
// in-memory map stays authoritative for this daemon's sessions.
func (c *PiCooldown) persist() {
	if c.file == "" {
		return
	}
	// Persisted files carry live entries only; expiry is filtered before the
	// bounded reader on the Pi side consumes them.
	now := time.Now()
	live := make(map[string]piCooldownEntry, len(c.entries))
	for model, entry := range c.entries {
		if time.UnixMilli(entry.Until).After(now) {
			live[model] = entry
		}
	}
	data, err := json.Marshal(map[string]map[string]piCooldownEntry{"entries": live})
	if err != nil {
		return
	}
	tmp := c.file + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return
	}
	_ = os.Rename(tmp, c.file)
}

// load adopts previously persisted evidence, dropping expired entries and
// anything malformed, oversized or beyond the expiry ceiling.
func (c *PiCooldown) load() {
	if c.file == "" {
		return
	}
	data, err := os.ReadFile(c.file)
	if err != nil {
		return
	}
	var doc struct {
		Entries map[string]piCooldownEntry `json:"entries"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.Entries == nil {
		return
	}
	now := time.Now()
	for model, entry := range doc.Entries {
		if len(c.entries) >= piCooldownMaxEntries {
			return
		}
		if entry.Until <= 0 || strings.ContainsFunc(model, unicode.IsControl) {
			continue
		}
		until := time.UnixMilli(entry.Until)
		if until.After(now.Add(piCooldownCeiling)) || !until.After(now) {
			continue
		}
		c.entries[model] = piCooldownEntry{Until: entry.Until, Cause: piCooldownCause(entry.Cause)}
	}
}

// piCooldownCause bounds a cause to one secret-redacted single line.
func piCooldownCause(cause string) string {
	cause = failureSummary(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, cause))
	if len([]rune(cause)) > piCooldownCauseLimit {
		cause = string([]rune(cause)[:piCooldownCauseLimit])
	}
	return cause
}

// piCooldownPath places the shared file inside the daemon state directory;
// an empty state directory keeps the cooldown memory-only.
func piCooldownPath(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, "pi-cooldown.json")
}
