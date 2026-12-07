package issue

import "testing"

func TestParseBaseBranch(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
		diag string
	}{
		{name: "omitted", body: "## Goal\n- ship it", want: "", diag: ""},
		{name: "empty body", body: "", want: "", diag: ""},
		{name: "valid", body: "Base Branch: release/2.x", want: "release/2.x", diag: ""},
		{name: "lowercase label", body: "base branch: main", want: "main", diag: ""},
		{name: "uppercase label keeps value case", body: "BASE BRANCH: DEV", want: "DEV", diag: ""},
		{name: "value trimmed", body: "  Base Branch:   main  ", want: "main", diag: ""},
		{name: "tab after delimiter", body: "Base Branch:\trelease/2.x", want: "release/2.x", diag: ""},
		{name: "extra label whitespace", body: "Base  Branch: main", want: "main", diag: ""},
		{name: "no space after delimiter", body: "Base Branch:main", want: "main", diag: ""},
		{name: "crlf line endings", body: "intro\r\nBase Branch: main\r\n", want: "main", diag: ""},
		{name: "value with slashes and colon", body: "Base Branch: a/b:c", want: "a/b:c", diag: ""},
		{name: "declaration among prose", body: "## Goal\n- ship it\n\nBase Branch: main\n\nDepends-on: #2", want: "main", diag: ""},

		{name: "explicit blank", body: "Base Branch:", diag: baseBranchBlankDiag},
		{name: "blank whitespace only", body: "Base Branch:   ", diag: baseBranchBlankDiag},

		{name: "duplicate identical", body: "Base Branch: main\nBase Branch: main", diag: baseBranchDuplicateDiag},
		{name: "duplicate differing", body: "Base Branch: main\nbase branch: dev", diag: baseBranchDuplicateDiag},
		{name: "blank plus valid counts duplicate", body: "Base Branch:\nBase Branch: main", diag: baseBranchDuplicateDiag},

		{name: "missing delimiter", body: "Base Branch release/2.x", diag: baseBranchMalformedDiag},
		{name: "bare label alone", body: "Base Branch", diag: baseBranchMalformedDiag},
		{name: "whitespace separated values", body: "Base Branch: main dev", diag: baseBranchMalformedDiag},
		{name: "trailing stray tokens", body: "Base Branch:   main extra  ", diag: baseBranchMalformedDiag},
		{name: "control byte", body: "Base Branch: release\x1b[0m", diag: baseBranchMalformedDiag},
		{name: "malformed wins over valid", body: "Base Branch: main\nBase Branch release", diag: baseBranchMalformedDiag},

		{name: "html comment ignored", body: "<!-- Base Branch: main -->", want: "", diag: ""},
		{name: "multiline comment ignored", body: "intro\n<!--\nBase Branch: main\n-->\noutro", want: "", diag: ""},
		{name: "comment closing on line exposes remainder", body: "<!-- c --> Base Branch: main", want: "main", diag: ""},
		{name: "trailing inline comment on declaration", body: "Base Branch: main <!-- note -->", want: "main", diag: ""},
		{name: "unterminated comment swallows rest", body: "intro <!--\nBase Branch: main", want: "", diag: ""},
		{name: "backtick fence ignored", body: "```\nBase Branch: main\n```", want: "", diag: ""},
		{name: "fence with info string ignored", body: "```sh\nBase Branch: main\n```", want: "", diag: ""},
		{name: "tilde fence ignored", body: "~~~\nBase Branch: main\n~~~", want: "", diag: ""},
		{name: "declaration before fence survives", body: "Base Branch: main\n```\nnoisy code\n```", want: "main", diag: ""},
		{name: "fence guards unterminated comment", body: "```\ntext <!--\n```\nBase Branch: main", want: "main", diag: ""},
		{name: "indented code ignored", body: "    Base Branch: main", want: "", diag: ""},
		{name: "tab indented code ignored", body: "\tBase Branch: main", want: "", diag: ""},
		{name: "block quote ignored", body: "> Base Branch: main", want: "", diag: ""},
		{name: "bullet list ignored", body: "- Base Branch: main", want: "", diag: ""},
		{name: "asterisk list ignored", body: "* Base Branch: main", want: "", diag: ""},
		{name: "ordered list ignored", body: "1. Base Branch: main", want: "", diag: ""},
		{name: "inline code example ignored", body: "`Base Branch: main`", want: "", diag: ""},
		{name: "quoted example in prose ignored", body: "write \"Base Branch: main\" on one line", want: "", diag: ""},
		{name: "different word is prose", body: "Base branches: main", want: "", diag: ""},
		{name: "glued label is prose", body: "BaseBranch: main", want: "", diag: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			branch, diag := ParseBaseBranch(tt.body)
			if branch != tt.want || diag != tt.diag {
				t.Fatalf("ParseBaseBranch(%q) = (%q, %q), want (%q, %q)", tt.body, branch, diag, tt.want, tt.diag)
			}
		})
	}
}

// TestParseBaseBranchDiagnosticsBounded pins the diagnostics to fixed
// constants: they must never echo any fragment of the issue body.
func TestParseBaseBranchDiagnosticsBounded(t *testing.T) {
	fixed := map[string]bool{
		baseBranchBlankDiag:     true,
		baseBranchDuplicateDiag: true,
		baseBranchMalformedDiag: true,
	}
	for _, body := range []string{
		"Base Branch:", "Base Branch: a b", "Base Branch secret/main\nBase Branch: main",
	} {
		_, diag := ParseBaseBranch(body)
		if !fixed[diag] {
			t.Fatalf("ParseBaseBranch(%q) diagnostic %q is not one of the fixed constants", body, diag)
		}
	}
}
