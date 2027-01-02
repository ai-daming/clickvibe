package execprep

// The deterministic currently-missing-tool classification (Issue #1025
// wave 2): which typed pre-start gaps provably mean the requested tool is
// currently absent from this machine, and which stay generic. The stage
// value alone is never sufficient evidence.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

func TestCurrentlyMissingToolClassification(t *testing.T) {
	cases := []struct {
		name string
		err  *MissingError
		want bool
	}{
		{"nil", nil, false},
		{"host-entry", &MissingError{Stage: StageHostEntry, Tool: toolenv.Go}, true},
		{"release-entry", &MissingError{Stage: StageReleaseEntry, Tool: toolenv.Node}, true},
		{"cache unconfigured", &MissingError{Stage: StageCache, Tool: toolenv.Node, cacheUnconfigured: true}, true},
		{"cache unavailable", &MissingError{Stage: StageCache, Tool: toolenv.Node}, false},
		{"spec", &MissingError{Stage: StageSpec, Tool: toolenv.Go}, false},
		{"release-path", &MissingError{Stage: StageReleasePath, Tool: toolenv.Go}, false},
		{"write-guard", &MissingError{Stage: StageWriteGuard, Tool: toolenv.Go}, false},
		{"provision", &MissingError{Stage: StageProvision, Tool: toolenv.Go}, false},
		{"validate", &MissingError{Stage: StageValidate, Tool: toolenv.Go}, false},
		{"npm", &MissingError{Stage: StageNPM, Tool: toolenv.Node}, false},
		{"unknown stage", &MissingError{Stage: "elsewhere"}, false},
	}
	for _, tc := range cases {
		if got := tc.err.CurrentlyMissingTool(); got != tc.want {
			t.Errorf("%s: CurrentlyMissingTool = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The unconfigured-cache gap is produced by the real Prepare path: a hard
// requirement the host cannot satisfy and no managed tool cache configured
// at all is a deterministic machine fact, while an unavailable cache or a
// failed acquisition stays generic — nothing is started either way.
func TestPrepareClassifiesMissingCacheShapes(t *testing.T) {
	pin := func(_ toolenv.Tool, _ string) (Constraint, bool) {
		return Constraint{Version: "99.99.99", Exact: true}, true
	}
	base := Request{
		Argv:        []string{"node", "--version"},
		Requirement: pin,
		Acquire:     provision.Acquire,
	}
	t.Run("no managed cache configured", func(t *testing.T) {
		req := base
		req.Cache = func() (path, root, issue string) { return "", "", "" }
		_, err := Prepare(context.Background(), req)
		var missing *MissingError
		if !errors.As(err, &missing) {
			t.Fatalf("Prepare error is not a typed MissingError: %v", err)
		}
		if missing.Stage != StageCache || !missing.CurrentlyMissingTool() {
			t.Fatalf("unconfigured cache must be a deterministic missing-tool fact: stage %s, classified %v (%v)", missing.Stage, missing.CurrentlyMissingTool(), missing.Err)
		}
	})
	t.Run("cache unavailable stays generic", func(t *testing.T) {
		req := base
		req.Cache = func() (path, root, issue string) { return "/cache", "", "shared lease held by another run" }
		_, err := Prepare(context.Background(), req)
		var missing *MissingError
		if !errors.As(err, &missing) {
			t.Fatalf("Prepare error is not a typed MissingError: %v", err)
		}
		if missing.Stage != StageCache || missing.CurrentlyMissingTool() {
			t.Fatalf("an unavailable cache must stay generic: stage %s, classified %v", missing.Stage, missing.CurrentlyMissingTool())
		}
	})
	t.Run("failed acquisition stays generic", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "go-cache")
		l := gocache.Layout{Path: path, Managed: true}
		if err := l.Ensure(); err != nil {
			t.Fatal(err)
		}
		layout := gocache.ToolsLayout(path)
		req := base
		req.Cache = func() (p, root, issue string) { return path, layout.Path, "" }
		req.Normalize = func(p string) (string, error) { return p, nil }
		req.Guard = func([]string, string) error { return nil }
		req.Acquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
			return nil, fmt.Errorf("download failed")
		}
		_, err := Prepare(context.Background(), req)
		var missing *MissingError
		if !errors.As(err, &missing) || missing.Stage != StageProvision || missing.CurrentlyMissingTool() {
			t.Fatalf("a failed acquisition must stay a generic provision gap: %v", err)
		}
	})
}

// The typed error's rendered cause is exactly the wire's cause shape:
// bounded, single-line, printable — a well-formed producer never trips it.
func TestMissingErrorCauseFitsEnvMissingWire(t *testing.T) {
	e := &MissingError{Tool: toolenv.Node, Version: "99.99.99", Stage: StageCache,
		Command: "node", Err: fmt.Errorf("no managed tool cache configured; install a compatible host node or configure the Runner's go_build_cache")}
	line := e.Error()
	if strings.ContainsAny(line, "\n\r") || len(line) > 512 || line == "" {
		t.Fatalf("rendered cause is not a bounded single line: %q", line)
	}
	m := &protocol.EnvMissing{
		Base: strings.Repeat("a", 40), Head: strings.Repeat("b", 40),
		CandidateBase: strings.Repeat("c", 40), Synth: strings.Repeat("d", 40),
		SynthTree: strings.Repeat("e", 40), CheckIndex: 0,
		ArgvDigest: strings.Repeat("f", 64), Tool: string(e.Tool), Version: e.Version,
		Stage: e.Stage, Cause: line,
		Platform: protocol.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"},
	}
	if !m.Valid() {
		t.Fatalf("a real typed gap must assemble into a valid EnvMissing report: %+v", m)
	}
}
