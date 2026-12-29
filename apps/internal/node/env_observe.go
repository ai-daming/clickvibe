package node

// Issue #1025 wave 2: the Runner's claim-poll environment observation.
// Every claim poll optionally carries protocol.ClaimPoll with one
// bounded, read-only EnvObservation: the Runner process's actual runtime
// platform plus, per managed family (go, node), the probed host version,
// a digest token of the supported sibling entry executables beside the
// probed host binary, and a digest token of the family's managed
// toolchain releases in this installation's managed tool cache for this
// platform (each release's supported entry executables included).
//
// The tokens change when the observed material changes, so the Server can
// see the same machine's environment recover instead of being blocked
// forever by an observation that never moves:
//
//   - a sibling repaired in place (gofmt beside an unchanged go, npm
//     beside an unchanged node) changes the sibling token with no
//     version change;
//   - a same-version release provisioned, refilled or reclaimed changes
//     the cache token; so does repairing a missing entry executable
//     inside an existing version's release directory;
//   - a configured but empty cache carries the empty-list digest, which
//     is distinct from absence; when the configuration itself is absent
//     the fact carries CacheUnconfigured, so the Server's positive proof
//     can separate "cache configured and empty" from "cache not
//     configured" and from "cache state unknown" (an unreadable or
//     overflowed listing reports no token and never claims unconfigured).
//
// The cache token digests the sorted release directory names under
// <tools>/toolchain/<tool>/<goos>-<goarch> in one bounded top-level
// listing (never a recursive walk, never a content hash). The listing is
// bounded at the source and fails open: an unreadable directory or one
// holding more releases than the bound reports nothing at all — the
// cache state was not proved, so the observation claims neither presence
// nor absence, and an unchanged environment can never be claimed falsely
// from an unproved read.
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
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// envObservationTTL bounds how long one observation is reused across
// claim polls. It is long enough that consecutive polls of one claim
// wait share a probe result and short enough that an environment change
// is advertised promptly.
const envObservationTTL = 60 * time.Second

// envObservationMaxReleases bounds the cache listing: a platform
// directory holding more published releases than this fails the
// observation open for that family (no cache token at all) instead of
// digesting an unbounded or ambiguous prefix, so a hostile or bloated
// cache can never make the probe unbounded or falsely stable.
const envObservationMaxReleases = 128

// envObservationReadBatch bounds one Readdirnames batch of the bounded
// listing; the loop never accumulates more than envObservationMaxReleases
// names before failing open.
const envObservationReadBatch = 32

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
// lookup, one bounded version command and bounded same-dir sibling
// lookups per family, and one bounded top-level listing per family's
// release dir.
func deriveEnvObservation(goBuildCache string) p.EnvObservation {
	return deriveEnvObservationFacts(goBuildCache, execprep.ObserveHost(context.Background(), "", nil))
}

// deriveEnvObservationFacts combines proved host facts with the managed
// tool cache state for the same installation, so each wire fact pairs the
// optional cache digest with the proved configuration fact: unconfigured
// only when the config itself is absent (the authoritative gocache
// resolution fell back to the install default) and the resolution itself
// proved. A failed resolution leaves the cache configuration unknown —
// absence alone never means unconfigured.
func deriveEnvObservationFacts(goBuildCache string, host []execprep.HostFact) p.EnvObservation {
	obs := p.EnvObservation{
		Platform: p.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH},
	}
	root := ""
	if layout, err := gocache.ResolveTools(goBuildCache); err == nil {
		root = layout.Path
	}
	for _, f := range host {
		if !f.Tool.Valid() {
			continue
		}
		fact := p.EnvToolFact{Tool: string(f.Tool), Version: f.Version}
		if f.Found {
			fact.Sibling = siblingToken(f.Tool, f.Siblings)
		}
		if root != "" {
			fact.Cache = toolchainCacheToken(root, f.Tool)
			// Exact authoritative config fact: the token proves nothing
			// about the configuration, so unconfigured is carried only
			// when the config itself is absent (ResolveTools fell back to
			// the install default) and the resolution itself proved. When
			// ResolveTools failed, the config state is unknown and stays
			// false — absence alone never means unconfigured.
			fact.CacheUnconfigured = goBuildCache == ""
		}
		obs.Tools = append(obs.Tools, fact)
	}
	return obs
}

// siblingToken digests the fixed supported sibling vocabulary of one
// family against the observed present set, so a sibling repaired in
// place beside an unchanged host binary changes the token. It is defined
// here so raw sibling names never travel the wire.
func siblingToken(tool toolenv.Tool, present []string) string {
	set := map[string]bool{}
	for _, s := range present {
		set[s] = true
	}
	h := sha256.New()
	for _, s := range execprep.FamilySiblings(tool) {
		h.Write([]byte(s))
		h.Write([]byte{0})
		if set[s] {
			h.Write([]byte{'1'})
		} else {
			h.Write([]byte{'0'})
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// toolchainCacheToken digests the platform's published release names and
// their supported entry executables for one family under the managed
// tool cache root. The listing is bounded at the source and fails open:
//
//   - a platform directory that cannot be opened (an unconfigured cache
//     root, a symlink or other unreadable shape) reports "" — nothing
//     was proved;
//   - a configured but empty cache reports the empty-list digest, which
//     is a proved fact and distinct from absence;
//   - a listing overflow or a read error reports "" — an unproved read
//     must never claim that an unchanged environment stayed unchanged.
func toolchainCacheToken(root string, tool toolenv.Tool) string {
	dir := filepath.Join(root, gocache.ToolchainTopDir, string(tool), runtime.GOOS+"-"+runtime.GOARCH)
	f, err := os.Open(dir)
	if err != nil {
		return ""
	}
	defer f.Close()
	var names []string
	for {
		batch, err := f.Readdirnames(envObservationReadBatch)
		names = append(names, batch...)
		if len(names) > envObservationMaxReleases {
			return ""
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return ""
		}
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		h.Write([]byte(n))
		h.Write([]byte{0})
		for _, sib := range execprep.FamilySiblings(tool) {
			if _, err := procenv.ExecutableLookup(sib, []string{filepath.Join(dir, n, "bin")}); err == nil {
				h.Write([]byte(sib))
				h.Write([]byte{0})
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
