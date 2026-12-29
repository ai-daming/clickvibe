package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestMacRunnerEndpointFile(t *testing.T) {
	useClaudeCaptureScratch(t)
	for _, cli := range []string{"claude", "pi"} {
		t.Run(cli, func(t *testing.T) {
			repo, bin, dir := launchFixture(t)
			if err := os.WriteFile(filepath.Join(dir, "other-session"), []byte("private"), 0600); err != nil {
				t.Fatal(err)
			}
			lead := captureCLIFixture(t, bin, cli, []string{`{"name":"cv_no_changes","arguments":{"summary":"read endpoint"}}`})
			script, err := os.ReadFile(lead[0])
			if err != nil {
				t.Fatal(err)
			}
			probe := `for arg do
 case "$arg" in
   */clickvibe-*.json|*/clickvibe-*.mjs)
     cat "$arg" >/dev/null || exit 21
     if cat "${arg%/*}/other-session" >/dev/null 2>&1; then exit 22; fi
     if ( : >> "$arg" ) 2>/dev/null; then exit 23; fi
     found=yes ;;
 esac
done
test "$found" = yes || exit 24
`
			if err := os.WriteFile(lead[0], []byte(strings.Replace(string(script), "#!/bin/sh\n", "#!/bin/sh\n"+probe, 1)), 0755); err != nil {
				t.Fatal(err)
			}
			lead = append(lead, configuredCLIArgs(cli, false)...)
			j := baseJob(repo)
			j.Base = headSHA(t, repo)
			j.Branch = "clickvibe/config-" + cli
			r, err := Run(t.Context(), j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, &memSink{repo: repo, artifactRoot: t.TempDir()})
			if err != nil || r.Status != "no_changes" {
				t.Fatalf("%s %v", r.Status, err)
			}
		})
	}
}
