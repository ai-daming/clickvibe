package checkenv

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// errReader fails every read with a non-ErrNotFound error.
type errReader struct{ err error }

func (r errReader) Read(_ context.Context, _ string) (File, error) {
	return File{}, r.err
}

// wantFact asserts one fact with the exact fields exists in the snapshot.
func wantFact(t *testing.T, s Snapshot, want Fact) {
	t.Helper()
	for _, f := range s.Facts {
		if f.Kind == want.Kind && f.Tool == want.Tool && f.Constraint == want.Constraint &&
			f.Origin.File == want.Origin.File && f.Origin.Entry == want.Origin.Entry {
			return
		}
	}
	t.Fatalf("missing fact %+v; got %+v", want, s.Facts)
}

func noFactTool(t *testing.T, s Snapshot, tool string) {
	t.Helper()
	for _, f := range s.Facts {
		if f.Tool == tool {
			t.Fatalf("unexpected %s fact %+v", tool, f)
		}
	}
}

func unknownsFor(s Snapshot, cause UnknownCause) []Unknown {
	var out []Unknown
	for _, u := range s.Unknowns {
		if u.Cause == cause {
			out = append(out, u)
		}
	}
	return out
}

// Acceptance 1 (ClickVibe sample): apps/web npm ci uses the root
// .node-version and the subdirectory npm lock; the root pnpm
// packageManager does not override the npm entry; the full build script
// additionally needs Go.
func TestResolveWebSubdirNpmEntryAndFullBuild(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version":              "26.13.0\n",
		"package.json":               `{"packageManager":"pnpm@12.4.1"}`,
		"apps/web/package.json":      `{"name":"web"}`,
		"apps/web/package-lock.json": `{"lockfileVersion":3}`,
		"apps/go.mod":                "module example.com/apps\n\ngo 1.27.4\n",
		"apps/build.sh":              "#!/bin/sh\ncd \"$(dirname \"$0\")\"\nnpm ci --no-fund --no-audit\nnpm run build\ngo build ./...\n",
	}}
	s := Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"npm", "ci", "--no-fund", "--no-audit"}, Dir: "apps/web"},
		{Index: 1, Argv: []string{"bash", "apps/build.sh"}, Dir: "."},
	})

	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "26.13.0",
		Origin: Origin{File: ".node-version", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "npm", Constraint: "lockfile apps/web/package-lock.json",
		Origin: Origin{File: "apps/web/package-lock.json", Entry: 0}})
	// The full build statically needs Go beyond Node/npm.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 1}})
	// The root pnpm declaration must not constrain an npm entry.
	noFactTool(t, s, "pnpm")
	if len(s.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts: %+v", s.Conflicts)
	}
}

// Acceptance 1 (subdirectory precedence): a nearer .node-version overrides
// the root one for entries in its subtree.
func TestResolveNearestNodeVersionWins(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version":                    "26.13.0\n",
		"apps/assistant/.node-version":     "20.11.1\n",
		"apps/assistant/package.json":      `{}`,
		"apps/assistant/package-lock.json": `{}`,
	}}
	s := Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/assistant"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "20.11.1",
		Origin: Origin{File: "apps/assistant/.node-version", Entry: 0}})
}

// Acceptance 2 (MamaMate sample, generic rules): the pnpm typecheck entry is
// pinned by the workspace-root packageManager; a gradle entry is an explicit
// unparsed unknown for Team review, never a missing constraint; a Python
// resource script is identified; the production packaging entry carries the
// declared Linux x64 platform constraint while the frontend entry does not.
func TestResolvePnpmGradlePythonAndPlatform(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version":                                  "26.13.0\n",
		"package.json":                                   `{"packageManager":"pnpm@10.34.10"}`,
		"pnpm-lock.yaml":                                 "lockfileVersion: 9\n",
		"apps/web-admin-dashboard/package.json":          `{"scripts":{"typecheck":"tsc -b"}}`,
		"apps/web-admin-dashboard/pnpm-lock.yaml":        "lockfileVersion: 9\n",
		"scripts/prepare-poster-fonts.py":                "print('split fonts')\n",
		"apps/mamamate-dsh-host/package.json":            `{"engines":{"node":"26.13.0","os":["linux"],"cpu":["x64"]}}`,
		"apps/mamamate-dsh-host/deploy/pack_runtime.mjs": "console.log('pack')\n",
	}}
	s := Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"pnpm", "typecheck"}, Dir: "apps/web-admin-dashboard"},
		{Index: 1, Argv: []string{"gradle", "test"}, Dir: "apps/server"},
		{Index: 2, Argv: []string{"python3", "scripts/prepare-poster-fonts.py"}, Dir: "."},
		{Index: 3, Argv: []string{"node", "deploy/pack_runtime.mjs"}, Dir: "apps/mamamate-dsh-host"},
	})

	wantFact(t, s, Fact{Kind: FactHard, Tool: "pnpm", Constraint: "10.34.10",
		Origin: Origin{File: "package.json", Entry: 0}})
	// Gradle-style dynamic entry: unknown unparsed, never a failed hard
	// constraint, left for the Team's in-copy review.
	var unparsed *Unknown
	for i := range s.Unknowns {
		if s.Unknowns[i].Cause == UnknownUnparsed && s.Unknowns[i].Tool == "gradle" {
			unparsed = &s.Unknowns[i]
		}
	}
	if unparsed == nil || unparsed.Origin.Entry != 1 {
		t.Fatalf("gradle unknown: %+v (all %+v)", unparsed, s.Unknowns)
	}
	// The Python resource script is a statically traceable tool requirement.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "python", Constraint: "python3",
		Origin: Origin{Entry: 2}})
	// Platform hard conditions only on the packaging entry that declares
	// them, not on the frontend entry.
	var plat []Fact
	for _, f := range s.Facts {
		if f.Tool == "platform" {
			plat = append(plat, f)
		}
	}
	if len(plat) != 2 {
		t.Fatalf("want two platform facts, got %+v", plat)
	}
	for _, f := range plat {
		if f.Origin.Entry != 3 || f.Origin.File != "apps/mamamate-dsh-host/package.json" {
			t.Fatalf("platform fact provenance: %+v", f)
		}
	}
}

