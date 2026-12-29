//go:build linux

package procenv

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func mkdirTest(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mountFor(mounts []SandboxMount, host, box string) bool {
	for _, m := range mounts {
		if m.Host == host && m.Box == box {
			return true
		}
	}
	return false
}

// linkFor reports whether links contain a sandbox link at box pointing to
// target.
func linkFor(links []SandboxLink, box, target string) bool {
	for _, l := range links {
		if l.Link == box && l.Target == target {
			return true
		}
	}
	return false
}

func findLink(links []SandboxLink, box, target string) (SandboxLink, bool) {
	for _, l := range links {
		if l.Link == box && l.Target == target {
			return l, true
		}
	}
	return SandboxLink{}, false
}

func hasMountBox(mounts []SandboxMount, box string) bool {
	for _, m := range mounts {
		if m.Box == box {
			return true
		}
	}
	return false
}

func TestLinuxSystemRuntimeDoesNotClaimLocalTree(t *testing.T) {
	if !linuxSystemRuntime("/usr/bin/git") || !linuxSystemRuntime("/lib64/ld-linux-x86-64.so.2") {
		t.Fatal("distribution runtime paths must stay system runtime")
	}
	for _, p := range []string{"/usr/local", "/usr/local/bin", "/usr/local/bin/tool"} {
		if linuxSystemRuntime(p) {
			t.Fatalf("%s must need an explicit narrow grant, not ambient system runtime", p)
		}
	}
}

func TestLinuxExactMountsPreservesExactTargetAndSpelling(t *testing.T) {
	base := t.TempDir()
	realFile := filepath.Join(base, "cert.pem")
	writeTestFile(t, realFile, "sample\n", 0o644)
	writeTestFile(t, filepath.Join(base, "adjacent-secret.txt"), "private\n", 0o600)
	link := filepath.Join(base, "alias.pem")
	if err := os.Symlink("cert.pem", link); err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(base, "tree")
	mkdirTest(t, realDir)
	writeTestFile(t, filepath.Join(realDir, "inside.txt"), "ok\n", 0o644)
	dirLink := filepath.Join(base, "tree-link")
	if err := os.Symlink("tree", dirLink); err != nil {
		t.Fatal(err)
	}

	mounts, err := LinuxExactMounts([]string{realFile, link, dirLink})
	if err != nil {
		t.Fatalf("LinuxExactMounts: %v", err)
	}
	if !mountFor(mounts, realFile, realFile) {
		t.Fatalf("real file not mounted same-path: %+v", mounts)
	}
	if !mountFor(mounts, realFile, link) {
		t.Fatalf("symlink alias not mounted with original spelling: %+v", mounts)
	}
	if !mountFor(mounts, realDir, dirLink) {
		t.Fatalf("directory symlink alias not mounted: %+v", mounts)
	}
	if hasMountBox(mounts, base) || hasMountBox(mounts, filepath.Join(base, "adjacent-secret.txt")) {
		t.Fatalf("exact helper widened to parent or sibling: %+v", mounts)
	}
	if _, err := LinuxExactMounts([]string{filepath.Join(base, "missing")}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing exact path did not fail closed naming the path: %v", err)
	}
	if _, err := LinuxExactMounts([]string{filepath.Dir(linuxHome())}); err == nil || !strings.Contains(err.Error(), "home directory") {
		t.Fatalf("home ancestor did not fail closed: %v", err)
	}
}

func TestLinuxTLSMountsExactConfiguredCertsOnly(t *testing.T) {
	base := t.TempDir()
	cert := filepath.Join(base, "corp-ca.pem")
	writeTestFile(t, cert, "sample cert\n", 0o644)
	writeTestFile(t, filepath.Join(base, "unrelated.key"), "not granted\n", 0o600)
	link := filepath.Join(base, "configured-ca.pem")
	if err := os.Symlink("corp-ca.pem", link); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(base, "certs")
	mkdirTest(t, store)
	writeTestFile(t, filepath.Join(store, "ca.pem"), "ca\n", 0o644)

	env := []string{
		"SSL_CERT_FILE=" + link,
		"SSL_CERT_DIR=" + store + string(os.PathListSeparator) + filepath.Join(base, "absent"),
		"CURL_CA_BUNDLE=relative/path",
		"UNRELATED_SECRET=/etc/shadow",
	}
	mounts, err := LinuxTLSMounts(env)
	if err != nil {
		t.Fatalf("LinuxTLSMounts: %v", err)
	}
	if !mountFor(mounts, cert, link) {
		t.Fatalf("configured cert symlink spelling lost: %+v", mounts)
	}
	if !mountFor(mounts, store, store) {
		t.Fatalf("configured cert store not granted: %+v", mounts)
	}
	if hasMountBox(mounts, filepath.Join(base, "unrelated.key")) || hasMountBox(mounts, base) {
		t.Fatalf("TLS helper widened beyond exact configured paths: %+v", mounts)
	}
	if len(mounts) != 2 {
		t.Fatalf("mounts = %+v, want exactly cert target + store", mounts)
	}

	if _, err := LinuxTLSMounts([]string{"SSL_CERT_FILE=" + linuxHome()}); err == nil || !strings.Contains(err.Error(), "home directory") {
		t.Fatalf("broad TLS grant did not fail closed: %v", err)
	}
}

// syntheticGo writes a minimal Go distribution marker tree with bin/go and
// the pkg/tool + src companions required by the discovery layout.
func syntheticGo(t *testing.T, root string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, "VERSION"), "go1.99\n", 0o644)
	writeTestFile(t, filepath.Join(root, "bin", "go"), "#!/bin/sh\n", 0o755)
	mkdirTest(t, filepath.Join(root, "pkg", "tool", "linux_amd64"))
	mkdirTest(t, filepath.Join(root, "src"))
}

