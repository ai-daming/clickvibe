package github

import (
	"context"
	"strings"
	"testing"
)

func TestBlockers(t *testing.T) {
	const cmd = "api --paginate repos/acme/demo/issues/7/dependencies/blocked_by"
	tests := []struct {
		name    string
		issueID string
		rules   []fakeRule
		want    []string
		wantErr string
	}{
		{
			name: "same repo",
			rules: []fakeRule{{cmd + "*", "0",
				`[{"state":"OPEN","number":8,"repository_url":"https://api.github.com/repos/acme/demo","html_url":"https://github.com/acme/demo/issues/8"}]`, ""}},
			want: []string{"acme/demo#8"},
		},
		{
			name: "cross repo",
			rules: []fakeRule{{cmd + "*", "0",
				`[{"state":"OPEN","number":3,"repository_url":"https://api.github.com/repos/acme/other","html_url":"https://github.com/acme/other/issues/3"}]`, ""}},
			want: []string{"acme/other#3"},
		},
		{
			name: "closed ignored",
			rules: []fakeRule{{cmd + "*", "0",
				`[{"state":"CLOSED","number":8,"repository_url":"https://api.github.com/repos/acme/demo","html_url":"https://github.com/acme/demo/issues/8"}]`, ""}},
			want: []string{},
		},
		{
			name: "multiple pages",
			rules: []fakeRule{{cmd + "*", "0",
				`[{"state":"OPEN","number":8,"repository_url":"https://api.github.com/repos/acme/demo","html_url":"https://github.com/acme/demo/issues/8"}][{"state":"OPEN","number":9,"repository_url":"https://api.github.com/repos/acme/demo","html_url":"https://github.com/acme/demo/issues/9"}]`, ""}},
			want: []string{"acme/demo#8", "acme/demo#9"},
		},
		{
			name:  "empty list is no dependencies",
			rules: []fakeRule{{cmd + "*", "0", "[]", ""}},
			want:  []string{},
		},
		{
			name:    "bad json",
			rules:   []fakeRule{{cmd + "*", "0", `[{broken`, ""}},
			wantErr: "read blockers",
		},
		{
			name:    "empty response",
			rules:   []fakeRule{{cmd + "*", "0", "", ""}},
			wantErr: "read blockers",
		},
		{
			name:    "null response",
			rules:   []fakeRule{{cmd + "*", "0", "null", ""}},
			wantErr: "read blockers",
		},
		{
			name:    "unknown state",
			rules:   []fakeRule{{cmd + "*", "0", `[{"state":"DRAFT","number":8,"repository_url":"https://api.github.com/repos/acme/demo"}]`, ""}},
			wantErr: "read blockers",
		},
		{
			name:    "open dependency missing number",
			rules:   []fakeRule{{cmd + "*", "0", `[{"state":"OPEN","number":0,"repository_url":"https://api.github.com/repos/acme/demo"}]`, ""}},
			wantErr: "read blockers",
		},
		{
			name:    "open dependency missing repo",
			rules:   []fakeRule{{cmd + "*", "0", `[{"state":"OPEN","number":8}]`, ""}},
			wantErr: "read blockers",
		},
		{
			name:    "cli error",
			rules:   []fakeRule{{cmd + "*", "1", "", "boom"}},
			wantErr: "boom",
		},
		{
			name:    "invalid issue id",
			issueID: "not-a-number",
			wantErr: "issue id must be a positive number",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			fakeBin(t, append(authRules(), tt.rules...)...)
			h := mustOpen(t, testProject(t))
			id := tt.issueID
			if id == "" {
				id = "7"
			}
			got, err := h.Blockers(context.Background(), id)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("want error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %v does not contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Blockers: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}
