package server

// Issue #1197 follow-up: the route regression pinning the source dates of
// GET /api/usage/runtime to their own proven observations. The response
// time (`generated`) is never reassigned onto a source: a source dates
// only from its own evidence — the latest runner heartbeat, the latest
// accepted defaults report, the latest dated archived execution — and a
// failed or absent source states no date at all.

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestUsageRuntimeSourceDates1197(t *testing.T) {
	t.Parallel()
	s, h, _ := rt1197Fixture(t)

	// Live route read: the runners source dates by the latest heartbeat
	// the registry proves — the exact last_seen of the shown runners, not
	// the response time. Defaults date by the latest accepted report; the
	// executions source stays stale and undated (its evidence is behind
	// history=1, nothing proven in hand).
	w := rt1197Get(t, h, "", true)
	if w.Code != http.StatusOK {
		t.Fatalf("live read: %d %s", w.Code, w.Body.String())
	}
	report := rt1197Decode(t, w)
	if _, err := time.Parse(time.RFC3339, report.Generated); err != nil {
		t.Fatalf("generated: %q", report.Generated)
	}
	latestSeen := ""
	for _, rn := range report.Runners {
		if rn.LastSeen > latestSeen {
			latestSeen = rn.LastSeen
		}
	}
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameRunners); src.UpdatedAt != latestSeen || latestSeen == "" {
		t.Fatalf("runners date must be the latest proven heartbeat: src=%q latest=%q", src.UpdatedAt, latestSeen)
	}
	latestReported := ""
	for _, rn := range report.Runners {
		for _, d := range rn.Defaults {
			if d.ReportedAt > latestReported {
				latestReported = d.ReportedAt
			}
		}
	}
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameDefaults); src.UpdatedAt != latestReported || latestReported == "" {
		t.Fatalf("defaults date must be the latest proven report: src=%q latest=%q", src.UpdatedAt, latestReported)
	}
	// The live team snapshot proves no timestamp of its own: the source
	// stays undated rather than borrowing the response time.
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameTeams); src.UpdatedAt != "" || src.State != p.UsageRuntimeSourceOK {
		t.Fatalf("teams source must stay undated without proven evidence: %+v", src)
	}
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameExecutions); src.State != p.UsageRuntimeSourceStale || src.UpdatedAt != "" {
		t.Fatalf("live executions source must stay stale and undated: %+v", src)
	}

	// History read: the executions source dates by the latest dated
	// archived record it actually served — verbatim the newest execution's
	// own occurred_at.
	report = rt1197Decode(t, rt1197Get(t, h, "?history=1", true))
	latestOcc := ""
	for i := range report.Executions {
		if stamp := report.Executions[i].Selection.OccurredAt; stamp > latestOcc {
			latestOcc = stamp
		}
	}
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameExecutions); src.State != p.UsageRuntimeSourceOK || src.UpdatedAt != latestOcc || latestOcc == "" {
		t.Fatalf("executions date must be the latest dated served record: src=%q latest=%q", src.UpdatedAt, latestOcc)
	}

	// Fail state: a broken defaults store fails the source alone and the
	// failed read proves no date in hand — no updated_at is stated, and
	// the other sources keep their own proven dates.
	root := filepath.Join(s.root, "model-credentials")
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	report = rt1197Decode(t, rt1197Get(t, h, "?history=1", true))
	src := rt1197Source(t, report, p.UsageRuntimeSourceNameDefaults)
	if src.State != p.UsageRuntimeSourceError || src.Detail == "" || src.UpdatedAt != "" {
		t.Fatalf("failed defaults source must state error without a date: %+v", src)
	}
	if r := rt1197Source(t, report, p.UsageRuntimeSourceNameRunners); r.UpdatedAt == "" || r.State != p.UsageRuntimeSourceOK {
		t.Fatalf("runners source must keep its proven date: %+v", r)
	}
	if e := rt1197Source(t, report, p.UsageRuntimeSourceNameExecutions); e.UpdatedAt != latestOcc {
		t.Fatalf("executions source must keep its proven date: %+v", e)
	}
}
