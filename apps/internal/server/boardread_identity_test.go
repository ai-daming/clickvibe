package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// teamSnapshotWith builds the tick body the Runner sends: the server-held
// claim/member binding the Board identity check verifies against.
func teamSnapshotWith(members ...p.MemberSnapshot) *p.TeamSnapshot {
	return &p.TeamSnapshot{Members: members}
}

func observeTeamSnapshot(t *testing.T, e boardEnv, key string, snap *p.TeamSnapshot) {
	t.Helper()
	b, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	e.s.setSnapshot(key, bytes.NewReader(b), "", "")
}

// TestBoardReadIdentityBoundToClaimSnapshot proves the identity fields of
// an execution request are checked against the server-held binding — the
// ever-observed set of runner-reported members — once it exists: a read
// naming a member (or a role) the binding does not name is forged and
// refused, and never reaches the archive. The bound identities — lead,
// worker, reviewer — keep working unchanged, and a binding from an earlier
// snapshot survives a later one that no longer lists the member: a revived
// identity stays bound.
func TestBoardReadIdentityBoundToClaimSnapshot(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardPost(t, e, j.Claim, "api", "worker", "p1", "readable post")
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(
		p.MemberSnapshot{ID: "api", Role: "worker", State: "running"},
		p.MemberSnapshot{ID: "cap", Role: "lead", State: "running"},
		p.MemberSnapshot{ID: "rev", Role: "reviewer", State: "running"},
	))
	// A later tick that no longer lists a once-bound member must not
	// unbind it: the binding accumulates and only grows.
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(
		p.MemberSnapshot{ID: "cap", Role: "lead", State: "running"},
	))

	for _, m := range []struct{ agent, role string }{
		{"api", "worker"}, {"cap", "lead"}, {"rev", "reviewer"},
	} {
		if rows := boardRead(t, e, j.Claim, m.agent, m.role, "", nil); len(rows) != 1 {
			t.Fatalf("bound member %s/%s must read: %+v", m.agent, m.role, rows)
		}
	}
	// Every bound read is archived with its claimed identity.
	rows := archivedBoardReads(t, e.root)
	if len(rows) != 3 {
		t.Fatalf("three archived reads: %d", len(rows))
	}

	for _, forged := range []p.BoardRequest{
		{Op: "read", Agent: "ghost", Role: "worker"},
		{Op: "read", Agent: "api", Role: "lead"},   // real agent, stolen role
		{Op: "read", Agent: "cap", Role: "worker"}, // bound only as lead
	} {
		if _, err := e.s.Board(t.Context(), j.Claim, forged); err == nil || !strings.Contains(err.Error(), "unknown board member") {
			t.Fatalf("forged identity must be refused: %+v got %v", forged, err)
		}
	}
	if n := len(archivedBoardReads(t, e.root)); n != 3 {
		t.Fatalf("a forged request must record nothing: %d", n)
	}
	// A later Runner assertion naming an already-bound agent under another
	// role cannot overwrite the canonical identity it was first bound with.
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(
		p.MemberSnapshot{ID: "api", Role: "lead", State: "running"},
	))
	if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "lead"}); err == nil || !strings.Contains(err.Error(), "unknown board member") {
		t.Fatalf("a bound member's role cannot be overwritten: %v", err)
	}
	if rows := boardRead(t, e, j.Claim, "api", "worker", "", nil); len(rows) != 1 {
		t.Fatalf("the canonical bound identity keeps working: %+v", rows)
	}
}

// TestBoardPostIdentityBehaviorPreserved pins the pre-#698 posting
// contract: the read binding gate is the read archive's contract, not a
// new posting rule, so a post keeps its existing identity behavior even
// when a binding observed on the same claim contradicts its fields.
func TestBoardPostIdentityBehaviorPreserved(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(
		p.MemberSnapshot{ID: "cap", Role: "lead", State: "running"},
	))
	id := boardPost(t, e, j.Claim, "api", "worker", "p1", "posted without a binding naming api")
	if id.ID == "" {
		t.Fatal("post behavior must be unchanged by the read binding gate")
	}
}

// TestBoardRedactedMemberNeverBinds: a member id the sanitizer redacted
// leaves the snapshot without a trustworthy shape, so it never binds — a
// client-supplied "[redacted]" identity is not a name and stays refused.
func TestBoardRedactedMemberNeverBinds(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(
		// A credential-shaped id is omitted whole by the team and would
		// arrive here redacted; a client cannot make it a name either way.
		p.MemberSnapshot{ID: "[redacted]", Role: "worker", State: "running"},
	))
	if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "[redacted]", Role: "worker"}); err == nil || !strings.Contains(err.Error(), "unknown board member") {
		t.Fatalf("a redacted id must never bind: %v", err)
	}
}

