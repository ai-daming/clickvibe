package team

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	defaultModelCooldown = 10 * time.Minute
	maxCooldownWindow    = 6 * time.Hour
	cooldownBuffer       = 15 * time.Second
)

// modelKey returns a stable, secret-safe key identifying a model command argv.
func modelKey(argv []string) string {
	sum := sha256.Sum256([]byte(strings.Join(argv, "\x00")))
	return hex.EncodeToString(sum[:])
}

// modelLabel returns a concise, secret-safe label for logs and diagnostics.
func modelLabel(argv []string) string {
	if len(argv) == 0 {
		return "unknown"
	}
	provider, model := modelPartsOf(argv)
	switch {
	case provider != "" && model != "":
		return provider + "/" + model
	case model != "":
		return model
	case provider != "":
		return provider
	default:
		return filepath.Base(argv[0])
	}
}

// isOptionToken reports whether a token is an option or a separator (for
// example "-", "--", or "-x") rather than a value, so short flags like
// "-m" never consume input or delimiters as their argument.
func isOptionToken(arg string) bool {
	return strings.HasPrefix(arg, "-")
}

// modelPartsOf extracts the secret-safe provider and model labels of a
// model command argv — the same fields modelLabel composes and the same
// fields a fallback switch record cites.
func modelPartsOf(argv []string) (provider, model string) {
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == "--provider" && i+1 < len(argv):
			provider = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--provider="):
			provider = strings.TrimPrefix(arg, "--provider=")
		case arg == "--model" && i+1 < len(argv):
			model = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--model="):
			model = strings.TrimPrefix(arg, "--model=")
		case arg == "-m" && i+1 < len(argv) && !isOptionToken(argv[i+1]):
			model = argv[i+1]
			i++
		}
	}
	return redactSecrets(strings.TrimSpace(provider)), redactSecrets(strings.TrimSpace(model))
}

// launchSwitch records that this launch is a fallback attempt: which
// provider and model ran immediately before it, and the bounded redacted
// cause of that candidate's failure. The zero value means the launch is
// the round's first candidate, not a fallback — nothing is invented.
type launchSwitch struct {
	PreviousProvider string
	PreviousModel    string
	SwitchReason     string
}

type cooldownEntry struct {
	Until    time.Time `json:"until"`
	Reason   string    `json:"reason,omitempty"`
	Waitable bool      `json:"waitable,omitempty"`
}

// modelCooldownStore persists active model cooldowns across concurrent and
// sequential team runs sharing the same Runner runtime directory. If file I/O
// fails (for example in a unit test with an unwritable parent directory), it
// gracefully falls back to an in-memory map without failing the run.
type modelCooldownStore struct {
	path     string
	lockPath string
	mu       sync.Mutex
	mem      map[string]cooldownEntry
}

func newModelCooldownStore(runtimeDir string) *modelCooldownStore {
	s := &modelCooldownStore{
		mem: map[string]cooldownEntry{},
	}
	if runtimeDir != "" {
		s.path = filepath.Join(runtimeDir, "model-cooldown.json")
		s.lockPath = filepath.Join(runtimeDir, "model-cooldown.lock")
	}
	return s
}

func (s *modelCooldownStore) get(argv []string, now time.Time) (cooldownEntry, bool) {
	if s == nil {
		return cooldownEntry{}, false
	}
	key := modelKey(argv)
	s.mu.Lock()
	defer s.mu.Unlock()

	if entries, ok := s.loadLocked(); ok {
		if e, exists := entries[key]; exists && now.Before(e.Until) {
			return e, true
		}
	}
	if e, exists := s.mem[key]; exists && now.Before(e.Until) {
		return e, true
	}
	return cooldownEntry{}, false
}

func (s *modelCooldownStore) mark(argv []string, until time.Time, reason string, waitable bool, now time.Time) {
	if s == nil || !now.Before(until) {
		return
	}
	key := modelKey(argv)
	reason = protocol.DiagnosticTail(reason)

	s.mu.Lock()
	defer s.mu.Unlock()

	// Always update the in-memory view, extending only.
	if prev, exists := s.mem[key]; !exists || until.After(prev.Until) {
		s.mem[key] = cooldownEntry{Until: until, Reason: reason, Waitable: waitable}
	} else {
		s.mem[key] = cooldownEntry{Until: prev.Until, Reason: prev.Reason, Waitable: prev.Waitable || waitable}
	}
	for k, e := range s.mem {
		if !now.Before(e.Until) {
			delete(s.mem, k)
		}
	}

	if s.path == "" || s.lockPath == "" {
		return
	}
	_ = s.withFileLock(func() error {
		entries := map[string]cooldownEntry{}
		if data, err := os.ReadFile(s.path); err == nil && len(data) > 0 {
			_ = json.Unmarshal(data, &entries)
		}
		for k, e := range entries {
			if !now.Before(e.Until) {
				delete(entries, k)
			}
		}
		if prev, exists := entries[key]; !exists || until.After(prev.Until) {
			entries[key] = cooldownEntry{Until: until, Reason: reason, Waitable: waitable}
		} else {
			entries[key] = cooldownEntry{Until: prev.Until, Reason: prev.Reason, Waitable: prev.Waitable || waitable}
		}
		raw, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		tmp, err := os.CreateTemp(filepath.Dir(s.path), ".model-cooldown-*.tmp")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(raw); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if err := os.Rename(tmpName, s.path); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		return nil
	})
}

func (s *modelCooldownStore) loadLocked() (map[string]cooldownEntry, bool) {
	if s.path == "" {
		return nil, false
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, false
	}
	entries := map[string]cooldownEntry{}
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, false
	}
	return entries, true
}

func (s *modelCooldownStore) withFileLock(fn func() error) error {
	f, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := lockStateFile(f); err != nil {
		return err
	}
	defer func() { _ = unlockStateFile(f) }()
	return fn()
}

func cooldownUntil(mf protocol.ModelFailure, now time.Time) time.Time {
	if !mf.RetryAt.IsZero() && mf.RetryAt.After(now) && mf.RetryAt.Sub(now) <= maxCooldownWindow {
		return mf.RetryAt.Add(cooldownBuffer)
	}
	return now.Add(defaultModelCooldown)
}

func (t *team) modelCandidates(m *member) [][]string {
	return OrderedModelCandidates(t.models, m.role, m.argv)
}

// OrderedModelCandidates returns the ordered launch candidates for one
// member: its primary command first, then the role's configured fallbacks,
// in configured order — the exact sequence a launch tries, one entry at a
// time. A command already seen collapses to its first slot and an empty
// command is skipped, so no candidate ever repeats. The read-only
// credential reporting (#1193) reuses this function so it reports the
// same candidate sequence the actual execution runs.
func OrderedModelCandidates(models protocol.Models, role string, primary []string) [][]string {
	seen := map[string]bool{}
	var out [][]string
	add := func(argv []string) {
		if len(argv) == 0 {
			return
		}
		k := modelKey(argv)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, argv)
	}
	add(primary)
	for _, fb := range models.Fallbacks(role) {
		add(fb)
	}
	return out
}