func TestLinuxToolMountsGoAliasAndDescendantDiscovery(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	mkdirTest(t, work)
	goRoot := filepath.Join(base, "opt", "go-1.99")
	syntheticGo(t, goRoot)
	aliasDir := filepath.Join(base, "opt", "go")
	if err := os.Symlink("go-1.99", aliasDir); err != nil {
		t.Fatal(err)
	}
	toolDir := filepath.Join(base, "toolbin")
	mkdirTest(t, toolDir)
	goLink := filepath.Join(toolDir, "go")
	if err := os.Symlink(filepath.Join(aliasDir, "bin", "go"), goLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-target", filepath.Join(toolDir, "broken")); err != nil {
		t.Fatal(err)
	}
	// A private adjacent directory next to the tool install must stay out.
	writeTestFile(t, filepath.Join(base, "opt", "private-secret.txt"), "private\n", 0o600)

	selected, err := ExecutableLookup("go", []string{toolDir})
	if err != nil {
		t.Fatalf("select go: %v", err)
	}
	tool, err := LinuxToolMounts(selected, work, []string{toolDir}, nil, false)
	if err != nil {
		t.Fatalf("LinuxToolMounts selected go: %v", err)
	}
	if tool.RealExecutable != filepath.Join(goRoot, "bin", "go") {
		t.Fatalf("real executable = %q", tool.RealExecutable)
	}
	if tool.Executable != goLink {
		t.Fatalf("alias spelling not preserved: %q, want %q", tool.Executable, goLink)
	}
	if !slices.Contains(tool.InstallRoots, goRoot) {
		t.Fatalf("install roots = %v, want %s", tool.InstallRoots, goRoot)
	}
	if !mountFor(tool.Mounts, goRoot, goRoot) || !mountFor(tool.Mounts, goRoot, aliasDir) {
		t.Fatalf("Go root real/alias mounts missing: %+v", tool.Mounts)
	}
	if !linkFor(tool.Links, goLink, filepath.Join(goRoot, "bin", "go")) {
		t.Fatalf("exact PATH-spelled entry link missing: mounts %+v links %+v", tool.Mounts, tool.Links)
	}
	if hasMountBox(tool.Mounts, toolDir) {
		t.Fatalf("ordinary PATH directory granted wholesale: %+v", tool.Mounts)
	}
	writeTestFile(t, filepath.Join(toolDir, "not-a-tool.txt"), "private\n", 0o600)
	if hasMountBox(tool.Mounts, filepath.Join(toolDir, "not-a-tool.txt")) {
		t.Fatalf("non-tool PATH file granted: %+v", tool.Mounts)
	}
	if hasMountBox(tool.Mounts, filepath.Join(base, "opt")) || hasMountBox(tool.Mounts, filepath.Join(base, "opt", "private-secret.txt")) {
		t.Fatalf("helper widened to mixed parent/private sibling: %+v", tool.Mounts)
	}

	// Shell selected, go only reachable as a descendant through the trusted
	// PATH alias: the verified Go root must still be granted.
	shell, err := ExecutableLookup("sh", []string{"/usr/bin", "/bin"})
	if err != nil {
		t.Fatalf("select sh: %v", err)
	}
	desc, err := LinuxToolMounts(shell, work, []string{toolDir, "/usr/bin", "/bin"}, nil, false)
	if err != nil {
		t.Fatalf("LinuxToolMounts shell with descendant alias: %v", err)
	}
	if !mountFor(desc.Mounts, goRoot, goRoot) || !mountFor(desc.Mounts, goRoot, aliasDir) {
		t.Fatalf("descendant go root not discovered from trusted PATH: %+v", desc.Mounts)
	}
}

