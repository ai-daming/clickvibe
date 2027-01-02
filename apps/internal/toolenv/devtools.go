package toolenv

// The single authoritative list of supported development tools (#1198).
// The Runner's capability heartbeat probes each declared toolchain
// directory for exactly these tools, and the Team command planner engages
// its configured-directory preparation only for command words that name
// one of them. One concept, one source: adding a tool here extends both
// consumers, and a name outside this list is never prepared specially by
// either side.

// DevTool is one supported development tool a declared toolchain directory
// may carry: the concrete executable name inside the declared directory
// and the argv its own version output uses. The table deliberately
// excludes claude / codex / pi: an AI CLI path is never mistaken for a
// development tool identity.
type DevTool struct {
	Name string
	Args []string
}

// DevTools is the fixed, ordered list of supported development tools.
// Order is the report order. Each entry is matched against the concrete
// `<dir>/<Name>` path (os.Stat follows a symlink such as a JDK's `java`
// link), never against an arbitrary directory listing, and the tool's own
// version argv is used: `go version`, `java -version` (stderr),
// `javac -version`, `kubectl version --client`, and `--version` for the
// rest.
var DevTools = []DevTool{
	{Name: "bazel", Args: []string{"--version"}},
	{Name: "cargo", Args: []string{"--version"}},
	{Name: "clang", Args: []string{"--version"}},
	{Name: "cmake", Args: []string{"--version"}},
	{Name: "docker", Args: []string{"--version"}},
	{Name: "gcc", Args: []string{"--version"}},
	{Name: "git", Args: []string{"--version"}},
	{Name: "go", Args: []string{"version"}},
	{Name: "gradle", Args: []string{"--version"}},
	{Name: "java", Args: []string{"-version"}},
	{Name: "javac", Args: []string{"-version"}},
	{Name: "kubectl", Args: []string{"version", "--client"}},
	{Name: "make", Args: []string{"--version"}},
	{Name: "mvn", Args: []string{"--version"}},
	{Name: "node", Args: []string{"--version"}},
	{Name: "npm", Args: []string{"--version"}},
	{Name: "python3", Args: []string{"--version"}},
	{Name: "rustc", Args: []string{"--version"}},
	{Name: "terraform", Args: []string{"--version"}},
}

// DevToolFor returns the supported development tool a bare command word
// names, if any. Matching is exact: a command word outside the
// authoritative list never engages development-tool preparation.
func DevToolFor(name string) (DevTool, bool) {
	for _, t := range DevTools {
		if t.Name == name {
			return t, true
		}
	}
	return DevTool{}, false
}
