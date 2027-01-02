package execprep

// The shared host candidate strategy on the shared preparation side
// (#1198): the formal-check Go/Node path resolves through the same ordered
// candidates and the same real-boundary verification seam as every role
// launch, so a configured first choice that is incompatible or cannot run
// under the boundary never blocks a usable second one, and the recorded
// causes follow into the managed fallback's error.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func writeFakeGo(t *testing.T, dir, version string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "go")
	script := "#!/bin/sh\nif [ \"$1\" = version ]; then echo \"go version go" + version + " ($0)\"; fi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func candidatePrepareRequest(t *testing.T, dirs []string, verify func(ctx context.Context, tool toolenv.Tool, entry, bin string) (string, string, string)) Request {
	t.Helper()
	return Request{
		Argv:           []string{"go", "version"},
		Env:            []string{"PATH=" + filepath.Join(dirs[0], "..")},
		HostCandidates: func(bin string) []string { return dirs },
		VerifyHost:     verify,
	}
}

func TestResolveFamilyCandidateFallthroughToNextCandidate(t *testing.T) {
	base := t.TempDir()
	incompatible := filepath.Join(base, "old-tools")
	compatible := filepath.Join(base, "cur-tools")
	badBin := writeFakeGo(t, incompatible, "go1.19.0")
	goodBin := writeFakeGo(t, compatible, DefaultGoVersion)

	req := candidatePrepareRequest(t, []string{badBin, goodBin}, nil)
	req.Requirement = func(toolenv.Tool, string) (Constraint, bool) {
		return Constraint{Version: DefaultGoVersion, Exact: true}, true
	}
	sel, closeFn, err := resolveFamily(context.Background(), req, toolenv.Go, nil)
	if err != nil {
		t.Fatalf("the compatible second candidate must win after the incompatible first: %v", err)
	}
	if closeFn != nil {
		defer closeFn()
	}
	if sel.Source != SourceHost || sel.Entry != goodBin {
		t.Fatalf("selection = %+v, want the compatible host go %q", sel, goodBin)
	}
	if sel.ActualVersion != DefaultGoVersion {
		t.Fatalf("actual = %q, want %q", sel.ActualVersion, DefaultGoVersion)
	}
}

func TestResolveFamilyVerifyHostRefusalFallsToNextCandidate(t *testing.T) {
	base := t.TempDir()
	first := filepath.Join(base, "refused-tools")
	second := filepath.Join(base, "working-tools")
	refusedBin := writeFakeGo(t, first, DefaultGoVersion)
	workingBin := writeFakeGo(t, second, DefaultGoVersion)

	calls := 0
	verify := func(ctx context.Context, tool toolenv.Tool, entry, bin string) (string, string, string) {
		calls++
		if entry == refusedBin {
			return "", "sandbox launch", "boundary refused the first candidate"
		}
		return DefaultGoVersion, "", ""
	}
	req := candidatePrepareRequest(t, []string{refusedBin, workingBin}, verify)
	sel, closeFn, err := resolveFamily(context.Background(), req, toolenv.Go, nil)
	if err != nil {
		t.Fatalf("the usable second candidate must win after the boundary refusal: %v", err)
	}
	if closeFn != nil {
		defer closeFn()
	}
	if sel.Entry != workingBin {
		t.Fatalf("selection entry = %q, want the second candidate %q", sel.Entry, workingBin)
	}
	if calls != 2 {
		t.Fatalf("verify calls = %d, want one per candidate (2)", calls)
	}
}

func TestResolveFamilyRefusedEveryCandidateRecordsCauses(t *testing.T) {
	base := t.TempDir()
	first := filepath.Join(base, "refused-tools")
	second := filepath.Join(base, "refused-too")
	refusedBin := writeFakeGo(t, first, DefaultGoVersion)
	refusedBin2 := writeFakeGo(t, second, DefaultGoVersion)
	verify := func(ctx context.Context, tool toolenv.Tool, entry, bin string) (string, string, string) {
		// The resolver already includes the executable's absolute path.
		return "", "sandbox launch", "boundary refused " + filepath.Base(filepath.Dir(entry))
	}
	req := candidatePrepareRequest(t, []string{refusedBin, refusedBin2}, verify)
	_, _, err := resolveFamily(context.Background(), req, toolenv.Go, nil)
	if err == nil {
		t.Fatal("no usable candidate must fall through to the managed fallback's error")
	}
	for _, want := range []string{"sandbox launch", "boundary refused refused-tools", "boundary refused refused-too"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal must record %q, got: %v", want, err)
		}
	}
	if n := strings.Count(err.Error(), "boundary refused"); n != 2 {
		t.Fatalf("refusal must record both candidates' causes, got %d: %v", n, err)
	}
}

func TestResolveFamilyNilSeamsKeepSingleLookup(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "cur-tools")
	goodBin := writeFakeGo(t, dir, DefaultGoVersion)
	req := Request{
		Argv: []string{"go", "version"},
		Env:  []string{"PATH=" + dir},
	}
	sel, closeFn, err := resolveFamily(context.Background(), req, toolenv.Go, nil)
	if err != nil {
		t.Fatal(err)
	}
	if closeFn != nil {
		defer closeFn()
	}
	if sel.Source != SourceHost || sel.Entry != goodBin {
		t.Fatalf("selection = %+v, want the single controlled-PATH host candidate %q", sel, goodBin)
	}
}

func TestResolveFamilyRefusesBundledNPMUnavailableInSandbox(t *testing.T) {
	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "second")
	fHostNodeDist(t, first, DefaultNodeVersion, "11.8.0")
	fHostNodeDist(t, second, DefaultNodeVersion, "11.8.0")
	req := Request{
		Argv: []string{"node", "--version"},
		Tmp:  t.TempDir(), Worktree: t.TempDir(),
		HostCandidates: func(bin string) []string {
			return []string{filepath.Join(first, bin), filepath.Join(second, bin)}
		},
		Requirement: func(tool toolenv.Tool, actual string) (Constraint, bool) {
			return Constraint{Version: DefaultNodeVersion, NPMConstraints: []string{">=11"}}, true
		},
		VerifyHost: func(_ context.Context, _ toolenv.Tool, entry, bin string) (string, string, string) {
			switch entry {
			case filepath.Join(first, "npm"):
				return "", "sandbox launch", "npm payload unreadable"
			case filepath.Join(second, "npm"):
				return "11.8.0", "", ""
			default:
				return DefaultNodeVersion, "", ""
			}
		},
	}
	result, err := Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	if got := result.Selections[0]; got.Entry != filepath.Join(second, "node") || got.NPMVersion != "11.8.0" {
		t.Fatalf("selected %+v, want the Node distribution whose npm can run in the sandbox", got)
	}
}