func TestLinuxToolMountsNodeNpmAliasedPath(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	mkdirTest(t, work)
	nodeRoot := filepath.Join(base, "opt", "node-v1")
	writeTestFile(t, filepath.Join(nodeRoot, "bin", "node"), "#!/bin/sh\n", 0o755)
	mkdirTest(t, filepath.Join(nodeRoot, "include", "node"))
	writeTestFile(t, filepath.Join(nodeRoot, "lib", "node_modules", "npm", "package.json"),
		`{"name":"npm","bin":{"npm":"bin/npm-cli.js"}}`, 0o644)
	npmTarget := filepath.Join(nodeRoot, "lib", "node_modules", "npm", "bin", "npm-cli.js")
	writeTestFile(t, npmTarget, "#!/usr/bin/env node\n", 0o755)
	npmLink := filepath.Join(nodeRoot, "bin", "npm")
	if err := os.Symlink("../lib/node_modules/npm/bin/npm-cli.js", npmLink); err != nil {
		t.Fatal(err)
	}
	nodeAlias := filepath.Join(base, "opt", "node")
	if err := os.Symlink("node-v1", nodeAlias); err != nil {
		t.Fatal(err)
	}
	pathDir := filepath.Join(nodeAlias, "bin")

	selected, err := ExecutableLookup("npm", []string{pathDir})
	if err != nil {
		t.Fatalf("select npm: %v", err)
	}
	tool, err := LinuxToolMounts(selected, work, []string{pathDir}, nil, false)
	if err != nil {
		t.Fatalf("LinuxToolMounts npm: %v", err)
	}
	if tool.RealExecutable != npmTarget {
		t.Fatalf("real executable = %q, want %q", tool.RealExecutable, npmTarget)
	}
	if tool.Executable != selected {
		t.Fatalf("npm alias spelling not preserved: %q, want %q", tool.Executable, selected)
	}
	if !mountFor(tool.Mounts, nodeRoot, nodeRoot) || !mountFor(tool.Mounts, nodeRoot, nodeAlias) {
		t.Fatalf("Node root real/alias mounts missing: %+v", tool.Mounts)
	}
	// The path directory itself lives through the alias mount; binding it
	// separately would nest a mount under the read-only alias root.
	if hasMountBox(tool.Mounts, pathDir) {
		t.Fatalf("nested PATH directory mount emitted: %+v", tool.Mounts)
	}
}

