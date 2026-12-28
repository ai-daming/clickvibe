package protocol

import "strings"

// #1022 wave 1: the optional runner platform declaration carried by the
// ordinary claim entry points (ClaimAny, ClaimWork, ClaimQueue). The Runner
// MAY send the ClaimPlatformHeader with its actual runtime.GOOS/GOARCH over
// the existing authenticated claim transport. Older Servers ignore the
// unknown header; older Runners simply omit it, and the Server treats a
// claim without a usable declaration as an unknown platform — unknown is
// never a satisfied mandatory condition. The standalone cross-platform
// verification protocol keeps its own host_os/host_arch body fields; this
// declaration shares nothing with it.

// ClaimPlatformHeader optionally declares the Runner's execution platform
// on the three claim operations. The value is "<goos>/<goarch>", for
// example "linux/amd64".
const ClaimPlatformHeader = "X-ClickVibe-Runner-Platform"

// RunnerPlatform is the declared execution platform of the Runner process
// that issued one claim request. The zero value is not sent over the wire;
// a missing or malformed declaration stays unknown at the entry.
type RunnerPlatform struct {
	GOOS   string `json:"goos"`
	GOARCH string `json:"goarch"`
}

// ParseRunnerPlatform decodes one ClaimPlatformHeader value. It reports
// false for anything that is not exactly two valid platform tokens joined
// by a single slash, so a broken or hostile value degrades to unknown
// instead of being trusted.
func ParseRunnerPlatform(value string) (RunnerPlatform, bool) {
	os, arch, ok := splitPlatformValue(value)
	if !ok {
		return RunnerPlatform{}, false
	}
	return RunnerPlatform{GOOS: os, GOARCH: arch}, true
}

// String renders the wire value "<goos>/<goarch>".
func (t RunnerPlatform) String() string {
	return t.GOOS + "/" + t.GOARCH
}

// Unknown reports whether this value carries no usable declaration.
func (t RunnerPlatform) Unknown() bool {
	_, _, ok := splitPlatformValue(t.String())
	return !ok
}

func splitPlatformValue(value string) (os, arch string, ok bool) {
	os, arch, found := strings.Cut(value, "/")
	if !found || strings.Contains(arch, "/") {
		return "", "", false
	}
	if !validPlatformVerifyToken(os) || !validPlatformVerifyToken(arch) {
		return "", "", false
	}
	return os, arch, true
}
