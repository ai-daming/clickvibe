package provision

// Fixture-based provisioning tests for the #1030 families (JDK, Python,
// pnpm): compatibility-line reuse, version isolation, fetch/checksum/
// probe failure, retry and preservation of existing releases. No network
// is used here; the official-network test exercises the real artifacts.

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

type fixtureFile struct {
	name string
	body string
	mode int64
	// link non-empty turns the entry into a tar symlink with this
	// Linkname (body is ignored).
	link string
	// dir turns the entry into a tar directory entry.
	dir bool
}

func fixtureArchive(t *testing.T, wrapper string, files ...fixtureFile) []byte {
	t.Helper()
	var entries []any
	for _, f := range files {
		if f.dir {
			entries = append(entries, &tar.Header{Name: wrapper + "/" + f.name + "/", Typeflag: tar.TypeDir, Mode: 0o755}, "")
			continue
		}
		if f.link != "" {
			entries = append(entries,
				&tar.Header{Name: wrapper + "/" + f.name, Typeflag: tar.TypeSymlink, Linkname: f.link, Mode: 0o777},
				"")
			continue
		}
		mode := f.mode
		if mode == 0 {
			mode = 0o644
		}
		entries = append(entries,
			&tar.Header{Name: wrapper + "/" + f.name, Mode: mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg},
			f.body,
		)
	}
	return archiveOf(t, entries...)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha512Integrity(b []byte) string {
	sum := sha512.Sum512(b)
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

// familyFixtureSource builds the real pinned source definition for an
// exact token, then replaces only the network fetch/checksum with local
// fixture bytes. Source naming, checksum parsing shape and postExtract
// stay the production code path.
func familyFixtureSource(t *testing.T, spec toolenv.Spec, archive []byte) distSource {
	t.Helper()
	src, err := officialSource(spec)
	if err != nil {
		t.Fatalf("officialSource(%+v): %v", spec, err)
	}
	if spec.Tool == toolenv.Pnpm {
		src.checksum = func(ctx context.Context, artifact string) (string, error) {
			return sha512Integrity(archive), nil
		}
	} else {
		src.checksum = func(ctx context.Context, artifact string) (string, error) {
			return sha256Hex(archive), nil
		}
	}
	src.fetch = func(ctx context.Context, url, dest string, limit int64) error {
		return os.WriteFile(dest, archive, 0o644)
	}
	return src
}

// pinFamilySeams replaces the supply seams for one test: sourceFor serves
// fixture sources keyed by "tool/version", resolveSpecFor maps requested
// lines (defaulting exact requests to themselves), and probeFn uses the
// real functional verifiers.
func pinFamilySeams(t *testing.T, sources map[string]distSource, resolved map[string]string) {
	t.Helper()
	oldSrc, oldResolve, oldProbe, oldLook := sourceFor, resolveSpecFor, probeFn, probeLookPath
	sourceFor = func(spec toolenv.Spec) (distSource, error) {
		key := string(spec.Tool) + "/" + spec.Version
		src, ok := sources[key]
		if !ok {
			return distSource{}, fmt.Errorf("fixture: no source pinned for %s", key)
		}
		return src, nil
	}
	resolveSpecFor = func(ctx context.Context, spec toolenv.Spec, goos, goarch string) (string, error) {
		key := string(spec.Tool) + "/" + spec.Version
		if v, ok := resolved[key]; ok {
			return v, nil
		}
		return spec.Version, nil
	}
	probeFn = probeRelease
	t.Cleanup(func() {
		sourceFor, resolveSpecFor, probeFn, probeLookPath = oldSrc, oldResolve, oldProbe, oldLook
	})
}

func jdkFixtureFiles(t *testing.T, version string) []fixtureFile {
	t.Helper()
	core := version
	if i := strings.IndexByte(core, '+'); i >= 0 {
		core = core[:i]
	}
	osName := map[string]string{"linux": "Linux", "darwin": "Mac OS X"}[runtime.GOOS]
	arch := map[string]string{"amd64": "amd64", "arm64": "aarch64"}[runtime.GOARCH]
	java := "#!/bin/sh\ncat <<'EOF'\n" +
		"version=" + core + "\n" +
		"runtime=" + version + "-LTS\n" +
		"os=" + osName + "\n" +
		"arch=" + arch + "\n" +
		"EOF\n"
	javac := "#!/bin/sh\n" +
		"if [ \"$1\" = \"-version\" ]; then echo \"javac " + core + "\"; exit 0; fi\n" +
		"if [ \"$1\" = \"-d\" ]; then mkdir -p \"$2\" && : > \"$2/Probe.class\"; exit 0; fi\n" +
		"exit 1\n"
	return []fixtureFile{
		{name: "bin/java", body: java, mode: 0o755},
		{name: "bin/javac", body: javac, mode: 0o755},
	}
}

func jreOnlyFixtureFiles(t *testing.T, version string) []fixtureFile {
	t.Helper()
	files := jdkFixtureFiles(t, version)
	return files[:1] // only bin/java, no javac
}

func jdkFixtureSource(t *testing.T, version string) distSource {
	t.Helper()
	archive := fixtureArchive(t, "jdk-"+version, jdkFixtureFiles(t, version)...)
	return familyFixtureSource(t, toolenv.Spec{Tool: toolenv.JDK, Version: version}, archive)
}

func pythonFixtureFiles(t *testing.T, version string) []fixtureFile {
	t.Helper()
	core, _, _ := strings.Cut(version, "+")
	platform := map[string]string{"linux": "linux", "darwin": "darwin"}[runtime.GOOS]
	machine := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	script := "#!/bin/sh\ncat <<'EOF'\n" +
		"version=" + core + "\n" +
		"platform=" + platform + "\n" +
		"machine=" + machine + "\n" +
		"EOF\n"
	return []fixtureFile{{name: "bin/python3", body: script, mode: 0o755}}
}

func pythonFixtureSource(t *testing.T, version string) distSource {
	t.Helper()
	archive := fixtureArchive(t, "python", pythonFixtureFiles(t, version)...)
	return familyFixtureSource(t, toolenv.Spec{Tool: toolenv.Python, Version: version}, archive)
}

func pnpmFixtureSource(t *testing.T, version string) distSource {
	t.Helper()
	archive := fixtureArchive(t, "package",
		fixtureFile{name: "bin/pnpm.cjs", body: version + "\n", mode: 0o644},
		fixtureFile{name: "package.json", body: `{"name":"pnpm","version":"` + version + `"}`, mode: 0o644},
	)
	return familyFixtureSource(t, toolenv.Spec{Tool: toolenv.Pnpm, Version: version}, archive)
}

// publishFakeNodeRelease writes a valid published Node release in the
// test cache whose bin/node pretends to run a pnpm CLI by echoing the
// first line of the script path it is given. The real pnpm probe and
// launcher are exercised without a real Node binary.
func publishFakeNodeRelease(t *testing.T, layoutRoot, version string) string {
	t.Helper()
	spec := toolenv.Spec{Tool: toolenv.Node, Version: version}
	dir := toolenv.HostDir(layoutRoot, spec)
	bin := toolenv.BinDir(dir)
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	node := "#!/bin/sh\n" +
		"if [ \"$2\" = \"--version\" ] && [ -f \"$1\" ]; then head -n 1 \"$1\" | tr -d '\\r\\n'; echo; exit 0; fi\n" +
		"echo \"fake node unexpected args: $*\" >&2; exit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "node"), []byte(node), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: toolenv.Node, Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAcquireRejectsPnpmCompatibilityLine(t *testing.T) {
	layout := newToolsLayout(t)
	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34"})
	if err == nil {
		if inst != nil {
			_ = inst.Close()
		}
		t.Fatal("compatibility-line pnpm request must be rejected")
	}
	for _, want := range []string{"pnpm", "10.34", "exact version", runtime.GOOS + "/" + runtime.GOARCH} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if _, statErr := os.Lstat(filepath.Join(layout.Path, "toolchain", "pnpm")); !os.IsNotExist(statErr) {
		t.Fatalf("rejected pnpm line must not create toolchain dirs: %v", statErr)
	}
}

func TestJDKCompatibleLineReuseAndVersionIsolation(t *testing.T) {
	const vOld = "21.0.5+11"
	const vNew = "21.0.13.1+2"
	layout := newToolsLayout(t)
	srcOld := jdkFixtureSource(t, vOld)
	srcNew := jdkFixtureSource(t, vNew)
	pinFamilySeams(t,
		map[string]distSource{
			"jdk/" + vOld: srcOld,
			"jdk/" + vNew: srcNew,
		},
		map[string]string{
			"jdk/21":      vNew,
			"jdk/21.0":    vNew,
			"jdk/" + vOld: vOld,
			"jdk/" + vNew: vNew,
		},
	)

	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: "21"})
	if err != nil {
		t.Fatalf("acquire JDK 21: %v", err)
	}
	defer inst.Close()
	if want := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.JDK, Version: vNew}); inst.Dir != want {
		t.Fatalf("JDK 21 resolved to %s, want exact release %s", inst.Dir, want)
	}
	m, err := toolenv.ReadManifest(inst.Dir)
	if err != nil || m.Version != vNew || m.Tool != toolenv.JDK {
		t.Fatalf("JDK manifest = %+v, %v; want exact %s", m, err, vNew)
	}

	// A compatible published release is reused with no source access:
	// sourceFor has no entry for the line and must not be called.
	inst2, fresh, err := acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: "21.0"})
	if err != nil || fresh {
		t.Fatalf("reuse JDK 21.0: fresh=%v err=%v", fresh, err)
	}
	defer inst2.Close()
	if inst2.Dir != inst.Dir {
		t.Fatalf("JDK 21.0 reused %s, want %s", inst2.Dir, inst.Dir)
	}

	// Acquiring an exact older release keeps both versions isolated.
	old, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: vOld})
	if err != nil {
		t.Fatalf("acquire JDK %s: %v", vOld, err)
	}
	defer old.Close()
	if old.Dir == inst.Dir {
		t.Fatal("distinct JDK versions must not share a directory")
	}
	if err := toolenv.Validate(old.Dir, toolenv.Spec{Tool: toolenv.JDK, Version: vOld}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("older JDK release disturbed: %v", err)
	}
	if err := toolenv.Validate(inst.Dir, toolenv.Spec{Tool: toolenv.JDK, Version: vNew}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("newer JDK release disturbed: %v", err)
	}
	// Repeating the compatibility line still selects the highest
	// compatible release, never the older one.
	again, fresh, err := acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: "21"})
	if err != nil || fresh {
		t.Fatalf("reuse JDK 21 after older publish: fresh=%v err=%v", fresh, err)
	}
	defer again.Close()
	if again.Dir != inst.Dir {
		t.Fatalf("JDK 21 after older publish chose %s, want %s", again.Dir, inst.Dir)
	}
}