func TestLinuxToolMountsJSPackageAndReleaseTree(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	mkdirTest(t, work)

	// Claude-style dedicated package under a mixed global node_modules
	// parent: only the package root may be granted.
	pkg := filepath.Join(base, "local", "lib", "node_modules", "@vendor", "cli")
	writeTestFile(t, filepath.Join(pkg, "package.json"),
		`{"name":"@vendor/cli","bin":{"cli":"bin/cli.exe"}}`, 0o644)
	writeTestFile(t, filepath.Join(pkg, "bin", "cli.exe"), "#!/bin/sh\n", 0o755)
	writeTestFile(t, filepath.Join(base, "local", "lib", "secret.txt"), "private\n", 0o600)
	toolDir := filepath.Join(base, "local", "bin")
	mkdirTest(t, toolDir)
	cliLink := filepath.Join(toolDir, "cli")
	if err := os.Symlink("../lib/node_modules/@vendor/cli/bin/cli.exe", cliLink); err != nil {
		t.Fatal(err)
	}
	selected, err := ExecutableLookup("cli", []string{toolDir})
	if err != nil {
		t.Fatal(err)
	}
	cli, err := LinuxToolMounts(selected, work, []string{toolDir}, nil, false)
	if err != nil {
		t.Fatalf("LinuxToolMounts package: %v", err)
	}
	if !linkFor(cli.Links, cliLink, filepath.Join(pkg, "bin", "cli.exe")) {
		t.Fatalf("exact PATH-spelled entry link missing: mounts %+v links %+v", cli.Mounts, cli.Links)
	}
	if hasMountBox(cli.Mounts, toolDir) {
		t.Fatalf("ordinary PATH directory granted wholesale: %+v", cli.Mounts)
	}
	if hasMountBox(cli.Mounts, filepath.Join(base, "local", "lib")) || hasMountBox(cli.Mounts, filepath.Join(base, "local")) {
		t.Fatalf("mixed global prefix granted: %+v", cli.Mounts)
	}
	if cli.Executable != cliLink {
		t.Fatalf("cli alias not preserved: %q", cli.Executable)
	}

	// Pi-style hoisted release tree: package.json dependencies + lock +
	// node_modules, with .bin symlink into the package bundle.
	release := filepath.Join(base, "share", "pi", "releases", "1.0")
	writeTestFile(t, filepath.Join(release, "package.json"),
		`{"dependencies":{"@scope/pi":"1.0"}}`, 0o644)
	writeTestFile(t, filepath.Join(release, "package-lock.json"), `{}`, 0o644)
	piPkg := filepath.Join(release, "node_modules", "@scope", "pi")
	writeTestFile(t, filepath.Join(piPkg, "package.json"),
		`{"name":"@scope/pi","bin":{"pi":"dist/bundle/cli.js"}}`, 0o644)
	writeTestFile(t, filepath.Join(piPkg, "dist", "bundle", "cli.js"), "#!/usr/bin/env node\n", 0o755)
	binDir := filepath.Join(release, "node_modules", ".bin")
	mkdirTest(t, binDir)
	piBinLink := filepath.Join(binDir, "pi")
	if err := os.Symlink("../@scope/pi/dist/bundle/cli.js", piBinLink); err != nil {
		t.Fatal(err)
	}
	piLink := filepath.Join(toolDir, "pi")
	if err := os.Symlink(piBinLink, piLink); err != nil {
		t.Fatal(err)
	}
	selectedPi, err := ExecutableLookup("pi", []string{toolDir})
	if err != nil {
		t.Fatal(err)
	}
	pi, err := LinuxToolMounts(selectedPi, work, []string{toolDir}, nil, false)
	if err != nil {
		t.Fatalf("LinuxToolMounts pi: %v", err)
	}
	if !mountFor(pi.Mounts, release, release) {
		t.Fatalf("dedicated release root not granted: %+v", pi.Mounts)
	}
	if hasMountBox(pi.Mounts, filepath.Join(base, "share", "pi")) || hasMountBox(pi.Mounts, filepath.Join(base, "share")) {
		t.Fatalf("release parent widened: %+v", pi.Mounts)
	}
	if pi.Executable != piLink {
		t.Fatalf("pi alias not preserved: %q", pi.Executable)
	}
}

