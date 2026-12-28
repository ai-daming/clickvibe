//go:build darwin

package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Pure profile-construction tests (#1016): the read-grant contract is
// verified as code without needing sandbox-exec or a macOS host at runtime.
func TestFSBoxDarwinProfileHomeParams(t *testing.T) {
	home := "/Users/op"
	params, profile := sandboxProfileHomeParams(home, "/tmp/work", []string{"/tmp/out"}, []string{home + "/Library/Caches/cv"})
	for _, p := range []string{"PH=" + home, "D0=/tmp/work", "W0=/tmp/out", "R0=" + home + "/Library/Caches/cv"} {
		if !containsParam(params, p) {
			t.Fatalf("params %v missing %q", params, p)
		}
	}
	for _, rule := range []string{
		`(deny file-read* (subpath (param "PH")))`,
		`(subpath (param "D0"))`,
		`(subpath (param "W0"))`,
		`(subpath (param "R0"))`,
		`(deny file-write*)`,
	} {
		if !strings.Contains(profile, rule) {
			t.Fatalf("profile %q missing rule %s", profile, rule)
		}
	}
	// The PH deny must precede the read re-allows so grants override it.
	if strings.Index(profile, `(deny file-read*`) > strings.Index(profile, `(allow file-read*`) {
		t.Fatalf("read re-allow does not override the home deny: %q", profile)
	}
}

func TestFSBoxDarwinProfileNoHome(t *testing.T) {
	params, profile := sandboxProfileHomeParams("", "/tmp/work", nil, nil)
	if containsParamPrefix(params, "PH=") {
		t.Fatalf("params %v carry PH without a personal home", params)
	}
	if strings.Contains(profile, `"PH"`) {
		t.Fatalf("profile %q references PH without a personal home", profile)
	}
	if !strings.Contains(profile, `(allow file-read* (subpath (param "D0")))`) {
		t.Fatalf("profile lost the work-dir read allow: %q", profile)
	}
}

func TestFSBoxDarwinProfileOnlyWorkReadable(t *testing.T) {
	// readOnlyDir invocations grant no write, but the work dir must stay
	// readable even when it lives inside the personal home.
	home := "/Users/op"
	_, profile := sandboxProfileHomeParams(home, home+"/runs/r1", nil, nil)
	homeDeny := strings.Index(profile, `(deny file-read* (subpath (param "PH")))`)
	workAllow := strings.Index(profile, `(subpath (param "D0"))`)
	if homeDeny == -1 || workAllow == -1 || homeDeny > workAllow {
		t.Fatalf("work dir inside home not re-allowed after home deny: %q", profile)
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
	if !strings.Contains(profile, `(deny file-read*`) {
		t.Fatalf("profile lacks the personal-home read deny: %q", profile)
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
