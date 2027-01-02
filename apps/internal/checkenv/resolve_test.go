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
	// Gradle-style dynamic entry: static guessing retired (#1222) — it
	// yields no fact and no unparsed unknown noise, and never a failed
	// hard constraint. The entry runs as configured under the trusted
	// environment.
	for _, f := range s.Facts {
		if f.Origin.Entry == 1 {
			t.Fatalf("gradle entry must stay fact-free: %+v", f)
		}
	}
	for _, u := range s.Unknowns {
		if u.Origin.Entry == 1 {
			t.Fatalf("gradle entry must produce no unknown noise: %+v", u)
		}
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

	// Lock file removed: no fact and no unknown noise (#1222) — the file
	// was never a declaration of absence; npm itself reports the missing
	// lock at run time.
	delete(files, "apps/web/package-lock.json")
	s = Resolve(ctx, &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"},
	})
	noFactTool(t, s, "npm")
	for _, u := range s.Unknowns {
		if u.Origin.File == "apps/web/package-lock.json" {
			t.Fatalf("missing lock must produce no unknown: %+v", u)
		}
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

	// Work directory change moves the lock expectation to the new subtree:
	// no lock reachable from apps/admin means no npm fact and no unknown.
	files["apps/web/package.json"] = `{}`
	files["apps/admin/package.json"] = `{}`
	s = Resolve(ctx, &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/admin"},
	})
	noFactTool(t, s, "npm")
	for _, u := range s.Unknowns {
		if u.Origin.File == "apps/admin/package-lock.json" {
			t.Fatalf("work-dir change must produce no unknown: %+v", u)
		}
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

// Missing version file: no fact and no unknown noise (#1222) — the file
// was never declared, so guessing its absence is exactly the static noise
// this package no longer produces. The managed default release applies.
func TestResolveMissingNodeVersionYieldsNothing(t *testing.T) {
	r := &mapReader{files: map[string]string{}}
	s := Resolve(context.Background(), r, []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "."}})
	if len(s.Facts) != 0 || len(s.Unknowns) != 0 {
		t.Fatalf("missing version file must yield nothing, got facts %+v unknowns %+v", s.Facts, s.Unknowns)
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

	// Dynamic command: variables and chaining prove nothing statically —
	// no fact and no unparsed noise (#1222); the command runs as configured.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"sh", "-c", "cd $1 && npm ci"}, Dir: "."},
	})
	if len(s.Facts) != 0 || len(s.Unknowns) != 0 {
		t.Fatalf("dynamic sh -c must yield nothing, got facts %+v unknowns %+v", s.Facts, s.Unknowns)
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

	// Dynamic cd: no directory-relative facts and no unparsed noise
	// (#1222) — later commands run as configured.
	files["apps/build.sh"] = "#!/bin/sh\ncd \"$DIR\" && npm ci\n"
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
	})
	if len(s.Unknowns) != 0 {
		t.Fatalf("dynamic cd must produce no unknown noise, got %+v", s.Unknowns)
	}
	noFactTool(t, s, "npm")
}

// Regression: a .mjs entry script is branch-aware only for the simple
// `command === "literal"` guard matched by the entry's first extra argv
// token, so the matched branch's own tool invocations still trace
// deterministically. Script-source platform conditions are retired
// (#1222): no branch — matched or not — yields a platform fact or an
// unknown, and an unmatched selection stays silent.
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
	// packaging entry selects "package": the python invocation it performs
	// is a deterministic traced tool requirement, but the script's platform
	// guard yields no fact and no unknown (#1222).
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tools/runtime-control.mjs", "package", "/tmp/x.tar.gz"}, Dir: "."},
	})
	noFactTool(t, s, "platform")
	noFactTool(t, s, "python")
	for _, u := range s.Unknowns {
		if u.Tool == "platform" {
			t.Fatalf("script platform guard must produce no unknown: %+v", u)
		}
	}

	// install entry: same script, different selection — the package
	// branch's python invocation is not inherited, and no platform fact
	// or unknown appears.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "runtime-control.mjs", "install"}, Dir: "."},
	})
	noFactTool(t, s, "platform")
	noFactTool(t, s, "python")

	// Unmatched selection: no unknown noise (#1222) and no platform fact.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "runtime-control.mjs", "other"}, Dir: "."},
	})
	noFactTool(t, s, "platform")
	if len(s.Unknowns) != 0 {
		t.Fatalf("unmatched selection must stay silent, got %+v", s.Unknowns)
	}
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
	// Entry 2 selects the package branch: script-source platform guessing
	// is retired (#1222) — the guard yields no platform fact for any entry,
	// and entry 3 (install) inherits nothing.
	for _, f := range s.Facts {
		if f.Tool == "platform" {
			t.Fatalf("script-source platform facts must stay retired: %+v", s.Facts)
		}
	}
	if len(s.Unknowns) != 0 {
		t.Fatalf("gradlew and script branches must produce no unknown noise (#1222), got %+v", s.Unknowns)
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
	// missing root lockfile yields no fact and no unknown (#1222): the
	// check itself reports the missing lock at run time.
	for _, u := range s.Unknowns {
		if u.Tool == "-c" || u.Origin.Entry == 3 {
			t.Fatalf("deterministic sh -c must parse and a missing lock must stay silent, got unknown %+v", s.Unknowns)
		}
	}
}

