package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type fixture struct {
	mu         sync.Mutex
	comments   map[string][]p.Comment
	commentErr error
	issues     []p.Issue
	base       string
	pr         p.PR
	// prOwner names the issue whose Publish produced f.pr, and prs keeps
	// every issue's published PR: a host lookup is keyed by the issue, so
	// one issue's PR can never leak into another's merge checks when two
	// candidates rest in the lane at once.
	prOwner                 string
	prs                     map[string]p.PR
	publishedIssue          p.Issue // issue payload the last Publish received
	merges, records, closes int
	loseAck, failMerge      bool
	// failLookupOnceMerged makes exactly one Lookup fail after a merge has
	// landed: the write succeeded but its confirmation read is lost.
	failLookupOnceMerged bool
	// Body-edit injection: loseEdit reports failure after the write landed;
	// failGet makes the next n Get reads fail; failGetAfterEdit makes the
	// first read after a landed write fail (an unresolved outcome).
	failList         bool
	gets             atomic.Int64
	edits            int
	loseEdit         bool
	failGet          int
	failGetAfterEdit bool
	// Comment-gate injection: when gateIssue names an issue, Comment on it
	// signals commentEntered and blocks until commentGate closes.
	gateIssue      string
	commentGate    chan struct{}
	commentEntered chan struct{}
}

func (f *fixture) List(context.Context) ([]p.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failList {
		return nil, errors.New("list lost")
	}
	return append([]p.Issue(nil), f.issues...), nil
}
func (f *fixture) Get(_ context.Context, id string) (p.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets.Add(1)
	if f.failGet > 0 {
		f.failGet--
		return p.Issue{}, errors.New("read lost")
	}
	if f.failGetAfterEdit && f.edits > 0 {
		f.failGetAfterEdit = false
		return p.Issue{}, errors.New("read lost")
	}
	for _, i := range f.issues {
		if i.ID == id {
			return i, nil
		}
	}
	return p.Issue{}, errors.New("missing")
}
func (f *fixture) Create(_ context.Context, t, b, k string) (p.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := p.Issue{ID: k, Title: t, Body: b}
	f.issues = append(f.issues, i)
	return i, nil
}

// FindCreate mirrors the backend marker lookup: an issue created for the
// request ID counts as found.
func (f *fixture) FindCreate(_ context.Context, requestID string) (p.Issue, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, i := range f.issues {
		if i.ID == requestID {
			return i, true, nil
		}
	}
	return p.Issue{}, false, nil
}
func (f *fixture) Base(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.base, nil
}
func (f *fixture) Lookup(_ context.Context, id string, _ string) (p.PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failLookupOnceMerged && f.pr.Merged {
		f.failLookupOnceMerged = false
		return p.PR{}, errors.New("lookup lost")
	}
	// The fixture's single mutable slot is the current truth for the issue
	// that published last (or, before any publish, the only truth there
	// is); other issues read the PR their own publish recorded, and an
	// issue that never published has no PR at all.
	if f.prOwner == "" {
		return f.pr, nil
	}
	if id != f.prOwner {
		if p, ok := f.prs[id]; ok {
			return p, nil
		}
		return p.PR{}, nil
	}
	return f.pr, nil
}

