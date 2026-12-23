package server

// Response contracts for the #832 shared runtime display skeleton: the
// collaboration response type carries the optional runtime report, and a
// snapshot's new optional run/model fields pass the same display boundary as
// every other snapshot field.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestCollaborationRuntimeContract(t *testing.T) {
	start := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	report := collaborationReport{
		Project: "demo", Issue: "42",
		Members: []collabMember{{ID: "api", Session: "run-session", Role: "worker"}},
		Runtime: &p.RuntimeReport{
			FirstStart: &p.FirstStart{StartedAt: start, Kind: p.StartTeam, Session: "run-session"},
			Runs:       []p.RunFacts{{Session: "run-session", Start: &p.FirstStart{StartedAt: start, Kind: p.StartTeam, Session: "run-session"}}},
			Members: []p.MemberFacts{{
				Session: "run-session", ID: "api", Role: "worker",
				LatestModel: &p.LatestModel{Model: "zai/glm-5.3", Source: p.ModelSourceSnapshot, Session: "run-session"},
			}},
		},
	}
	data, err := json.Marshal(&report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), `"runtime":{`) {
		t.Fatalf("runtime report missing: %s", data)
	}
	back := decodeCollaboration(t, data)
	if back.Runtime == nil || back.Runtime.FirstStart == nil || back.Runtime.FirstStart.Kind != p.StartTeam ||
		len(back.Runtime.Runs) != 1 || len(back.Runtime.Members) != 1 ||
		back.Runtime.Members[0].LatestModel == nil || back.Runtime.Members[0].LatestModel.Source != p.ModelSourceSnapshot {
		t.Fatalf("runtime response lost facts: %+v", back.Runtime)
	}

	// A report assembled before the field existed still decodes unchanged.
	legacy, err := json.Marshal(collaborationReport{
		Project: "demo", Issue: "42",
		Members: []collabMember{{ID: "api", Session: "run-session", Role: "worker"}},
	})
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	if strings.Contains(string(legacy), `"runtime"`) {
		t.Fatalf("nil runtime must stay omitted: %s", legacy)
	}
	if back := decodeCollaboration(t, legacy); back.Runtime != nil {
		t.Fatalf("legacy response gained runtime facts: %+v", back.Runtime)
	}
}

func TestSnapshotRuntimeFieldsBoundary(t *testing.T) {
	snap := p.TeamSnapshot{
		Session:  p.RunSession("claim"),
		Instance: "0123456789abcdef",
		Members: []p.MemberSnapshot{{
			ID: "api", Role: "worker", State: "running",
			Model: "zai/glm-5.3", Provider: "zai-coding-cn",
		}},
	}
	sanitizeSnapshot(&snap, "runner-token", "console-password")
	if snap.Session != p.RunSession("claim") || snap.Instance != "0123456789abcdef" {
		t.Fatalf("valid run association dropped: %+v", snap)
	}
	if m := snap.Members[0]; m.Model != "zai/glm-5.3" || m.Provider != "zai-coding-cn" {
		t.Fatalf("valid model observation dropped: %+v", m)
	}

	bad := p.TeamSnapshot{
		Session:  strings.Repeat("a", 48), // claim-key shape
		Instance: "Bearer ghp_leak777",
		Members: []p.MemberSnapshot{{
			ID: "api", Role: "worker", State: "running",
			Model: "ghp_leak777", Provider: "sk-secret",
		}},
	}
	sanitizeSnapshot(&bad, "runner-token", "console-password")
	if bad.Session != "" || bad.Instance != "" {
		t.Fatalf("unsafe run association survived: %+v", bad)
	}
	if m := bad.Members[0]; m.Model != "" || m.Provider != "" {
		t.Fatalf("unsafe model observation survived: %+v", m)
	}
}