// Acceptance 3: after modifying a version file, a command, a work directory,
// or with a missing/truncated/failed read, Resolve re-derives: unknowns stay
// unknowns (never misreported as missing hard constraints) and conflicts
// keep every source with its file and entry.
func TestResolveReDerivesAfterChangesAndKeepsUnknowns(t *testing.T) {
	ctx := context.Background()
	files := map[string]string{
		".node-version":              "26.13.0\n",
		"apps/web/package.json":      `{"engines":{"node":">=22"}}`,
		"apps/web/package-lock.json": `{"lockfileVersion":3}`,
	}

	// Conflict: same step, same tool, two hard exact pins that provably
	// have an empty intersection. Every source keeps its file and entry.
	provably := map[string]string{
		".node-version":         "24.4.0\n",
		"apps/web/package.json": `{"engines":{"node":"26.13.0"}}`,
	}
	s := Resolve(ctx, &mapReader{files: provably}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	if len(s.Conflicts) != 1 || len(s.Conflicts[0].Facts) != 2 {
		t.Fatalf("conflict: %+v", s.Conflicts)
	}
	cf := s.Conflicts[0]
	if cf.Facts[0].Origin.File == cf.Facts[1].Origin.File {
		t.Fatalf("conflict facts must keep distinct origins: %+v", cf)
	}

	// Not a conflict: an exact pin inside a range — the intersection is
	// provably non-empty, so both facts stay and no conflict is declared.
	rangeFiles := map[string]string{
		".node-version":              "26.13.0\n",
		"apps/web/package.json":      `{"engines":{"node":">=22"}}`,
		"apps/web/package-lock.json": `{"lockfileVersion":3}`,
	}
	s = Resolve(ctx, &mapReader{files: rangeFiles}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("non-empty intersection must not conflict: %+v", s.Conflicts)
	}
	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "26.13.0",
		Origin: Origin{File: ".node-version", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: ">=22",
		Origin: Origin{File: "apps/web/package.json", Entry: 0}})

	// Not a conflict: a lock-file existence fact is a different dimension
	// from a version pin and is never compared against one. The real
	// MamaMate case: pnpm 10.34.10 (packageManager) plus pnpm-lock.yaml
	// both hold with no conflict verdict.
	pnpmFiles := map[string]string{
		"package.json":   `{"packageManager":"pnpm@10.34.10"}`,
		"pnpm-lock.yaml": "lockfileVersion: 9\n",
	}
	s = Resolve(ctx, &mapReader{files: pnpmFiles}, []Entry{
		{Index: 0, Argv: []string{"pnpm", "typecheck"}, Dir: "."},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("lockfile must not conflict with version pin: %+v", s.Conflicts)
	}
	wantFact(t, s, Fact{Kind: FactHard, Tool: "pnpm", Constraint: "10.34.10",
		Origin: Origin{File: "package.json", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "pnpm", Constraint: "lockfile pnpm-lock.yaml",
		Origin: Origin{File: "pnpm-lock.yaml", Entry: 0}})

	// Version file modified: re-derive picks up the new constraint.
	files[".node-version"] = "24.4.0\n"
	s = Resolve(ctx, &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "24.4.0",
		Origin: Origin{File: ".node-version", Entry: 0}})
	for _, f := range s.Facts {
		if f.Constraint == "26.13.0" {
			t.Fatalf("stale constraint after version change: %+v", s.Facts)
		}
	}

	// Lock file removed: unknown missing, not a failed hard constraint.
	delete(files, "apps/web/package-lock.json")
	s = Resolve(ctx, &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	found := false
	for _, u := range unknownsFor(s, UnknownMissing) {
		if u.Tool == "npm" && u.Origin.File == "apps/web/package-lock.json" && u.Origin.Entry == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing lock unknown: %+v", s.Unknowns)
	}

	// Truncated read: unknown truncated, not missing, no fact.
	tr := &mapReader{
		files:     map[string]string{".node-version": "26."},
		truncated: map[string]bool{".node-version": true},
	}
	s = Resolve(ctx, tr, []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "."}})
	if len(s.Facts) != 0 {
		t.Fatalf("truncated read must not yield a fact: %+v", s.Facts)
	}
	var trunc *Unknown
	for i := range s.Unknowns {
		if s.Unknowns[i].Cause == UnknownTruncated {
			trunc = &s.Unknowns[i]
		}
	}
	if trunc == nil || trunc.Origin.File != ".node-version" || trunc.Origin.Entry != 0 {
		t.Fatalf("truncated unknown: %+v", s.Unknowns)
	}

	// Read error: unknowns with cause error, and Resolve itself returns no
	// error — the failure stays in the snapshot, fail-open.
	s = Resolve(ctx, errReader{err: fmt.Errorf("boom")}, []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "."}})
	if len(unknownsFor(s, UnknownError)) == 0 {
		t.Fatalf("error unknown: %+v", s.Unknowns)
	}

	// Work directory change moves the lock expectation to the new subtree.
	files["apps/web/package.json"] = `{}`
	files["apps/admin/package.json"] = `{}`
	s = Resolve(ctx, &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/admin"},
	})
	noFactTool(t, s, "npm") // no lock reachable from apps/admin
	found = false
	for _, u := range unknownsFor(s, UnknownMissing) {
		if u.Tool == "npm" && u.Origin.File == "apps/admin/package-lock.json" {
			found = true
		}
	}
	if !found {
		t.Fatalf("work-dir change unknown: %+v", s.Unknowns)
	}
}

// Unselected entries must not contribute: the resolver reads only files
// reachable from the selected argv and directories.
func TestResolveIgnoresUnselectedSources(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version":              "26.13.0\n",
		"apps/web/package.json":      `{}`,
		"apps/web/package-lock.json": `{}`,
		"apps/other/package.json":    `{"engines":{"os":["win32"]}}`,
		".github/workflows/ci.yml":   "runs-on: ubuntu-latest\nnode-version: 22\n",
	}}
	s := Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	noFactTool(t, s, "platform")
	for _, f := range s.Facts {
		if f.Kind == FactCIExample || f.Origin.File == ".github/workflows/ci.yml" {
			t.Fatalf("unselected source produced a fact: %+v", f)
		}
	}
}

// Missing version file: an unknown missing, never a hard fact.
func TestResolveMissingNodeVersionIsUnknown(t *testing.T) {
	r := &mapReader{files: map[string]string{"package-lock.json": `{}`}}
	s := Resolve(context.Background(), r, []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "."}})
	found := false
	for _, u := range unknownsFor(s, UnknownMissing) {
		if u.Tool == "node" && u.Origin.File == ".node-version" && u.Origin.Entry == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing node-version unknown: %+v", s.Unknowns)
	}
}

