//go:build darwin

package team

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Pure profile-construction tests (#1016): the read-grant contract is
// verified as code without needing sandbox-exec or a macOS host at runtime.
func TestFSBoxDarwinProfileDefaultDenyReads(t *testing.T) {
	home := "/Users/op"
	params, profile := sandboxProfileHomeParams(home, "/tmp/work", []string{"/tmp/out"}, []string{home + "/Library/Caches/cv"}, []string{"/Users/op/bin/tool"})
	for _, p := range []string{"PH=" + home, "D0=/tmp/work", "W0=/tmp/out", "R0=" + home + "/Library/Caches/cv", "F0=/Users/op/bin/tool"} {
		if !containsParam(params, p) {
			t.Fatalf("params %v missing %q", params, p)
		}
	}
	for _, rule := range []string{
		`(allow default) (deny file-read*)`,
		`(subpath (param "D0"))`,
		`(subpath (param "W0"))`,
		`(subpath (param "R0"))`,
		`(literal (param "F0"))`,
		`(deny file-read* (subpath (param "PH")))`,
		`(deny file-write*)`,
	} {
		if !strings.Contains(profile, rule) {
			t.Fatalf("profile %q missing rule %s", profile, rule)
		}
	}
	// SBPL last-match-wins: the system allow must precede, and the grants
	// follow, the personal-home deny, so PH overrides the system set and the
	// grants override PH.
	sysAllow := strings.Index(profile, `(allow file-read*`)
	phDeny := strings.Index(profile, `(deny file-read* (subpath (param "PH")))`)
	grantAllow := strings.LastIndex(profile, `(allow file-read*`)
	if sysAllow == -1 || phDeny == -1 || grantAllow == -1 || !(sysAllow < phDeny && phDeny < grantAllow) {
		t.Fatalf("read rule order wrong (sys=%d ph=%d grant=%d): %q", sysAllow, phDeny, grantAllow, profile)
	}
	// No broad recursive system grant may appear.
	for _, broad := range []string{"/Users", `/subpath "/private"`, `/subpath "/Library"`, "/usr/local", "/opt", "/Volumes", `/subpath "/System"`} {
		if strings.Contains(profile, broad) {
			t.Fatalf("profile grants broad path %q: %q", broad, profile)
		}
	}
	for _, s := range sandboxSystemReads {
		want := fmt.Sprintf("(subpath %q)", s.path)
		if s.file {
			want = fmt.Sprintf("(literal %q)", s.path)
		}
		if !strings.Contains(profile, want) {
			t.Fatalf("profile missing system resource %s: %q", want, profile)
		}
	}
	// Directory-typed system reads must never appear as bare literals, and
	// no whole /dev or /private/etc directory grant may appear.
	for _, bad := range []string{`(literal "/dev")`, `(subpath "/dev")`, `(subpath "/private/etc")`} {
		if strings.Contains(profile, bad) {
			t.Fatalf("profile grants broad device/config path %s: %q", bad, profile)
		}
	}
}

func TestFSBoxDarwinProfileNoHome(t *testing.T) {
	params, profile := sandboxProfileHomeParams("", "/tmp/work", nil, nil, nil)
	if containsParamPrefix(params, "PH=") {
		t.Fatalf("params %v carry PH without a personal home", params)
	}
	if strings.Contains(profile, `"PH"`) {
		t.Fatalf("profile %q references PH without a personal home", profile)
	}
	if !strings.Contains(profile, `(allow default) (deny file-read*)`) {
		t.Fatalf("profile is not default-deny for reads: %q", profile)
	}
	if !strings.Contains(profile, `(allow file-read* (subpath (param "D0")))`) {
		t.Fatalf("profile lost the work-dir read allow: %q", profile)
	}
}

func TestFSBoxDarwinProfileOnlyWorkReadable(t *testing.T) {
	// readOnlyDir invocations grant no write, but the work dir must stay
	// readable even when it lives inside the personal home.
	home := "/Users/op"
	_, profile := sandboxProfileHomeParams(home, home+"/runs/r1", nil, nil, nil)
	homeDeny := strings.Index(profile, `(deny file-read* (subpath (param "PH")))`)
	workAllow := strings.LastIndex(profile, `(subpath (param "D0"))`)
	if homeDeny == -1 || workAllow == -1 || homeDeny > workAllow {
		t.Fatalf("work dir inside home not re-allowed after home deny: %q", profile)
	}
}

// Write-overlap contract as pure validation: a write grant that is an
// ancestor of the work dir would make the whole subtree writable under the
// recursive SBPL write rule, so it must be rejected before any process runs.
func TestFSBoxDarwinWriteRootOverlapRejected(t *testing.T) {
	base := t.TempDir()
	parent := mustMkdir(t, filepath.Join(base, "parent"))
	work := mustMkdir(t, filepath.Join(parent, "work"))
	out := mustMkdir(t, filepath.Join(parent, "out"))
	for name, writable := range map[string][]string{
		"parent of work":    {parent},
		"base above parent": {base},
	} {
		if _, err := sandboxPathsReadGrant([]string{"/usr/bin/true"}, work, writable, nil, false); err == nil {
			t.Fatalf("%s: ancestor write grant accepted", name)
		} else if !strings.Contains(err.Error(), "ancestor of work dir") {
			t.Fatalf("%s: error %v does not name the overlap", name, err)
		}
	}
	// Sibling write grants and the work dir itself stay accepted, including
	// a grant inside the work dir (denied only in the read-only form).
	if _, err := sandboxPathsReadGrant([]string{"/usr/bin/true"}, work, []string{out, work}, nil, false); err != nil {
		t.Fatalf("sibling and self write grants rejected: %v", err)
	}
}

// Exact-file read grants stay literals: a standalone file does not open up
// its containing directory, while a directory grant keeps its subpath.
func TestFSBoxDarwinProfileFileGrantLiteral(t *testing.T) {
	_, profile := sandboxProfileHomeParams("", "/tmp/work", nil, nil, []string{"/etc/tool.cfg"})
	if !strings.Contains(profile, `(literal (param "F0"))`) {
		t.Fatalf("profile lacks literal file grant: %q", profile)
	}
	if strings.Contains(profile, `(subpath (param "F0"))`) {
		t.Fatalf("file grant became a recursive subpath: %q", profile)
	}
}

// Argv shape through the real entry point (requires sandbox-exec on the host).
func TestFSBoxDarwinSandboxArgvReadShape(t *testing.T) {
	requireFSBoxTool(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	cache := filepath.Join(dir, "cache")
	for _, p := range []string{out, cache} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wrapped, err := sandboxArgvRead([]string{"/usr/bin/true"}, dir, []string{out}, []string{cache}, false)
	if err != nil {
		t.Fatalf("sandboxArgvRead: %v", err)
	}
	profile := ""
	for i, a := range wrapped {
		if a == "-p" && i+1 < len(wrapped) {
			profile = wrapped[i+1]
		}
	}
	if profile == "" {
		t.Fatalf("wrapped argv has no profile: %v", wrapped)
	}
	if !strings.Contains(profile, `(deny file-read*)`) {
		t.Fatalf("profile lacks the default read deny: %q", profile)
	}
}

func containsParam(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func containsParamPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}