func TestPythonCompatibleLineReuseAndVersionIsolation(t *testing.T) {
	const vOld = "3.11.18+20261215"
	const vNew = "3.12.16+20261215"
	layout := newToolsLayout(t)
	pinFamilySeams(t,
		map[string]distSource{
			"python/" + vOld: pythonFixtureSource(t, vOld),
			"python/" + vNew: pythonFixtureSource(t, vNew),
		},
		map[string]string{
			"python/3":    vNew,
			"python/3.12": vNew,
			"python/3.11": vOld,
		},
	)

	max, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: "3"})
	if err != nil {
		t.Fatalf("acquire Python 3: %v", err)
	}
	defer max.Close()
	if want := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Python, Version: vNew}); max.Dir != want {
		t.Fatalf("Python 3 resolved to %s, want %s", max.Dir, want)
	}
	reuse, fresh, err := acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: "3.12"})
	if err != nil || fresh || reuse.Dir != max.Dir {
		t.Fatalf("Python 3.12 reuse: fresh=%v dir=%s err=%v", fresh, reuse.Dir, err)
	}
	_ = reuse.Close()

	old, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: "3.11"})
	if err != nil {
		t.Fatalf("acquire Python 3.11: %v", err)
	}
	defer old.Close()
	if old.Dir == max.Dir {
		t.Fatal("distinct Python versions must not share a directory")
	}
	if err := toolenv.Validate(old.Dir, toolenv.Spec{Tool: toolenv.Python, Version: vOld}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("3.11 release disturbed: %v", err)
	}
	if err := toolenv.Validate(max.Dir, toolenv.Spec{Tool: toolenv.Python, Version: vNew}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("3.12 release disturbed: %v", err)
	}
	// A request for 3 still reuses the higher compatible release.
	again, fresh, err := acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: "3"})
	if err != nil || fresh || again.Dir != max.Dir {
		t.Fatalf("Python 3 reuse after 3.11 publish: fresh=%v dir=%s err=%v", fresh, again.Dir, err)
	}
	_ = again.Close()
}