// TestBoardIdentityUnboundBeforeRegistrationRefused covers the startup
// window: before the Runner has registered any member on the claim's
// binding, no read may resolve an identity — so a client-supplied
// role/agent is never archived. The same response keeps the legacy
// validation for malformed identities.
func TestBoardIdentityUnboundBeforeRegistrationRefused(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardPost(t, e, j.Claim, "api", "worker", "p1", "readable post")
	for _, pair := range [][2]string{{"lead", "lead"}, {"api", "worker"}, {"rev", "reviewer"}, {"ghost", "worker"}} {
		if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: pair[0], Role: pair[1]}); err == nil || !strings.Contains(err.Error(), "unknown board member") {
			t.Fatalf("unbound read %s/%s must be refused: %v", pair[0], pair[1], err)
		}
	}
	if n := len(archivedBoardReads(t, e.root)); n != 0 {
		t.Fatalf("unbound reads must record nothing: %d", n)
	}
	if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "", Role: "worker"}); err == nil {
		t.Fatal("empty agent still refused")
	}
	if _, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "x", Role: "human"}); err == nil {
		t.Fatal("non-team role still refused")
	}
	// Registration must precede the first read: once the Runner's tick
	// names the member, the same read works and records its fact.
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}))
	if rows := boardRead(t, e, j.Claim, "api", "worker", "", nil); len(rows) != 1 {
		t.Fatalf("bound read after registration: %+v", rows)
	}
	if n := len(archivedBoardReads(t, e.root)); n != 1 {
		t.Fatalf("bound read records one fact: %d", n)
	}
}

// TestBoardReadIdentityBindingSurvivesServerRestart proves the binding is
// persisted with the active lease: a Server restart mid-claim still
// resolves legitimate bound reads and still refuses unregistered ones.
func TestBoardReadIdentityBindingSurvivesServerRestart(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardPost(t, e, j.Claim, "api", "worker", "p1", "readable post")
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(
		p.MemberSnapshot{ID: "api", Role: "worker", State: "running"},
		p.MemberSnapshot{ID: "cap", Role: "lead", State: "running"},
	))
	s2, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "ghost", Role: "worker"}); err == nil || !strings.Contains(err.Error(), "unknown board member") {
		t.Fatalf("restart must still refuse an unregistered member: %v", err)
	}
	posts, err := s2.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker"})
	if err != nil || len(posts) != 1 {
		t.Fatalf("restart must keep the bound identity working: %+v %v", posts, err)
	}
}

// Exercise the redactor with a path longer than its diagnostic budget
// and leave room for file and temporary-write suffixes under macOS PATH_MAX.
func longBoardReadTestPath(t *testing.T) string {
	t.Helper()
	path := t.TempDir()
	for len(path) < 720 {
		path = filepath.Join(path, strings.Repeat("segment", 9))
	}
	return path
}

