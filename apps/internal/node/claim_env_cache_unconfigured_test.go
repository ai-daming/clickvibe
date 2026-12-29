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

func TestDeriveEnvObservationCacheUnconfigured(t *testing.T) {
	host := fixtureHostFacts()

	// Unconfigured config: the authoritative gocache resolution proves the
	// configuration absent, so every fact carries the flag — with or
	// without a cache token.
	obs := deriveEnvObservationFacts("", host)
	if len(obs.Tools) != 2 {
		t.Fatalf("observation lost families: %+v", obs.Tools)
	}
	for _, f := range obs.Tools {
		if !f.CacheUnconfigured {
			t.Fatalf("%s: unconfigured config did not prove CacheUnconfigured", f.Tool)
		}
	}

	// Configured config with an absent cache root: never unconfigured, and
	// the unreadable root stays an unproved token (unknown), distinct from
	// the unconfigured state above.
	cfg := filepath.Join(t.TempDir(), "go-build")
	obs = deriveEnvObservationFacts(cfg, host)
	for _, f := range obs.Tools {
		if f.CacheUnconfigured {
			t.Fatalf("%s: configured path carried the unconfigured flag", f.Tool)
		}
		if f.Cache != "" {
			t.Fatalf("%s: absent cache root reported token %q", f.Tool, f.Cache)
		}
	}

	// A failed resolution (non-absolute configured path) leaves the cache
	// configuration unknown on every family: absence alone never means
	// unconfigured.
	obs = deriveEnvObservationFacts("relative/not-absolute", host)
	for _, f := range obs.Tools {
		if f.CacheUnconfigured || f.Cache != "" {
			t.Fatalf("%s: unknown cache resolution reported flag=%v token=%q", f.Tool, f.CacheUnconfigured, f.Cache)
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
	// a token, with no unconfigured flag — distinct from unknown (no
	// token) and from unconfigured (flag).
	cfg := filepath.Join(t.TempDir(), "go-build")
	toolsRoot := filepath.Join(filepath.Dir(cfg), "tools")
	writeFixtureReleases(t, toolsRoot, "go")
	writeFixtureReleases(t, toolsRoot, "node")
	obs := deriveEnvObservationFacts(cfg, fixtureHostFacts())
	for _, f := range obs.Tools {
		if f.CacheUnconfigured {
			t.Fatalf("%s: configured cache carried the unconfigured flag", f.Tool)
		}
		if f.Cache == "" {
			t.Fatalf("%s: configured empty cache reported no token", f.Tool)
		}
	}
}