func TestPnpmExactVersionsUnderNodeRuntime(t *testing.T) {
	layout := newToolsLayout(t)
	publishFakeNodeRelease(t, layout.Path, defaultNodeFixtureVersion)
	pinFamilySeams(t,
		map[string]distSource{
			"pnpm/10.34.10": pnpmFixtureSource(t, "10.34.10"),
			"pnpm/9.15.0":   pnpmFixtureSource(t, "9.15.0"),
		},
		nil,
	)

	inst, fresh, err := acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err != nil || !fresh {
		t.Fatalf("acquire pnpm 10.34.10: fresh=%v err=%v", fresh, err)
	}
	defer inst.Close()
	if want := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"}); inst.Dir != want {
		t.Fatalf("pnpm dir %s, want %s", inst.Dir, want)
	}
	launcher := filepath.Join(toolenv.BinDir(inst.Dir), "pnpm")
	if fi, err := os.Stat(launcher); err != nil || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("published pnpm launcher missing or not executable: %v %v", fi, err)
	}
	// The launcher executes package/bin/pnpm.cjs under PATH node and
	// preserves arguments (the fake node checks $1 script and $2 --version).
	nodeBin := toolenv.BinDir(toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeFixtureVersion}))
	out, err := runProbeCommand(context.Background(), launcher, "", []string{
		"PATH=" + nodeBin + ":/usr/bin:/bin",
	}, "--version")
	if err != nil || strings.TrimSpace(out) != "10.34.10" {
		t.Fatalf("published pnpm launcher output %q, err %v", out, err)
	}
	reuse, fresh, err := acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err != nil || fresh || reuse.Dir != inst.Dir {
		t.Fatalf("pnpm reuse: fresh=%v dir=%s err=%v", fresh, reuse.Dir, err)
	}
	_ = reuse.Close()
	other, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "9.15.0"})
	if err != nil {
		t.Fatalf("acquire pnpm 9.15.0 beside 10.34.10: %v", err)
	}
	defer other.Close()
	if other.Dir == inst.Dir {
		t.Fatal("distinct pnpm versions must not share a directory")
	}
	if err := toolenv.Validate(inst.Dir, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("10.34.10 release disturbed: %v", err)
	}
}

