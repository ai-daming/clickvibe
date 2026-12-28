package github

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeRule drives the fake gh/git executables. Fields:
// pattern (glob matched against the joined argv), exit code,
// stdout and stderr with \n / \t escapes (interpreted via printf %b).
// A pattern may be prefixed with "@N:" to apply only on the Nth
// invocation that matches the glob (used when one command must return
// different results before and after a write).
type fakeRule [4]string

const dispatcherScript = `#!/bin/bash
if [ -n "$FAKE_LOG" ]; then
  printf '%s\t' "$@" >> "$FAKE_LOG"
  echo >> "$FAKE_LOG"
  if [ -n "$GIT_TERMINAL_PROMPT" ]; then
    echo "env GIT_TERMINAL_PROMPT=$GIT_TERMINAL_PROMPT" >> "$FAKE_LOG"
  fi
fi
while IFS= read -r key && IFS= read -r pat && IFS= read -r ex && IFS= read -r out && IFS= read -r errout; do
  [ -z "$pat" ] && continue
  occ=""
  case "$pat" in
    @*:*) occ="${pat%%:*}"; occ="${occ#@}"; pat="${pat#*:}";;
  esac
  if [[ "$*" == $pat ]]; then
    # Only numbered rules need state. Keys are assigned by fakeBin.
    if [ -n "$occ" ]; then
      if [ -z "${seen[$key]}" ]; then
        n=0
        if [ -f "$FAKE_STATE/$key" ]; then read -r n < "$FAKE_STATE/$key"; fi
        seen[$key]=$((n+1))
        echo "${seen[$key]}" > "$FAKE_STATE/$key"
      fi
      [ "${seen[$key]}" = "$occ" ] || continue
    fi
    [ -n "$out" ] && printf '%b' "$out"
    [ -n "$errout" ] && printf '%b' "$errout" >&2
    exit "$ex"
  fi
done < "$FAKE_RULES"
echo "fake: unmatched call: $*" >&2
exit 64
`

func fakeBin(t *testing.T, rules ...fakeRule) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"gh", "git"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(dispatcherScript), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var b strings.Builder
	keys := map[string]int{}
	rules = append(rules, fakeRule{"ls-tree --name-only * -- .github/required-checks", "0", "", ""})
	for _, r := range rules {
		pat := r[0]
		if strings.HasPrefix(pat, "@") {
			_, pat, _ = strings.Cut(pat, ":")
		}
		if keys[pat] == 0 {
			keys[pat] = len(keys) + 1
		}
		b.WriteString(strconv.Itoa(keys[pat]) + "\n")
		for i, f := range r {
			if strings.Contains(f, "\n") {
				t.Fatalf("rule field %d contains raw newline: %q", i, f)
			}
			b.WriteString(f + "\n")
		}
	}
	rulesFile := filepath.Join(dir, "rules")
	if err := os.WriteFile(rulesFile, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_RULES", rulesFile)
	t.Setenv("FAKE_STATE", filepath.Join(dir, "state"))
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_LOG", filepath.Join(t.TempDir(), "calls.log"))
}

func logLines(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(os.Getenv("FAKE_LOG"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if l != "" {
			// argv was tab-joined; normalise to spaces so assertions can
			// match on ordinary command text.
			lines = append(lines, strings.ReplaceAll(strings.TrimSuffix(l, "\t"), "\t", " "))
		}
	}
	return lines
}

func hasCall(t *testing.T, prefix string) bool {
	t.Helper()
	for _, l := range logLines(t) {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

func authRules() []fakeRule {
	return []fakeRule{
		{"auth status*", "0", "", ""},
		{"api user --jq .login*", "0", "octocat\\n", ""},
	}
}

func emptyCommentsRules(num string) fakeRule {
	return fakeRule{"api --paginate repos/acme/demo/issues/" + num + "/comments*", "0", "", ""}
}
