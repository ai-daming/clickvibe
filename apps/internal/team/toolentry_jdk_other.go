//go:build !darwin

package team

// Non-macOS host JDK identification (#1198): no system Java launcher has
// to be rejected by path, and no platform-specific installation discovery
// runs — the PATH selection remains the only host JDK source, exactly as
// before this fix. Linux behaviour is unchanged.

// jdkSystemLauncherPath has no rejection to perform outside macOS: a real
// JDK distribution found on PATH is never assumed to be a system launcher.
func jdkSystemLauncherPath(real string) bool {
	return false
}

// jdkHostHomes returns no additional installations outside macOS: the
// PATH selection already reaches the standard Linux JDK installs.
func jdkHostHomes() []jdkHostHome {
	return nil
}
