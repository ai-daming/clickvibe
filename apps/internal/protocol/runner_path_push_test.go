package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func validExpectedConfig() *ExpectedPathConfig {
	return &ExpectedPathConfig{
		Revision: 7,
		Paths: []ExpectedPath{
			{Kind: PathKindToolchain, Index: 0, Path: "/opt/custom/bin"},
			{Kind: PathKindToolchain, Index: 1, Path: "/opt/jdk-21/bin"},
			{Kind: PathKindCLI, Index: 0, Path: "/usr/local/bin"},
		},
	}
}

func TestExpectedPathConfigValidateAcceptsCompleteList(t *testing.T) {
	if err := validExpectedConfig().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	// An empty (non-nil) list explicitly removes every pushed path.
	empty := &ExpectedPathConfig{Revision: 8, Paths: []ExpectedPath{}}
	if err := empty.Validate(); err != nil {
		t.Fatalf("empty list (explicit removal) rejected: %v", err)
	}
}

func TestExpectedPathConfigValidateRefuses(t *testing.T) {
	cases := []struct {
		name string
		cfg  func() *ExpectedPathConfig
	}{
		{"nil config", func() *ExpectedPathConfig { return nil }},
		{"zero revision", func() *ExpectedPathConfig {
			c := validExpectedConfig()
			c.Revision = 0
			return c
		}},
		{"nil paths", func() *ExpectedPathConfig {
			return &ExpectedPathConfig{Revision: 1}
		}},
		{"bad kind", func() *ExpectedPathConfig {
			c := validExpectedConfig()
			c.Paths[0].Kind = "other"
			return c
		}},
		{"negative index", func() *ExpectedPathConfig {
			c := validExpectedConfig()
			c.Paths[0].Index = -1
			return c
		}},
		{"non-contiguous index", func() *ExpectedPathConfig {
			c := validExpectedConfig()
			c.Paths[1].Index = 3 // second toolchain entry must be 1
			return c
		}},
		{"duplicate index", func() *ExpectedPathConfig {
			c := validExpectedConfig()
			c.Paths[1] = ExpectedPath{Kind: PathKindToolchain, Index: 0, Path: "/dup"}
			return c
		}},
		{"empty path", func() *ExpectedPathConfig {
			c := validExpectedConfig()
			c.Paths[0].Path = ""
			return c
		}},
		{"oversize path", func() *ExpectedPathConfig {
			c := validExpectedConfig()
			c.Paths[0].Path = strings.Repeat("a", maxExpectedPathBytes+1)
			return c
		}},
		{"control character in path", func() *ExpectedPathConfig {
			c := validExpectedConfig()
			c.Paths[0].Path = "/opt/x\ny"
			return c
		}},
	}
	for _, c := range cases {
		if err := c.cfg().Validate(); err == nil {
			t.Fatalf("%s: accepted", c.name)
		}
	}
}

func TestRemotePathReportValidate(t *testing.T) {
	good := &RemotePathReport{
		Revision: 7,
		Results: []PathObservation{
			{Kind: PathKindToolchain, Index: 0, State: ObservationAvailable,
				Tools: []PathTool{{Name: "java", Version: "21"}}},
			{Kind: PathKindCLI, Index: 0, State: ObservationUnavailable, Reason: CLIReasonPathInvalid},
		},
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid report rejected: %v", err)
	}
	bad := []struct {
		name   string
		mutate func(*RemotePathReport)
	}{
		{"nil report", func(r *RemotePathReport) { r.Revision, r.Results = 0, nil }},
		{"negative revision", func(r *RemotePathReport) { r.Revision = -1 }},
		{"results without revision", func(r *RemotePathReport) { r.Revision = 0 }},
		{"nil results", func(r *RemotePathReport) { r.Results = nil }},
		{"duplicate kind+index", func(r *RemotePathReport) {
			r.Results = append(r.Results, r.Results[0])
		}},
		{"result carries invalid state", func(r *RemotePathReport) {
			r.Results[0].State = "ready" // #1064 state is not valid here
		}},
		{"tool name carries a host path", func(r *RemotePathReport) {
			r.Results[0].Tools[0].Name = "/opt/jdk-21/bin/java"
		}},
	}
	for _, c := range bad {
		cp := *good
		cp.Results = append([]PathObservation(nil), good.Results...)
		for i := range cp.Results {
			cp.Results[i].Tools = append([]PathTool(nil), good.Results[i].Tools...)
		}
		c.mutate(&cp)
		if err := cp.Validate(); err == nil {
			t.Fatalf("%s: accepted", c.name)
		}
	}
	// Revision 0 with an explicitly empty list is a valid "nothing pushed".
	none := &RemotePathReport{Revision: 0, Results: []PathObservation{}}
	if err := none.Validate(); err != nil {
		t.Fatalf("empty report rejected: %v", err)
	}
}

