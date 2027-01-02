//go:build linux

package procenv

// Narrow install/package provenance for Linux sandbox read grants (#1017).
// Discovery uses explicit layout markers, never a directory named "bin" or
// a mixed global prefix, and never recursively walks personal directories.
// The trusted controlled PATH may contain tool aliases (a symlink to a
// versioned Go/Node/JS/Codex/JDK tree); each alias is examined at most once
// and only its verified dedicated install/package root is granted. An
// absent, broken or unrecognized alias is skipped independently so an
// ordinary launch is never failed by an unrelated PATH entry. Only an exact
// executable entry discovered in a trusted PATH directory stays optional
// through launch, so a staging file removed by an atomic tool update is
// skipped instead of failing the selected command; verified companion roots
// and aliases, the selected tool and explicit roots fail closed.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// maxToolPathCandidates bounds how many PATH entries are inspected across
	// one launch; maxToolDirEntries bounds one directory read.
	maxToolPathCandidates = 512
	maxToolDirEntries     = 256
	maxToolReadBytes      = 1 << 20
)

// LinuxToolMounts resolves one trusted-selected executable plus the trusted
// controlled tool directories into read-only sandbox mounts. selected must
// already be resolved from trusted provenance:
//   - a bare name resolved through procenv.ExecutableLookup on toolPath,
//   - a checkout-relative executable already under workDir,
//   - an absolute model/project executable when trustedSelection is true,
//   - an absolute platform-request path only when it already lies under
//     workDir, a trusted tool directory, the system runtime or an
//     independently authorized root (trustedSelection false).
//
// authorizedRoots are independent administrative grants of dedicated tool
// installation directories; they are validated and mounted as given, never
// inferred from a caller path. An explicitly trusted selected executable
// outside every trusted location may still receive its exact resolved target
// mount, but without package proof no companion tree is inferred.
func LinuxToolMounts(selected, workDir string, toolPath, authorizedRoots []string, trustedSelection bool) (LinuxTool, error) {
	if strings.TrimSpace(selected) == "" {
		return LinuxTool{}, fmt.Errorf("linux tool mounts: empty selected executable")
	}
	selClean, err := linuxCleanAbsolute(selected)
	if err != nil {
		return LinuxTool{}, fmt.Errorf("linux tool mounts selected: %w", err)
	}
	work := ""
	if strings.TrimSpace(workDir) != "" {
		work, err = linuxCleanAbsolute(workDir)
		if err != nil {
			return LinuxTool{}, fmt.Errorf("linux tool mounts workdir: %w", err)
		}
	}

	mb := newMountBuilder()
	var roots []string
	rootSeen := map[string]bool{}
	recordRoot := func(root string) {
		if !rootSeen[root] {
			rootSeen[root] = true
			roots = append(roots, root)
		}
	}
	addRootMount := func(root string, box string) {
		if box == "" || box == root {
			if !linuxSystemRuntime(root) {
				_ = mb.add(root, root, true)
			}
			return
		}
		// The alias box must never collide with the worktree or a broad
		// mixed directory; an unsafe alias is skipped rather than widening.
		if work != "" && (box == work || linuxPathContains(work, box) || linuxPathContains(box, work)) {
			return
		}
		if err := linuxRejectBroad(box, "linux tool alias"); err != nil {
			return
		}
		_ = mb.add(root, box, true)
	}
	addRootWithLinks := func(root string, links []linuxLinkStep) {
		recordRoot(root)
		addRootMount(root, root)
		for _, step := range links {
			if step.Link == "" || step.Link == root {
				continue
			}
			if work != "" && (step.Link == work || linuxPathContains(work, step.Link)) {
				continue // repository-controlled symlink: never an inferred grant
			}
			realLink, err := filepath.EvalSymlinks(step.Link)
			if err != nil {
				continue
			}
			if filepath.Clean(realLink) == root {
				addRootMount(root, step.Link)
			}
		}
	}

	// Independently authorized installation roots are explicit grants.
	var explicitDirs []string
	for i, raw := range authorizedRoots {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		clean, err := linuxCleanAbsolute(raw)
		if err != nil {
			return LinuxTool{}, fmt.Errorf("linux tool authorized root[%d]: %w", i, err)
		}
		real, fi, _, err := linuxResolve(clean)
		if err != nil {
			return LinuxTool{}, fmt.Errorf("linux tool authorized root[%d] %q: %w", i, clean, err)
		}
		if !fi.IsDir() {
			return LinuxTool{}, fmt.Errorf("linux tool authorized root[%d]: %q is not a directory", i, clean)
		}
		if err := linuxVerifyRootBoundary(real, work); err != nil {
			return LinuxTool{}, err
		}
		explicitDirs = append(explicitDirs, clean, real)
		recordRoot(real)
		addRootMount(real, real)
		if clean != real {
			addRootMount(real, clean)
		}
	}
	insideExplicit := func(path string) bool {
		for _, dir := range explicitDirs {
			if linuxPathContains(dir, path) {
				return true
			}
		}
		return false
	}

	// Trusted controlled tool directories: bind each safe directory as
	// spelled, map a symlinked directory to its verified dedicated root at
	// both real and alias paths, and remember the rest for one-level alias
	// discovery below.
	type scanDir struct{ clean, real string }
	var scans []scanDir
	seenPath := map[string]bool{}
	for i, raw := range toolPath {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		clean, err := linuxCleanAbsolute(raw)
		if err != nil {
			return LinuxTool{}, fmt.Errorf("linux tool path[%d]: %w", i, err)
		}
		if seenPath[clean] {
			continue
		}
		seenPath[clean] = true
		if err := linuxRejectBroad(clean, "linux tool path"); err != nil {
			return LinuxTool{}, err
		}
		fi, err := os.Stat(clean)
		if err != nil || !fi.IsDir() {
			continue // absent or unusable PATH entry: skip independently
		}
		real, rfi, _, err := linuxResolve(clean)
		if err != nil || !rfi.IsDir() {
			continue
		}
		if err := linuxRejectBroad(real, "linux tool path"); err != nil {
			return LinuxTool{}, err
		}
		if linuxSystemRuntime(clean) || linuxSystemRuntime(real) {
			continue // covered by the sandbox system runtime
		}
		if work != "" && (clean == work || linuxPathContains(clean, work) || linuxPathContains(work, clean)) {
			continue // never bind a worktree ancestor/relative PATH entry
		}
		// A trusted PATH directory is never granted wholesale: an ordinary
		// directory (for example ~/.local/bin) is authorized for executable
		// discovery and launch only, so its entries are resolved below and
		// granted exactly — the executable file itself plus its verified
		// companion root. Unrelated files and subdirectories stay invisible
		// and are never read.
		if real != clean {
			if root := firstUsableRoot(findRootCandidatesForDir(real), work); root != "" {
				recordRoot(root)
				addRootMount(root, root)
				addRootMount(root, aliasRootFor(root, real, clean))
				continue
			}
		}
		scans = append(scans, scanDir{clean: clean, real: real})
	}

	// One-level executable-alias discovery inside trusted tool dirs:
	// descendants such as `sh -c 'go version'` find verified companion roots
	// through the authorized PATH aliases without scanning personal trees.
	if len(scans) > maxToolDirEntries {
		scans = scans[:maxToolDirEntries]
	}
	budget := maxToolPathCandidates
	for _, dir := range scans {
		if budget <= 0 {
			break
		}
		entries, err := os.ReadDir(dir.real)
		if err != nil {
			continue
		}
		if len(entries) > maxToolDirEntries {
			entries = entries[:maxToolDirEntries]
		}
		explicitDir := insideExplicit(dir.clean) || insideExplicit(dir.real)
		for _, entry := range entries {
			if budget <= 0 {
				break
			}
			budget--
			name := entry.Name()
			if name == "" || name == "." || name == ".." {
				continue
			}
			hostPath := filepath.Join(dir.clean, name)
			ok, err := executableFile(hostPath)
			if err != nil || !ok {
				continue
			}
			realExe, realFI, links, err := linuxResolve(hostPath)
			if err != nil || !realFI.Mode().IsRegular() {
				continue
			}
			if explicitDir && (insideExplicit(realExe) || linuxSystemRuntime(realExe) ||
				toolDirsRefuseCredential(realExe) != "") {
				continue // Already visible, or excluded by the credential boundary.
			}
			for _, root := range findRootCandidatesForExe(realExe) {
				if linuxVerifyRootBoundary(root, work) != nil || (explicitDir && toolDirsRefuseCredential(root) != "") {
					continue
				}
				addRootWithLinks(root, links)
				break
			}
			if explicitDir {
				// The bind provides the host's own symlink. An external target
				// is reachable only through an independently proven runtime.
				continue
			}
			// The PATH spelling itself stays resolvable for descendants:
			// the exact executable is granted at its trusted alias name
			// (omitted when a verified root bind already covers it). Only
			// the file enters the grant — never its directory, its other
			// files or any subdirectory.
			if err := linuxRejectBroad(realExe, "linux tool entry"); err != nil {
				continue
			}
			if err := linuxRejectBroad(hostPath, "linux tool entry"); err != nil {
				continue
			}
			_ = mb.addFileMode(realExe, hostPath, true)
		}
	}

	// Selected executable resolution.
	selReal, selFI, selLinks, err := linuxResolve(selClean)
	if err != nil {
		return LinuxTool{}, fmt.Errorf("linux tool selected %q: %w", selClean, err)
	}
	if !selFI.Mode().IsRegular() || selFI.Mode().Perm()&0o111 == 0 {
		return LinuxTool{}, fmt.Errorf("linux tool selected %q is not an executable regular file", selClean)
	}
	if reason, bad := mb.broken[selClean]; bad {
		// A hostile alias inside a bound tree would dangle inside the
		// sandbox; the selected tool must fail closed instead of launching
		// and failing mid-run (Issue #1017).
		return LinuxTool{}, fmt.Errorf("linux tool selected %q: %s", selClean, reason)
	}
	selInWork := work != "" && linuxPathContains(work, selClean)
	if selInWork {
		if !(linuxPathContains(work, selReal) || linuxSystemRuntime(selReal) || mb.covers(selReal)) {
			return LinuxTool{}, &ToolPolicyError{fmt.Sprintf("linux tool selected %q resolves outside the worktree to %q and is not an authorized tool", selClean, selReal)}
		}
	} else {
		if !trustedSelection && !linuxSelectedUnderTrusted(selClean, selReal, toolPath, authorizedRoots) {
			return LinuxTool{}, &ToolPolicyError{fmt.Sprintf("linux tool selected %q is outside the trusted tool directories, worktree and authorized roots", selClean)}
		}
		explicitEntry := insideExplicit(selClean)
		if explicitEntry && toolDirsRefuseCredential(selReal) != "" {
			return LinuxTool{}, &ToolPolicyError{"trusted tool directory selection resolves into an AI CLI credential directory"}
		}
		pickedRoot := ""
		for _, root := range findRootCandidatesForExe(selReal) {
			if linuxVerifyRootBoundary(root, work) != nil || (explicitEntry && toolDirsRefuseCredential(root) != "") {
				continue
			}
			addRootWithLinks(root, selLinks)
			pickedRoot = root
			break
		}
		if pickedRoot == "" && !mb.covers(selReal) && !linuxSystemRuntime(selReal) {
			if explicitEntry {
				return LinuxTool{}, &ToolPolicyError{"trusted tool directory selection resolves outside configured directories and verified runtime roots"}
			}
			// Explicit trusted selection may mount an exact standalone
			// executable target; no companion directory is inferred. The
			// alias spelling is kept as the sandbox path when it differs, so
			// the launcher and its shell descendants resolve the same name.
			if err := linuxRejectBroad(selReal, "linux tool selected"); err != nil {
				return LinuxTool{}, err
			}
			if err := mb.addFileMode(selReal, selClean, false); err != nil {
				return LinuxTool{}, err
			}
		}
	}
	// Everything the selected executable resolves through is required: a
	// grant first discovered while scanning the PATH must not stay optional
	// if it is the selected tool or covers it.
	mb.require(selReal)
	mb.require(selClean)

	executable := ""
	switch {
	case mb.linkTarget(selClean) == selReal && linuxVisible(mb, selReal, work):
		// A sandbox-visible link already resolves the alias spelling to the
		// canonical file: the launcher keeps its alias name while the
		// runtime sees the real path after resolving the link.
		executable = selClean
	case linuxAliasVisible(mb, selClean, selLinks, work):
		executable = selClean
	case linuxVisible(mb, selReal, work):
		executable = selReal
	default:
		return LinuxTool{}, fmt.Errorf("linux tool selected %q is not reachable inside the sandbox after verified grants", selClean)
	}
	return LinuxTool{
		Executable:     executable,
		RealExecutable: selReal,
		InstallRoots:   roots,
		Mounts:         mb.mounts(),
		Links:          mb.linksList(),
	}, nil
}

