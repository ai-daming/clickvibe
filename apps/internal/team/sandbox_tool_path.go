//go:build darwin || linux

package team

// SandboxToolPath returns the filesystem-isolation tool the platform
// sandbox builds around every isolated command: /usr/bin/sandbox-exec on
// macOS, /usr/bin/bwrap on Linux. It is the same path the platform's
// sandboxArgv validates, so a sibling package can name the exact missing
// or unusable component in its own recovery message without re-deriving
// the path. Other platforms have no Unix filesystem sandbox and never call
// this.
func SandboxToolPath() string { return fsboxToolPath }
