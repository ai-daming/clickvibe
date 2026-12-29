package provision

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// TestOfficialDistributionsNetwork acquires the real official Go, Node.js,
// JDK, Python and pnpm distributions over the network, probes the
// downloaded tools and runs one real compile/script/package-script against
// them. It only runs when explicitly requested:
//
//	CV_TOOL_SUPPLY_NET=1 go test ./internal/toolenv/provision -run TestOfficialDistributionsNetwork -v
//
// so the normal suite stays hermetic. Raw evidence is logged and, when
// CV_TOOL_SUPPLY_EVIDENCE_DIR is set, written there per tool plus combined.
func TestOfficialDistributionsNetwork(t *testing.T) {
	if os.Getenv("CV_TOOL_SUPPLY_NET") != "1" {
		t.Skip("official-network acceptance requires CV_TOOL_SUPPLY_NET=1")
	}
	layout := newToolsLayout(t)
	platform := runtime.GOOS + "/" + runtime.GOARCH

	type section struct {
		name string
		b    *strings.Builder
	}
	var sections []section
	open := func(name string) *strings.Builder {
		b := &strings.Builder{}
		sections = append(sections, section{name: name, b: b})
		fmt.Fprintf(b, "tool=%s\nplatform=%s\n", name, platform)
		return b
	}
	describe := func(b *strings.Builder, inst *Installation, requested string) toolenv.Manifest {
		t.Helper()
		m, err := toolenv.ReadManifest(inst.Dir)
		if err != nil {
			t.Fatalf("read manifest of %s: %v", inst.Dir, err)
		}
		fmt.Fprintf(b, "requested=%s\npublished=%s\ndir=%s\n", requested, m.Version, inst.Dir)
		return m
	}

	// Go: official release, version+platform probe, real compile+run.
	t.Run("go", func(t *testing.T) {
		b := open("go")
		spec := toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"}
		start := time.Now()
		inst, err := Acquire(context.Background(), layout, spec)
		if err != nil {
			t.Fatalf("acquire official %s %s: %v", spec.Tool, spec.Version, err)
		}
		defer inst.Close()
		describe(b, inst, spec.Version)
		fmt.Fprintf(b, "acquired_in=%s\n", time.Since(start))
		out, err := runProbe(context.Background(), filepath.Join(toolenv.BinDir(inst.Dir), "go"), "version")
		if err != nil {
			t.Fatalf("probe official go: %v", err)
		}
		fmt.Fprintf(b, "command=%s version\noutput=%s\nresult=pass\n", filepath.Join(toolenv.BinDir(inst.Dir), "go"), strings.TrimSpace(out))
		if !strings.Contains(out, "go1.27.4") {
			t.Fatalf("official go reports %q, want go1.27.4", out)
		}
		reuse, err := Acquire(context.Background(), layout, spec)
		if err != nil {
			t.Fatalf("reuse official go: %v", err)
		}
		defer reuse.Close()
		if reuse.Dir != inst.Dir {
			t.Fatalf("go reuse dir %s != %s", reuse.Dir, inst.Dir)
		}
		fmt.Fprintf(b, "reuse_dir=%s\nreuse_result=same-release\n", reuse.Dir)

		work := t.TempDir()
		src := filepath.Join(work, "main.go")
		if err := os.WriteFile(src, []byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"tool-supply-go-ok\") }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		goBin := filepath.Join(toolenv.BinDir(inst.Dir), "go")
		home := filepath.Join(work, "home")
		tmp := filepath.Join(work, "tmp")
		_ = os.MkdirAll(home, 0o700)
		_ = os.MkdirAll(tmp, 0o700)
		env := []string{
			"PATH=" + toolenv.BinDir(inst.Dir) + ":/usr/bin:/bin",
			"HOME=" + home,
			"GOCACHE=" + filepath.Join(work, "gocache"),
			"GOPATH=" + filepath.Join(work, "gopath"),
			"GOTOOLCHAIN=local",
			"TMPDIR=" + tmp,
			"GOFLAGS=-mod=mod",
		}
		build := exec.CommandContext(ctx, goBin, "run", src)
		build.Dir = work
		build.Env = env
		outBytes, err := build.CombinedOutput()
		fmt.Fprintf(b, "command=%s run %s\noutput=%s\n", goBin, src, strings.TrimSpace(string(outBytes)))
		if err != nil {
			t.Fatalf("provisioned go failed to compile and run a program: %v\n%s", err, outBytes)
		}
		if !strings.Contains(string(outBytes), "tool-supply-go-ok") {
			t.Fatalf("unexpected go program output: %s", outBytes)
		}
		fmt.Fprintf(b, "result=pass\n")
	})

	// Node.js: official release, version+platform probe, real script,
	// and the v-spelled alias reusing one published release.
	var nodeDir string
	t.Run("node", func(t *testing.T) {
		b := open("node")
		spec := toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}
		start := time.Now()
		inst, err := Acquire(context.Background(), layout, spec)
		if err != nil {
			t.Fatalf("acquire official %s %s: %v", spec.Tool, spec.Version, err)
		}
		defer inst.Close()
		nodeDir = inst.Dir
		describe(b, inst, spec.Version)
		fmt.Fprintf(b, "acquired_in=%s\n", time.Since(start))
		nodeBin := filepath.Join(toolenv.BinDir(inst.Dir), "node")
		out, err := runProbe(context.Background(), nodeBin, "--version")
		if err != nil {
			t.Fatalf("probe official node: %v", err)
		}
		fmt.Fprintf(b, "command=%s --version\noutput=%s\n", nodeBin, strings.TrimSpace(out))
		if strings.TrimSpace(out) != "v26.13.0" {
			t.Fatalf("official node reports %q, want v26.13.0", out)
		}
		platformOut, err := runProbe(context.Background(), nodeBin, "-p", "process.platform+':'+process.arch")
		if err != nil {
			t.Fatalf("probe official node platform: %v", err)
		}
		fmt.Fprintf(b, "command=%s -p process.platform+':'+process.arch\noutput=%s\n", nodeBin, strings.TrimSpace(platformOut))
		reuse, err := Acquire(context.Background(), layout, spec)
		if err != nil {
			t.Fatalf("reuse official node: %v", err)
		}
		defer reuse.Close()
		if reuse.Dir != inst.Dir {
			t.Fatalf("reuse dir %s != %s", reuse.Dir, inst.Dir)
		}
		alias, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: spec.Tool, Version: "v" + spec.Version})
		if err != nil {
			t.Fatalf("acquire v-spelled node alias: %v", err)
		}
		defer alias.Close()
		if alias.Dir != inst.Dir {
			t.Fatalf("node alias reused dir %s != %s", alias.Dir, inst.Dir)
		}
		fmt.Fprintf(b, "reuse_dir=%s\nalias=v%s alias_dir=%s alias_result=same-release\n", reuse.Dir, spec.Version, alias.Dir)
		// A real npm/npx sibling ships inside the Node release.
		for _, sibling := range []string{"npm", "npx"} {
			p := filepath.Join(toolenv.BinDir(inst.Dir), sibling)
			if fi, err := os.Stat(p); err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
				t.Fatalf("node release has no executable %s: %v %v", sibling, fi, err)
			}
		}

		work := t.TempDir()
		script := filepath.Join(work, "main.js")
		if err := os.WriteFile(script, []byte("console.log('tool-supply-node-ok', process.version, process.platform, process.arch);\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		env := []string{
			"PATH=" + toolenv.BinDir(inst.Dir) + ":/usr/bin:/bin",
			"HOME=" + filepath.Join(work, "home"),
		}
		run := exec.CommandContext(ctx, nodeBin, script)
		run.Dir = work
		run.Env = env
		outBytes, err := run.CombinedOutput()
		fmt.Fprintf(b, "command=%s %s\noutput=%s\n", nodeBin, script, strings.TrimSpace(string(outBytes)))
		if err != nil {
			t.Fatalf("provisioned node failed to run a script: %v\n%s", err, outBytes)
		}
		if !strings.Contains(string(outBytes), "tool-supply-node-ok") {
			t.Fatalf("unexpected node output: %s", outBytes)
		}
		fmt.Fprintf(b, "result=pass\n")
	})

	// JDK 21 compatibility line: resolves to one exact full JDK release,
	// probes javac/java, compiles and runs a real Java class.
	t.Run("jdk-21", func(t *testing.T) {
		b := open("jdk")
		request := toolenv.Spec{Tool: toolenv.JDK, Version: "21"}
		start := time.Now()
		inst, err := Acquire(context.Background(), layout, request)
		if err != nil {
			t.Fatalf("acquire official JDK 21: %v", err)
		}
		defer inst.Close()
		m := describe(b, inst, request.Version)
		fmt.Fprintf(b, "acquired_in=%s\n", time.Since(start))
		if m.Tool != toolenv.JDK || !toolenv.Satisfies("21", m.Version) {
			t.Fatalf("JDK 21 release manifest %+v does not satisfy request 21", m)
		}
		binDir := toolenv.BinDir(inst.Dir)
		javaBin := filepath.Join(binDir, "java")
		javacBin := filepath.Join(binDir, "javac")
		for _, p := range []string{javaBin, javacBin} {
			if fi, err := os.Stat(p); err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
				t.Fatalf("JDK release lacks executable %s: %v %v", p, fi, err)
			}
		}
		verOut, err := runProbeCombined(context.Background(), javacBin, "", []string{"PATH=" + binDir + ":/usr/bin:/bin", "HOME=" + t.TempDir()}, "-version")
		if err != nil {
			t.Fatalf("probe javac -version: %v", err)
		}
		fmt.Fprintf(b, "command=%s -version\noutput=%s\n", javacBin, strings.TrimSpace(verOut))

		work := t.TempDir()
		home := filepath.Join(work, "home")
		tmp := filepath.Join(work, "tmp")
		classes := filepath.Join(work, "classes")
		for _, d := range []string{home, tmp, classes} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		src := filepath.Join(work, "Main.java")
		javaSrc := `public class Main {
    public static void main(String[] args) {
        System.out.println("tool-supply-jdk-ok " + System.getProperty("java.version") + " " + System.getProperty("java.runtime.version") + " " + System.getProperty("os.name") + " " + System.getProperty("os.arch"));
    }
}
`
		if err := os.WriteFile(src, []byte(javaSrc), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		env := []string{"PATH=" + binDir + ":/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + tmp, "LANG=C", "LC_ALL=C"}
		compile := exec.CommandContext(ctx, javacBin, "-d", classes, src)
		compile.Dir = work
		compile.Env = env
		compileOut, err := compile.CombinedOutput()
		fmt.Fprintf(b, "command=%s -d %s %s\noutput=%s\n", javacBin, classes, src, strings.TrimSpace(string(compileOut)))
		if err != nil {
			t.Fatalf("official JDK javac failed to compile: %v\n%s", err, compileOut)
		}
		run := exec.CommandContext(ctx, javaBin, "-cp", classes, "Main")
		run.Dir = work
		run.Env = env
		runOut, err := run.CombinedOutput()
		fmt.Fprintf(b, "command=%s -cp %s Main\noutput=%s\n", javaBin, classes, strings.TrimSpace(string(runOut)))
		if err != nil {
			t.Fatalf("official JDK java failed to run: %v\n%s", err, runOut)
		}
		if !strings.Contains(string(runOut), "tool-supply-jdk-ok") {
			t.Fatalf("unexpected Java program output: %s", runOut)
		}
		// Line reuse must return the same exact release with no download.
		reuse, fresh, err := acquire(context.Background(), layout, request)
		if err != nil || fresh || reuse.Dir != inst.Dir {
			t.Fatalf("JDK 21 reuse: fresh=%v dir=%s err=%v", fresh, reuse.Dir, err)
		}
		_ = reuse.Close()
		fmt.Fprintf(b, "reuse_request=21\nreuse_dir=%s\nreuse_result=same-exact-release\nresult=pass\n", reuse.Dir)
	})

	// Python 3 compatibility line: resolves to one exact stable release,
	// runs a real Python script file, and reuses the published release.
	t.Run("python-3", func(t *testing.T) {
		b := open("python")
		request := toolenv.Spec{Tool: toolenv.Python, Version: "3"}
		start := time.Now()
		inst, err := Acquire(context.Background(), layout, request)
		if err != nil {
			t.Fatalf("acquire official Python 3: %v", err)
		}
		defer inst.Close()
		m := describe(b, inst, request.Version)
		fmt.Fprintf(b, "acquired_in=%s\n", time.Since(start))
		if m.Tool != toolenv.Python || !toolenv.Satisfies("3", m.Version) {
			t.Fatalf("Python 3 release manifest %+v does not satisfy request 3", m)
		}
		pyBin := filepath.Join(toolenv.BinDir(inst.Dir), "python3")
		work := t.TempDir()
		home := filepath.Join(work, "home")
		tmp := filepath.Join(work, "tmp")
		for _, d := range []string{home, tmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		script := filepath.Join(work, "main.py")
		pySrc := "import platform, sys\nprint('tool-supply-python-ok', '%d.%d.%d' % sys.version_info[:3], sys.platform, platform.machine())\n"
		if err := os.WriteFile(script, []byte(pySrc), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		env := []string{"PATH=" + toolenv.BinDir(inst.Dir) + ":/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + tmp, "PYTHONDONTWRITEBYTECODE=1"}
		run := exec.CommandContext(ctx, pyBin, "-I", "-B", script)
		run.Dir = work
		run.Env = env
		outBytes, err := run.CombinedOutput()
		fmt.Fprintf(b, "command=%s -I -B %s\noutput=%s\n", pyBin, script, strings.TrimSpace(string(outBytes)))
		if err != nil {
			t.Fatalf("provisioned Python failed to run a script: %v\n%s", err, outBytes)
		}
		if !strings.Contains(string(outBytes), "tool-supply-python-ok") {
			t.Fatalf("unexpected Python script output: %s", outBytes)
		}
		pyCore, _, _ := strings.Cut(m.Version, "+")
		if !strings.Contains(string(outBytes), "tool-supply-python-ok "+pyCore+" ") {
			t.Fatalf("Python script version output %q does not match manifest %q", outBytes, pyCore)
		}
		reuse, fresh, err := acquire(context.Background(), layout, request)
		if err != nil || fresh || reuse.Dir != inst.Dir {
			t.Fatalf("Python 3 reuse: fresh=%v dir=%s err=%v", fresh, reuse.Dir, err)
		}
		_ = reuse.Close()
		fmt.Fprintf(b, "reuse_request=3\nreuse_dir=%s\nreuse_result=same-exact-release\nresult=pass\n", reuse.Dir)
	})

	// pnpm: official registry package run under the selected managed Node
	// release; exact version selection, real package script, reuse and
	// distinct-version coexistence.
	t.Run("pnpm", func(t *testing.T) {
		b := open("pnpm")
		nodeSpec := toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}
		nodeInst, err := Acquire(context.Background(), layout, nodeSpec)
		if err != nil {
			t.Fatalf("acquire Node runtime for pnpm: %v", err)
		}
		defer nodeInst.Close()
		if nodeInst.Dir != nodeDir {
			t.Fatalf("selected Node release %s differs from acquired Node %s", nodeInst.Dir, nodeDir)
		}
		selectedNodeBin := toolenv.BinDir(nodeInst.Dir)
		nodeVersion, err := runProbe(context.Background(), filepath.Join(selectedNodeBin, "node"), "--version")
		if err != nil {
			t.Fatalf("probe selected Node for pnpm: %v", err)
		}
		fmt.Fprintf(b, "selected_node_published=%s\nselected_node_dir=%s\nselected_node_entry=%s\nselected_node_version=%s\n", nodeSpec.Version, nodeInst.Dir, filepath.Join(selectedNodeBin, "node"), strings.TrimSpace(nodeVersion))

		selectedNodeExe := filepath.Join(selectedNodeBin, "node")
		request := toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"}
		start := time.Now()
		inst, err := Acquire(WithNodeRuntime(context.Background(), selectedNodeExe), layout, request)
		if err != nil {
			t.Fatalf("acquire official pnpm 10.34.10: %v", err)
		}
		defer inst.Close()
		describe(b, inst, request.Version)
		fmt.Fprintf(b, "acquired_in=%s\n", time.Since(start))
		pnpmBin := filepath.Join(toolenv.BinDir(inst.Dir), "pnpm")
		work := t.TempDir()
		home := filepath.Join(work, "home")
		tmp := filepath.Join(work, "tmp")
		for _, d := range []string{home, tmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		env := []string{
			"PATH=" + selectedNodeBin + ":" + toolenv.BinDir(inst.Dir) + ":/usr/bin:/bin",
			"HOME=" + home,
			"TMPDIR=" + tmp,
			"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
			"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
			"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
			"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ver := exec.CommandContext(ctx, pnpmBin, "--version")
		ver.Dir = work
		ver.Env = env
		verOut, err := ver.CombinedOutput()
		fmt.Fprintf(b, "command=%s --version\noutput=%s\n", pnpmBin, strings.TrimSpace(string(verOut)))
		if err != nil {
			t.Fatalf("provisioned pnpm --version failed: %v\n%s", err, verOut)
		}
		if strings.TrimSpace(string(verOut)) != "10.34.10" {
			t.Fatalf("provisioned pnpm reports %q, want 10.34.10", verOut)
		}
		pkgJSON := "{\"name\":\"tool-supply-pnpm-probe\",\"version\":\"1.0.0\",\"private\":true,\"scripts\":{\"say\":\"node -e \\\"console.log('tool-supply-pnpm-ok')\\\"\"}}\n"
		if err := os.WriteFile(filepath.Join(work, "package.json"), []byte(pkgJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		run := exec.CommandContext(ctx, pnpmBin, "run", "--silent", "say")
		run.Dir = work
		run.Env = env
		runOut, err := run.CombinedOutput()
		fmt.Fprintf(b, "command=%s run --silent say\noutput=%s\n", pnpmBin, strings.TrimSpace(string(runOut)))
		if err != nil {
			t.Fatalf("provisioned pnpm failed to run a package script: %v\n%s", err, runOut)
		}
		if !strings.Contains(string(runOut), "tool-supply-pnpm-ok") {
			t.Fatalf("unexpected pnpm package-script output: %s", runOut)
		}
		reuse, fresh, err := acquire(context.Background(), layout, request)
		if err != nil || fresh || reuse.Dir != inst.Dir {
			t.Fatalf("pnpm reuse: fresh=%v dir=%s err=%v", fresh, reuse.Dir, err)
		}
		_ = reuse.Close()
		fmt.Fprintf(b, "reuse_request=10.34.10\nreuse_dir=%s\nreuse_result=same-exact-release\n", reuse.Dir)

		// A different claimed package-manager version selects a distinct
		// release without disturbing the first.
		otherReq := toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.9"}
		other, err := Acquire(WithNodeRuntime(context.Background(), selectedNodeExe), layout, otherReq)
		if err != nil {
			t.Fatalf("acquire official pnpm 10.34.9: %v", err)
		}
		defer other.Close()
		describe(b, other, otherReq.Version)
		if other.Dir == inst.Dir {
			t.Fatal("distinct pnpm versions must not share a release directory")
		}
		otherBin := filepath.Join(toolenv.BinDir(other.Dir), "pnpm")
		otherEnv := []string{
			"PATH=" + selectedNodeBin + ":" + toolenv.BinDir(other.Dir) + ":/usr/bin:/bin",
			"HOME=" + home,
			"TMPDIR=" + tmp,
		}
		otherVer := exec.CommandContext(ctx, otherBin, "--version")
		otherVer.Dir = work
		otherVer.Env = otherEnv
		otherOut, err := otherVer.CombinedOutput()
		fmt.Fprintf(b, "command=%s --version\noutput=%s\n", otherBin, strings.TrimSpace(string(otherOut)))
		if err != nil {
			t.Fatalf("provisioned pnpm 10.34.9 --version failed: %v\n%s", err, otherOut)
		}
		if strings.TrimSpace(string(otherOut)) != "10.34.9" {
			t.Fatalf("second pnpm release reports %q, want 10.34.9", otherOut)
		}
		// The first version is untouched and still runs.
		again := exec.CommandContext(ctx, pnpmBin, "--version")
		again.Dir = work
		again.Env = env
		againOut, err := again.CombinedOutput()
		fmt.Fprintf(b, "command=%s --version (after second version)\noutput=%s\n", pnpmBin, strings.TrimSpace(string(againOut)))
		if err != nil || strings.TrimSpace(string(againOut)) != "10.34.10" {
			t.Fatalf("first pnpm version disturbed: out=%q err=%v", againOut, err)
		}
		if err := toolenv.Validate(inst.Dir, request, runtime.GOOS, runtime.GOARCH); err != nil {
			t.Fatalf("first pnpm release no longer valid: %v", err)
		}
		fmt.Fprintf(b, "second_version_dir=%s\nisolation_result=both-releases-valid\nexact_input_versions=10.34.10,10.34.9\nresult=pass\n", other.Dir)
	})

	// Persist raw evidence per section next to the delivery; a failed write
	// is a failed acceptance, not a silent gap.
	var combined strings.Builder
	for _, s := range sections {
		fmt.Fprintf(&combined, "=== %s ===\n%s\n", s.name, s.b.String())
	}
	t.Logf("official distribution evidence:\n%s", combined.String())
	if evDir := os.Getenv("CV_TOOL_SUPPLY_EVIDENCE_DIR"); evDir != "" {
		if err := os.MkdirAll(evDir, 0o755); err != nil {
			t.Fatalf("create evidence dir %s: %v", evDir, err)
		}
		if err := os.WriteFile(filepath.Join(evDir, "official-download-evidence.txt"), []byte(combined.String()), 0o644); err != nil {
			t.Fatalf("write official-download-evidence.txt to %s: %v", evDir, err)
		}
		for _, s := range sections {
			name := strings.ReplaceAll(s.name, "/", "-") + "-evidence.txt"
			if err := os.WriteFile(filepath.Join(evDir, name), []byte(s.b.String()), 0o644); err != nil {
				t.Fatalf("write %s to %s: %v", name, evDir, err)
			}
		}
	}
	_ = gocache.ToolsLayout // referenced to keep the import pinned for readers
}

// TestOfficialLineResolutionNetwork proves the F1 fix against the real
// official release metadata: short Go/Node compatibility lines resolve to
// exact published stable release tokens for the host platform, without
// constructing bare-name archives. Metadata only, no artifact download.
//
//	CV_TOOL_SUPPLY_NET=1 go test ./internal/toolenv/provision -run TestOfficialLineResolutionNetwork -v
func TestOfficialLineResolutionNetwork(t *testing.T) {
	if os.Getenv("CV_TOOL_SUPPLY_NET") != "1" {
		t.Skip("official-network acceptance requires CV_TOOL_SUPPLY_NET=1")
	}
	log := os.Getenv("CV_TOOL_SUPPLY_LOG")
	write := func(text string) {
		if log == "" {
			return
		}
		f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		f.WriteString(text)
	}
	t.Run("go", func(t *testing.T) {
		got, err := resolveGoVersion(context.Background(), toolenv.Spec{Tool: toolenv.Go, Version: "1.27"}, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			t.Fatalf("resolve Go line 1.27: %v", err)
		}
		if !toolenv.Satisfies("1.27", got) || len(strings.Split(got, ".")) < 3 {
			t.Fatalf("resolved token %q is not an exact release on line 1.27", got)
		}
		write(fmt.Sprintf("tool=go request=1.27 resolved=%s platform=%s\n", got, runtime.GOOS+"/"+runtime.GOARCH))
	})
	t.Run("node", func(t *testing.T) {
		for _, line := range []string{"22", "22.14"} {
			got, err := resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: line}, runtime.GOOS, runtime.GOARCH)
			if err != nil {
				t.Fatalf("resolve Node line %s: %v", line, err)
			}
			if !toolenv.Satisfies(line, got) || len(strings.Split(got, ".")) < 3 {
				t.Fatalf("resolved token %q is not an exact release on line %s", got, line)
			}
			write(fmt.Sprintf("tool=node request=%s resolved=%s platform=%s\n", line, got, runtime.GOOS+"/"+runtime.GOARCH))
		}
	})
	t.Run("node-darwin-arm64", func(t *testing.T) {
		// Metadata only: the official dist index must prove darwin/arm64
		// support for line 22 via its real platform labels.
		got, err := resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22"}, "darwin", "arm64")
		if err != nil {
			t.Fatalf("resolve Node line 22 on darwin/arm64: %v", err)
		}
		if !toolenv.Satisfies("22", got) {
			t.Fatalf("resolved token %q is not on line 22", got)
		}
		write(fmt.Sprintf("tool=node request=22 resolved=%s platform=darwin/arm64\n", got))
	})
}
