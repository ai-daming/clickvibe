package server

// #1005 wave 1: the shared status projection behind Items is extracted so
// the new lightweight ItemStatuses list serves only host list, decision and
// lease facts and never waits on the archive lock, while the old Items keeps
// its existing statistics wiring (first start, missing start, usage) over the
// same status rows — unchanged behaviour for existing callers.

import (
	"testing"
	"time"
)

// ItemStatuses agrees with Items on every status fact — project, issue,
// status, run clock — and carries none of the statistics wiring.
func TestItemStatusesServeStatusFactsWithoutRuntime(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)
	j, _ := ready(t, s)
	itemTeamStart(t, s, j.Claim, j.Issue.ID, base)
	renewTo(t, s, j.Claim, base.Add(8*time.Minute))

	full := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	light, err := s.ItemStatuses(t.Context(), "demo")
	if err != nil {
		t.Fatalf("ItemStatuses: %v", err)
	}
	if len(light) != 1 {
		t.Fatalf("want one status item, got %d", len(light))
	}
	it := light[0]
	if it.Project != full.Project || it.Issue.ID != full.Issue.ID {
		t.Fatalf("status item identity: %+v", it)
	}
	if it.Status != full.Status || it.RunSeconds != full.RunSeconds {
		t.Fatalf("status facts diverge from Items: %+v vs %+v", it, full)
	}
	if it.FirstStart != nil || it.StartMissing != "" || it.Usage != nil {
		t.Fatalf("lightweight list carried statistics wiring: %+v", it)
	}
}

// A corrupt issue archive never blocks or taints the lightweight list: the
// status read performs no event scan at all, while the old Items still
// reports the archive gap through its own wiring.
func TestItemStatusesDoNotTouchTheArchive(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)
	j, _ := ready(t, s)
	itemTeamStart(t, s, j.Claim, j.Issue.ID, base)
	corruptIssueArchive(t, s, "demo", "opaque")

	reads := map[string]int{}
	s.itemEventReadHook = func(project, issue string) { reads[project+"#"+issue]++ }
	light, err := s.ItemStatuses(t.Context(), "demo")
	if err != nil {
		t.Fatalf("ItemStatuses: %v", err)
	}
	if len(light) != 1 || light[0].Issue.ID != j.Issue.ID {
		t.Fatalf("lightweight list: %+v", light)
	}
	if len(reads) != 0 {
		t.Fatalf("status list scanned issue events: %+v", reads)
	}
	// The old Items keeps its behaviour over the same corrupt record:
	// the verified online start stays, the archive gap is reported in the
	// usage summary, and usage is still wired.
	full := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	if full.FirstStart == nil || full.StartMissing != "" || full.Usage == nil || len(full.Usage.Gaps) != 1 {
		t.Fatalf("Items lost its statistics wiring: %+v %+v", full.FirstStart, full.Usage)
	}
}

// Scoping and the unknown-project contract match Items.
func TestItemStatusesScopeAndUnknownProject(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	if _, err := s.ItemStatuses(t.Context(), "nonsense"); err == nil {
		t.Fatal("unknown project accepted")
	}
	if _, err := s.Items(t.Context(), "nonsense"); err == nil {
		t.Fatal("unknown project accepted on Items")
	}
}
