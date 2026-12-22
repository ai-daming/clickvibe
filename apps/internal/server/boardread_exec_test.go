package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// execBoardRead drives the real execution HTTP route the Runner uses,
// carrying the shared exec bearer token and the claim header.
func execBoardRead(t *testing.T, h http.Handler, claim, agent, role string) (int, []p.Post, string) {
	t.Helper()
	body, err := json.Marshal(p.BoardRequest{Op: "read", Agent: agent, Role: role})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/v1/exec/board", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set("X-ClickVibe-Claim", claim)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code == http.StatusOK {
		var posts []p.Post
		if err := json.Unmarshal(w.Body.Bytes(), &posts); err != nil {
			t.Fatalf("decode board read response: %v", err)
		}
		return w.Code, posts, ""
	}
	return w.Code, nil, w.Body.String()
}

func execRegisterMembers(t *testing.T, h http.Handler, claim string, members ...p.MemberSnapshot) {
	t.Helper()
	body, err := json.Marshal(teamSnapshotWith(members...))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/v1/exec/tick?bind=1", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set("X-ClickVibe-Claim", claim)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("register members tick: %d %s", w.Code, w.Body.String())
	}
}

// TestBoardReadExecIdentityRegistration exercises the real exec route:
// before the Runner registers a member, no read — forged or otherwise —
// is served or archived; after the Lead's registration its first action
// reads and archives; dynamically registered workers and reviewers read
// immediately; and a forged identity is still refused after registration.
func TestBoardReadExecIdentityRegistration(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	h := execH(e.s)
	j := claimFor(t, e, "demo")
	post := boardPost(t, e, j.Claim, "api", "worker", "p1", "readable post")

	// Startup: before the Runner's first registration, a forged read is
	// refused by the real exec route and leaves no archived fact.
	code, posts, body := execBoardRead(t, h, j.Claim, "ghost", "worker")
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, "unknown board member") || posts != nil {
		t.Fatalf("pre-registration forged read: %d %+v %q", code, posts, body)
	}
	if code, _, _ := execBoardRead(t, h, j.Claim, "lead", "lead"); code != http.StatusUnprocessableEntity {
		t.Fatalf("pre-registration unbound lead read must also be refused: %d", code)
	}
	if n := len(archivedBoardReads(t, e.root)); n != 0 {
		t.Fatalf("no unbound read may be archived: %d", n)
	}

	// The Runner's synchronous registration names the Lead before its first
	// action; that first action now works and records the read fact. The
	// registration push updates the binding without publishing a pre-session
	// observation as the displayed team snapshot.
	execRegisterMembers(t, h, j.Claim, p.MemberSnapshot{ID: "lead", Role: "lead", State: "running"})
	if sn, ok := leaseSnapshot(e.s, j.Claim); ok {
		t.Fatalf("registration push must not replace the displayed snapshot: %+v", sn)
	}
	code, posts, body = execBoardRead(t, h, j.Claim, "lead", "lead")
	if code != http.StatusOK || len(posts) != 1 || posts[0].ID != post.ID {
		t.Fatalf("early lead read: %d %+v %q", code, posts, body)
	}
	rows := archivedBoardReads(t, e.root)
	if len(rows) != 1 || rows[0].Agent != "lead" || rows[0].Role != "lead" || len(rows[0].PostIDs) != 1 || rows[0].PostIDs[0] != post.ID {
		t.Fatalf("early lead read archive: %+v", rows)
	}

	// Forged identities remain refused after registration, including a real
	// member id with another member's role and a not-yet-registered worker.
	for _, pair := range [][2]string{{"ghost", "worker"}, {"lead", "worker"}, {"api", "worker"}} {
		if code, _, _ := execBoardRead(t, h, j.Claim, pair[0], pair[1]); code != http.StatusUnprocessableEntity {
			t.Fatalf("forged post-registration read %s/%s: %d", pair[0], pair[1], code)
		}
	}
	if n := len(archivedBoardReads(t, e.root)); n != 1 {
		t.Fatalf("forged reads must record nothing: %d", n)
	}

	// Dynamic Worker and Reviewer registration binds them before their
	// sessions: their first reads work immediately and archive their facts.
	execRegisterMembers(t, h, j.Claim,
		p.MemberSnapshot{ID: "lead", Role: "lead", State: "running"},
		p.MemberSnapshot{ID: "api", Role: "worker", State: "running"},
		p.MemberSnapshot{ID: "rev", Role: "reviewer", State: "running"},
	)
	for _, pair := range [][2]string{{"api", "worker"}, {"rev", "reviewer"}} {
		code, posts, body = execBoardRead(t, h, j.Claim, pair[0], pair[1])
		if code != http.StatusOK || len(posts) != 1 || posts[0].ID != post.ID {
			t.Fatalf("dynamic %s/%s read: %d %+v %q", pair[0], pair[1], code, posts, body)
		}
	}
	if rows := archivedBoardReads(t, e.root); len(rows) != 3 {
		t.Fatalf("dynamic reads archive: %d %+v", len(rows), rows)
	}

	// A later tick naming an already-bound member with another role cannot
	// overwrite its canonical identity.
	execRegisterMembers(t, h, j.Claim, p.MemberSnapshot{ID: "api", Role: "lead", State: "running"})
	if code, _, _ := execBoardRead(t, h, j.Claim, "api", "lead"); code != http.StatusUnprocessableEntity {
		t.Fatalf("bound role must not be overwritten: %d", code)
	}
	if code, _, _ := execBoardRead(t, h, j.Claim, "api", "worker"); code != http.StatusOK {
		t.Fatalf("bound canonical identity must keep working: %d", code)
	}
}