// ReadPR reads the exact PR back by its recorded reference (#992): the
// fixture's single slot answers only its own ID, and only for the issue
// that owns it — every other reference reads as absent.
func (f *fixture) ReadPR(_ context.Context, issueID, id string) (p.PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pr.ID != "" && f.pr.ID == id && (f.prOwner == "" || f.prOwner == issueID) {
		return f.pr, nil
	}
	return p.PR{}, nil
}
func (f *fixture) Publish(_ context.Context, i p.Issue, b, h, a, s string) (p.PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishedIssue = i
	f.pr = p.PR{ID: "pr", Head: h, Base: a, Branch: b}
	f.prOwner = i.ID
	if f.prs == nil {
		f.prs = make(map[string]p.PR)
	}
	f.prs[i.ID] = f.pr
	return f.prs[i.ID], nil
}
func (f *fixture) RecordReview(context.Context, p.PR, p.Review) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records++
	return nil
}
func (f *fixture) Merge(_ context.Context, x p.PR) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.merges++
	if f.failMerge {
		return errors.New("merge unknown")
	}
	if f.prs != nil {
		for id, p := range f.prs {
			if p.Head == x.Head && p.ID == x.ID {
				p.Merged = true
				f.prs[id] = p
			}
		}
	}
	if f.pr.ID == x.ID && f.pr.Head == x.Head {
		f.pr.Merged = true
	}
	if f.loseAck {
		return errors.New("response lost")
	}
	return nil
}
func (f *fixture) Close(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	for i := range f.issues {
		if f.issues[i].ID == id {
			f.issues[i].Closed = true
		}
	}
	return nil
}
func TestMain(m *testing.M) {
	// The fixture repos are the product's supported isolated environment:
	// real repositories addressed by path, never ambient repo-selection
	// facts. A sandbox or shell that exports GIT_DIR/GIT_WORK_TREE and
	// friends would otherwise redirect every fixture and Server child git
	// to a foreign repository (exit 128) without any assertion being
	// wrong. Only repo-selection variables are dropped; ordinary git
	// configuration (user, safe.directory, proxy) stays as the host has it.
	for _, k := range []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM",
	} {
		if err := os.Unsetenv(k); err != nil {
			fmt.Fprintln(os.Stderr, "unsetting", k, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func gitTest(t *testing.T, d string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", d, "-c", "user.name=Test", "-c", "user.email=dev@example.org", "-c", "commit.gpgsign=false"}, args...)...)
	var out, errb bytes.Buffer
	c.Stdout = &out
	c.Stderr = &errb
	if e := c.Run(); e != nil {
		t.Fatal("stdout:", out.String(), "stderr:", errb.String(), e)
	}
	return strings.TrimSpace(out.String())
}

// Build real Git objects once. Materialize private refs, index and objects
// for every test so a moving branch can never affect another server.
var seed struct {
	once       sync.Once
	files      fstest.MapFS
	base, head string
	indexInit  []byte
}

func testRepo(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	seed.once.Do(func() {
		src := t.TempDir()
		gitTest(t, src, "init", "--template=", "-b", "main")
		gitTest(t, src, "commit", "--allow-empty", "-m", "base")
		seed.base = gitTest(t, src, "rev-parse", "HEAD")
		seed.head = gitTest(t, src, "commit-tree", "HEAD^{tree}", "-p", seed.base, "-m", "candidate")
		tree := os.DirFS(src)
		seed.files = fstest.MapFS{}
		err := fs.WalkDir(tree, ".", func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			b, err := fs.ReadFile(tree, path)
			if err == nil {
				seed.files[path] = &fstest.MapFile{Data: b, Mode: 0644}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		// Build one pre-initialized log-index database and keep its bytes.
		// Every test server would otherwise open a fresh SQLite file and
		// re-run the schema DDL, which is the dominant single cost of this
		// package under -race. Seeding the initialized file lets the server
		// take the cheap already-initialized schema path instead.
		tmp := t.TempDir()
		db, err := openLogIndex(filepath.Join(tmp, logIndexDirName, logIndexDBName), true)
		if err != nil {
			t.Fatal(err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
		if seed.indexInit, err = os.ReadFile(filepath.Join(tmp, logIndexDirName, logIndexDBName)); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.CopyFS(d, seed.files); err != nil {
		t.Fatal(err)
	}
	return d
}

func setup(t *testing.T, manual bool) (*Server, *fixture, p.Project, string) {
	t.Helper()
	return setupRepo(t, testRepo(t), manual)
}

func setupRepo(t *testing.T, d string, manual bool) (*Server, *fixture, p.Project, string) {
	t.Helper()
	project := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main", Manual: manual}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	root := t.TempDir()
	// Seed the pre-initialized log index so the server takes the cheap
	// already-initialized schema path instead of re-running the SQLite
	// DDL for every fresh test server under -race.
	if err := os.MkdirAll(filepath.Join(root, logIndexDirName), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, logIndexDirName, logIndexDBName), seed.indexInit, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	// Each fixture owns its cached SQLite writer. Close it before the temp
	// directory is removed and release its resources during the test run.
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	return s, f, project, root
}

// claimCtx is the Runner identity test claims dispatch as. Model-carrying
// fixtures register this ID as a capable Runner so the #1085 runtime
// capability gate admits the dispatch; projects without a model requirement
// pass every Runner unconditionally.
func claimCtx() context.Context {
	return context.WithValue(context.Background(), claimRunnerKey{}, runnerIdentity{id: "aaaaaaaaaaaaaaaa"})
}

func ready(t *testing.T, s *Server) (p.Job, p.Result) {
	j, err := s.Claim(claimCtx())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	h := seed.head
	if j.Base != seed.base {
		h = gitTest(t, j.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j.Base, "-m", "candidate")
	}
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, h)
	return j, p.Result{Status: "ready", Summary: "done", Head: h, Review: p.Review{Decision: "approve", Message: "ok", Head: h, Base: j.Base, Digest: j.Digest}}
}
func TestOwnershipAndUncertainMerge(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	if other, err := s.Claim(ctx); err != nil || other.Claim != "" {
		t.Fatal(other, err)
	}
	f.loseAck = true
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 || f.records != 1 {
		t.Fatal(f)
	}
	_ = s.Finish(ctx, j.Claim, r)
	if f.merges != 1 || f.closes != 1 {
		t.Fatal("duplicate write")
	}
}
func TestStaleAndRevoked(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"review", "issue", "base", "pause", "head"} {
		t.Run(reason, func(t *testing.T) {
			s, f, _, _ := setup(t, false)
			ctx := t.Context()
			j, r := ready(t, s)
			switch reason {
			case "review":
				r.Review.Digest = "bad"
			case "issue":
				f.issues[0].Body = "new"
			case "base":
				f.base = "another"
			case "pause":
				if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
					t.Fatal(err)
				}
			case "head":
				gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, j.Base)
			}
			_ = s.Finish(ctx, j.Claim, r)
			if f.merges != 0 || f.closes != 0 {
				t.Fatal(f)
			}
		})
	}
}
func TestApprovalAndArchiveSurviveReplacement(t *testing.T) {
	t.Parallel()
	s, f, proj, dir := setup(t, true)
	ctx := t.Context()
	j, r := ready(t, s)
	e := p.Event{ID: "x", Agent: "w", Role: "worker", Kind: "talk", Text: "hello"}
	for range 2 {
		if err := s.Log(ctx, j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	req := p.BoardRequest{ID: "post", Role: "reviewer", Agent: "r", Op: "post", Text: "one"}
	for range 2 {
		if _, err := s.Board(ctx, j.Claim, req); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 0 {
		t.Fatal(f, err)
	}
	if w := execCall(t, s, "review", j.Claim, p.Review{Round: 9, Decision: "changes", Message: "late",
		Digest: j.Digest, Reviewer: "r", Guidance: "g"}); w.Code != 409 {
		t.Fatalf("a finished claim must not write history: %d", w.Code)
	}
	d, _ := readDecision(t.Context(), proj, j.Issue.ID)
	if len(d.Rounds) != 1 || d.Rounds[0].Message != "ok" {
		t.Fatalf("only the delivered review may be in the history, never the late record: %+v", d.Rounds)
	}
	s, err := New(dir, []p.Project{proj}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if es, err := s.Logs(ctx, "demo", j.Issue.ID); err != nil || len(es) < 1 || es[0].Text != "hello" && es[len(es)-1].Text != "hello" && !strings.Contains(strings.Join(eventTexts(es), "/"), "hello") {
		t.Fatal(es, err)
	}
	ps, err := s.Posts(ctx, "")
	if err != nil || len(ps) != 1 {
		t.Fatal(ps, err)
	}
	a := p.Action{Action: "approve", Project: "demo", Issue: j.Issue.ID, Head: "bad"}
	if err := s.Act(ctx, a); err == nil {
		t.Fatal("stale approval")
	}
	a.Head = r.Head
	if err := s.Act(ctx, a); err != nil || f.merges != 1 || f.closes != 1 {
		t.Fatal(f, err)
	}
}
func eventTexts(es []p.Event) (xs []string) {
	for _, v := range es {
		xs = append(xs, v.Text)
	}
	return
}
func TestProjectControlsAndDependencies(t *testing.T) {
	t.Parallel()
	s, f, project, _ := setup(t, false)
	ctx := t.Context()
	f.issues[0].Body = "Depends-on: #2"
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "等待核实", Labels: []string{"draft"}})
	if j, e := s.Claim(ctx); j.Claim != "" || e != nil {
		t.Fatal(j, e)
	}
	f.issues[1].Closed = true
	j, r := ready(t, s)
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: "opaque", Action: "cancel"}); err != nil {
		t.Fatal(err)
	}
	_ = s.Finish(ctx, j.Claim, r)
	s, err := New(t.TempDir(), []p.Project{project}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	if j, e := s.Claim(ctx); !reflect.DeepEqual(j, p.Job{}) || e != nil {
		t.Fatal(j, e)
	}
}
func TestExpiredOwnerCannotPublish(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, r := ready(t, s)
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	_ = s.Finish(t.Context(), j.Claim, r)
	if f.merges != 0 {
		t.Fatal("expired owner")
	}
}

func TestAdmissionIgnoresTitle(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"[draft] 括号在标题里的展示", "[WIP] 修改标识", "取消", "恢复"} {
		i := p.Issue{Title: text, Labels: []string{"ready"}}
		pr := p.Project{RequiredLabel: "ready"}
		if !admits(pr, i) {
			t.Fatalf("title interfered with explicit admission %q", text)
		}
		i.Labels = append(i.Labels, "draft")
		if admits(pr, i) {
			t.Fatal("draft label ignored")
		}
	}
}
