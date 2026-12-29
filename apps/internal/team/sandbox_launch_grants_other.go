//go:build !darwin

package team

// Outside macOS the boundary does not deny reads, so no explicit read
// grants are derived and the launch behavior is unchanged (#1016).
func sandboxLaunchReadGrants(argv []string, dir string, env []string, identity bool) ([]string, error) {
	return nil, nil
}

// SandboxArgvReadLaunch: outside macOS the boundary does not deny reads,
// so there are no derived launch grants and the rendered boundary is the
// same SandboxArgvRead plan the launch itself uses.
func SandboxArgvReadLaunch(argv []string, dir string, writable, env []string) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, false)
}

// sandboxArgvReadGrants: the platform boundary has no read-grant form here.
func sandboxArgvReadGrants(argv []string, dir string, writable, readable []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, readOnlyDir)
}

func rememberClone(repo, wt string) func() { return func() {} }
func forgetClone(wt string)                {}
func privateGitEnv(wt string) []string     { return scrubEnv() }

func rememberIntegration(repo, wt string) func() { return func() {} }