// Regression: sh -c with the deterministic `cd <literal> && <tool>` form
// resolves the subcommand in the named sub-directory; a dynamic command
// string stays unknown. Real-shape case: root-configured argv running the
// web sub-directory install.
func TestResolveShDashCLiteralCd(t *testing.T) {
	files := map[string]string{
		".node-version":              "26.13.0\n",
		"apps/web/package-lock.json": `{"lockfileVersion":3}`,
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"sh", "-c", "cd apps/web && npm ci --no-fund --no-audit"}, Dir: "."},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "26.13.0",
		Origin: Origin{File: ".node-version", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "npm", Constraint: "lockfile apps/web/package-lock.json",
		Origin: Origin{File: "apps/web/package-lock.json", Entry: 0}})
	for _, u := range s.Unknowns {
		if u.Tool == "-c" {
			t.Fatalf("deterministic sh -c must parse, got unknown %+v", s.Unknowns)
		}
	}

	// Dynamic command: variables and chaining leave the cwd unknown.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"sh", "-c", "cd $1 && npm ci"}, Dir: "."},
	})
	found := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownUnparsed && u.Tool == "-c" && u.Origin.Entry == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("dynamic sh -c must stay unparsed, got %+v", s.Unknowns)
	}
	noFactTool(t, s, "npm")
}

// Regression: a traced shell script shifts its working directory on
// unambiguous cd lines only — the `cd "$(dirname "$0")"` script-dir idiom
// and a plain literal path. A dynamic cd leaves the cwd unknown and the
// later commands derive no directory-relative facts.
func TestResolveScriptCdDirectoryTracking(t *testing.T) {
	build := `#!/bin/sh
set -e
cd "$(dirname "$0")"
cd web
npm ci --no-fund --no-audit
go build ./cmd/x
`
	files := map[string]string{
		".node-version":              "26.13.0\n",
		"apps/go.mod":                "module x\n\ngo 1.27.4\n",
		"apps/build.sh":              build,
		"apps/web/package-lock.json": `{"lockfileVersion":3}`,
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
	})
	// npm ci runs in apps/web: the web sub-directory lock is the measured
	// difference — it is expected there, not at apps/ or the root.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "npm", Constraint: "lockfile apps/web/package-lock.json",
		Origin: Origin{File: "apps/web/package-lock.json", Entry: 0}})
	// go build from apps/web resolves the nearest ancestor go.mod.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 0}})

	// Dynamic cd: cwd unknown, no directory-relative facts.
	files["apps/build.sh"] = "#!/bin/sh\ncd \"$DIR\" && npm ci\n"
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
	})
	found := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownUnparsed && u.Tool == "cwd" {
			found = true
		}
	}
	if !found {
		t.Fatalf("dynamic cd must leave cwd unknown, got %+v", s.Unknowns)
	}
	noFactTool(t, s, "npm")
}

// Regression: a .mjs entry script is branch-aware only for the simple
// `command === "literal"` guard matched by the entry's first extra argv
// token. A direct process.platform/process.arch !== check inside the
// matched branch is a hard platform constraint; other branches (install,
// frontend) do not inherit it, and an unmatched selection stays unknown.
func TestResolveJSBranchGuardPlatform(t *testing.T) {
	script := `import fs from "node:fs";
const command = process.argv[2];
if (command === "verify") {
  console.log(JSON.stringify(await verifyRuntime()));
} else if (command === "package") {
  if (process.platform !== "linux" || process.arch !== "x64")
    throw Error("must be linux x64");
  await exec("python3", ["deploy/pack_runtime.py"]);
} else if (command === "install") {
  await exec("node", ["setup.mjs"]);
}
`
	files := map[string]string{
		".node-version":             "26.13.0\n",
		"tools/runtime-control.mjs": script,
		"runtime-control.mjs":       script,
	}
	// packaging entry selects "package": platform hard facts from the
	// script guard itself, plus the python invocation it performs.
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tools/runtime-control.mjs", "package", "/tmp/x.tar.gz"}, Dir: "."},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=linux",
		Origin: Origin{File: "tools/runtime-control.mjs", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "cpu=x64",
		Origin: Origin{File: "tools/runtime-control.mjs", Entry: 0}})

	// install entry: same script, different selection — no platform fact
	// is inherited from the unreachable package branch.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "runtime-control.mjs", "install"}, Dir: "."},
	})
	noFactTool(t, s, "platform")

	// Unmatched selection: the branch dimension stays explicitly unknown.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "runtime-control.mjs", "other"}, Dir: "."},
	})
	found := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownUnparsed && u.Tool == "other" && u.Origin.Entry == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("unmatched branch must stay unparsed, got %+v", s.Unknowns)
	}
	noFactTool(t, s, "platform")
}

