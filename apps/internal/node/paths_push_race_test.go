package node

import (
	"io"
	"log/slog"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func newPathsTestClient(t *testing.T) *Client {
	t.Helper()
	return &Client{dir: t.TempDir(), beatNow: make(chan struct{}, 1), bgLog: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// TestPathsProbeLatePublicationNeverOverwrites: a probe pass paused after
// its revision's liveness comparison must never resume and overwrite a
// newer pass's result with a stale one — the stale revision would shadow
// the current one (currentPathsProbe returns nil on the revision mismatch)
// and the current revision would then never be re-probed. The install
// (applyExpectedConfig) and the publish (publishPathsProbe) share one
// mutex, so check and store are one step against each other.
func TestPathsProbeLatePublicationNeverOverwrites(t *testing.T) {
	c := newPathsTestClient(t)
	c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: 1, Paths: []p.ExpectedPath{
		{Kind: p.PathKindToolchain, Index: 0, Path: "/no/such/dir"},
	}})
	if !c.publishPathsProbe(mustCfg(t, 1), pathsProbeResult{results: []p.PathObservation{{Kind: p.PathKindToolchain, Index: 0}}}) {
		t.Fatal("rev1 publish under its own revision must succeed")
	}
	// A newer revision installs; its own pass publishes over the stale one.
	c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: 2, Paths: []p.ExpectedPath{}})
	if !c.publishPathsProbe(mustCfg(t, 2), pathsProbeResult{}) {
		t.Fatal("rev2 publish under its own revision must succeed")
	}
	// The paused rev1 pass resumes after rev2's result landed: discarded.
	if c.publishPathsProbe(mustCfg(t, 1), pathsProbeResult{results: []p.PathObservation{{Kind: p.PathKindToolchain, Index: 0}}}) {
		t.Fatal("stale rev1 publish must be discarded")
	}
	if res := c.pathsProbe.Load(); res == nil || res.revision != 2 {
		t.Fatalf("rev2 result must survive the late rev1 pass: %+v", res)
	}
	if cur := c.currentPathsProbe(); cur == nil || cur.revision != 2 {
		t.Fatalf("current revision must stay probeable: %+v", cur)
	}
}

// TestPathsProbeInstallPublishRace hammers the install/publish interleaving
// under the race detector: concurrent configuration installs and probe
// publishes must always leave the published result bound to the installed
// revision.
func TestPathsProbeInstallPublishRace(t *testing.T) {
	c := newPathsTestClient(t)
	var wg sync.WaitGroup
	for rev := int64(1); rev <= 50; rev++ {
		wg.Add(2)
		cfg := &p.ExpectedPathConfig{Revision: rev, Paths: []p.ExpectedPath{}}
		go func() { defer wg.Done(); c.applyExpectedConfig(cfg) }()
		go func() {
			defer wg.Done()
			if c.publishPathsProbe(cfg, pathsProbeResult{}) {
				if cur := c.pathsCfg.Load(); cur == nil || cur.Revision < rev {
					t.Errorf("published revision %d over a newer install %v", rev, cur)
				}
			}
		}()
	}
	wg.Wait()
	// At least the current revision's own publish must succeed and stay
	// bound to it, whatever interleavings the hammered ones took.
	latest := c.pathsCfg.Load()
	if !c.publishPathsProbe(latest, pathsProbeResult{}) {
		t.Fatal("publish under the installed revision must succeed")
	}
	if res := c.pathsProbe.Load(); res == nil || res.revision != latest.Revision {
		t.Fatalf("published result must stay bound to its revision: %+v", res)
	}
}

func mustCfg(t *testing.T, rev int64) *p.ExpectedPathConfig {
	t.Helper()
	return &p.ExpectedPathConfig{Revision: rev, Paths: []p.ExpectedPath{}}
}