const defaultNodeFixtureVersion = "26.13.0"

func TestPnpmRuntimeMissingFailsThenRetrySucceeds(t *testing.T) {
	layout := newToolsLayout(t)
	pinFamilySeams(t,
		map[string]distSource{"pnpm/10.34.10": pnpmFixtureSource(t, "10.34.10")},
		nil,
	)
	oldLook := probeLookPath
	probeLookPath = func(string) (string, error) { return "", fmt.Errorf("not found") }
	t.Cleanup(func() { probeLookPath = oldLook })

	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err == nil {
		_ = inst.Close()
		t.Fatal("pnpm without a Node runtime must fail")
	}
	for _, want := range []string{"pnpm", "10.34.10", runtime.GOOS + "/" + runtime.GOARCH, "Node.js runtime", "retry"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing-runtime error %q does not name %q", err, want)
		}
	}
	releaseDir := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if _, statErr := os.Lstat(releaseDir); !os.IsNotExist(statErr) {
		t.Fatalf("failed pnpm probe must not publish a release: %v", statErr)
	}
	assertNoStaging(t, filepath.Dir(releaseDir))

	// Supply a valid Node release; the same retry succeeds.
	publishFakeNodeRelease(t, layout.Path, defaultNodeFixtureVersion)
	probeLookPath = oldLook
	inst, err = Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err != nil {
		t.Fatalf("retry pnpm after Node runtime restored: %v", err)
	}
	if err := inst.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestJDKRejectsJREOnlyPreservesExistingAndRecovers(t *testing.T) {
	const vGood = "21.0.5+11"
	const vBad = "21.0.13.1+2"
	layout := newToolsLayout(t)
	goodArchive := fixtureArchive(t, "jdk-"+vGood, jdkFixtureFiles(t, vGood)...)
	sources := map[string]distSource{
		"jdk/" + vGood: familyFixtureSource(t, toolenv.Spec{Tool: toolenv.JDK, Version: vGood}, goodArchive),
	}
	// Mutable JRE-only source for vBad; repaired for the retry.
	jreArchive := fixtureArchive(t, "jdk-"+vBad, jreOnlyFixtureFiles(t, vBad)...)
	badSrc := familyFixtureSource(t, toolenv.Spec{Tool: toolenv.JDK, Version: vBad}, jreArchive)
	sources["jdk/"+vBad] = badSrc
	pinFamilySeams(t, sources, map[string]string{"jdk/21": vGood})

	existing, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: "21"})
	if err != nil {
		t.Fatalf("publish existing JDK: %v", err)
	}
	defer existing.Close()

	// Request the newer exact release: it resolves to itself, downloads a
	// JRE-only archive and must be refused by the functional probe.
	_, err = Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: vBad})
	if err == nil {
		t.Fatal("a JRE-only distribution must not satisfy the JDK requirement")
	}
	for _, want := range []string{"javac", "full JDK", runtime.GOOS + "/" + runtime.GOARCH} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("JRE rejection error %q does not name %q", err, want)
		}
	}
	badDir := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.JDK, Version: vBad})
	if _, statErr := os.Lstat(badDir); !os.IsNotExist(statErr) {
		t.Fatalf("JRE-only release must not publish: %v", statErr)
	}
	assertNoStaging(t, filepath.Dir(badDir))
	if err := toolenv.Validate(existing.Dir, toolenv.Spec{Tool: toolenv.JDK, Version: vGood}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("existing JDK disturbed by failed sibling acquire: %v", err)
	}

	// Repair the fixture source to a full JDK and retry the same version.
	repairedArchive := fixtureArchive(t, "jdk-"+vBad, jdkFixtureFiles(t, vBad)...)
	repaired := familyFixtureSource(t, toolenv.Spec{Tool: toolenv.JDK, Version: vBad}, repairedArchive)
	sources["jdk/"+vBad] = repaired
	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: vBad})
	if err != nil {
		t.Fatalf("retry JDK after source repaired: %v", err)
	}
	if err := inst.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPythonFetchAndChecksumFailurePreserveExistingAndRetry(t *testing.T) {
	const vExisting = "3.11.18+20261215"
	const vTarget = "3.12.16+20261215"
	layout := newToolsLayout(t)
	targetArchive := fixtureArchive(t, "python", pythonFixtureFiles(t, vTarget)...)
	targetSrc := familyFixtureSource(t, toolenv.Spec{Tool: toolenv.Python, Version: vTarget}, targetArchive)
	// First fail the network fetch, then fail checksum verification.
	var fetchErr, sumErr error = fmt.Errorf("connection reset by peer"), nil
	baseChecksum := targetSrc.checksum
	baseFetch := targetSrc.fetch
	targetSrc.fetch = func(ctx context.Context, url, dest string, limit int64) error {
		if fetchErr != nil {
			return fetchErr
		}
		return baseFetch(ctx, url, dest, limit)
	}
	targetSrc.checksum = func(ctx context.Context, artifact string) (string, error) {
		if sumErr != nil {
			return "", sumErr
		}
		return baseChecksum(ctx, artifact)
	}
	pinFamilySeams(t,
		map[string]distSource{
			"python/" + vExisting: pythonFixtureSource(t, vExisting),
			"python/" + vTarget:   targetSrc,
		},
		map[string]string{"python/3.11": vExisting, "python/3.12": vTarget},
	)

	existing, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: "3.11"})
	if err != nil {
		t.Fatalf("publish existing Python: %v", err)
	}
	defer existing.Close()

	_, err = Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: "3.12"})
	if err == nil || !strings.Contains(err.Error(), "connection reset by peer") {
		t.Fatalf("fetch failure must preserve the cause, got %v", err)
	}
	for _, want := range []string{"python", vTarget, runtime.GOOS + "/" + runtime.GOARCH, "retry"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("fetch failure %q does not name %q", err, want)
		}
	}
	targetDir := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Python, Version: vTarget})
	if _, statErr := os.Lstat(targetDir); !os.IsNotExist(statErr) {
		t.Fatalf("fetch failure must not publish a release: %v", statErr)
	}
	assertNoStaging(t, filepath.Dir(targetDir))
	if err := toolenv.Validate(existing.Dir, toolenv.Spec{Tool: toolenv.Python, Version: vExisting}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("existing Python disturbed by failed sibling: %v", err)
	}

	// Restore fetch but inject a checksum mismatch from the official listing.
	fetchErr = nil
	sumErr = fmt.Errorf("official checksum listing temporarily unavailable")
	_, err = Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: "3.12"})
	if err == nil || !strings.Contains(err.Error(), "checksum listing temporarily unavailable") {
		t.Fatalf("checksum resolution failure must preserve its cause, got %v", err)
	}
	if _, statErr := os.Lstat(targetDir); !os.IsNotExist(statErr) {
		t.Fatalf("checksum failure must not publish a release: %v", statErr)
	}
	assertNoStaging(t, filepath.Dir(targetDir))

	// Restore the official checksum and retry: the version publishes.
	sumErr = nil
	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: "3.12"})
	if err != nil {
		t.Fatalf("retry Python after checksum restored: %v", err)
	}
	if err := inst.Close(); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.Validate(existing.Dir, toolenv.Spec{Tool: toolenv.Python, Version: vExisting}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("existing Python disturbed after retry: %v", err)
	}
}