func TestLinuxToolMountsCodexReleaseAlias(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	mkdirTest(t, work)
	release := filepath.Join(base, ".codex", "packages", "standalone", "releases", "1.0")
	writeTestFile(t, filepath.Join(release, "bin", "codex"), "#!/bin/sh\n", 0o755)
	mkdirTest(t, filepath.Join(release, "resources"))
	mkdirTest(t, filepath.Join(release, "path"))
	writeTestFile(t, filepath.Join(release, "codex-package.json"),
		`{"layoutVersion":1,"entrypoint":"bin/codex","resourcesDir":"resources","pathDir":"path"}`, 0o644)
	current := filepath.Join(base, ".codex", "packages", "standalone", "current")
	if err := os.Symlink(filepath.Join("releases", "1.0"), current); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(base, ".codex", "auth.json"), "identity-secret\n", 0o600)
	toolDir := filepath.Join(base, "localbin")
	mkdirTest(t, toolDir)
	codexLink := filepath.Join(toolDir, "codex")
	if err := os.Symlink(filepath.Join(current, "bin", "codex"), codexLink); err != nil {
		t.Fatal(err)
	}
	selected, err := ExecutableLookup("codex", []string{toolDir})
	if err != nil {
		t.Fatal(err)
	}
	tool, err := LinuxToolMounts(selected, work, []string{toolDir}, nil, false)
	if err != nil {
		t.Fatalf("LinuxToolMounts codex: %v", err)
	}
	if !mountFor(tool.Mounts, release, release) || !mountFor(tool.Mounts, release, current) {
		t.Fatalf("codex real/alias root missing: %+v", tool.Mounts)
	}
	if hasMountBox(tool.Mounts, filepath.Join(base, ".codex")) || hasMountBox(tool.Mounts, filepath.Join(base, ".codex", "auth.json")) {
		t.Fatalf("standalone release widened to identity tree: %+v", tool.Mounts)
	}
	if tool.Executable != codexLink {
		t.Fatalf("codex alias not preserved: %q", tool.Executable)
	}
}

func TestLinuxToolMountsJDKRequiresTrustedSelectionOrRoot(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	mkdirTest(t, work)
	jdk := filepath.Join(base, "jdk")
	java := filepath.Join(jdk, "bin", "java")
	writeTestFile(t, java, "#!/bin/sh\n", 0o755)
	writeTestFile(t, filepath.Join(jdk, "lib", "modules"), "image\n", 0o644)
	writeTestFile(t, filepath.Join(jdk, "release"), "JAVA_VERSION=\"25\"\n", 0o644)

	if _, err := LinuxToolMounts(java, work, nil, nil, false); err == nil {
		t.Fatalf("arbitrary absolute platform executable was accepted without trust")
	}
	explicit, err := LinuxToolMounts(java, work, nil, []string{jdk}, false)
	if err != nil {
		t.Fatalf("authorized root selection: %v", err)
	}
	if !mountFor(explicit.Mounts, jdk, jdk) || explicit.Executable != java {
		t.Fatalf("authorized JDK grant wrong: %+v exec=%q", explicit.Mounts, explicit.Executable)
	}
	trusted, err := LinuxToolMounts(java, work, nil, nil, true)
	if err != nil {
		t.Fatalf("trusted selection: %v", err)
	}
	if !mountFor(trusted.Mounts, jdk, jdk) {
		t.Fatalf("trusted JDK root not inferred from marker: %+v", trusted.Mounts)
	}
}

