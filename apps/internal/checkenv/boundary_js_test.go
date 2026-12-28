package checkenv

// F1 regressions for the shared evidence boundary of the JS entry trace
// (issue #1020). Each case reproduces a script where an earlier
// implementation reported a hard platform condition that the actual
// entry execution disproves; Resolve must keep the dynamic and
// unsupported shapes as explicit unknowns instead, and must keep proven
// guards hard (positive controls).
import (
	"context"
	"testing"
)

func runBoundary(script string, args ...string) Snapshot {
	return Resolve(context.Background(), &mapReader{files: map[string]string{"entry.mjs": script}},
		[]Entry{{Index: 0, Argv: append([]string{"node", "entry.mjs"}, args...), Dir: "."}})
}

func assertNoHardPlatform(t *testing.T, s Snapshot, why string) {
	t.Helper()
	for _, f := range s.Facts {
		if f.Tool == "platform" && f.Kind == FactHard {
			t.Fatalf("%s: unexpected hard platform fact %+v", why, f)
		}
	}
}

func assertUnknownPlatform(t *testing.T, s Snapshot, why string) {
	t.Helper()
	for _, u := range s.Unknowns {
		if u.Tool == "platform" && u.Cause == UnknownUnparsed {
			return
		}
	}
	t.Fatalf("%s: platform guard must stay an explicit unknown, got %+v", why, s.Unknowns)
}

// A matched branch that terminates (process.exit) makes every later line
// unreachable on the selected path: a guard after it can never constrain
// the entry and must not be reported hard.
func TestBoundaryEarlyExit(t *testing.T) {
	s := runBoundary(`const command = process.argv[2];
if (command === "install") {
  process.exit(0);
}
if (process.platform !== "win32") {
  throw new Error("platform");
}
`, "install")
	assertNoHardPlatform(t, s, "after proven exit")
}

// An entry-called function may rebind a same-named identifier at another
// argv position; the top-level guard must keep the top-level binding, so
// a branch that never matches in reality must not spuriously become hard.
func TestBoundaryCrossFunctionSameName(t *testing.T) {
	s := runBoundary(`const command = process.argv[2];
function helper() {
  const command = process.argv[3];
}
helper();
if (command === "install") {
  if (process.platform !== "win32") throw new Error("platform");
}
`, "other", "install")
	assertNoHardPlatform(t, s, "shadowed binding must not match foreign argv")
	// The mismatched branch stays a conservative unknown, never negated.
	assertUnknownPlatform(t, s, "shadowed guard")
}

// A bare block does not change the evidence: a guard inside a bare block
// on a proven path stays hard; the same guard inside a dead branch's bare
// block yields nothing.
func TestBoundaryBareBlock(t *testing.T) {
	dead := runBoundary(`const command = process.argv[2];
if (command === "package") {
  {
    if (process.platform !== "win32") throw new Error("platform");
  }
}
`, "install")
	assertNoHardPlatform(t, dead, "bare block inside dead branch")
	live := runBoundary(`const command = process.argv[2];
if (command === "package") {
  {
    if (process.platform !== "win32") throw new Error("platform");
  }
}
`, "package")
	found := false
	for _, f := range live.Facts {
		if f.Kind == FactHard && f.Tool == "platform" && f.Constraint == "os=win32" {
			found = true
		}
	}
	if !found {
		t.Fatalf("proven guard inside bare block must stay hard, got %+v", live.Facts)
	}
}

// An early top-level return terminates the selected path the same way an
// exit does (CommonJS-style module idiom).
func TestBoundaryEarlyReturn(t *testing.T) {
	s := runBoundary(`const command = process.argv[2];
if (command === "install") {
  return;
}
if (process.platform !== "win32") {
  throw new Error("platform");
}
`, "install")
	assertNoHardPlatform(t, s, "after proven return")
}

// A function-scoped binding selects guards inside its own function only:
// the MamaMate shape (destructured binding inside the entry function)
// must keep its proven hard guard.
func TestBoundaryFunctionScopedBinding(t *testing.T) {
	s := runBoundary(`async function main() {
  const [command] = process.argv.slice(2);
  if (command === "package") {
    if (process.platform !== "linux" || process.arch !== "x64")
      throw Error("must be Linux x64");
  }
}
main().catch(() => {});
`, "package", "a.tar.gz")
	found := false
	for _, f := range s.Facts {
		if f.Kind == FactHard && f.Tool == "platform" &&
			(f.Constraint == "os=linux" || f.Constraint == "cpu=x64") {
			found = true
		}
	}
	if !found {
		t.Fatalf("function-scoped proven guard must stay hard, got %+v / %+v", s.Facts, s.Unknowns)
	}
}