// Regression on the real MamaMate design-snapshot shape (aa4ea37, excerpts
// from the source-trace originals): the same entry dimension compares the
// packageManager pin and the matched lock as separate dimensions — no
// conflict; the runtime-control.mjs `command === "package"` branch carries
// the direct platform guard, install and the frontend entry do not; gradle
// stays an explicit unparsed unknown for the Team.
func TestResolveMamaMateSnapshotShape(t *testing.T) {
	// Lines quoted verbatim from the aa4ea37 runtime-control.mjs source
	// trace; surrounding lines are the same if/else-if chain shape.
	control := `const command = process.argv[2];
if (command === "verify-workspace") {
  await checkWorkspace(value);
} else if (command === "verify") {
  console.log(JSON.stringify(await verifyRuntime(value || runtimeRoot)));
} else if (command === "package") {
  if (process.platform !== "linux" || process.arch !== "x64")
    throw Error("Production DSH archive must be built on Linux x64");
  await exec("python3", [path.join(path.dirname(fileURLToPath(import.meta.url)), "deploy/pack_runtime.py")]);
} else if (command === "install") {
  await checkWorkspace(runtimeRoot);
}
`
	files := map[string]string{
		".node-version":             "26.13.0\n",
		"package.json":              `{"packageManager":"pnpm@10.34.10"}`,
		"pnpm-lock.yaml":            "lockfileVersion: 9\n",
		"tools/runtime-control.mjs": control,
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"pnpm", "typecheck"}, Dir: "apps/web-admin-dashboard"},
		{Index: 1, Argv: []string{"./gradlew", "test"}, Dir: "apps/server"},
		{Index: 2, Argv: []string{"node", "tools/runtime-control.mjs", "package", "/tmp/x.tar.gz"}, Dir: "."},
		{Index: 3, Argv: []string{"node", "runtime-control.mjs", "install"}, Dir: "apps/mamamate-dsh-host"},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("pnpm pin and lockfile are different dimensions, got conflict: %+v", s.Conflicts)
	}
	// Entry 0: workspace-root pnpm pin (pnpm/corepack workspace semantics)
	// plus the pnpm lock, both hard, no conflict between them.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "pnpm", Constraint: "10.34.10",
		Origin: Origin{File: "package.json", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "pnpm", Constraint: "lockfile pnpm-lock.yaml",
		Origin: Origin{File: "pnpm-lock.yaml", Entry: 0}})
	// Entry 2 selects the package branch: the direct platform guard is a
	// hard constraint from the script itself; entry 3 (install) gets none.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=linux",
		Origin: Origin{File: "tools/runtime-control.mjs", Entry: 2}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "cpu=x64",
		Origin: Origin{File: "tools/runtime-control.mjs", Entry: 2}})
	for _, f := range s.Facts {
		if f.Tool == "platform" && f.Origin.Entry == 3 {
			t.Fatalf("install entry must not inherit package-branch platform: %+v", s.Facts)
		}
	}
	// gradle is dynamic: unparsed unknown, left for Team review, never a
	// failed hard constraint.
	found := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownUnparsed && u.Tool == "gradlew" && u.Origin.Entry == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("gradlew must stay unparsed, got %+v", s.Unknowns)
	}
}

// Regression from the confirmed real originals (commit 226109e9 of this
// repository): the ClickVibe design snapshot's four entries resolved
// against the verbatim apps/build.sh and the real declared files must
// reproduce the recorded snapshot — the web sub-directory npm lock, the
// apps/go.mod go pin, the .node-version node pin on every node-reaching
// entry, the dynamic sh -c kept as an unparsed unknown, the root npm ci
// missing its lock, and no conflicts (root packageManager pnpm@12.4.1
// never overrides an npm entry).
func TestResolveClickVibeOriginals226109e9(t *testing.T) {
	// Verbatim apps/build.sh at 226109e9 (verified with git show).
	build := `#!/bin/sh
set -eu
cd "$(dirname "$0")"
dest=${1:-./dist}
mkdir -p "$dest"
names="clickvibe-runner clickvibe-server clickvibe-intake clickvibe-backup"
suffix=
if [ "${GOOS-}" = windows ]; then
  suffix=.exe
fi
if [ "${CV_SKIP_WEB_BUILD-}" != 1 ]; then
  (
    cd web
    npm ci --no-fund --no-audit
    npm run build
  )
fi
version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
for name in $names; do
  go build -trimpath -ldflags="-s -w -X github.com/ai-daming/clickvibe/apps/internal/buildinfo.Version=$version" -o "$dest/$name$suffix.new" "./cmd/$name"
done
for name in $names; do
  mv -f "$dest/$name$suffix.new" "$dest/$name$suffix"
done
`
	files := map[string]string{
		".node-version":              "26.13.0\n",
		"package.json":               "{\n  \"private\": true,\n  \"packageManager\": \"pnpm@12.4.1\"\n}\n",
		"apps/build.sh":              build,
		"apps/go.mod":                "module github.com/ai-daming/clickvibe/apps\n\ngo 1.27.4\n",
		"apps/web/package.json":      "{\n  \"name\": \"clickvibe-web\",\n  \"private\": true,\n  \"version\": \"0.0.0\",\n  \"type\": \"module\"\n}\n",
		"apps/web/package-lock.json": "{\n  \"name\": \"clickvibe-web\",\n  \"lockfileVersion\": 3\n}\n",
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci", "--no-fund", "--no-audit"}, Dir: "apps/web"},
		{Index: 1, Argv: []string{"./build.sh"}, Dir: "apps"},
		{Index: 2, Argv: []string{"sh", "-c", "cd apps/web && npm ci --no-fund --no-audit"}, Dir: "."},
		{Index: 3, Argv: []string{"npm", "ci", "--no-fund", "--no-audit"}, Dir: "."},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("real originals must have no conflicts, got %+v", s.Conflicts)
	}
	for _, want := range []Fact{
		{Kind: FactHard, Tool: "node", Constraint: "26.13.0", Origin: Origin{File: ".node-version", Entry: 0}},
		{Kind: FactHard, Tool: "npm", Constraint: "lockfile apps/web/package-lock.json", Origin: Origin{File: "apps/web/package-lock.json", Entry: 0}},
		{Kind: FactHard, Tool: "node", Constraint: "26.13.0", Origin: Origin{File: ".node-version", Entry: 1}},
		{Kind: FactHard, Tool: "go", Constraint: "1.27.4", Origin: Origin{File: "apps/go.mod", Entry: 1}},
		{Kind: FactHard, Tool: "npm", Constraint: "lockfile apps/web/package-lock.json", Origin: Origin{File: "apps/web/package-lock.json", Entry: 1}},
		{Kind: FactHard, Tool: "node", Constraint: "26.13.0", Origin: Origin{File: ".node-version", Entry: 2}},
		{Kind: FactHard, Tool: "npm", Constraint: "lockfile apps/web/package-lock.json", Origin: Origin{File: "apps/web/package-lock.json", Entry: 2}},
		{Kind: FactHard, Tool: "node", Constraint: "26.13.0", Origin: Origin{File: ".node-version", Entry: 3}},
	} {
		wantFact(t, s, want)
	}
	// The root pnpm declaration must not constrain any npm entry.
	for _, f := range s.Facts {
		if f.Tool == "pnpm" {
			t.Fatalf("root pnpm packageManager leaked into npm entries: %+v", s.Facts)
		}
	}
	// The sh -c deterministic form now parses — no -c unknown; entry 3's
	// missing root lockfile is a missing unknown, not a failure.
	for _, u := range s.Unknowns {
		if u.Tool == "-c" {
			t.Fatalf("deterministic sh -c must parse, got unknown %+v", s.Unknowns)
		}
	}
	foundLock := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownMissing && u.Tool == "npm" && u.Origin.File == "package-lock.json" && u.Origin.Entry == 3 {
			foundLock = true
		}
	}
	if !foundLock {
		t.Fatalf("expected root lockfile missing unknown, got %+v", s.Unknowns)
	}
}

