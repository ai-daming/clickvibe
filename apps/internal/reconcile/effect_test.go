package reconcile

import "testing"

func TestOperationPolicy(t *testing.T) {
	for _, tc := range []struct {
		record   string
		want     Effect
		resume   bool
		explicit bool
	}{
		{"", Effect{Kind: None}, true, false},
		{"push:abcdef", Effect{Push, "abcdef"}, true, true},
		{"create_pr:abcdef", Effect{CreatePR, "abcdef"}, true, true},
		{"update_pr_body:abcdef", Effect{UpdatePRBody, "abcdef"}, true, true},
		{"merge:abcdef", Effect{Merge, "abcdef"}, true, true},
		{"future:abcdef", Effect{Kind: Invalid}, false, false},
		{"push", Effect{Kind: Invalid}, false, false},
		{"push:", Effect{Kind: Invalid}, false, false},
		{"merge: \t", Effect{Kind: Invalid}, false, false},
		{" ", Effect{Kind: Invalid}, false, false},
	} {
		t.Run(tc.record, func(t *testing.T) {
			effect := Parse(tc.record)
			if effect != tc.want || effect.Allows(Resume) != tc.resume ||
				effect.Allows(ResolveUnmerged) != tc.explicit || !effect.Allows(Cancel) || effect.Allows("reply") {
				t.Fatalf("wrong recovery policy for %q: %+v", tc.record, effect)
			}
		})
	}
}
