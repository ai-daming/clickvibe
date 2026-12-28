//go:build !linux

package intake

// argv keeps the launch unchanged: Linux filesystem isolation (#1017,
// shared fsbox primitive) applies only on Linux. macOS keeps its existing
// platform boundary and Windows its existing sandbox; neither is changed by
// this switch.
func (s modelSandbox) argv(launchArgs []string) ([]string, error) {
	return launchArgs, nil
}
