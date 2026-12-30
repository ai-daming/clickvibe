//go:build !linux

package team

// boxHomePath is a passthrough where the team Linux sandbox does not pin
// the managed identity home at a box spelling: macOS and Windows keep the
// host spellings in the launch environment.
func boxHomePath(env []string, path string) string {
	return path
}
