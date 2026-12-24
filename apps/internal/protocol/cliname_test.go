package protocol

import "testing"

// TestCommandNameBasics covers the forms every platform agrees on: empty
// argv and bare or path-qualified names that need no platform adjustment.
func TestCommandNameBasics(t *testing.T) {
	t.Parallel()
	cases := []struct {
		argv []string
		want string
	}{
		{nil, ""},
		{[]string{}, ""},
		{[]string{"codex"}, "codex"},
		{[]string{"/opt/bin/codex", "exec"}, "codex"},
		{[]string{"claude", "-p"}, "claude"},
		{[]string{"pi", "--tools", "read"}, "pi"},
		{[]string{"my-wrapper"}, "my-wrapper"},
		{[]string{"./run.sh"}, "run.sh"},
	}
	for _, tc := range cases {
		if got := CommandName(tc.argv); got != tc.want {
			t.Fatalf("CommandName(%v) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}
