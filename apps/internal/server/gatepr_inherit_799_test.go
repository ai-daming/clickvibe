package server

// The merge and pre-approval gates share gatePR's recheck judgment (#799
// regression against #667's approval inheritance): an approval-inherited
// candidate — ordinary CI-fix rework or a queue synthesis — is a new head
// whose hosted checks have never been read, so its first empty read must
// arm the normal wait instead of being taken as the re-read of an already
// judged candidate. Only a candidate whose own pre-approval gate actually
// passed on this head may treat an empty snapshot as final.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestInheritedApprovalFirstEmptyCheckWaitsObserving(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"ordinary rework", "queue synthesis"} {
		t.Run(scenario, func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			pr.Manual = false
			pr.ProtectedPaths = []string{"secure/**"}
			var err error
			if s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: &observingHost{fixture: f}}, true); err != nil {
				t.Fatal(err)
			}
			h := s.hosts[pr.Name].(*observingHost)
			ctx := t.Context()
			if err := os.MkdirAll(filepath.Join(pr.Path, "secure"), 0o700); err != nil {
				t.Fatal(err)
			}
			candidateFile(t, pr, "secure/one.txt", "one")
			j, r := readyFor(t, s, "opaque", "secure/one.txt")
			if err := s.Finish(ctx, j.Claim, r); err != nil {
				t.Fatal(err)
			}
			// The fresh approval candidate owes its own first empty read:
			// the pre-approval gate waits once before judging.
			if len(h.reads) != 1 || h.reads[0] {
				t.Fatalf("the fresh candidate must open with an unrechecked empty read: %v", h.reads)
			}
			advanceClock(t, s, time.Minute)
			if _, err := s.Claim(ctx); err != nil {
				t.Fatal(err)
			}
			if len(h.reads) != 2 || !h.reads[1] {
				t.Fatalf("the due pass must recheck: %v", h.reads)
			}
			d := readDecisionOr(t, ctx, pr, "opaque")
			if d.Hold != "approval" {
				t.Fatalf("the gate pass must open the approval hold: %+v", d)
			}
			approved := r.Head
			if scenario == "ordinary rework" {
				// A CI failure at the merge withdraws the approved candidate
				// to the Lead; the rework below inherits the approval only
				// through the identical protected change.
				h.verdict = "failed"
				if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
					Source: "web", Actor: "web:basic:alice", RequestID: "req-799"}); err == nil {
					t.Fatal("the failed merge verdict must return the round")
				}
				d = readDecisionOr(t, ctx, pr, "opaque")
				if d.Delivery != nil || d.Handoff == nil || f.merges != 0 {
					t.Fatalf("expected a CI-fix handoff: %+v", d)
				}
				h.verdict = ""
				// #761's shape: the rework keeps the identical protected change
				// and repairs only unprotected files.
				if err := os.MkdirAll(filepath.Join(pr.Path, "secure"), 0o700); err != nil {
					t.Fatal(err)
				}
				candidateFile(t, pr, "secure/one.txt", "one")
				candidateFile(t, pr, "fix.txt", "repair")
				j, r = readyFor(t, s, "opaque", "fix.txt")
				if err := s.Finish(ctx, j.Claim, r); err != nil {
					t.Fatal(err)
				}
				approved = r.Head
			} else {
				// A baseline advance parks the approved candidate in the merge
				// lane; the queue then synthesizes a new head that inherits
				// the same approval.
				advance(t, f, pr, "base0", "0")
				if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r.Head,
					Source: "web", Actor: "web:basic:alice", RequestID: "req-799"}); err != nil {
					t.Fatal(err)
				}
				d = readDecisionOr(t, ctx, pr, "opaque")
				if d.Hold != "queue" || d.Lane == nil || f.merges != 0 {
					t.Fatalf("the approved candidate must park for the queue: %+v", d)
				}
				s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
				if err != nil {
					t.Fatal(err)
				}
				vj, err := s.Claim(ctx)
				if err != nil || vj.Queue == nil {
					t.Fatal(vj, err)
				}
				syn := synth(t, pr, vj.Base, r.Head, j.Branch)
				if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
					t.Fatal(err)
				}
				approved = syn
			}
			// The inherited candidate is a new head: its first hosted-checks
			// verdict must be an unrechecked empty read, never the recheck of
			// the candidate the human approved.
			n := len(h.reads)
			if n < 2 || h.reads[n-1] {
				t.Fatalf("the inherited candidate's first empty read must wait, not recheck: %v", h.reads)
			}
			d = readDecisionOr(t, ctx, pr, "opaque")
			if d.Delivery == nil || !d.Delivery.Authorized || d.Delivery.Pending != "checks" || d.Hold != "blocked" || f.merges != 0 {
				t.Fatalf("the inherited candidate must wait for its own checks: %+v", d)
			}
			// The wait passes on its schedule and the inherited head merges
			// on a rechecked verdict — no second approval was asked.
			advanceClock(t, s, time.Minute)
			if _, err := s.Claim(ctx); err != nil {
				t.Fatal(err)
			}
			if f.merges != 1 || !f.issues[0].Closed || f.pr.Head != approved {
				t.Fatalf("the inherited candidate must merge after its checks: %+v %v", f, h.reads)
			}
			if len(h.reads) != n+1 || !h.reads[n] {
				t.Fatalf("the merge must judge a rechecked verdict: %v", h.reads)
			}
		})
	}
}