// TestSafeStripsFileSystemPaths asserts the actual redaction contract on
// real filesystem errors carrying long managed paths: the path fields are
// gone, the operation and the underlying cause stay, and the result stays
// bounded.
func TestSafeStripsFileSystemPaths(t *testing.T) {
	t.Parallel()
	long := longBoardReadTestPath(t)
	if err := os.MkdirAll(filepath.Dir(long), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(long, []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	// A real *fs.PathError whose Path is the long managed path.
	_, err := os.ReadFile(filepath.Join(long, "board_reads"))
	var pe *fs.PathError
	if err == nil || !errors.As(err, &pe) {
		t.Fatalf("expected a path error, got %v", err)
	}
	got := Safe(err)
	if strings.Contains(got, long) || strings.Contains(got, "segment") {
		t.Fatalf("path must not reach the diagnostic: %q", got)
	}
	if !strings.Contains(got, "open") || !strings.Contains(got, "not a directory") {
		t.Fatalf("operation and cause must survive: %q", got)
	}
	// A real *fs.LinkError carries two path fields; both must go.
	missing := long + "-absent"
	lerr := os.Link(missing, missing+"-moved")
	if lerr == nil {
		t.Fatal("link of an absent path must fail")
	}
	got = Safe(lerr)
	if strings.Contains(got, long) || strings.Contains(got, "-moved") {
		t.Fatalf("link error paths must not reach the diagnostic: %q", got)
	}
	if !strings.Contains(got, "link") {
		t.Fatalf("link operation must survive: %q", got)
	}
	if Safe(nil) != "" {
		t.Fatal("no error, no diagnostic")
	}
}

// TestBoardReadArchiveFailureLogStripsPaths walks the real capture
// failure path on a long managed root and asserts the actual log line:
// the failure is observable and single-line, and neither the root path
// nor its segments appear in it.
func TestBoardReadArchiveFailureLogStripsPaths(t *testing.T) {
	long := longBoardReadTestPath(t)
	if err := os.MkdirAll(long, 0700); err != nil {
		t.Fatal(err)
	}
	d := testRepo(t)
	f := &fixture{base: seed.base}
	f.issues = append(f.issues, p.Issue{ID: "t1", Title: "work", Body: "goal"})
	demo := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main"}
	s, err := New(long, []p.Project{demo}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	e := boardEnv{s: s, root: long}
	j := claimFor(t, e, "demo")
	boardPost(t, e, j.Claim, "api", "worker", "p1", "readable post")
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}))

	// A file where the board_reads directory belongs fails every capture.
	if err := os.WriteFile(filepath.Join(long, "board_reads"), []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var buf bytes.Buffer
	w := writerFunc(func(b []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(b)
	})
	oldOutput, oldFlags := log.Default().Writer(), log.Flags()
	log.Default().SetOutput(w)
	log.SetFlags(0)
	defer func() {
		log.Default().SetOutput(oldOutput)
		log.SetFlags(oldFlags)
	}()

	posts, err := s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker"})
	if err != nil || len(posts) != 1 || posts[0].ID == "" {
		t.Fatalf("failed capture must not break the read: %+v %v", posts, err)
	}

	mu.Lock()
	defer mu.Unlock()
	line := buf.String()
	if !strings.Contains(line, "board read archive failed") {
		t.Fatalf("failure must be observable in the log: %q", line)
	}
	if strings.Count(strings.TrimRight(line, "\n"), "\n") != 0 {
		t.Fatalf("diagnostic stays single-line: %q", line)
	}
	if strings.Contains(line, long) || strings.Contains(line, "segment") {
		t.Fatalf("managed path must not reach the log: %q", line)
	}
	if !strings.Contains(line, "not a directory") {
		t.Fatalf("bounded cause must survive: %q", line)
	}
	if len(line) > 1024 {
		t.Fatalf("diagnostic stays bounded: %d bytes", len(line))
	}
	_ = slog.Default() // slog routes through the captured log writer
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// TestBoardReadsHiddenCursorIsUnknown proves a cursor naming a record of a
// removed project gets exactly the unknown-cursor treatment: resolving it
// before the hosting check would let a query distinguish hidden IDs from
// made-up ones — a visibility oracle.
func TestBoardReadsHiddenCursorIsUnknown(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	jd := claimFor(t, e, "demo")
	jb := claimFor(t, e, "beta")
	boardPost(t, e, jd.Claim, "api", "worker", "d1", "demo post")
	boardPost(t, e, jb.Claim, "api", "worker", "b1", "beta post")
	boardRead(t, e, jd.Claim, "api", "worker", "", nil)
	boardRead(t, e, jb.Claim, "api", "worker", "", nil)

	var hidden, visible string
	for _, row := range archivedBoardReads(t, e.root) {
		if row.Project == "beta" {
			hidden = row.ID
		} else {
			visible = row.ID
		}
	}
	if hidden == "" || visible == "" {
		t.Fatalf("fixture needs one record per project: %q %q", hidden, visible)
	}
	s2, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.BoardReads(t.Context(), p.BoardReadFilter{Before: hidden}); !isFilterRejection(err) {
		t.Fatalf("hidden cursor must be indistinguishable from unknown: %v", err)
	}
	if rows := boardReadQuery(t, s2, p.BoardReadFilter{}); len(rows) != 1 {
		t.Fatalf("hosted records still list: %+v", rows)
	}
	// The hosted cursor itself resolves without error; the demo read is
	// the oldest record, so its page past itself is empty.
	rows, err := s2.BoardReads(t.Context(), p.BoardReadFilter{Before: visible})
	if err != nil || len(rows) != 0 {
		t.Fatalf("a hosted cursor still resolves: %+v %v", rows, err)
	}
}

func isFilterRejection(err error) bool { return err != nil && errors.Is(err, p.ErrBoardReadFilter) }

// TestBoardReadsMalformedRecordIsAnError covers the record a decoder
// accepts but that carries no server-assigned identity: it is neither
// served nor silently skipped — the archive is declared broken.
func TestBoardReadsMalformedRecordIsAnError(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	boardRead(t, e, j.Claim, "api", "worker", "", nil)
	if err := os.WriteFile(filepath.Join(boardReadsDir(e.root), "malformed.json"), []byte(`{"project":"demo","agent":"api","role":"worker"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.BoardReads(t.Context(), p.BoardReadFilter{}); err == nil {
		t.Fatal("a syntactically valid but malformed record must fail loudly, not vanish")
	}
	if _, err := e.s.BoardReads(t.Context(), p.BoardReadFilter{Project: "demo"}); err == nil {
		t.Fatal("malformed records fail every query, not just unfiltered ones")
	}
}
