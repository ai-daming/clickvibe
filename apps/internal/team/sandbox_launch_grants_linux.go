//go:build linux

package team

import "context"

// SandboxArgvReadLaunch is the native-launch grant form of SandboxArgvRead
// for a read-only self-check of one native model CLI (the Runner's
// `--version` probe, #1079). The Linux boundary is a closed synthetic root,
// so the probe's selected executable — for example the managed install
// recorded in runner.json, which may sit outside the probe scratch tree and
// the controlled PATH — is granted through the same verified launch path the
// real model launch uses: the trusted-selection flow of
// sandboxArgvCommandReadGrantReadOnly mounts exactly the selected executable
// (plus its verified companion roots) and nothing wider. No identity
// configuration grant applies because the probe passes no private CLI state
// (sandboxLaunchReadGrants derives none outside macOS). An error means the
// boundary could not be established or the program could not be resolved to
// an authorized executable file, and the command must not run.
func SandboxArgvReadLaunch(argv []string, dir string, writable, env []string) ([]string, error) {
	grants, err := sandboxLaunchReadGrants(argv, dir, env, true)
	if err != nil {
		return nil, err
	}
	boxed, _, _, err := sandboxArgvCommandReadGrantReadOnly(
		withSandboxTrustedSelection(context.Background()),
		argv, dir, writable, grants, env, false,
	)
	return boxed, err
}