// aliasRootFor maps the root-relative suffix of realDir back onto the
// trusted PATH spelling cleanDir (for example node/bin -> node).
func aliasRootFor(root, realDir, cleanDir string) string {
	rel, err := filepath.Rel(root, realDir)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return cleanDir
	}
	suffix := string(filepath.Separator) + rel
	if strings.HasSuffix(cleanDir, suffix) {
		return strings.TrimSuffix(cleanDir, suffix)
	}
	return cleanDir
}

func linuxVerifyRootBoundary(root, work string) error {
	clean, err := linuxCleanAbsolute(root)
	if err != nil {
		return fmt.Errorf("linux tool root: %w", err)
	}
	if clean != root {
		return fmt.Errorf("linux tool root %q is not canonical", root)
	}
	fi, err := os.Stat(clean)
	if err != nil {
		return fmt.Errorf("linux tool root %q: %w", clean, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("linux tool root %q is not a directory", clean)
	}
	if err := linuxRejectBroad(clean, "linux tool root"); err != nil {
		return err
	}
	if work != "" && (clean == work || linuxPathContains(clean, work) || linuxPathContains(work, clean)) {
		return fmt.Errorf("linux tool root %q overlaps the worktree %q", clean, work)
	}
	return nil
}

func firstUsableRoot(candidates []string, work string) string {
	for _, root := range candidates {
		if linuxVerifyRootBoundary(root, work) == nil {
			return root
		}
	}
	return ""
}

func linuxSelectedUnderTrusted(selClean, selReal string, toolPath, authorizedRoots []string) bool {
	if linuxSystemRuntime(selClean) || linuxSystemRuntime(selReal) {
		return true
	}
	for _, raw := range toolPath {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		clean, err := linuxCleanAbsolute(raw)
		if err != nil {
			continue
		}
		if linuxPathContains(clean, selClean) || linuxPathContains(clean, selReal) {
			return true
		}
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			real = filepath.Clean(real)
			if linuxPathContains(real, selClean) || linuxPathContains(real, selReal) {
				return true
			}
		}
	}
	for _, raw := range authorizedRoots {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		clean, err := linuxCleanAbsolute(raw)
		if err != nil {
			continue
		}
		if linuxPathContains(clean, selClean) || linuxPathContains(clean, selReal) {
			return true
		}
		if real, err := filepath.EvalSymlinks(clean); err == nil {
			real = filepath.Clean(real)
			if linuxPathContains(real, selClean) || linuxPathContains(real, selReal) {
				return true
			}
		}
	}
	return false
}

