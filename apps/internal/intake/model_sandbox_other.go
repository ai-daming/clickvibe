//go:build !linux

package intake

// argv keeps the launch unchanged: Linux filesystem isolation (#1017,
// shared fsbox primitive) applies only on Linux. macOS keeps its existing
// platform boundary and Windows its existing sandbox; neither is changed by
// this switch. env is the managed model environment; only the Linux entry
// reads its TLS trust paths.
func (s modelSandbox) argv(launchArgs []string, env []string) ([]string, error) {
	_ = env
	return launchArgs, nil
}
