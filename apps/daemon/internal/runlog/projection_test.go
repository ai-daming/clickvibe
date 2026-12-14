package runlog

import (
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
		{"find with flags", `find /tmp/clickvibe/wt-lead/apps/daemon/internal/webui/dist -type f`, `find apps/daemon/internal/webui/dist -type f`},
		{"grep multiple quoted paths", `grep -n "board" "/tmp/clickvibe/wt-lead/apps/web-console/src/components/app-shell.tsx" "/tmp/clickvibe/wt-lead/apps/web-console/src/routes/app-routes.tsx"`,
			`grep -n "board" apps/web-console/src/components/app-shell.tsx apps/web-console/src/routes/app-routes.tsx`},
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
	} {
		if got := ProjectDiagnosticPaths(root, tc.text); got != tc.want {
			t.Fatalf("%s: ProjectDiagnosticPaths = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := ProjectDiagnosticPaths("", "/tmp/clickvibe/wt-review/apps/c.go:3"); !strings.Contains(got, "/tmp/clickvibe") {
		t.Fatalf("missing root must not project: %q", got)
	}
}