func linuxVisible(mb *mountBuilder, p, work string) bool {
	if linuxSystemRuntime(p) {
		return true
	}
	if work != "" && linuxPathContains(work, p) {
		return true
	}
	return mb.covers(p)
}

func linuxAliasVisible(mb *mountBuilder, selected string, links []linuxLinkStep, work string) bool {
	if !linuxVisible(mb, selected, work) {
		return false
	}
	for _, step := range links {
		if !linuxVisible(mb, step.Link, work) || !linuxVisible(mb, step.Target, work) {
			return false
		}
	}
	return true
}

// linuxRefuseToolRoot refuses mixed global prefixes and the closed system
// runtime as companion tool roots. /usr/local is explicitly outside the
// distribution runtime and is a host-installed mixed tree — on runner images
// it carries a Node/npm prefix plus unrelated tools (ghcup and others), so a
// marker match on /usr/local itself (bin/node + include/node + the hoisted
// npm package) must never bind the whole tree: it would expose unrelated
// host-installed tools into every sandbox (Issue #1017) and carry relative
// alias symlinks that collide with the sandbox links of separately granted
// tools. Dedicated versioned installs, packages and release trees nested
// below these prefixes stay allowed.
func linuxRefuseToolRoot(p string) bool {
	return p == string(filepath.Separator) || p == "/usr/local" || linuxSystemRuntime(p)
}