// Regression on dimension-separated conflict detection: two different
// exact os pins on the same step are a provably empty intersection and
// must conflict with both sources named; an os pin next to a cpu pin or
// next to a version pin is a different dimension and never conflicts.
// With script-source platform guessing retired (#1222), both os sources
// are declared manifests: the entry's own nearest engines and the engines
// of a sub-directory the traced shell script provably cds into.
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

	// Same os dimension, disjoint exact pins from two manifest sources (the
	// entry's nearest package.json engines and the engines of a
	// sub-directory the traced shell script provably cds into): conflict
	// naming both files.
	files := map[string]string{
		".node-version":          "26.13.0\n",
		"package.json":           `{"engines":{"os":["linux"]}}`,
		"package-lock.json":      `{}`,
		"tool.sh":                "#!/bin/sh\nnpm ci\ncd tool\nnpm ci\n",
		"tool/package.json":      `{"engines":{"os":["win32"]}}`,
		"tool/package-lock.json": `{}`,
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"sh", "tool.sh"}, Dir: "."},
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

// Lead counterexample 2, migrated to #1222: a process.platform comparison
// in script source is no longer a constraint source at all. Whatever the
// consequence shape — a terminating throw, a console.warn continue, or a
// variable operand — the traced script yields no platform fact and no
// unknown: dispatch-time platform matching (#1022) reads only declared
// engines facts, and the entry runs as configured.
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
	for _, sel := range []string{"package", "install", "audit"} {
		s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
			{Index: 0, Argv: []string{"node", "tools/control.mjs", sel}, Dir: "."},
		})
		noFactTool(t, s, "platform")
		for _, u := range s.Unknowns {
			if u.Tool == "platform" {
				t.Fatalf("%s: script platform condition must produce no unknown: %+v", sel, u)
			}
		}
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "tools/control.mjs", "package"}, Dir: "."},
	})
	noFactTool(t, s, "platform")
}

// Lead counterexamples (ceb0dca5 lead verification), migrated to #1222:
// every shape that once narrowed platform recognition now yields nothing
// at all — no hard platform fact and no explicit unknown — because
// script-source platform guessing is retired. The traced tool
// invocations inside provably reachable branches keep working.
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
	assertNoPlatform := func(s Snapshot) {
		t.Helper()
		noFactTool(t, s, "platform")
		for _, u := range s.Unknowns {
			if u.Tool == "platform" {
				t.Fatalf("script platform condition must produce no unknown: %+v", u)
			}
		}
	}

	t.Run("arbitrary-selector-not-argv", func(t *testing.T) {
		// The guard variable is not bound to process.argv, so no argv token
		// can prove the branch selected — and the guard itself proves
		// nothing either (#1222).
		assertNoPlatform(entry(`const mode = detectMode();
if (mode === "package") {
  if (process.platform !== "linux") throw Error("linux only");
}
`))
	})

	t.Run("unrelated-next-throw", func(t *testing.T) {
		assertNoPlatform(entry(`const command = process.argv[2];
if (command === "package") {
  if (process.platform !== "linux") console.warn("unverified host platform, continuing");
  throw Error("package requires an explicit archive path");
}
`))
	})

	t.Run("guard-conjunction", func(t *testing.T) {
		assertNoPlatform(entry(`const command = process.argv[2];
if (command === "package") {
  if (process.platform !== "linux" && process.arch !== "x64") throw Error("unsupported host");
}
`))
	})

	t.Run("uninvoked-function", func(t *testing.T) {
		// The guard lives inside a function the entry never provably calls;
		// static tracing must not treat its body as entry control flow.
		assertNoPlatform(entry(`function buildArchive() {
  if (process.platform !== "linux") throw Error("linux only");
}
const command = process.argv[2];
if (command === "package") {
  console.log("packaging");
}
`))
	})

	t.Run("terminating-guards-yield-nothing", func(t *testing.T) {
		// Even the once-hard shapes — an || guard with a next-line throw,
		// and a top-level guard after the chain — yield no platform fact
		// and no unknown (#1222); the python invocation in the matched
		// branch still traces.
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
		assertNoPlatform(s)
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

	// Disjoint set vs exact pin from two declared manifest sources (the
	// root engines and a provable sub-directory npm invocation's engines):
	// conflict. With script-source platform guessing retired (#1222),
	// every platform fact comes from a manifest.
	files := map[string]string{
		".node-version":          "26.13.0\n",
		"package.json":           `{"engines":{"os":["linux","darwin"]}}`,
		"package-lock.json":      `{}`,
		"tool.sh":                "#!/bin/sh\nnpm ci\ncd tool\nnpm ci\n",
		"tool/package.json":      `{"engines":{"os":["win32"]}}`,
		"tool/package-lock.json": `{}`,
	}
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"sh", "tool.sh"}, Dir: "."},
	})
	if len(s.Conflicts) != 1 || len(s.Conflicts[0].Facts) != 2 {
		t.Fatalf("disjoint os set vs pin must conflict, got %+v", s.Conflicts)
	}

	// Overlapping set vs pin: no provable conflict.
	files["tool/package.json"] = `{"engines":{"os":["linux"]}}`
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"sh", "tool.sh"}, Dir: "."},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("overlapping os set and pin must not conflict, got %+v", s.Conflicts)
	}

	// An exclusion list beside a satisfying inclusion list never produces
	// a provable conflict verdict, and the manifest facts stay recorded.
	files["package.json"] = `{"engines":{"os":["!win32"]}}`
	files["tool/package.json"] = `{"engines":{"os":["linux"]}}`
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"sh", "tool.sh"}, Dir: "."},
	})
	if len(s.Conflicts) != 0 {
		t.Fatalf("exclusion list must not produce a conflict verdict, got %+v", s.Conflicts)
	}
	platform = 0
	for _, f := range s.Facts {
		if f.Tool == "platform" {
			platform++
		}
	}
	if platform != 2 {
		t.Fatalf("both manifest os facts must stay recorded, got %+v", s.Facts)
	}
}