func TestPythonChecksumMismatchFailsCleanlyAndRetry(t *testing.T) {
	const v = "3.12.16+20261215"
	layout := newToolsLayout(t)
	archive := fixtureArchive(t, "python", pythonFixtureFiles(t, v)...)
	src := familyFixtureSource(t, toolenv.Spec{Tool: toolenv.Python, Version: v}, archive)
	bad := true
	base := src.checksum
	src.checksum = func(ctx context.Context, artifact string) (string, error) {
		if bad {
			return strings.Repeat("0", 64), nil
		}
		return base(ctx, artifact)
	}
	pinFamilySeams(t, map[string]distSource{"python/" + v: src}, nil)
	releaseDir := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Python, Version: v})
	_, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: v})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("bad checksum must fail naming the mismatch, got %v", err)
	}
	if _, statErr := os.Lstat(releaseDir); !os.IsNotExist(statErr) {
		t.Fatalf("checksum mismatch must not publish: %v", statErr)
	}
	assertNoStaging(t, filepath.Dir(releaseDir))
	bad = false
	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Python, Version: v})
	if err != nil {
		t.Fatalf("retry after checksum corrected: %v", err)
	}
	_ = inst.Close()
}

func TestPnpmProbeUsesSelectedNodeRuntimeWithoutFallback(t *testing.T) {
	layout := newToolsLayout(t)
	// A higher managed Node release that would fail the launcher, plus an
	// ambient PATH node that would too: the probe must use the explicitly
	// selected Node entry and never fall back to either.
	trapDir := publishFakeNodeRelease(t, layout.Path, "26.13.0")
	if err := os.WriteFile(filepath.Join(toolenv.BinDir(trapDir), "node"), []byte("#!/bin/sh\necho trap-node >&2\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	selectedDir := publishFakeNodeRelease(t, layout.Path, "22.14.0")
	selectedNode := filepath.Join(toolenv.BinDir(selectedDir), "node")
	ambientDir := t.TempDir()
	ambientNode := filepath.Join(ambientDir, "node")
	if err := os.WriteFile(ambientNode, []byte("#!/bin/sh\necho ambient-node >&2\nexit 8\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldLook := probeLookPath
	probeLookPath = func(string) (string, error) { return ambientNode, nil }
	t.Cleanup(func() { probeLookPath = oldLook })
	pinFamilySeams(t,
		map[string]distSource{"pnpm/10.34.10": pnpmFixtureSource(t, "10.34.10")},
		nil,
	)

	// Pinned selected Node succeeds even though a higher cached/ambient
	// Node is present and broken.
	inst, err := Acquire(WithNodeRuntime(context.Background(), selectedNode), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err != nil {
		t.Fatalf("acquire pnpm with selected Node: %v", err)
	}
	defer inst.Close()

	// Reset the published pnpm release so the probe runs again with the
	// trap Node explicitly selected: it must fail and must not fall back
	// to the selected-good/ambient nodes.
	if err := forceRemoveAll(inst.Dir); err != nil {
		t.Fatal(err)
	}
	_ = inst.Close()
	badNode := filepath.Join(toolenv.BinDir(trapDir), "node")
	_, err = Acquire(WithNodeRuntime(context.Background(), badNode), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err == nil {
		t.Fatal("pnpm probe must not fall back when the selected Node runtime fails")
	}
	for _, want := range []string{"pnpm", "10.34.10", badNode, "no available Node.js runtime", "retry"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("selected-node failure %q does not name %q", err, want)
		}
	}
	// Relative selected path is refused specifically.
	_, err = Acquire(WithNodeRuntime(context.Background(), "node"), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err == nil || !strings.Contains(err.Error(), "must be an absolute executable path") {
		t.Fatalf("relative selected Node path must be refused, got %v", err)
	}
	// Missing selected path is refused specifically, no fallback.
	missing := filepath.Join(t.TempDir(), "missing-node")
	_, err = Acquire(WithNodeRuntime(context.Background(), missing), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err == nil || !strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), "unusable") {
		t.Fatalf("missing selected Node path must be refused, got %v", err)
	}
}

// A pnpm release already in the cache must be re-probed under the newly
// selected Node on every acquire: a cache published under one Node must
// not be fast-path accepted when a different, incompatible Node is now
// selected, and the failure must happen without any download attempt,
// preserving the published release for a later retry under a compatible
// Node.
func TestPnpmReuseProbesSelectedNodeAndRefusesDownload(t *testing.T) {
	layout := newToolsLayout(t)
	goodDir := publishFakeNodeRelease(t, layout.Path, "22.14.0")
	pinFamilySeams(t,
		map[string]distSource{"pnpm/10.34.10": pnpmFixtureSource(t, "10.34.10")},
		nil,
	)
	ctx := context.Background()

	// First acquire publishes the cache under the good selected Node.
	inst, err := Acquire(WithNodeRuntime(ctx, filepath.Join(toolenv.BinDir(goodDir), "node")), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err != nil {
		t.Fatalf("initial pnpm acquire under selected Node: %v", err)
	}
	releaseDir := inst.Dir

	// A new selected Node that cannot run the cached launcher: reuse must
	// fail before any download (no source pinned would surface a distinct
	// "no source pinned" error if the fetch path were reached).
	trapDir := publishFakeNodeRelease(t, layout.Path, "26.13.0")
	trapNode := filepath.Join(toolenv.BinDir(trapDir), "node")
	if err := os.WriteFile(trapNode, []byte("#!/bin/sh\necho trap-node >&2\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = Acquire(WithNodeRuntime(ctx, trapNode), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err == nil {
		t.Fatal("cached pnpm must not be reused when the newly selected Node cannot run it")
	}
	for _, want := range []string{"pnpm", "10.34.10", "cached release cannot run under the selected Node.js runtime", trapNode, "preserved", "retry"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("reuse-rejection error %q does not name %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "no source pinned") {
		t.Errorf("reuse rejection reached the download path: %v", err)
	}
	if err := toolenv.Validate(releaseDir, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("failed reuse must preserve the published release: %v", err)
	}
	assertNoStaging(t, filepath.Dir(releaseDir))
	_ = inst.Close()

	// Selecting the compatible Node again reuses the cached release with
	// no fresh preparation.
	reuse, fresh, err := acquire(WithNodeRuntime(ctx, filepath.Join(toolenv.BinDir(goodDir), "node")), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err != nil {
		t.Fatalf("compatible-Node reuse after rejection: %v", err)
	}
	if fresh || reuse.Dir != releaseDir {
		t.Fatalf("compatible-Node reuse after rejection: fresh=%v dir=%s", fresh, reuse.Dir)
	}
	_ = reuse.Close()
}

func TestPnpmNativeOnlyPackageLayoutRejectedWithRecovery(t *testing.T) {
	layout := newToolsLayout(t)
	publishFakeNodeRelease(t, layout.Path, defaultNodeFixtureVersion)
	const version = "12.4.1"
	archive := fixtureArchive(t, "package",
		fixtureFile{name: "bin/pnpm.mjs", body: "// native wrapper\n", mode: 0o755},
		fixtureFile{name: "pnpm", body: "#!/bin/sh\n", mode: 0o755},
	)
	src := familyFixtureSource(t, toolenv.Spec{Tool: toolenv.Pnpm, Version: version}, archive)
	pinFamilySeams(t, map[string]distSource{"pnpm/" + version: src}, nil)
	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Pnpm, Version: version})
	if err == nil {
		_ = inst.Close()
		t.Fatal("pnpm package without Node CLI bin/pnpm.cjs must be rejected")
	}
	for _, want := range []string{"pnpm", version, runtime.GOOS + "/" + runtime.GOARCH, "bin/pnpm.cjs", "Node CLI entry", "retry"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unsupported pnpm layout error %q does not name %q", err, want)
		}
	}
	releaseDir := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.Pnpm, Version: version})
	if _, statErr := os.Lstat(releaseDir); !os.IsNotExist(statErr) {
		t.Fatalf("unsupported pnpm layout must not publish: %v", statErr)
	}
	assertNoStaging(t, filepath.Dir(releaseDir))
}

func assertNoStaging(t *testing.T, parent string) {
	t.Helper()
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stagingPrefix) {
			t.Fatalf("staging leftover %s", e.Name())
		}
	}
}

func TestVerifySumSha512Integrity(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "archive")
	body := []byte("pnpm-package-bytes")
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	good := sha512Integrity(body)
	if err := verifySum(p, good, "registry metadata"); err != nil {
		t.Fatalf("matching sha512 integrity must pass: %v", err)
	}
	if err := verifySum(p, sha512Integrity([]byte("other")), "registry metadata"); err == nil || !strings.Contains(err.Error(), "checksum mismatch") || !strings.Contains(err.Error(), "sha512") {
		t.Fatalf("mismatching sha512 integrity must fail naming sha512 mismatch, got %v", err)
	}
	if err := verifySum(p, "sha512-not-base64!!", "registry metadata"); err == nil || !strings.Contains(err.Error(), "not a valid sha512") {
		t.Fatalf("malformed integrity must be refused, got %v", err)
	}
}

func TestSourceNamingForNewFamilies(t *testing.T) {
	jdk, err := officialSource(toolenv.Spec{Tool: toolenv.JDK, Version: "21.0.13.1+2"})
	if err != nil {
		t.Fatal(err)
	}
	const jdkAsset = "OpenJDK21U-jdk_x64_linux_hotspot_21.0.13.1_2.tar.gz"
	if got := jdk.artifactName("21.0.13.1+2", "linux", "amd64"); got != jdkAsset {
		t.Fatalf("jdk artifact name %q, want %q", got, jdkAsset)
	}
	if got := jdk.artifactName("21.0.13.1+2", "darwin", "arm64"); got != "OpenJDK21U-jdk_aarch64_mac_hotspot_21.0.13.1_2.tar.gz" {
		t.Fatalf("jdk darwin arm64 artifact name %q", got)
	}
	if got := jdk.artifactName("21.0.13.1+2", "windows", "amd64"); got != "" {
		t.Fatalf("unsupported jdk platform must name no artifact, got %q", got)
	}
	if got := jdk.artifactURL(jdkAsset); !strings.HasPrefix(got, "https://github.com/adoptium/temurin21-binaries/releases/download/jdk-21.0.13.1%2B2/") {
		t.Fatalf("jdk artifact URL %q", got)
	}

	py, err := officialSource(toolenv.Spec{Tool: toolenv.Python, Version: "3.12.16+20261215"})
	if err != nil {
		t.Fatal(err)
	}
	const pyAsset = "cpython-3.12.16+20261215-x86_64-unknown-linux-gnu-install_only.tar.gz"
	if got := py.artifactName("3.12.16+20261215", "linux", "amd64"); got != pyAsset {
		t.Fatalf("python artifact name %q, want %q", got, pyAsset)
	}
	if got := py.artifactURL(pyAsset); !strings.Contains(got, "/releases/download/20261215/cpython-3.12.16%2B20261215-x86_64-unknown-linux-gnu-install_only.tar.gz") {
		t.Fatalf("python artifact URL %q", got)
	}
	if got := py.artifactName("3.12.16+20261215", "windows", "amd64"); got != "" {
		t.Fatalf("unsupported python platform must name no artifact, got %q", got)
	}

	pn, err := officialSource(toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"})
	if err != nil {
		t.Fatal(err)
	}
	if got := pn.artifactName("10.34.10", "linux", "amd64"); got != "pnpm-10.34.10.tgz" {
		t.Fatalf("pnpm artifact name %q", got)
	}
	if got := pn.artifactURL("pnpm-10.34.10.tgz"); got != "https://registry.npmjs.org/pnpm/-/pnpm-10.34.10.tgz" {
		t.Fatalf("pnpm artifact URL %q", got)
	}
	if _, err := officialSource(toolenv.Spec{Tool: toolenv.JDK, Version: "21"}); err == nil {
		t.Fatal("JDK source must require a resolved exact token")
	}
	if _, err := officialSource(toolenv.Spec{Tool: toolenv.Python, Version: "3.12"}); err == nil {
		t.Fatal("Python source must require a resolved exact token")
	}
	if _, err := officialSource(toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34"}); err == nil {
		t.Fatal("pnpm source must require an exact version")
	}
}
