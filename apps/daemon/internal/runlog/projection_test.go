package runlog

import (
	"os"
	"strings"
	"testing"
)

func TestWorktreeRelative(t *testing.T) {
	root := "/tmp/clickvibe/wt-lead"
	for _, tc := range []struct {
		name, path, want string
	}{
		{"root itself", root, "."},
		{"file under root", root + "/apps/web-console/qa", "apps/web-console/qa"},
		{"nested", root + "/apps/daemon/internal/webui/dist", "apps/daemon/internal/webui/dist"},
		{"adjacent prefix is not inside", root + "-other/apps/x", ""},
		{"traversal escapes", root + "/../outside/x", ""},
		{"outside tree", "/tmp/elsewhere/x", ""},
		{"relative operand stays relative", "apps/x", ""},
		{"missing context", "", ""},
	} {
		if got := WorktreeRelative(root, tc.path); got != tc.want {
			t.Fatalf("%s: WorktreeRelative = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := WorktreeRelative("", root+"/apps/x"); got != "" {
		t.Fatalf("missing root projected %q", got)
	}
}

func TestProjectWorktreePaths(t *testing.T) {
	const root = "/tmp/clickvibe/wt-lead"
	for _, tc := range []struct {
		name, script, want string
	}{
		{"plain ls", `ls /tmp/clickvibe/wt-lead/apps/web-console/qa`, `ls apps/web-console/qa`},
		{"executable operand is not rewritten", `/tmp/clickvibe/wt-lead/ls -la /tmp/clickvibe/wt-lead/apps`, `/tmp/clickvibe/wt-lead/ls -la apps`},
		{"quoted glob keeps its quoting", `ls "/tmp/clickvibe/wt-lead/apps/*.go"`, `ls 'apps/*.go'`},
		{"double quoted stays quoted", `cat "/tmp/clickvibe/wt-lead/apps/x"`, `cat 'apps/x'`},
		{"inner traversal is not proven", `cat /tmp/clickvibe/wt-lead/a/../b`, `cat /tmp/clickvibe/wt-lead/a/../b`},
		{"assignment value untouched", `FOO=/tmp/clickvibe/wt-lead/x cmd /tmp/clickvibe/wt-lead/y`, `FOO=/tmp/clickvibe/wt-lead/x cmd /tmp/clickvibe/wt-lead/y`},
		{"assignment prefix with known command", `FOO=/tmp/clickvibe/wt-lead/x ls /tmp/clickvibe/wt-lead/y`, `FOO=/tmp/clickvibe/wt-lead/x ls y`},
		{"search pattern kept", `grep -e "/tmp/clickvibe/wt-lead/literal" /tmp/clickvibe/wt-lead/file.go`, `grep -e "/tmp/clickvibe/wt-lead/literal" file.go`},
		{"rg pattern kept paths projected", `rg board /tmp/clickvibe/wt-lead/a.go /tmp/clickvibe/wt-lead/b.go`, `rg board a.go b.go`},
		{"find predicate pattern kept", `find /tmp/clickvibe/wt-lead/apps -name "/tmp/clickvibe/wt-lead/*.go" -type f`, `find apps -name "/tmp/clickvibe/wt-lead/*.go" -type f`},
		{"dash leading relative pinned", `ls /tmp/clickvibe/wt-lead/-n`, `ls ./-n`},
		{"tilde leading relative pinned", `cat '/tmp/clickvibe/wt-lead/~u/x'`, `cat './~u/x'`},
		{"unknown command untouched", `go test /tmp/clickvibe/wt-lead/internal/runlog`, `go test /tmp/clickvibe/wt-lead/internal/runlog`},
		{"inline flag value keeps next operand", `grep --regexp=board /tmp/clickvibe/wt-lead/a.go`, `grep --regexp=board a.go`},
		{"double dash ends flag parsing", `grep -- /tmp/clickvibe/wt-lead/lit /tmp/clickvibe/wt-lead/a.go`, `grep -- /tmp/clickvibe/wt-lead/lit a.go`},
		{"double dash positional pattern kept", `grep -- -board- /tmp/clickvibe/wt-lead/a.go`, `grep -- -board- a.go`},
		{"unknown value flag bails conservatively", `rg --threads 4 /tmp/clickvibe/wt-lead/a.go`, `rg --threads 4 /tmp/clickvibe/wt-lead/a.go`},
		{"find projects leading start points", `find /tmp/clickvibe/wt-lead/d1 /tmp/clickvibe/wt-lead/d2 -name x`, `find d1 d2 -name x`},
		{"find stops at first predicate", `find /tmp/clickvibe/wt-lead/d1 -name /tmp/clickvibe/wt-lead/p`, `find d1 -name /tmp/clickvibe/wt-lead/p`},
		{"codex shell unwrap projects inner script", `bash -lc 'ls /tmp/clickvibe/wt-lead/apps'`, `bash -lc 'ls apps'`},
		{"double quoted backslash data stays literal", `cat "/tmp/clickvibe/wt-lead/a\nb"`, `cat "/tmp/clickvibe/wt-lead/a\nb"`},
		{"for word untouched, body arg projected", `for f in /tmp/clickvibe/wt-lead/a; do cat /tmp/clickvibe/wt-lead/a; done`, `for f in /tmp/clickvibe/wt-lead/a; do cat a; done`},
		{"case pattern untouched, body projected", `case /tmp/clickvibe/wt-lead/x in *) cat /tmp/clickvibe/wt-lead/x;; esac`, `case /tmp/clickvibe/wt-lead/x in *) cat x;; esac`},
		{"redirect target kept conservative", `grep x < /tmp/clickvibe/wt-lead/apps/a.go`, `grep x < /tmp/clickvibe/wt-lead/apps/a.go`},
		{"shell -c call keeps its operands", `bash -c /tmp/clickvibe/wt-lead/tool.sh /tmp/clickvibe/wt-lead/data`, `bash -c /tmp/clickvibe/wt-lead/tool.sh /tmp/clickvibe/wt-lead/data`},
		{"find with flags", `find /tmp/clickvibe/wt-lead/apps/daemon/internal/webui/dist -type f`, `find apps/daemon/internal/webui/dist -type f`},
		{"grep multiple quoted paths", `grep -n "board" "/tmp/clickvibe/wt-lead/apps/web-console/src/components/app-shell.tsx" "/tmp/clickvibe/wt-lead/apps/web-console/src/routes/app-routes.tsx"`,
			`grep -n "board" 'apps/web-console/src/components/app-shell.tsx' 'apps/web-console/src/routes/app-routes.tsx'`},
		{"path with space stays quoted", `ls "/tmp/clickvibe/wt-lead/my dir/x.txt"`, `ls 'my dir/x.txt'`},
		{"mixed inside and outside", `grep x /tmp/clickvibe/wt-lead/apps/a.go /tmp/elsewhere/b.go`, `grep x apps/a.go /tmp/elsewhere/b.go`},
		{"adjacent root untouched", `ls /tmp/clickvibe/wt-lead-other/x`, `ls /tmp/clickvibe/wt-lead-other/x`},
		{"expansion word untouched", `ls $HOME/apps /tmp/clickvibe/wt-lead/apps`, `ls $HOME/apps apps`},
		{"glob pattern projects prefix", `rg foo /tmp/clickvibe/wt-lead/apps/**/*.go`, `rg foo apps/**/*.go`},
		{"pipeline and subshell", `cd /tmp/clickvibe/wt-lead/apps && find . -type f | grep dist`, `cd apps && find . -type f | grep dist`},
		{"redaction marker survives projection", `cat '/tmp/clickvibe/wt-lead/[REDACTED]-notes.txt'`, `cat '[REDACTED]-notes.txt'`},
		{"unparseable keeps generic", `ls "unclosed /tmp/clickvibe/wt-lead/apps`, `ls "unclosed /tmp/clickvibe/wt-lead/apps`},
		{"no absolute path unchanged", `go test ./internal/runlog`, `go test ./internal/runlog`},
		{"traversal untouched", `cat /tmp/clickvibe/wt-lead/../outside/x`, `cat /tmp/clickvibe/wt-lead/../outside/x`},
	} {
		if got := ProjectWorktreePaths(tc.script, root); got != tc.want {
			t.Fatalf("%s: ProjectWorktreePaths = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := ProjectWorktreePaths(`ls /tmp/clickvibe/wt-lead/apps`, ""); got != `ls /tmp/clickvibe/wt-lead/apps` {
		t.Fatalf("missing root projected: %q", got)
	}
}

func TestProjectDiagnosticPaths(t *testing.T) {
	const root = "/tmp/clickvibe/wt-review"
	for _, tc := range []struct {
		name, text, want string
	}{
		{"file line column", "build failed: /tmp/clickvibe/wt-review/apps/daemon/x.go:12:5: undefined: Foo", "build failed: apps/daemon/x.go:12:5: undefined: Foo"},
		{"line only", "panic at /tmp/clickvibe/wt-review/apps/a_test.go:88", "panic at apps/a_test.go:88"},
		{"trailing sentence period", "cannot read /tmp/clickvibe/wt-review/apps/b.go.", "cannot read apps/b.go."},
		{"outside path kept", "cannot read /tmp/elsewhere/b.go", "cannot read /tmp/elsewhere/b.go"},
		{"adjacent root kept", "cannot read /tmp/clickvibe/wt-review2/b.go", "cannot read /tmp/clickvibe/wt-review2/b.go"},
		{"redacted marker kept whole", "token=[REDACTED] in /tmp/clickvibe/wt-review/apps/c.go:3", "token=[REDACTED] in apps/c.go:3"},
		{"no path unchanged", "context deadline exceeded", "context deadline exceeded"},
		{"normal link kept whole", "see https://example.com/docs/guide or /tmp/clickvibe/wt-review/apps/d.go:9",
			"see https://example.com/docs/guide or apps/d.go:9"},
		{"redacted url host kept", "POST https://[REDACTED]/v1 failed at /tmp/clickvibe/wt-review/apps/e.go:2",
			"POST https://[REDACTED]/v1 failed at apps/e.go:2"},
	} {
		if got := ProjectDiagnosticPaths(root, tc.text); got != tc.want {
			t.Fatalf("%s: ProjectDiagnosticPaths = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := ProjectDiagnosticPaths("", "/tmp/clickvibe/wt-review/apps/c.go:3"); !strings.Contains(got, "/tmp/clickvibe") {
		t.Fatalf("missing root must not project: %q", got)
	}
}

func TestProjectWorktreePathsProvenance(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(root+"/apps", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+"/apps/a.go", []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, root+"/sym"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, script, want string
	}{
		{"existing file projects", "cat " + root + "/apps/a.go", "cat apps/a.go"},
		{"missing tail uses nearest existing ancestor", "cat " + root + "/newdir/sub/x.go", "cat newdir/sub/x.go"},
		{"symlinked component is not proven", "cat " + root + "/sym/x", "cat " + root + "/sym/x"},
		{"missing root child file", "cat " + root + "/gone.txt", "cat gone.txt"},
	} {
		if got := ProjectWorktreePaths(tc.script, root); got != tc.want {
			t.Fatalf("%s: ProjectWorktreePaths = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestProjectDiagnosticPathsQuotedSpaces(t *testing.T) {
	root := "/tmp/clickvibe/wt-review"
	if got := ProjectDiagnosticPaths(root, `cannot read '/tmp/clickvibe/wt-review/my dir/x.go':3`); got != `cannot read 'my dir/x.go':3` {
		t.Fatalf("quoted spaced path = %q", got)
	}
	if got := ProjectDiagnosticPaths(root, `cannot read "/tmp/clickvibe/wt-review/other dir/y.go"`); got != `cannot read 'other dir/y.go'` {
		t.Fatalf("double quoted spaced path = %q", got)
	}
	if got := ProjectDiagnosticPaths(root, `cannot read /tmp/clickvibe/wt-review/plain z.go`); !strings.Contains(got, "plain") {
		t.Fatalf("unquoted spaced token changed unexpectedly: %q", got)
	}
}
