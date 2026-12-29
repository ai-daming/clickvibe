package node

import (
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// fixtureHostFacts builds proved host facts for both families without
// touching the host PATH: the version probe entry is only ever read from
// these facts, never executed.
func fixtureHostFacts() []execprep.HostFact {
	return []execprep.HostFact{
		{Tool: toolenv.Go, Found: true, Version: "1.27.4", Siblings: []string{"gofmt"}},
		{Tool: toolenv.Node, Found: true, Version: "26.13.0", Siblings: []string{"npm", "npx"}},
	}
}

// TestDeriveEnvObservationCacheTokens pins the cache-token semantics of
// the claim-poll observation. The positive unconfigured proof does not
// travel here at all: it rides only EnvMissing.CacheUnconfigured on the
// proved queue result, from the real typed cache-unconfigured failure. A
// blank GoBuildCache config is a managed default, which production passes
// to team — it is configured, never unconfigured, and no flag may ever be
// inferred from an omitted config.
func TestDeriveEnvObservationCacheTokens(t *testing.T) {
	host := fixtureHostFacts()

	// Configured config with an absent cache root: the unreadable root
	// stays an unproved token (unknown), nothing else.
	cfg := filepath.Join(t.TempDir(), "go-build")
	obs := deriveEnvObservationFacts(cfg, host)
	if len(obs.Tools) != 2 {
		t.Fatalf("observation lost families: %+v", obs.Tools)
	}
	for _, f := range obs.Tools {
		if f.Cache != "" {
			t.Fatalf("%s: absent cache root reported token %q", f.Tool, f.Cache)
		}
	}

	// A failed resolution (non-absolute configured path) leaves the cache
	// state unknown on every family: no token is reported at all.
	obs = deriveEnvObservationFacts("relative/not-absolute", host)
	for _, f := range obs.Tools {
		if f.Cache != "" {
			t.Fatalf("%s: unknown cache resolution reported token %q", f.Tool, f.Cache)
		}
	}

	// Same-version sibling repair stays visible on the host facts even
	// when the cache state is unknown: the sibling token changes with no
	// version change.
	before := deriveEnvObservationFacts("relative/not-absolute", host).Tools[1].Sibling
	host[1].Siblings = []string{"npm", "npx", "corepack"}
	after := deriveEnvObservationFacts("relative/not-absolute", host).Tools[1].Sibling
	if before == "" || after == "" || before == after {
		t.Fatalf("sibling repair not visible without a version change: %q vs %q", before, after)
	}
}

func TestDeriveEnvObservationConfiguredEmptyCacheDistinct(t *testing.T) {
	// A configured and proved-empty cache reports the empty-list digest:
	// a token distinct from unknown (no token), and never conflated with
	// any unconfigured state.
	cfg := filepath.Join(t.TempDir(), "go-build")
	toolsRoot := filepath.Join(filepath.Dir(cfg), "tools")
	writeFixtureReleases(t, toolsRoot, "go")
	writeFixtureReleases(t, toolsRoot, "node")
	obs := deriveEnvObservationFacts(cfg, fixtureHostFacts())
	for _, f := range obs.Tools {
		if f.Cache == "" {
			t.Fatalf("%s: configured empty cache reported no token", f.Tool)
		}
	}
	if !obs.Valid() {
		t.Fatalf("configured-empty observation rejected: %+v", obs)
	}
}

func TestDeriveEnvObservationBlankConfigStaysValidObservation(t *testing.T) {
	// Omitted config but active default cache: the derivation must keep a
	// fully valid observation. Whatever the host's real default resolves
	// to (a token when the managed default root is readable, none when
	// not), the observation never invents an unconfigured fact — the
	// field does not even exist on EnvToolFact.
	obs := deriveEnvObservationFacts("", fixtureHostFacts())
	if !obs.Valid() {
		t.Fatalf("blank-config observation rejected: %+v", obs)
	}
	if len(obs.Tools) != 2 {
		t.Fatalf("observation lost families: %+v", obs.Tools)
	}
}