// Regression on dimension-separated conflict detection: two different
// exact os pins on the same step are a provably empty intersection and
// must conflict with both sources named; an os pin next to a cpu pin or
// next to a version pin is a different dimension and never conflicts.
func TestResolvePlatformDimensionConflicts(t *testing.T) {
	base := map[string]string{
		".node-version": "26.13.0\n",
	}
	mk := func(extra map[string]string) *mapReader {
		f := map[string]string{}
		for k, v := range base {
			f[k] = v
		}
		for k, v := range extra {
			f[k] = v
		}
		return &mapReader{files: f}
	}
	entry := []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"}}

	// Same os dimension, disjoint exact pins from two same-level sources
	// (the traced script's direct platform guard and the entry's nearest
	// package.json engines): conflict naming both files.
	script := `if (process.platform !== "win32")
  throw Error("windows only");
`
	files := map[string]string{
		".node-version":         "26.13.0\n",
		"apps/web/package.json": `{"engines":{"os":["linux"]}}`,
		"apps/web/tool.mjs":     script,
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tool.mjs", "run"}, Dir: "apps/web"},
	})
	if len(s.Conflicts) != 1 || len(s.Conflicts[0].Facts) != 2 {
		t.Fatalf("disjoint os pins must conflict, got %+v", s.Conflicts)
	}
	for _, f := range s.Conflicts[0].Facts {
		if f.Tool != "platform" || f.Origin.Entry != 0 {
			t.Fatalf("conflict must be same step same tool: %+v", s.Conflicts[0])
		}
	}

	// os next to cpu: different dimensions, facts stay, no conflict.
	s = Resolve(context.Background(), mk(map[string]string{
		"apps/web/package.json": `{"engines":{"os":["linux"],"cpu":["x64"]}}`,
	}), entry)
	if len(s.Conflicts) != 0 {
		t.Fatalf("os and cpu are different dimensions, got %+v", s.Conflicts)
	}

	// os pin next to a version pin: different dimensions, no conflict.
	s = Resolve(context.Background(), mk(map[string]string{
		"apps/web/package.json": `{"engines":{"node":"26.13.0","os":["linux"]}}`,
	}), entry)
	if len(s.Conflicts) != 0 {
		t.Fatalf("os and node version are different dimensions, got %+v", s.Conflicts)
	}
}

// Lead counterexample 1 (46f8e9a3, shell): the real build.sh changes the
// working directory only inside a subshell `( cd web && ... )`. A subshell
// boundary is local: after `)` the script continues in the caller's
// directory, so a later `go build` resolves the caller-directory go.mod
// (apps), never the subshell's apps/web/go.mod. A script invoked as an
// independent child inherits the caller's working directory; its own
// directory is selected only by a recognized cd (the script-dir idiom).
// A dynamic cd keeps the cwd unknown, and a subshell's unknown cwd never
// leaks across the `)` boundary.
func TestResolveShellSubshellBoundary(t *testing.T) {
	build := `#!/bin/sh
set -eu
cd "$(dirname "$0")"
(
  cd web
  npm ci --no-fund --no-audit
)
go build -o dist/x ./cmd/x
`
	files := map[string]string{
		"apps/build.sh":              build,
		"apps/go.mod":                "module x\n\ngo 1.27.4\n",
		"apps/web/go.mod":            "module y\n\ngo 1.26.0\n",
		"apps/web/.node-version":     "24.0.0\n",
		"apps/web/package-lock.json": `{"lockfileVersion":3}`,
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
	})
	// After the subshell closes, go build runs in apps: the caller
	// directory go.mod is the constraint, not the subshell's web one.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 0}})
	for _, f := range s.Facts {
		if f.Origin.File == "apps/web/go.mod" {
			t.Fatalf("subshell cd web leaked past the ) boundary: %+v", s.Facts)
		}
	}
	// The npm ci inside the subshell resolves in apps/web: web's own
	// .node-version and npm lock apply there.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "24.0.0",
		Origin: Origin{File: "apps/web/.node-version", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "npm", Constraint: "lockfile apps/web/package-lock.json",
		Origin: Origin{File: "apps/web/package-lock.json", Entry: 0}})

	// An independent child script inherits the caller's working directory;
	// its own directory is selected only by a recognized cd.
	files["scripts/go.mod"] = "module z\n\ngo 1.22.0\n"
	files["scripts/plain.sh"] = "#!/bin/sh\ngo build ./cmd/x\n"
	files["scripts/idiom.sh"] = "#!/bin/sh\ncd \"$(dirname \"$0\")\"\ngo build ./cmd/x\n"
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"sh", "scripts/plain.sh"}, Dir: "apps"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 0}})
	for _, f := range s.Facts {
		if f.Origin.File == "scripts/go.mod" {
			t.Fatalf("child script must inherit the caller directory, not its own: %+v", s.Facts)
		}
	}
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"sh", "scripts/idiom.sh"}, Dir: "apps"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.22.0",
		Origin: Origin{File: "scripts/go.mod", Entry: 0}})

	// A dynamic cd inside a subshell leaves the cwd unknown; the unknown
	// never leaks past the `)` boundary — the later go build is again
	// measured in the caller directory.
	build = "#!/bin/sh\n(\n  cd \"$SOMEWHERE\"\n  npm ci\n)\ngo build -o dist/x ./cmd/x\n"
	files["apps/build.sh"] = build
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
	})
	noFactTool(t, s, "npm")
	noFactTool(t, s, "node")
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 0}})
}