func TestValidatePathPush(t *testing.T) {
	// Old Runner snapshot: no fields at all stays valid.
	old := RunnerSnapshot{ID: "abc", Capacity: 1}
	if err := old.ValidatePathPush(); err != nil {
		t.Fatalf("legacy snapshot rejected: %v", err)
	}
	// Support declared with no report yet is valid.
	supportOnly := RunnerSnapshot{ID: "abc", Capacity: 1, PathsSupport: PathPushSupportV1}
	if err := supportOnly.ValidatePathPush(); err != nil {
		t.Fatalf("support-only snapshot rejected: %v", err)
	}
	// Full supported report is valid.
	full := supportOnly
	full.RemotePaths = &RemotePathReport{Revision: 3, Results: []PathObservation{
		{Kind: PathKindCLI, Index: 0, State: ObservationAvailable},
	}}
	if err := full.ValidatePathPush(); err != nil {
		t.Fatalf("supported report rejected: %v", err)
	}
	refuse := []struct {
		name string
		snap func() RunnerSnapshot
	}{
		{"report without support marker (old snapshot impersonating a result)", func() RunnerSnapshot {
			s := supportOnly
			s.PathsSupport = ""
			s.RemotePaths = full.RemotePaths
			return s
		}},
		{"unknown support marker", func() RunnerSnapshot {
			s := supportOnly
			s.PathsSupport = "paths-v2"
			return s
		}},
		{"malformed report under valid marker", func() RunnerSnapshot {
			s := supportOnly
			s.RemotePaths = &RemotePathReport{Revision: 1, Results: []PathObservation{
				{Kind: "bogus", Index: 0, State: ObservationAvailable},
			}}
			return s
		}},
	}
	for _, c := range refuse {
		if err := c.snap().ValidatePathPush(); err == nil {
			t.Fatalf("%s: accepted", c.name)
		}
	}
}

// The revision-echo matcher: only a supported report probed under exactly
// the expected revision counts as a current result; anything else — old
// snapshot, stale revision, absent report — reads as unknown, never as a
// result.
func TestCurrentRemotePaths(t *testing.T) {
	results := []PathObservation{{Kind: PathKindToolchain, Index: 0, State: ObservationAvailable}}
	current := RunnerSnapshot{
		ID:           "abc",
		PathsSupport: PathPushSupportV1,
		RemotePaths:  &RemotePathReport{Revision: 9, Results: results},
	}
	stale := current
	stale.RemotePaths = &RemotePathReport{Revision: 8, Results: results}
	legacy := RunnerSnapshot{ID: "abc"} // old snapshot: no marker, no report
	markerOnly := RunnerSnapshot{ID: "abc", PathsSupport: PathPushSupportV1}

	if got := CurrentRemotePaths(current, 9); got == nil {
		t.Fatalf("current report read as unknown")
	}
	if got := CurrentRemotePaths(stale, 9); got != nil {
		t.Fatalf("stale revision impersonated a current result: %+v", got)
	}
	if got := CurrentRemotePaths(legacy, 9); got != nil {
		t.Fatalf("legacy snapshot impersonated a result: %+v", got)
	}
	if got := CurrentRemotePaths(markerOnly, 9); got != nil {
		t.Fatalf("report-less snapshot impersonated a result: %+v", got)
	}
}

// Backward compatibility on the wire: an old snapshot's JSON decodes with
// the new fields zeroed, and a new snapshot round-trips through JSON
// keeping validation valid.
func TestPathPushWireBackwardCompatibility(t *testing.T) {
	var old RunnerSnapshot
	if err := json.Unmarshal([]byte(`{"id":"abc","capacity":1}`), &old); err != nil {
		t.Fatalf("legacy decode: %v", err)
	}
	if old.PathsSupport != "" || old.RemotePaths != nil {
		t.Fatalf("legacy decode polluted: %+v", old)
	}
	if err := old.ValidatePathPush(); err != nil {
		t.Fatalf("legacy snapshot invalid: %v", err)
	}
	newer := validExpectedConfig()
	blob, err := json.Marshal(newer)
	if err != nil {
		t.Fatalf("marshal downlink: %v", err)
	}
	var back ExpectedPathConfig
	if err := json.Unmarshal(blob, &back); err != nil {
		t.Fatalf("unmarshal downlink: %v", err)
	}
	if err := back.Validate(); err != nil {
		t.Fatalf("round-tripped downlink invalid: %v", err)
	}
	// nil vs empty list must stay distinguishable on the wire: a present
	// empty list encodes as [] and decodes as the explicit removal.
	emptyBlob, err := json.Marshal(&ExpectedPathConfig{Revision: 2, Paths: []ExpectedPath{}})
	if err != nil {
		t.Fatalf("marshal removal: %v", err)
	}
	if !strings.Contains(string(emptyBlob), `"paths":[]`) {
		t.Fatalf("empty list lost on the wire: %s", emptyBlob)
	}
}