// TestBoardReadExecProfileEventBindsLegacyRunner covers the older Runner
// registration path: the authenticated profile event logged before a
// member's session starts is enough to bind that member, so an older Runner
// without the synchronous binding push still gets a bound first read, while
// non-profile events never bind and forged identities stay refused.
func TestBoardReadExecProfileEventBindsLegacyRunner(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	h := execH(e.s)
	j := claimFor(t, e, "demo")
	post := boardPost(t, e, j.Claim, "api", "worker", "p1", "readable post")

	postEvent := func(ev p.Event) int {
		t.Helper()
		body, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/api/v1/exec/event", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer private")
		r.Header.Set("X-ClickVibe-Claim", j.Claim)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}

	// A non-profile event naming the Lead binds nothing.
	if code := postEvent(p.Event{ID: "n1", Agent: "lead", Role: "lead", Kind: "note", Text: "not a registration"}); code != http.StatusOK {
		t.Fatalf("non-profile event: %d", code)
	}
	if code, _, _ := execBoardRead(t, h, j.Claim, "lead", "lead"); code != http.StatusUnprocessableEntity {
		t.Fatalf("a non-profile event must not bind: %d", code)
	}

	// The profile event written before the Lead session registers the Lead.
	if code := postEvent(p.Event{ID: "p1", Agent: "lead", Role: "lead", Kind: "profile", Text: "built-in lead guidance version x"}); code != http.StatusOK {
		t.Fatalf("profile event: %d", code)
	}
	code, posts, body := execBoardRead(t, h, j.Claim, "lead", "lead")
	if code != http.StatusOK || len(posts) != 1 || posts[0].ID != post.ID {
		t.Fatalf("legacy profile-bound lead read: %d %+v %q", code, posts, body)
	}
	rows := archivedBoardReads(t, e.root)
	if len(rows) != 1 || rows[0].Agent != "lead" || rows[0].Role != "lead" {
		t.Fatalf("profile-bound read archive: %+v", rows)
	}

	// A profile event for a dynamically registered worker binds that worker
	// while a forged identity stays refused and records nothing.
	if code := postEvent(p.Event{ID: "p2", Agent: "api", Role: "worker", Kind: "profile", Text: "built-in worker guidance version y"}); code != http.StatusOK {
		t.Fatalf("worker profile event: %d", code)
	}
	if code, posts, body := execBoardRead(t, h, j.Claim, "api", "worker"); code != http.StatusOK || len(posts) != 1 || posts[0].ID != post.ID {
		t.Fatalf("profile-bound worker read: %d %+v %q", code, posts, body)
	}
	if code, _, _ := execBoardRead(t, h, j.Claim, "ghost", "worker"); code != http.StatusUnprocessableEntity {
		t.Fatalf("forged read after profile registrations: %d", code)
	}
	if n := len(archivedBoardReads(t, e.root)); n != 2 {
		t.Fatalf("only bound reads archive: %d", n)
	}
}