// Lead counterexample 2 (46f8e9a3, js): a process.platform comparison
// yields a hard Linux condition only when mismatch provably terminates
// (throw / process.exit) inside the branch selected by the entry's argv.
// A non-terminating comparison (console.warn) never produces a hard
// condition — it stays an explicit unknown; the plain install command of
// the real runtime-control script carries no production platform limit.
func TestResolveJSTerminationRequired(t *testing.T) {
	script := `const command = process.argv[2];
if (command === "package") {
  if (process.platform !== "linux" || process.arch !== "x64")
    throw Error("Production DSH archive must be built on Linux x64");
  await exec("python3", ["deploy/pack_runtime.py"]);
} else if (command === "install") {
  if (process.platform !== "linux")
    console.warn("unverified host platform, continuing");
  await checkWorkspace(runtimeRoot);
} else if (command === "audit") {
  if (process.platform !== allowedOS)
    process.exit(1);
}
`
	files := map[string]string{
		".node-version":     "26.13.0\n",
		"tools/control.mjs": script,
	}
	// package: the guard terminates on mismatch — hard platform facts.
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tools/control.mjs", "package"}, Dir: "."},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=linux",
		Origin: Origin{File: "tools/control.mjs", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "cpu=x64",
		Origin: Origin{File: "tools/control.mjs", Entry: 0}})

	// install: the comparison only warns — never a hard condition, and
	// the unprovable termination is recorded as an explicit unknown.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tools/control.mjs", "install"}, Dir: "."},
	})
	for _, f := range s.Facts {
		if f.Tool == "platform" && f.Kind == FactHard {
			t.Fatalf("non-terminating comparison must not be a hard condition: %+v", s.Facts)
		}
	}
	found := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownUnparsed && u.Tool == "platform" && u.Origin.File == "tools/control.mjs" && u.Origin.Entry == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("non-terminating platform comparison must stay an unknown, got %+v", s.Unknowns)
	}

	// audit: the comparison is against a variable, not a literal — the
	// constraint cannot be determined, so it stays unknown, not hard.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tools/control.mjs", "audit"}, Dir: "."},
	})
	noFactTool(t, s, "platform")
}

// Lead counterexamples (ceb0dca5 lead verification, TestLead1020HardEvidence):
// four shapes whose platform condition cannot be proven from the entry must
// not produce hard platform facts. Each subtest failed against the pre-fix
// resolver (see artifacts/1020-f1-narrow-before-ea1eb7b7.log) and passes
// after narrowing to provable recognition. The positive — the real MamaMate
// runtime-control.mjs package guard (|| of both comparisons, next-line
// throw, argv-bound selector) — stays hard, install/typecheck stay free of
// platform facts, and a top-level guard after unmatched branches still
// applies (scope restored).
func TestResolveJSUnprovenPlatformGuards(t *testing.T) {
	entry := func(script string) Snapshot {
		files := map[string]string{
			".node-version":     "26.13.0\n",
			"tools/control.mjs": script,
		}
		return Resolve(context.Background(), &mapReader{files: files}, []Entry{
			{Index: 0, Argv: []string{"node", "tools/control.mjs", "package"}, Dir: "."},
		})
	}

	t.Run("arbitrary-selector-not-argv", func(t *testing.T) {
		// The guard variable is not bound to process.argv, so no argv token
		// can prove the branch selected — the guard is not an entry condition.
		s := entry(`const mode = detectMode();
if (mode === "package") {
  if (process.platform !== "linux") throw Error("linux only");
}
`)
		noFactTool(t, s, "platform")
	})

	t.Run("unrelated-next-throw", func(t *testing.T) {
		// The guard's consequence is the same-line console.warn; the throw on
		// the next line is a separate top-level statement of the selected
		// branch, not the guard's mismatch termination.
		s := entry(`const command = process.argv[2];
if (command === "package") {
  if (process.platform !== "linux") console.warn("unverified host platform, continuing");
  throw Error("package requires an explicit archive path");
}
`)
		noFactTool(t, s, "platform")
	})

	t.Run("guard-conjunction", func(t *testing.T) {
		// With && the mismatch termination fires only when both comparisons
		// fail; neither os nor cpu alone is provably hard. Only an || guard
		// (the real MamaMate package shape) proves each dimension.
		s := entry(`const command = process.argv[2];
if (command === "package") {
  if (process.platform !== "linux" && process.arch !== "x64") throw Error("unsupported host");
}
`)
		noFactTool(t, s, "platform")
	})

	t.Run("uninvoked-function", func(t *testing.T) {
		// The guard lives inside a function the entry never provably calls;
		// static tracing must not treat its body as entry control flow.
		s := entry(`function buildArchive() {
  if (process.platform !== "linux") throw Error("linux only");
}
const command = process.argv[2];
if (command === "package") {
  console.log("packaging");
}
`)
		noFactTool(t, s, "platform")
	})

	t.Run("positive-real-shape-and-scope-restore", func(t *testing.T) {
		// The real MamaMate package branch (|| guard, next-line throw) is
		// hard on both dimensions; an unmatched earlier branch does not leak,
		// and a top-level guard after the chain still applies (scope restored
		// on branch exit).
		s := entry(`const command = process.argv[2];
if (command === "install") {
  await checkWorkspace(runtimeRoot);
} else if (command === "package") {
  if (process.platform !== "linux" || process.arch !== "x64")
    throw Error("Production DSH archive must be built on Linux x64");
  await exec("python3", ["deploy/pack_runtime.py"]);
}
if (process.platform !== "linux") throw Error("all commands need linux");
`)
		wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=linux",
			Origin: Origin{File: "tools/control.mjs", Entry: 0}})
		wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "cpu=x64",
			Origin: Origin{File: "tools/control.mjs", Entry: 0}})
		// install argv on the same script: no package-branch platform facts,
		// but the top-level guard still applies — branch exit restored scope.
		files := map[string]string{
			".node-version": "26.13.0\n",
			"tools/control.mjs": `const command = process.argv[2];
if (command === "install") {
  if (process.platform !== "win32") console.warn("unverified host, continuing");
} else if (command === "package") {
  if (process.platform !== "linux") throw Error("linux only");
}
if (process.platform !== "linux") throw Error("all commands need linux");
`,
		}
		s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
			{Index: 0, Argv: []string{"node", "tools/control.mjs", "install"}, Dir: "."},
		})
		for _, f := range s.Facts {
			if f.Tool == "platform" && f.Constraint != "os=linux" {
				t.Fatalf("unselected package branch leaked or warn became hard: %+v", s.Facts)
			}
		}
		wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=linux",
			Origin: Origin{File: "tools/control.mjs", Entry: 0}})
	})
}

