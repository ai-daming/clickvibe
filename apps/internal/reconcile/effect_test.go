package reconcile

import "testing"

func TestOperationPolicy(t *testing.T) {
	for _, tc := range []struct {
		record   string
		want     Effect
		resume   bool
		confirm  bool
		explicit bool
	}{
		{"", Effect{Kind: None}, true, false, false},
		{"push:abcdef", Effect{Push, "abcdef"}, true, true, false},
		{"create_pr:abcdef", Effect{CreatePR, "abcdef"}, true, true, false},
		{"update_pr_body:abcdef", Effect{UpdatePRBody, "abcdef"}, true, true, false},
		{"merge:abcdef", Effect{Merge, "abcdef"}, true, false, true},
		{"verify_merge:abcdef", Effect{VerifyMerge, "abcdef"}, true, false, false},
		{"close_issue:abcdef", Effect{CloseIssue, "abcdef"}, true, false, false},
		{"future:abcdef", Effect{Kind: Invalid}, false, false, false},
		{"push", Effect{Kind: Invalid}, false, false, false},
		{"push:", Effect{Kind: Invalid}, false, false, false},
		{"merge: \t", Effect{Kind: Invalid}, false, false, false},
		{" ", Effect{Kind: Invalid}, false, false, false},
	} {
		t.Run(tc.record, func(t *testing.T) {
			effect := Parse(tc.record)
			if effect != tc.want || effect.Allows(Resume) != tc.resume ||
				effect.Allows(ResumeConfirm) != tc.confirm || effect.Allows(ResolveUnmerged) != tc.explicit ||
				!effect.Allows(Cancel) || effect.Allows("reply") {
				t.Fatalf("wrong recovery policy for %q: %+v", tc.record, effect)
			}
			// Only effects with an explicit form advertise a public command.
			if got, want := effect.ConfirmCommand() != "", tc.confirm || tc.explicit; got != want {
				t.Fatalf("confirm command %q present=%t, want %t", effect.ConfirmCommand(), got, want)
			}
			if tc.confirm {
				// The public delivery command is the plain literal; the
				// operation binding lives only in the queued action.
				if effect.ConfirmCommand() != "/resume --confirm" {
					t.Fatalf("delivery confirm command = %q, want the plain literal", effect.ConfirmCommand())
				}
				if effect.ConfirmAction() != "resume_confirm:"+effect.Record() ||
					!effect.Authorizes(effect.ConfirmAction()) {
					t.Fatalf("queued confirm action not bound to the record: %q", effect.ConfirmAction())
				}
			}
			if tc.explicit && effect.ConfirmCommand() != "/resolve-unmerged" {
				t.Fatalf("merge confirm command = %q, want /resolve-unmerged", effect.ConfirmCommand())
			}
			if effect.Authorizes("") || effect.Authorizes("resume") ||
				effect.Authorizes("resume_confirm:"+effect.Record()+"x") {
				t.Fatalf("Authorizes accepted a foreign queued action for %q", tc.record)
			}
		})
	}
}

// TestExactCommandInterpretation pins the centralized command-to-intent
// rules: only the exact advertised commands are actions, and their meaning
// depends solely on the durable operation and phase.
func TestExactCommandInterpretation(t *testing.T) {
	for _, tc := range []struct {
		record, text string
		action       string
		confirmed    bool
	}{
		{"push:abc", "/resume", Resume, false},
		{"push:abc", "/resume --confirm", Resume, true},
		{"push:abc", "/resume --confirm push:abc", "", false},
		{"push:abc", "/resume --confirm ", Resume, true},
		{"push:abc", "/resume  --confirm", "", false},
		{"push:abc", "/resume --confirm create_pr:abc", "", false},
		{"push:abc", "/resolve-unmerged", "", false},
		{"push:abc", "/resolve_unmerged", "", false},
		{"push:abc", "resume", "", false},
		{"push:abc", "/cancel", Cancel, false},
		{"create_pr:abc", "/resume --confirm", Resume, true},
		{"update_pr_body:abc", "/resume --confirm", Resume, true},
		{"merge:abc", "/resume", Resume, false},
		{"merge:abc", "/resolve-unmerged", ResolveUnmerged, true},
		{"merge:abc", "/resolve_unmerged", ResolveUnmerged, true},
		{"merge:abc", "/resume --confirm", "", false},
		{"merge:abc", "/cancel", Cancel, false},
		{"verify_merge:abc", "/resume", Resume, false},
		{"verify_merge:abc", "/resume --confirm", "", false},
		{"verify_merge:abc", "/resolve-unmerged", "", false},
		{"verify_merge:abc", "/resolve_unmerged", "", false},
		{"verify_merge:abc", "/cancel", Cancel, false},
		{"close_issue:abc", "/resume", Resume, false},
		{"close_issue:abc", "/resume --confirm", "", false},
		{"close_issue:abc", "/resolve-unmerged", "", false},
		{"close_issue:abc", "/resolve_unmerged", "", false},
		{"close_issue:abc", "/cancel", Cancel, false},
		{"", "/resume", Resume, false},
		{"", "/resolve-unmerged", "", false},
		{"", "/resume --confirm", "", false},
		{"", "/cancel", Cancel, false},
		{"future:abc", "/resume", "", false},
		{"future:abc", "/resume --confirm", "", false},
		{"future:abc", "/resolve-unmerged", "", false},
		{"future:abc", "/cancel", Cancel, false},
		{"push: ", "/resume", "", false},
		{"push: ", "/resume --confirm", "", false},
		{"push: ", "/cancel", Cancel, false},
		{"", "", "", false},
	} {
		t.Run(tc.record+" | "+tc.text, func(t *testing.T) {
			action, confirmed, ok := Parse(tc.record).Interpret(tc.text)
			if ok != (tc.action != "") || action != tc.action || confirmed != tc.confirmed {
				t.Fatalf("Interpret(%q) on %q = (%q, %t, %t), want (%q, %t, %t)",
					tc.text, tc.record, action, confirmed, ok, tc.action, tc.confirmed, tc.action != "")
			}
		})
	}
}

func TestDiagnosticStripsLegacyPersistedSuffixes(t *testing.T) {
	for reason, want := range map[string]string{
		"The daemon stopped during the merging stage. If the merge did not land, use resolve_unmerged.":                                       "The daemon stopped during the merging stage.",
		"The daemon stopped during the running stage. A durable operation was still pending. If the remote write did not happen, use resume.": "The daemon stopped during the running stage. A durable operation was still pending.",
		"plain cause": "plain cause",
	} {
		if got := Diagnostic(reason); got != want {
			t.Fatalf("Diagnostic(%q) = %q, want %q", reason, got, want)
		}
	}
}