// findRootCandidatesForDir returns verified dedicated runtime roots that
// contain dir, outermost first, from marker+layout checks only.
func findRootCandidatesForDir(dir string) []string {
	var out []string
	d := filepath.Clean(dir)
	for depth := 0; depth < 32; depth++ {
		if d == string(filepath.Separator) || d == "." || d == "" {
			break
		}
		if linuxRefuseToolRoot(d) {
			break // every remaining ancestor is broader still
		}
		if isGoRoot(d, "") || isNodeRoot(d) || isCodexRoot(d) || isJDKRoot(d) {
			out = append([]string{d}, out...)
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return out
}

// findRootCandidatesForExe returns verified dedicated runtime/package roots
// that own realExe, outermost first.
func findRootCandidatesForExe(realExe string) []string {
	var out []string
	d := filepath.Dir(realExe)
	for depth := 0; depth < 32; depth++ {
		d = filepath.Clean(d)
		if d == string(filepath.Separator) || d == "." || d == "" {
			break
		}
		if linuxRefuseToolRoot(d) {
			break // every remaining ancestor is broader still
		}
		if isGoRoot(d, realExe) || isNodeRoot(d) || isCodexRoot(d) || isJDKRoot(d) ||
			isJSReleaseRoot(d, realExe) || isJSPackageRoot(d, realExe) {
			out = append([]string{d}, out...)
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return out
}

func regularFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

func regularExecutable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

func directory(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func readSmallFile(p string, max int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max+1))
}

// isGoRoot verifies the Go distribution layout: VERSION naming a go1.x
// release, bin/go, pkg/tool and src.
func isGoRoot(dir, realExe string) bool {
	if !regularExecutable(filepath.Join(dir, "bin", "go")) ||
		!directory(filepath.Join(dir, "pkg", "tool")) ||
		!directory(filepath.Join(dir, "src")) {
		return false
	}
	if realExe != "" {
		rel, err := filepath.Rel(dir, realExe)
		if err != nil || !filepath.IsLocal(rel) || !strings.HasPrefix(filepath.ToSlash(rel), "bin/") {
			return false
		}
	}
	raw, err := readSmallFile(filepath.Join(dir, "VERSION"), 64)
	if err != nil {
		return false
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	line = strings.TrimSpace(line)
	return len(line) > 2 && strings.HasPrefix(line, "go") && line[2] >= '0' && line[2] <= '9'
}

// isNodeRoot verifies a dedicated Node installation: bin/node,
// include/node and the bundled npm package manifest.
func isNodeRoot(dir string) bool {
	if !regularExecutable(filepath.Join(dir, "bin", "node")) ||
		!directory(filepath.Join(dir, "include", "node")) {
		return false
	}
	return packageNamed(filepath.Join(dir, "lib", "node_modules", "npm", "package.json"), "npm")
}

// isJDKRoot verifies a JDK layout: release with JAVA_VERSION, lib/modules
// and bin/java. Only an explicitly trusted selection or authorized root can
// reach this marker; it is never inferred from an arbitrary request path.
func isJDKRoot(dir string) bool {
	if !regularExecutable(filepath.Join(dir, "bin", "java")) {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "lib", "modules")); err != nil {
		return false
	}
	raw, err := readSmallFile(filepath.Join(dir, "release"), 4096)
	if err != nil {
		return false
	}
	return strings.Contains(string(raw), `JAVA_VERSION="`)
}

type codexPackageMarker struct {
	LayoutVersion int    `json:"layoutVersion"`
	Entrypoint    string `json:"entrypoint"`
	ExecServer    string `json:"execServer"`
	ResourcesDir  string `json:"resourcesDir"`
	PathDir       string `json:"pathDir"`
}

func isCodexRoot(dir string) bool {
	raw, err := readSmallFile(filepath.Join(dir, "codex-package.json"), 1<<16)
	if err != nil {
		return false
	}
	var marker codexPackageMarker
	if json.Unmarshal(raw, &marker) != nil {
		return false
	}
	entry := safeRelativeMarkerPath(marker.Entrypoint)
	if entry == "" || !regularExecutable(filepath.Join(dir, entry)) {
		return false
	}
	for _, sub := range []string{marker.ResourcesDir, marker.PathDir} {
		if sub == "" {
			continue
		}
		rel := safeRelativeMarkerPath(sub)
		if rel == "" || !directory(filepath.Join(dir, rel)) {
			return false
		}
	}
	return true
}

func packageNamed(p, name string) bool {
	raw, err := readSmallFile(p, 1<<20)
	if err != nil {
		return false
	}
	var pkg struct {
		Name string `json:"name"`
	}
	return json.Unmarshal(raw, &pkg) == nil && pkg.Name == name
}

func isJSPackageRoot(dir, realExe string) bool {
	raw, err := readSmallFile(filepath.Join(dir, "package.json"), 1<<20)
	if err != nil {
		return false
	}
	var pkg struct {
		Name string          `json:"name"`
		Bin  json.RawMessage `json:"bin"`
	}
	if json.Unmarshal(raw, &pkg) != nil || strings.TrimSpace(pkg.Name) == "" {
		return false
	}
	rel, err := filepath.Rel(dir, realExe)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return false
	}
	rel = filepath.ToSlash(rel)
	var single string
	if json.Unmarshal(pkg.Bin, &single) == nil {
		return safeRelativeMarkerPath(single) != "" && filepath.ToSlash(filepath.Clean(single)) == rel
	}
	var bins map[string]string
	if json.Unmarshal(pkg.Bin, &bins) == nil {
		for _, value := range bins {
			if safeRelativeMarkerPath(value) != "" && filepath.ToSlash(filepath.Clean(value)) == rel {
				return true
			}
		}
	}
	return false
}

// isJSReleaseRoot verifies a dedicated JavaScript release tree that owns
// hoisted dependencies: package.json naming the selected package as a
// dependency, package-lock.json, and node_modules/<package>. A global/mixed
// prefix fails the marker because it lacks the release manifest.
func isJSReleaseRoot(dir, realExe string) bool {
	rel, err := filepath.Rel(dir, realExe)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	pkgName := jsPackageNameFromRel(filepath.ToSlash(rel))
	if pkgName == "" {
		return false
	}
	if !directory(filepath.Join(dir, "node_modules")) || !regularFile(filepath.Join(dir, "package-lock.json")) {
		return false
	}
	raw, err := readSmallFile(filepath.Join(dir, "package.json"), 1<<20)
	if err != nil {
		return false
	}
	var pkg struct {
		Dependencies map[string]json.RawMessage `json:"dependencies"`
	}
	if json.Unmarshal(raw, &pkg) != nil {
		return false
	}
	_, ok := pkg.Dependencies[pkgName]
	return ok
}

func jsPackageNameFromRel(rel string) string {
	parts := strings.Split(rel, "/")
	if len(parts) < 3 || parts[0] != "node_modules" {
		return ""
	}
	if strings.HasPrefix(parts[1], "@") {
		if len(parts) < 4 || parts[1] == "@" || parts[2] == "" {
			return ""
		}
		return parts[1] + "/" + parts[2]
	}
	return parts[1]
}

func safeRelativeMarkerPath(p string) string {
	if p == "" || filepath.IsAbs(p) || hasControlChar(p) {
		return ""
	}
	clean := filepath.Clean(p)
	if clean == "." || clean == ".." || !filepath.IsLocal(clean) {
		return ""
	}
	return clean
}
