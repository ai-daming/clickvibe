package server

// #677: the blocked display distinguishes an actual dependency wait from
// the other blocked shapes structurally: only a real errBlocked claim
// failure carries Item.WaitingFor — the normalized references actually
// waited on — while an admission/label block and a closed (historical)
// dependency stay unset on waiting_for even when blocked_by lists the
// dependency. The references pass through from the errBlocked source;
// the rendered English detail is never parsed.

import (
	"errors"
	"slices"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func waitingForServer(t *testing.T, projects []p.Project, hosts map[string]p.Host) *Server {
	t.Helper()
	s, err := New(t.TempDir(), projects, hosts, true)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func waitingForItem(t *testing.T, s *Server, project, id string) p.Item {
	t.Helper()
	it, err := s.Item(t.Context(), project, id)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func claimNone(t *testing.T, s *Server) {
	t.Helper()
	if j, err := s.Claim(t.Context()); err != nil || j.Claim != "" {
		t.Fatalf("claim must stay empty: %+v %v", j, err)
	}
}

// A claim blocked by an open dependency reads as a dependency wait with
// waiting_for set to the normalized reference actually waited on, without
// turning into an automatic wait (wait_kind stays empty, so Feishu and the
// retry machinery keep reading it as an ordinary block).
func TestWaitingForActualDependencyWait(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	demo := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main"}
	f := &fixture{issues: []p.Issue{
		{ID: "700", Title: "dependency", Body: "goal", Labels: []string{"wontfix"}},
		{ID: "677", Title: "work", Body: "goal\n\nDepends-on: #700"},
	}, base: seed.base}
	s := waitingForServer(t, []p.Project{demo}, map[string]p.Host{"demo": f})

	claimNone(t, s)
	it := waitingForItem(t, s, "demo", "677")
	if it.Status != "blocked" {
		t.Fatalf("status = %q, want blocked", it.Status)
	}
	if len(it.WaitingFor) != 1 || it.WaitingFor[0] != "demo#700" {
		t.Fatalf("WaitingFor = %v, want [demo#700]", it.WaitingFor)
	}
	if len(it.BlockedBy) != 1 || it.BlockedBy[0] != "demo#700" {
		t.Fatalf("BlockedBy = %v, want [demo#700]", it.BlockedBy)
	}
	if it.WaitKind != "" || it.WaitNext != nil {
		t.Fatalf("a dependency wait is not an automatic wait: %+v", it)
	}
	if !strings.Contains(it.Detail, "waiting for dependency: #700") {
		t.Fatalf("the existing wait wording stays unchanged: %q", it.Detail)
	}
	if reply := it.Reply(); !strings.Contains(reply, "当前受阻。") || strings.Contains(reply, "自动退避重试") || strings.Contains(reply, "无需人工介入") {
		t.Fatalf("a dependency wait carries no automatic-retry sentence: %q", reply)
	}
}

// A cross-project reference keeps the normalized "<project>#<id>" format
// in waiting_for (matching blocked_by), and the shared normalization drops
// duplicate and self references.
func TestWaitingForCrossProjectNormalization(t *testing.T) {
	t.Parallel()
	demo := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	other := p.Project{Name: "other", Repo: "acme/other", Kind: "local", Path: testRepo(t), Base: "main"}
	df := &fixture{issues: []p.Issue{
		{ID: "677", Title: "work", Body: "goal\n\nDepends-on: acme/other#9"},
	}, base: seed.base}
	of := &fixture{issues: []p.Issue{
		{ID: "9", Title: "other", Body: "goal", Labels: []string{"wontfix"}},
	}, base: seed.base}
	s := waitingForServer(t, []p.Project{demo, other}, map[string]p.Host{"demo": df, "other": of})

	claimNone(t, s)
	it := waitingForItem(t, s, "demo", "677")
	if len(it.WaitingFor) != 1 || it.WaitingFor[0] != "other#9" {
		t.Fatalf("WaitingFor = %v, want [other#9]", it.WaitingFor)
	}
	if !slices.Equal(it.BlockedBy, it.WaitingFor) {
		t.Fatalf("BlockedBy = %v, WaitingFor = %v, want the same format", it.BlockedBy, it.WaitingFor)
	}
	if got := s.normRefs(demo, []string{"acme/other#9", "other#9", "#677"}, "677"); !slices.Equal(got, []string{"other#9"}) {
		t.Fatalf("normRefs = %v, want [other#9]", got)
	}
}

// A historical closed dependency remains listed in blocked_by but never
// appears in waiting_for: only the open dependency the claim actually
// failed on is recorded there (and keeps the existing detail wording).
func TestWaitingForExcludesClosedHistoricalDependency(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	demo := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main"}
	f := &fixture{issues: []p.Issue{
		{ID: "700", Title: "old dependency", Body: "goal", Closed: true},
		{ID: "701", Title: "open dependency", Body: "goal", Labels: []string{"wontfix"}},
		{ID: "677", Title: "work", Body: "goal\n\nDepends-on: #700\nDepends-on: #701"},
	}, base: seed.base}
	s := waitingForServer(t, []p.Project{demo}, map[string]p.Host{"demo": f})

	claimNone(t, s)
	it := waitingForItem(t, s, "demo", "677")
	if it.Status != "blocked" {
		t.Fatalf("status = %q, want blocked", it.Status)
	}
	if !slices.Equal(it.BlockedBy, []string{"demo#700", "demo#701"}) {
		t.Fatalf("BlockedBy = %v, want [demo#700 demo#701]", it.BlockedBy)
	}
	if !slices.Equal(it.WaitingFor, []string{"demo#701"}) {
		t.Fatalf("WaitingFor = %v, want [demo#701]", it.WaitingFor)
	}
	if strings.Contains(it.Detail, "#700") || !strings.Contains(it.Detail, "#701") {
		t.Fatalf("the detail names only the actual wait: %q", it.Detail)
	}
}

// An admission/label block is not a dependency wait. Even after a real
// dependency wait left its note, adding an exclusion label turns the card
// into an ordinary interception with waiting_for unset while blocked_by
// still lists the declared dependency; removing the label resumes the
// actual wait, and closing the dependency clears the note on the claim.
func TestWaitingForClearsOnInterceptionAndResolvedDependency(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	demo := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main"}
	f := &fixture{issues: []p.Issue{
		{ID: "700", Title: "dependency", Body: "goal", Labels: []string{"wontfix"}},
		{ID: "677", Title: "work", Body: "goal\n\nDepends-on: #700"},
	}, base: seed.base}
	s := waitingForServer(t, []p.Project{demo}, map[string]p.Host{"demo": f})
	ctx := t.Context()

	claimNone(t, s)
	if it := waitingForItem(t, s, "demo", "677"); !slices.Equal(it.WaitingFor, []string{"demo#700"}) {
		t.Fatalf("WaitingFor = %v, want [demo#700]", it.WaitingFor)
	}

	// Label interception after the dependency note: still blocked with the
	// declared dependency listed, but no longer waiting on it.
	f.issues[1].Labels = []string{"clickvibe:ignore"}
	claimNone(t, s)
	it := waitingForItem(t, s, "demo", "677")
	if it.Status != "blocked" || it.WaitKind != "" || it.WaitNext != nil {
		t.Fatalf("an intercepted issue reads as an ordinary block: %+v", it)
	}
	if !slices.Equal(it.BlockedBy, []string{"demo#700"}) {
		t.Fatalf("BlockedBy = %v, want [demo#700]", it.BlockedBy)
	}
	if it.WaitingFor != nil {
		t.Fatalf("an intercepted issue is not waiting on dependencies: %v", it.WaitingFor)
	}
	if strings.Contains(it.Detail, "waiting for dependency") {
		t.Fatalf("an intercepted issue keeps the stale dependency detail: %q", it.Detail)
	}
	if !strings.Contains(it.Detail, "clickvibe:ignore") {
		t.Fatalf("the intercepted detail names the current admission reason: %q", it.Detail)
	}

	// Removing the interception resumes the real dependency wait.
	f.issues[1].Labels = nil
	claimNone(t, s)
	if it := waitingForItem(t, s, "demo", "677"); !slices.Equal(it.WaitingFor, []string{"demo#700"}) {
		t.Fatalf("WaitingFor = %v, want [demo#700]", it.WaitingFor)
	}

	// Closing the dependency lets the claim succeed; the stale note clears
	// and the historical declaration stays in blocked_by only.
	f.issues[0].Closed = true
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != "677" {
		t.Fatalf("claim after dependency closed: %+v %v", j, err)
	}
	it = waitingForItem(t, s, "demo", "677")
	if it.Status != "starting" || it.WaitingFor != nil {
		t.Fatalf("claimed item carries a stale wait: status=%q waiting_for=%v", it.Status, it.WaitingFor)
	}
	if !slices.Equal(it.BlockedBy, []string{"demo#700"}) {
		t.Fatalf("historical BlockedBy = %v, want [demo#700]", it.BlockedBy)
	}
}

// A permanent non-dependency claim failure (here an unreadable issue)
// records its blocked reason but no waiting_for references.
func TestWaitingForUnsetOnNonDependencyClaimFailure(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	demo := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main"}
	f := &fixture{issues: []p.Issue{
		{ID: "677", Title: "work", Body: "goal"},
	}, base: seed.base}
	s := waitingForServer(t, []p.Project{demo}, map[string]p.Host{"demo": f})
	f.failGet = 1
	if j, err := s.Claim(t.Context()); err == nil || j.Claim != "" {
		t.Fatalf("claim expected to report the permanent read failure: %+v %v", j, err)
	}
	it := waitingForItem(t, s, "demo", "677")
	if it.Status != "blocked" || it.WaitKind != "" || it.WaitNext != nil {
		t.Fatalf("status = %q, want an ordinary blocked card: %+v", it.Status, it)
	}
	if it.WaitingFor != nil {
		t.Fatalf("a non-dependency failure must not carry waiting_for: %v", it.WaitingFor)
	}
}

// The blocked error wrapper preserves the original error identity and
// rendered wording while exposing the real waited-on references.
func TestErrBlockedRefsPreservesIdentityAndWording(t *testing.T) {
	t.Parallel()
	err := errBlockedRefs("#700", "acme/other#9")
	if !errors.Is(err, errBlocked) {
		t.Fatalf("wrapped error must still match errBlocked: %v", err)
	}
	var blocked *blockedErr
	if !errors.As(err, &blocked) || !slices.Equal(blocked.refs, []string{"#700", "acme/other#9"}) {
		t.Fatalf("blocked refs = %+v, want [#700 acme/other#9]", blocked)
	}
	if got := err.Error(); got != "waiting for dependency: #700, acme/other#9" {
		t.Fatalf("wording changed: %q", got)
	}
}
