package checkenv

// F1 regressions for the shared evidence boundary of the JS entry trace
// (issue #1020), migrated to #1222: each case reproduces a script where
// an earlier implementation reported a hard platform condition that the
// actual entry execution disproves. With script-source platform guessing
// retired, Resolve yields no platform fact and no platform unknown for
// every dynamic and unsupported shape — and for the once-proven guard
// shapes too. Platform routing is judged only from declared engines
// facts at dispatch time (#1022). The structural guarantees stay
// observable through the retained deterministic facts: a declared
// .node-version fact must still reach every entry whose trace stays on
// its path, and a dead branch must never leak one.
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
	return Resolve(context.Background(), &mapReader{files: map[string]string{".node-version": "26.13.0\n", "entry.mjs": script}},
		[]Entry{{Index: 0, Argv: append([]string{"node", "entry.mjs"}, args...), Dir: "."}})
}

// assertNoPlatform asserts the retired contract: no platform fact and no
// platform unknown at all (#1222).
func assertNoPlatform(t *testing.T, s Snapshot, why string) {
	t.Helper()
	for _, f := range s.Facts {
		if f.Tool == "platform" {
			t.Fatalf("%s: unexpected platform fact %+v", why, f)
		}
	}
	for _, u := range s.Unknowns {
		if u.Tool == "platform" {
			t.Fatalf("%s: unexpected platform unknown %+v", why, u)
		}
	}
}

// wantNodeVersion asserts the retained deterministic fact: the declared
// .node-version pin reached this entry's trace.
func wantNodeVersion(t *testing.T, s Snapshot, why string) {
	t.Helper()
	for _, f := range s.Facts {
		if f.Kind == FactHard && f.Tool == "node" && f.Constraint == "26.13.0" && f.Origin.File == ".node-version" {
			return
		}
	}
	t.Fatalf("%s: declared .node-version fact missing, got %+v / %+v", why, s.Facts, s.Unknowns)
}

// A matched branch that terminates (process.exit) makes every later line
// unreachable on the selected path: a guard after it can never constrain
// the entry and yields nothing.
func TestBoundaryEarlyExit(t *testing.T) {
	s := runBoundary(`const command = process.argv[2];
if (command === "install") {
  process.exit(0);
}
if (process.platform !== "win32") {
  throw new Error("platform");
}
`, "install")
	assertNoPlatform(t, s, "after proven exit")
}

// An entry-called function may rebind a same-named identifier at another
// argv position; the top-level guard must keep the top-level binding. The
// unmatched selection dimension yields no fact and, since #1222, no
// unknown either — the branch condition proves nothing statically.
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
	assertNoPlatform(t, s, "shadowed binding must not match foreign argv")
	if len(s.Unknowns) != 0 {
		t.Fatalf("unmatched selection dimension must stay silent (#1222), got %+v", s.Unknowns)
	}
}

// A bare block does not change the evidence: a guard inside a bare block —
// on a proven path or inside a dead branch — yields no platform fact and
// no unknown (#1222), while the retained declared fact still derives.
func TestBoundaryBareBlock(t *testing.T) {
	dead := runBoundary(`const command = process.argv[2];
if (command === "package") {
  {
    if (process.platform !== "win32") throw new Error("platform");
  }
}
`, "install")
	assertNoPlatform(t, dead, "bare block inside dead branch")
	wantNodeVersion(t, dead, "dead branch must not swallow the declared fact")

	live := runBoundary(`const command = process.argv[2];
if (command === "package") {
  {
    if (process.platform !== "win32") throw new Error("platform");
  }
}
`, "package")
	assertNoPlatform(t, live, "proven guard inside bare block is retired")
	wantNodeVersion(t, live, "live branch must keep the declared fact")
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
	assertNoPlatform(t, s, "after proven return")
}

// A function-scoped binding selects guards inside its own function only:
// the MamaMate shape (destructured binding inside the entry function)
// yields no platform fact and no unknown (#1222).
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
	assertNoPlatform(t, s, "function-scoped guard is retired")
}

// A multi-line `if (...)` condition (verbatim shape from the MamaMate
// aa4ea37 runtime-control.mjs pinned-contract check) opens no classified
// region: the consequence `throw` on its own line is guarded, never an
// unconditional early exit of the entry. The selected branch's platform
// guard yields no fact and no branch unknown (#1222), and the declared
// fact still derives on the selected path.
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
	files := map[string]string{".node-version": "26.13.0\n", "entry.mjs": verbatim}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "entry.mjs", "package", "a.tar.gz"}, Dir: "."},
	})
	assertNoPlatform(t, s, "guarded throw is retired")
	for _, u := range s.Unknowns {
		if u.Tool == "branch" {
			t.Fatalf("unclassifiable multi-line condition must produce no unknown (#1222), got %+v", s.Unknowns)
		}
	}
	wantNodeVersion(t, s, "selected branch keeps the declared fact")

	// install: the other entry carries no platform constraint either way.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "entry.mjs", "install"}, Dir: "."},
	})
	assertNoPlatform(t, s, "install entry")
}

// F3 regression (issue #1020 round 3 review), migrated to #1222: a
// multi-line `} else if` condition's region must take its pre-depth
// before the leading close braces, so a dead member's guard and bare
// throw never leak a fact and never swallow the later selected
// declaration. With platform guessing retired, isolation is observed
// through the declared node fact.
func TestBoundaryMultilineElseIfChainMember(t *testing.T) {
	// Dead chain member's guarded throw must yield nothing...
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
	assertNoPlatform(t, s, "unselected chain member")

	// ...and its bare throw must not swallow the later selected
	// declaration: the declared node fact still derives on the selected
	// path (region scoping preserved).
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
	assertNoPlatform(t, s, "dead branch throw must not leak")
	wantNodeVersion(t, s, "trace continues past the dead branch")
}

// F4 regression (issue #1020 round 3 review): an inline consequence on
// the closing line of a multi-line condition is the whole body — it must
// not open a region that swallows the following statement. Isolation is
// observed through the declared node fact; platform guards yield nothing.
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
	assertNoPlatform(t, s, "inline consequence and later guard yield nothing")
	wantNodeVersion(t, s, "trace continues past the inline consequence")
}

// Positive control: the multi-line chain member that IS selected keeps
// deriving its declared facts, with no platform fact or unknown from the
// retired guard shapes (#1222).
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
	assertNoPlatform(t, s, "selected member guard is retired")
	wantNodeVersion(t, s, "selected member keeps the declared fact")
}