// Lead counterexample 3 (46f8e9a3, version): .node-version 26.13.0 and
// engines.node >=27 on the same step are a provably empty intersection
// (26.13.0 does not satisfy >=27) and must conflict with both sources
// named. A satisfied range is no conflict. engines os/cpu lists are sets:
// their elements must not become mutually exclusive hard pins, and a
// disjoint set pair conflicts while a subset pair and an exclusion list
// keep the facts without a conflict verdict.
func TestResolveVersionRangeAndSetConflicts(t *testing.T) {
	entry := []Entry{{Index: 0, Argv: []string{"node", "--version"}, Dir: "."}}

	// 26.13.0 vs >=27: provably disjoint — conflict naming both sources.
	s := Resolve(context.Background(), &mapReader{files: map[string]string{
		".node-version": "26.13.0\n",
		"package.json":  `{"engines":{"node":">=27"}}`,
	}}, entry)
	if len(s.Conflicts) != 1 || len(s.Conflicts[0].Facts) != 2 {
		t.Fatalf("26.13.0 vs >=27 must conflict, got %+v", s.Conflicts)
	}
	note := s.Conflicts[0].Note
	if !strings.Contains(note, ".node-version") || !strings.Contains(note, "package.json") {
		t.Fatalf("conflict must name both sources, got %q", note)
	}

	// 26.13.0 satisfies >=26: facts stay, no conflict.
	s = Resolve(context.Background(), &mapReader{files: map[string]string{
		".node-version": "26.13.0\n",
		"package.json":  `{"engines":{"node":">=26"}}`,
	}}, entry)
	if len(s.Conflicts) != 0 {
		t.Fatalf("satisfied range must not conflict, got %+v", s.Conflicts)
	}

	// Two disjoint exact pins still conflict (existing behavior preserved).
	s = Resolve(context.Background(), &mapReader{files: map[string]string{
		".node-version": "26.13.0\n",
		"package.json":  `{"engines":{"node":"27.0.0"}}`,
	}}, entry)
	if len(s.Conflicts) != 1 {
		t.Fatalf("two different exact pins must conflict, got %+v", s.Conflicts)
	}

	// A short compatibility line beside a longer exact pin on the same
	// line is a refinement, not a conflict (review finding F1).
	s = Resolve(context.Background(), &mapReader{files: map[string]string{
		".node-version": "22\n",
		"package.json":  `{"engines":{"node":"22.14.0"}}`,
	}}, entry)
	if len(s.Conflicts) != 0 {
		t.Fatalf("line 22 beside exact 22.14.0 must not conflict, got %+v", s.Conflicts)
	}
	s = Resolve(context.Background(), &mapReader{files: map[string]string{
		".node-version": "22.14\n",
		"package.json":  `{"engines":{"node":"22.14.0"}}`,
	}}, entry)
	if len(s.Conflicts) != 0 {
		t.Fatalf("line 22.14 beside exact 22.14.0 must not conflict, got %+v", s.Conflicts)
	}
	// Lines on different minors remain a provable conflict.
	s = Resolve(context.Background(), &mapReader{files: map[string]string{
		".node-version": "22\n",
		"package.json":  `{"engines":{"node":"24.4.0"}}`,
	}}, entry)
	if len(s.Conflicts) != 1 {
		t.Fatalf("line 22 beside exact 24.4.0 must conflict, got %+v", s.Conflicts)
	}

	// An engines os/cpu list is one set-valued fact, not several mutually
	// exclusive pins, and never conflicts with itself.
	s = Resolve(context.Background(), &mapReader{files: map[string]string{
		".node-version": "26.13.0\n",
		"package.json":  `{"engines":{"os":["linux","darwin"],"cpu":["x64","arm64"]}}`,
	}}, entry)
	if len(s.Conflicts) != 0 {
		t.Fatalf("list elements must not become mutually exclusive pins, got %+v", s.Conflicts)
	}
	platform := 0
	for _, f := range s.Facts {
		if f.Tool == "platform" {
			platform++
		}
	}
	if platform != 2 {
		t.Fatalf("an os list and a cpu list are two facts, got %d: %+v", platform, s.Facts)
	}

	// Disjoint set vs exact pin from a terminating script guard: conflict.
	guard := `if (process.platform !== "win32")
  throw Error("windows only");
`
	files := map[string]string{
		".node-version": "26.13.0\n",
		"package.json":  `{"engines":{"os":["linux","darwin"]}}`,
		"tool.mjs":      guard,
	}
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tool.mjs", "run"}, Dir: "."},
	})
	if len(s.Conflicts) != 1 || len(s.Conflicts[0].Facts) != 2 {
		t.Fatalf("disjoint os set vs pin must conflict, got %+v", s.Conflicts)
	}

	// Overlapping set vs pin: no provable conflict.
	files["package.json"] = `{"engines":{"os":["linux","darwin"]}}`
	files["tool.mjs"] = `if (process.platform !== "linux")
  throw Error("linux only");
`
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tool.mjs", "run"}, Dir: "."},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("overlapping os set and pin must not conflict, got %+v", s.Conflicts)
	}

	// An exclusion list never produces a provable conflict verdict.
	files["package.json"] = `{"engines":{"os":["!win32"]}}`
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tool.mjs", "run"}, Dir: "."},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("exclusion list must not produce a conflict verdict, got %+v", s.Conflicts)
	}
	if len(s.Facts) == 0 {
		t.Fatalf("exclusion list fact must still be recorded: %+v", s.Facts)
	}
}