// The actual MamaMate aa4ea37 entry point, migrated to #1222: the
// verbatim excerpt of apps/mamamate-dsh-host/runtime-control.mjs (see
// acceptance/1020-aa4ea37-runtime-entry.txt). The selector is a
// destructured argv binding, all branching lives inside `async function
// main()`, and the file executes it via the run-as-main idiom
// `main().catch(...)`. The `package` command's production platform guard
// yields no fact and no unknown (#1222) — platform routing is judged only
// from declared engines facts at dispatch time — while the matched
// branch's python invocation still traces deterministically, and no
// selector variable ever stays an unparsed unknown.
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
	// yields no platform fact and no unknown (#1222); the matched branch's
	// python invocation is still a deterministic traced tool requirement.
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "apps/mamamate-dsh-host/runtime-control.mjs", "package", "/tmp/mamamate-dsh-runtime.tar.gz"}, Dir: "."},
	})
	noFactTool(t, s, "platform")
	for _, u := range s.Unknowns {
		if u.Tool == "command" || u.Tool == "platform" {
			t.Fatalf("provably bound selector and the retired platform guard must not stay unknown: %+v", s.Unknowns)
		}
	}
	noFactTool(t, s, "python")

	// install: the actual host-install entry — no platform fact either.
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"node", "runtime-control.mjs", "install"}, Dir: "apps/mamamate-dsh-host"},
	})
	noFactTool(t, s, "platform")
	for _, u := range s.Unknowns {
		if u.Tool == "command" {
			t.Fatalf("provably bound selector must not stay unknown: %+v", s.Unknowns)
		}
	}
}

// Structural guards for the retired platform-recognition shape (#1222):
// every small verifiable form — a comparison outside an `if`, an `&&`
// guard, a === comparison, an unreachable binding — yields no hard
// platform fact and no unknown at all.
func TestResolveJSPlatformGuardShape(t *testing.T) {
	resolve := func(script string) Snapshot {
		return Resolve(context.Background(), &mapReader{files: map[string]string{
			".node-version":     "26.13.0\n",
			"tools/control.mjs": script,
		}}, []Entry{
			{Index: 0, Argv: []string{"node", "tools/control.mjs", "package"}, Dir: "."},
		})
	}
	assertNothingPlatform := func(s Snapshot) {
		t.Helper()
		noFactTool(t, s, "platform")
		for _, u := range s.Unknowns {
			if u.Tool == "platform" {
				t.Fatalf("script platform condition must produce no unknown: %+v", u)
			}
		}
	}

	t.Run("comparison-outside-if-not-a-guard", func(t *testing.T) {
		assertNothingPlatform(resolve(`const command = process.argv[2];
if (command === "package") {
  console.assert(process.platform !== "linux", "host os");
}
`))
	})

	t.Run("conjunction-yields-nothing", func(t *testing.T) {
		assertNothingPlatform(resolve(`const command = process.argv[2];
if (command === "package") {
  if (process.platform !== "linux" && process.arch !== "x64") throw Error("unsupported host");
}
`))
	})

	t.Run("positive-comparison-yields-nothing", func(t *testing.T) {
		assertNothingPlatform(resolve(`const command = process.argv[2];
if (command === "package") {
  if (process.platform === "win32") throw Error("windows only");
}
`))
	})

	t.Run("binding-inside-uninvoked-function-unprovable", func(t *testing.T) {
		// An argv binding inside a function the entry never provably calls
		// is not a reachable binding: its guard stays unprovable.
		assertNothingPlatform(resolve(`function hidden() {
  const command = process.argv[2];
  if (command === "package") {
    if (process.platform !== "linux") throw Error("linux only");
  }
}
console.log("ready");
`))
	})
}