// TestLinuxToolMountsOrdinaryPathEntryExactOnly proves the ~/.local/bin
// contract: an ordinary user-owned PATH directory is authorized for
// executable discovery and launch only. Each executable receives one exact
// entry (plus its verified companion root when it has one); sibling files,
// subdirectories and unverified trees stay outside every grant.
func TestLinuxToolMountsOrdinaryPathEntryExactOnly(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	mkdirTest(t, work)
	localBin := filepath.Join(base, ".local", "bin")
	mkdirTest(t, localBin)
	plainScript := filepath.Join(localBin, "deploy")
	writeTestFile(t, plainScript, "#!/bin/sh\n", 0o755)
	writeTestFile(t, filepath.Join(localBin, "notes.txt"), "private\n", 0o600)
	mkdirTest(t, filepath.Join(localBin, "subdir"))
	writeTestFile(t, filepath.Join(localBin, "subdir", "nested.sh"), "#!/bin/sh\n", 0o755)
	writeTestFile(t, filepath.Join(base, ".local", "private-state"), "secret\n", 0o600)

	selected, err := ExecutableLookup("deploy", []string{localBin})
	if err != nil {
		t.Fatal(err)
	}
	tool, err := LinuxToolMounts(selected, work, []string{localBin}, nil, false)
	if err != nil {
		t.Fatalf("LinuxToolMounts ordinary PATH entry: %v", err)
	}
	if !mountFor(tool.Mounts, plainScript, plainScript) {
		t.Fatalf("exact executable entry missing: %+v", tool.Mounts)
	}
	if tool.Executable != plainScript {
		t.Fatalf("executable spelling = %q, want %q", tool.Executable, plainScript)
	}
	for _, denied := range []string{
		localBin,
		filepath.Join(localBin, "notes.txt"),
		filepath.Join(localBin, "subdir"),
		filepath.Join(localBin, "subdir", "nested.sh"),
		filepath.Join(base, ".local"),
		filepath.Join(base, ".local", "private-state"),
	} {
		if hasMountBox(tool.Mounts, denied) {
			t.Fatalf("grant widened to %s: %+v", denied, tool.Mounts)
		}
	}

	// A descendant shell in the same entry resolves the alias name again:
	// the exact entry mount carries it without any directory grant.
	shell, err := ExecutableLookup("sh", []string{"/usr/bin", "/bin"})
	if err != nil {
		t.Fatal(err)
	}
	desc, err := LinuxToolMounts(shell, work, []string{localBin}, nil, false)
	if err != nil {
		t.Fatalf("LinuxToolMounts descendant: %v", err)
	}
	if !mountFor(desc.Mounts, plainScript, plainScript) {
		t.Fatalf("descendant exact entry missing: %+v", desc.Mounts)
	}
	if hasMountBox(desc.Mounts, localBin) {
		t.Fatalf("descendant grant widened to the PATH directory: %+v", desc.Mounts)
	}
}

