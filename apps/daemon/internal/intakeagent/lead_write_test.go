package intakeagent

import (
	"context"
	"strings"
	"testing"
)

func TestLeadNativeCreateLookup(t *testing.T) {
	cases := []struct {
		name   string
		issues []IssueRef
	}{
		{name: "existing candidate", issues: []IssueRef{{Number: 7, Title: "existing-hit"}}},
		{name: "no candidates", issues: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			issues := tc.issues
			req := Request{
				ConversationID: "test",
				phase:          phaseDiscussion,
				Repo:           "a/b",
				BaseBranch:     "main",
				LoadOpenIssues: func(context.Context) ([]IssueRef, error) {
					reads++
					return issues, nil
				},
			}
			p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
			ctx, _, cleanup, err := p.prepareLead(t.Context(), req)
			if err != nil {
				t.Fatalf("prepareLead: %v", err)
			}
			defer cleanup()
			ctx, turn := withTools(ctx, []toolDefinition{{Name: "create_issue"}, {Name: "search_issues"}})
			text, err := executeTool(ctx, "create_issue", []byte("{}"))
			if err != nil {
				t.Fatalf("create_issue: %v", err)
			}
			if len(tc.issues) > 0 {
				if !strings.Contains(text, "existing-hit") {
					t.Fatalf("first create_issue should surface existing candidate, got %q", text)
				}
				if calls, err := turn.result(); err != nil || len(calls) != 0 {
					t.Fatalf("first create_issue should not record call, got %d", len(calls))
				}
				if _, err := executeTool(ctx, "create_issue", []byte("{}")); err != nil {
					t.Fatalf("resubmit create_issue: %v", err)
				}
			}
			if reads != 1 {
				t.Fatalf("LoadOpenIssues reads = %d, want 1", reads)
			}
			if turn.issueCandidates() == nil {
				t.Fatal("issueCandidates() is nil")
			}
			if calls, err := turn.result(); err != nil || len(calls) != 1 {
				t.Fatalf("recorded calls = %d, want 1", len(calls))
			}
		})
	}
}