// The actual MamaMate aa4ea37 entry point: the Lead-supplied verbatim
// excerpt of apps/mamamate-dsh-host/runtime-control.mjs (see
// acceptance/1020-aa4ea37-runtime-entry.txt). The selector is a
// destructured binding `const [command, value, expectedFile] =
// process.argv.slice(2)`, all branching lives inside `async function
// main()`, and the file executes it via the run-as-main idiom
// `main().catch(...)`. The `package` command carries the production
// platform guard (|| + next-line throw) — hard os=linux cpu=x64; the
// `install` command carries no platform constraint. The selector variable
// must not stay an unparsed unknown once provably argv-bound.
func TestResolveMamaMateVerbatimEntry(t *testing.T) {
	// Verbatim entry-point excerpt (acceptance/1020-aa4ea37-runtime-entry.txt).
	verbatim := `async function main() {
  const [command, value, expectedFile] = process.argv.slice(2);
  if (command === "install") {
    if (process.versions.node !== contract.nodeVersion)
      throw Error("Install with pinned Node " + contract.nodeVersion);
    const { stdout } = await exec("python3", [
      path.join(runtimeDir, "../deploy/prepare_runtime.py"),
      process.execPath, process.platform + "-" + process.arch,
    ], { maxBuffer: 8 * 1024 * 1024 });
    process.stdout.write(stdout);
  } else if (command === "prepare") {
    await checkWorkspace(value);
    await patchRuntime(value, true);
    await fs.mkdir(path.join(value, "bin"));
    await fs.copyFile(process.execPath, path.join(value, "bin/node"));
    await fs.chmod(path.join(value, "bin/node"), 0o755);
    await fs.writeFile(
      path.join(value, "bin/dsh"),
      '#!/bin/sh\nDIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)\nexec "$DIR/node" "$DIR/../node_modules/@deepseek-ai/dsh/lib/bin.js" "$@"\n',
      { mode: 0o755 },
    );
    console.log(JSON.stringify(await verifyRuntime(value)));
  } else if (command === "verify-workspace") {
    await checkWorkspace(value);
    console.log(JSON.stringify(await verifyRuntime(value)));
  } else if (command === "verify") {
    const expected = expectedFile
      ? JSON.parse(await fs.readFile(expectedFile, "utf8"))
      : contract;
    console.log(
      JSON.stringify(await verifyRuntime(value || runtimeRoot, expected)),
    );
  } else if (command === "package") {
    if (process.platform !== "linux" || process.arch !== "x64")
      throw Error("Production DSH archive must be built on Linux x64");
    await checkWorkspace(runtimeRoot);
    await verifyRuntime();
    if (!value) throw Error("Archive path required");
    await exec(
      "python3",
      [
        path.join(
          path.dirname(fileURLToPath(import.meta.url)),
          "deploy/pack_runtime.py",
        ),
        runtimeRoot,
        path.resolve(value),
      ],
      { maxBuffer: 1024 * 1024 },
    );
    console.log(
      createHash("sha256")
        .update(await fs.readFile(path.resolve(value)))
        .digest("hex"),
    );
  } else
    throw Error(
      "Usage: runtime-control.mjs install|verify [runtime] [contract]|package <archive>",
    );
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
	files := map[string]string{
		".node-version": "26.13.0\n",
		"apps/mamamate-dsh-host/runtime-control.mjs": verbatim,
	}

	// package: the actual production packaging entry — the platform guard
	// is provably selected and provably terminating: hard on both dims.
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "apps/mamamate-dsh-host/runtime-control.mjs", "package", "/tmp/mamamate-dsh-runtime.tar.gz"}, Dir: "."},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=linux",
		Origin: Origin{File: "apps/mamamate-dsh-host/runtime-control.mjs", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "platform", Constraint: "cpu=x64",
		Origin: Origin{File: "apps/mamamate-dsh-host/runtime-control.mjs", Entry: 0}})
	// The selector is provably argv-bound — not an unparsed unknown.
	for _, u := range s.Unknowns {
		if u.Tool == "command" || u.Tool == "platform" {
			t.Fatalf("provably bound selector and terminating guard must not stay unknown: %+v", s.Unknowns)
		}
	}

	// install: the actual host-install entry — no production platform fact.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "runtime-control.mjs", "install"}, Dir: "apps/mamamate-dsh-host"},
	})
	for _, f := range s.Facts {
		if f.Tool == "platform" {
			t.Fatalf("install entry must carry no platform fact: %+v", s.Facts)
		}
	}
	for _, u := range s.Unknowns {
		if u.Tool == "command" {
			t.Fatalf("provably bound selector must not stay unknown: %+v", s.Unknowns)
		}
	}
}

// Structural guards for the platform-recognition shape, each a small
// verifiable form: only `if` guards with provably terminating literal
// comparisons produce hard platform facts.
func TestResolveJSPlatformGuardShape(t *testing.T) {
	resolve := func(script string) Snapshot {
		return Resolve(context.Background(), &mapReader{files: map[string]string{
			".node-version":     "26.13.0\n",
			"tools/control.mjs": script,
		}}, []Entry{
			{Index: 0, Argv: []string{"node", "tools/control.mjs", "package"}, Dir: "."},
		})
	}
	hasHardPlatform := func(s Snapshot) bool {
		for _, f := range s.Facts {
			if f.Kind == FactHard && f.Tool == "platform" {
				return true
			}
		}
		return false
	}
	hasPlatformUnknown := func(s Snapshot) bool {
		for _, u := range s.Unknowns {
			if u.Tool == "platform" {
				return true
			}
		}
		return false
	}

	t.Run("comparison-outside-if-not-a-guard", func(t *testing.T) {
		// A platform comparison outside an `if` guard is not a branch
		// condition — never a hard fact.
		s := resolve(`const command = process.argv[2];
if (command === "package") {
  console.assert(process.platform !== "linux", "host os");
}
`)
		if hasHardPlatform(s) {
			t.Fatalf("non-if comparison must not be hard: %+v", s.Facts)
		}
	})

	t.Run("conjunction-stays-explicit-unknown", func(t *testing.T) {
		// An && guard proves no single dimension; it must surface as an
		// explicit unknown, not silently vanish.
		s := resolve(`const command = process.argv[2];
if (command === "package") {
  if (process.platform !== "linux" && process.arch !== "x64") throw Error("unsupported host");
}
`)
		if hasHardPlatform(s) {
			t.Fatalf("&& guard must not be hard: %+v", s.Facts)
		}
		if !hasPlatformUnknown(s) {
			t.Fatalf("&& guard must stay an explicit unknown: %+v", s.Unknowns)
		}
	})

	t.Run("positive-comparison-stays-unknown", func(t *testing.T) {
		// A === comparison's meaning depends on surrounding control flow —
		// unprovable, so unknown, never hard.
		s := resolve(`const command = process.argv[2];
if (command === "package") {
  if (process.platform === "win32") throw Error("windows only");
}
`)
		if hasHardPlatform(s) {
			t.Fatalf("=== comparison must not be hard: %+v", s.Facts)
		}
		if !hasPlatformUnknown(s) {
			t.Fatalf("=== comparison must stay an explicit unknown: %+v", s.Unknowns)
		}
	})

	t.Run("binding-inside-uninvoked-function-unprovable", func(t *testing.T) {
		// An argv binding inside a function the entry never provably calls
		// is not a reachable binding: its guard stays unprovable.
		s := resolve(`function hidden() {
  const command = process.argv[2];
  if (command === "package") {
    if (process.platform !== "linux") throw Error("linux only");
  }
}
console.log("ready");
`)
		if hasHardPlatform(s) {
			t.Fatalf("unreachable binding must not prove a branch: %+v", s.Facts)
		}
	})
}
