package protocol

import "testing"

func TestParseRunnerPlatform(t *testing.T) {
	t.Parallel()
	cases := []struct {
		value  string
		goos   string
		goarch string
		ok     bool
	}{
		{"linux/amd64", "linux", "amd64", true},
		{"darwin/arm64", "darwin", "arm64", true},
		{"windows/386", "windows", "386", true},
		{"", "", "", false},
		{"linux", "", "", false},
		{"linux/", "", "", false},
		{"/amd64", "", "", false},
		{"linux/amd64/extra", "", "", false},
		{"Linux/amd64", "", "", false},
		{"linux/AMD64", "", "", false},
		{"lin ux/amd64", "", "", false},
		{"linux/amd 64", "", "", false},
		{"/", "", "", false},
	}
	for _, c := range cases {
		plat, ok := ParseRunnerPlatform(c.value)
		if ok != c.ok || (ok && (plat.GOOS != c.goos || plat.GOARCH != c.goarch)) {
			t.Fatalf("ParseRunnerPlatform(%q) = %+v, %v; want %s/%s %v", c.value, plat, ok, c.goos, c.goarch, c.ok)
		}
	}
}

func TestRunnerPlatformRoundTripAndUnknown(t *testing.T) {
	t.Parallel()
	plat, ok := ParseRunnerPlatform("linux/amd64")
	if !ok {
		t.Fatal("linux/amd64 must parse")
	}
	if plat.String() != "linux/amd64" {
		t.Fatalf("round trip: %q", plat.String())
	}
	if plat.Unknown() {
		t.Fatal("a parsed declaration is never unknown")
	}
	if !(RunnerPlatform{}.Unknown()) {
		t.Fatal("zero value must read as unknown")
	}
	if !(RunnerPlatform{GOOS: "linux"}.Unknown()) {
		t.Fatal("a partial declaration must read as unknown")
	}
	if _, ok := ParseRunnerPlatform(RunnerPlatform{GOOS: "linux"}.String()); ok {
		t.Fatal("an unknown value must not re-parse as a declaration")
	}
}

// The standalone cross-platform verification poll keeps its own body
// fields; the claim header must not alias its wire value.
func TestClaimPlatformHeaderIndependentOfPlatformVerify(t *testing.T) {
	t.Parallel()
	if ClaimPlatformHeader != "X-ClickVibe-Runner-Platform" {
		t.Fatalf("unexpected header name %q", ClaimPlatformHeader)
	}
	for _, header := range []string{PlatformVerifyLeaseHeader, ProgressCapabilityHeader} {
		if header == ClaimPlatformHeader {
			t.Fatal("claim platform header must not collide with platform-verify headers")
		}
	}
}
