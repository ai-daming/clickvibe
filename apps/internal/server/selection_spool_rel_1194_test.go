package server

// Issue #1194 mixed-version follow-up: the credential-selection sidecar's
// durable spool name changed to the version-safe private name, and the
// Server's archive-boundary projections must treat both durable names as
// the same admin-only slot — spools written by earlier builds of this
// extension carry the plain name and cite the same way.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func Test1194SelectionAtPrivateSpoolRelAttributes(t *testing.T) {
	t.Parallel()
	sess := "sess-spoolrel"
	f1 := selTestFact(sess, "req-spoolrel-1")
	cred := selTestID("a")
	sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f1.Key()}, cred)

	s, f, _, _ := setup(t, false)
	job, _ := finishIssue(t, s, f)
	ubody, err := json.Marshal(p.JournalUsage{Facts: []usage.Fact{f1}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}})
	if err != nil {
		t.Fatal(err)
	}
	sbody, err := json.Marshal(sel)
	if err != nil {
		t.Fatal(err)
	}
	// The launch's sidecar is archived under the version-safe private
	// spool rel, through the same write-time admin visibility boundary.
	digests := archive1194Launch(t, s, job, selLaunchSummary(sess, "w1", 1, 1, "ok"), map[string][]byte{
		p.JournalUsageName:             ubody,
		p.CredentialSelectionSpoolName: sbody,
	})

	rep := adminQuery(s, p.UsageQuery{Project: job.Project.Name})
	if len(rep.Selections) != 1 || rep.Selections[0].Kind != p.CredentialSelectionInitial ||
		rep.Selections[0].Credential.ID != cred {
		t.Fatalf("selections %+v", rep.Selections)
	}
	d1 := detailByReq(rep, f1.RequestID)
	if d1 == nil || d1.CredentialSelection != sel.ID {
		t.Fatalf("req detail %+v, want the selection citation %q", d1, sel.ID)
	}

	// The projection treats the new rel as the private slot too: an
	// ordinary caller's journal body loses the citation, the admin's keeps
	// it. The bytes stay sealed by their write-time manifest marker
	// regardless of the rel.
	sumBytes, err := json.Marshal(p.JournalSummary{
		Version: 1, Session: sess, Member: "w1", Role: "worker",
		Launch: 1, Attempt: 1, Instance: "inst", Outcome: "ok",
		Files: []p.JournalEntry{
			{Rel: p.CredentialSelectionSpoolName, Digest: digests[p.CredentialSelectionSpoolName], Size: int64(len(sbody))},
			{Rel: p.JournalUsageName, Digest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Size: int64(len(ubody))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ordinary := s.publicJournalBody(context.Background(), job.Project.Name, job.Issue.ID, p.JournalKind, string(sumBytes))
	if strings.Contains(ordinary, p.CredentialSelectionSpoolName) {
		t.Fatal("an ordinary journal body still names the private spool rel")
	}
	admin := s.publicJournalBody(p.WithAdmin(context.Background(), "admin"), job.Project.Name, job.Issue.ID, p.JournalKind, string(sumBytes))
	if !strings.Contains(admin, p.CredentialSelectionSpoolName) {
		t.Fatal("the admin journal body lost the private slot citation")
	}
	// The recognition helper stays the shared derivation: the fixture's
	// identified credential is derived with the same key shape the Runner
	// uses, so this import pinning is compile-time only.
}
