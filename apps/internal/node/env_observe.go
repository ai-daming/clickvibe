package node

// Issue #1025 wave 2: the Runner's claim-poll environment observation.
// Every claim poll optionally carries protocol.ClaimPoll with one
// bounded, read-only EnvObservation: the Runner process's actual runtime
// platform plus, per managed family (go, node), the probed host version
// and an opaque digest token of the family's published toolchain
// releases in this installation's managed tool cache for this platform.
//
// The cache token digests the sorted release directory names under
// <tools>/toolchain/<tool>/<goos>-<goarch> (a single bounded top-level
// listing, never a recursive walk, never a content hash): it changes
// when a release is provisioned into the cache or reclaimed from it, so
// the Server can see a same machine's environment recover — a missing
// same-version tool installed, or a repaired cache refilled — instead of
// merely knowing the cache root's path. An unconfigured, unreadable or
// empty cache carries no token: absence is the observable fact, never an
// invented one.
//
// Probes are memoized for a short TTL so the claim-poll cadence never
// re-executes the bounded version probes per poll, while a recovery that
// lands between polls is still advertised within one TTL window. A poll
// that returns unknown/wait therefore causes no re-provisioning on the
// Runner side: observation is read-only and cached. Older Servers ignore
// the unknown JSON body; nothing else about poll semantics changes.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// envObservationTTL bounds how long one observation is reused across
// claim polls. It is long enough that consecutive polls of one claim
// wait share a probe result and short enough that an environment change
// is advertised promptly.
const envObservationTTL = 60 * time.Second

// envObservationMaxReleases bounds the digest input: a directory holding
// more published releases than this stops being individually enumerated
// and contributes a stable overflow marker instead, so a hostile or
// bloated cache can never make the probe unbounded.
const envObservationMaxReleases = 128

// claimPollBody returns the optional claim poll payload: a ClaimPoll
// when the current observation is fully valid, nil otherwise so the wire
// body stays exactly an older Runner's ("null").
func (c *Client) claimPollBody() any {
	obs := c.envObservation()
	if !obs.Valid() {
		return nil
	}
	return p.ClaimPoll{EnvObservation: &obs}
}

// envObservation returns the memoized observation, refreshing it after
// its TTL expires. The test hook observeOverride replaces the whole
// derivation; it is nil in production.
func (c *Client) envObservation() p.EnvObservation {
	c.envObsMu.Lock()
	defer c.envObsMu.Unlock()
	compute := func() p.EnvObservation { return deriveEnvObservation(c.goBuildCache) }
	if c.observeOverride != nil {
		compute = c.observeOverride
	} else {
		compute = func() p.EnvObservation { return deriveEnvObservation(c.goBuildCache) }
	}
	if !c.envObsAt.IsZero() && time.Since(c.envObsAt) < envObservationTTL {
		return c.envObs
	}
	c.envObs = compute()
	c.envObsAt = time.Now()
	return c.envObs
}

// deriveEnvObservation probes the host families and this installation's
// managed tool cache. It never writes, downloads or walks: one PATH
// lookup plus one bounded version command per family, and one top-level
// directory listing per family's release dir.
func deriveEnvObservation(goBuildCache string) p.EnvObservation {
	obs := p.EnvObservation{
		Platform: p.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH},
	}
	root := ""
	if layout, err := gocache.ResolveTools(goBuildCache); err == nil {
		root = layout.Path
	}
	for _, f := range execprep.ObserveHost(context.Background(), "", nil) {
		if !f.Tool.Valid() {
			continue
		}
		fact := p.EnvToolFact{Tool: string(f.Tool), Version: f.Version}
		if root != "" {
			fact.Cache = toolchainCacheToken(root, string(f.Tool))
		}
		obs.Tools = append(obs.Tools, fact)
	}
	return obs
}

// toolchainCacheToken digests the platform's published release names for
// one family under the managed tool cache root. An absent, unreadable or
// empty release directory yields "" — the cache state was not proved, so
// nothing is claimed.
func toolchainCacheToken(root, tool string) string {
	dir := filepath.Join(root, gocache.ToolchainTopDir, tool, runtime.GOOS+"-"+runtime.GOARCH)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return ""
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	h := sha256.New()
	for i, n := range names {
		if i == envObservationMaxReleases {
			h.Write([]byte("#overflow"))
			break
		}
		h.Write([]byte(n))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
