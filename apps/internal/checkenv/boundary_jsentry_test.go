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

func runBoundaryScript(t *testing.T, files map[string]string, scriptFile string, args ...string) Snapshot {
	t.Helper()
	return Resolve(context.Background(), &mapReader{files: files},
		[]Entry{{Index: 0, Argv: append([]string{"node", scriptFile}, args...), Dir: "."}})
}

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
	// The branch is provably not selected (top-level command binds
	// argv[2]="other"), so its platform guard is unreachable and no
	// platform unknown is owed — but the entry's selection dimension
	// stays an explicit unknown (tool = the unmatched subcommand), never
	// a silent clean bill.
	hasUnknown := false
	for _, u := range s.Unknowns {
		if u.Tool == "other" {
			hasUnknown = true
		}
	}
	if !hasUnknown {
		t.Fatalf("unmatched selection dimension must stay an explicit unknown, got %+v", s.Unknowns)
	}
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

// A multi-line `if (...)` condition (verbatim shape from the MamaMate
// aa4ea37 runtime-control.mjs pinned-contract check) opens no classified
// region: the consequence `throw` on its own line is guarded, never an
// unconditional early exit of the entry. The selected branch's platform
// guard later in the file must therefore still be reported hard, and the
// unclassifiable condition itself stays an explicit branch unknown.
func TestBoundaryMultilineConditionGuardedThrow(t *testing.T) {
	// Faithful minimal excerpt of the real script: multi-line pinned
	// contract check, entry function with destructured argv binding, the
	// package branch's || platform guard with next-line throw, and the
	// run-as-main idiom behind its own multi-line condition.
	verbatim := `const contract = { schemaVersion: 1 };
if (
  contract.schemaVersion !== 1 ||
  !/^\d+\.\d+\.\d+$/.test("1.0.0")
)
  throw Error("Invalid pinned DSH contract");
async function main() {
  const [command] = process.argv.slice(2);
  if (command === "package") {
    if (process.platform !== "linux" || process.arch !== "x64")
      throw Error("Production DSH archive must be built on Linux x64");
  } else
    throw Error("Usage: runtime-control.mjs package <archive>");
}
if (
  process.argv[1] &&
  path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)
)
  main().catch((error) => {
    console.error(error.message);
    process.exitCode = 1;
  });
`
	files := map[string]string{"entry.mjs": verbatim}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "entry.mjs", "package", "a.tar.gz"}, Dir: "."},
	})
	for _, want := range []string{"os=linux", "cpu=x64"} {
		found := false
		for _, f := range s.Facts {
			if f.Kind == FactHard && f.Tool == "platform" && f.Constraint == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("guarded throw must not terminate the trace: missing hard %s, got %+v / %+v", want, s.Facts, s.Unknowns)
		}
	}
	// install: the other entry carries no platform constraint; the
	// mismatch must not leak the package branch's guard either way.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "entry.mjs", "install"}, Dir: "."},
	})
	assertNoHardPlatform(t, s, "install entry")
	// The unclassifiable multi-line condition keeps an explicit unknown.
	hasBranchUnknown := false
	for _, u := range s.Unknowns {
		if u.Tool == "branch" {
			hasBranchUnknown = true
		}
	}
	if !hasBranchUnknown {
		t.Fatalf("unclassifiable multi-line condition must stay an explicit branch unknown, got %+v", s.Unknowns)
	}
}

// F3 regression (issue #1020 round 3 review): a multi-line `} else if`
// condition's region must take its pre-depth before the leading close
// braces. Otherwise the unproven region ends at its first body statement
// and the dead member leaks: its platform guard is reported hard, and a
// bare throw in it terminates the entry path so later selected facts
// disappear. Both directions below failed before the fix.

func TestBoundaryMultilineElseIfChainMember(t *testing.T) {
	// Dead chain member's guarded throw must not be hard...
	s := runBoundary(`const command = process.argv[2];
if (command === "install") {
  console.log("install");
} else if (
  command === "package"
) {
  if (process.platform !== "win32")
    throw Error("Windows required");
}
`, "install")
	assertNoHardPlatform(t, s, "unselected chain member")

	// ...and its bare throw must not swallow the later selected guard.
	s = runBoundary(`const command = process.argv[2];
if (command === "install") {
  console.log("install");
} else if (
  command === "package"
) {
  throw Error("dead branch");
}
if (command === "install") {
  if (process.platform !== "linux")
    throw Error("Linux required");
}
`, "install")
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=linux",
		Origin: Origin{File: "entry.mjs", Entry: 0}})
}

// F4 regression (issue #1020 round 3 review): an inline consequence on
// the closing line of a multi-line condition is the whole body — it must
// not open a region that swallows the following statement.
func TestBoundaryMultilineCondInlineConsequence(t *testing.T) {
	s := runBoundary(`const command = process.argv[2];
if (
  command === "package"
) throw Error("dead branch");
if (command === "install") {
  if (process.platform !== "linux")
    throw Error("Linux required");
}
`, "install")
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=linux",
		Origin: Origin{File: "entry.mjs", Entry: 0}})
	for _, f := range s.Facts {
		if f.Tool == "platform" && f.Constraint == "os=win32" {
			t.Fatalf("dead condition's inline body leaked a fact: %+v", s.Facts)
		}
	}
}

// Positive control: the multi-line chain member that IS selected still
// reports its guard hard, with the branch unknown only for the
// unclassifiable members.
func TestBoundaryMultilineElseIfSelectedMember(t *testing.T) {
	s := runBoundary(`const command = process.argv[2];
if (command === "install") {
  console.log("install");
} else if (
  command === "package"
) {
  if (process.platform !== "linux")
    throw Error("Linux required");
}
`, "package")
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=linux",
		Origin: Origin{File: "entry.mjs", Entry: 0}})
}