// TestLinuxToolMountsPathScanEntriesStayOptional proves grants discovered
// from the trusted PATH are opportunistic (skipped safely if the entry
// vanishes during an atomic tool update), while the selected executable and
// the grants it needs stay required.
func TestLinuxToolMountsPathScanEntriesStayOptional(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	mkdirTest(t, work)
	toolDir := filepath.Join(base, "bin")
	mkdirTest(t, toolDir)
	plain := filepath.Join(toolDir, "deploy")
	writeTestFile(t, plain, "#!/bin/sh\n", 0o755)
	transient := filepath.Join(toolDir, "clickvibe-server.new")
	writeTestFile(t, transient, "#!/bin/sh\n", 0o755)
	goRoot := filepath.Join(base, "opt", "go-1.99")
	syntheticGo(t, goRoot)
	if err := os.Symlink(filepath.Join(goRoot, "bin", "go"), filepath.Join(toolDir, "go")); err != nil {
		t.Fatal(err)
	}
	findMount := func(mounts []SandboxMount, host, box string) (SandboxMount, bool) {
		for _, m := range mounts {
			if m.Host == host && m.Box == box {
				return m, true
			}
		}
		return SandboxMount{}, false
	}

	shell, err := ExecutableLookup("sh", []string{"/usr/bin", "/bin"})
	if err != nil {
		t.Fatal(err)
	}
	desc, err := LinuxToolMounts(shell, work, []string{toolDir, "/usr/bin", "/bin"}, nil, false)
	if err != nil {
		t.Fatalf("descendant PATH grants: %v", err)
	}
	for _, p := range []string{plain, transient} {
		m, ok := findMount(desc.Mounts, p, p)
		if !ok || !m.Optional {
			t.Fatalf("PATH-scanned entry %s must be optional: %+v", p, desc.Mounts)
		}
	}
	if m, ok := findMount(desc.Mounts, goRoot, goRoot); !ok || !m.Optional {
		t.Fatalf("unrelated PATH companion root %s must be optional: %+v", goRoot, desc.Mounts)
	}
	link := filepath.Join(toolDir, "go")
	if l, ok := findLink(desc.Links, link, filepath.Join(goRoot, "bin", "go")); !ok {
		t.Fatalf("go alias link missing: %+v", desc.Links)
	} else if !l.Optional {
		t.Fatalf("unrelated PATH alias link must be optional: %+v", l)
	}

	// Selecting an entry grants it as required.
	selected, err := ExecutableLookup("deploy", []string{toolDir})
	if err != nil {
		t.Fatal(err)
	}
	tool, err := LinuxToolMounts(selected, work, []string{toolDir}, nil, false)
	if err != nil {
		t.Fatalf("selected PATH entry: %v", err)
	}
	if m, ok := findMount(tool.Mounts, plain, plain); !ok || m.Optional {
		t.Fatalf("selected entry must be required: %+v", tool.Mounts)
	}
	// Selecting a companion-root tool promotes its verified root and alias.
	selectedGo, err := ExecutableLookup("go", []string{toolDir})
	if err != nil {
		t.Fatal(err)
	}
	goTool, err := LinuxToolMounts(selectedGo, work, []string{toolDir}, nil, false)
	if err != nil {
		t.Fatalf("selected go: %v", err)
	}
	if m, ok := findMount(goTool.Mounts, goRoot, goRoot); !ok || m.Optional {
		t.Fatalf("selected companion root must be required: %+v", goTool.Mounts)
	}
	if l, ok := findLink(goTool.Links, link, filepath.Join(goRoot, "bin", "go")); !ok || l.Optional {
		t.Fatalf("selected alias link must be required: %+v", goTool.Links)
	}
}

func TestLinuxToolMountsRejectsWorktreeSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	mkdirTest(t, work)
	privateDir := filepath.Join(base, "private")
	privateExe := filepath.Join(privateDir, "runner")
	writeTestFile(t, privateExe, "#!/bin/sh\n", 0o755)
	writeTestFile(t, filepath.Join(privateDir, "secret.txt"), "private\n", 0o600)
	repoTool := filepath.Join(work, "tool")
	if err := os.Symlink(privateExe, repoTool); err != nil {
		t.Fatal(err)
	}
	selected, err := ExecutableLookup("./tool", []string{})
	if err == nil {
		t.Fatalf("test setup: relative lookup expected refusal, got %s", selected)
	}
	selected, err = ExecutableLookup(repoTool, nil)
	if err != nil {
		t.Fatal(err)
	}
	tool, err := LinuxToolMounts(selected, work, nil, nil, false)
	if err == nil {
		if hasMountBox(tool.Mounts, privateDir) || hasMountBox(tool.Mounts, privateExe) {
			t.Fatalf("repository symlink target was granted: %+v", tool.Mounts)
		}
		t.Fatalf("worktree symlink escape accepted: %+v", tool)
	}
	if !strings.Contains(err.Error(), "resolves outside the worktree") {
		t.Fatalf("unexpected escape error: %v", err)
	}
}
