package team

// #803 tool-return progress observation wiring: every successful and failed
// native tool report (shell and file tools alike), every cv_* tool return
// including cv_exec's success and failure exits, and the legacy command
// notification all observe the executing worker's own clone once. The end
// checkout snapshot captured for native evidence is reused by the
// observation, no return observes twice, uncommitted files never enter a
// saved snapshot, and discussion/verification reply rounds as well as Lead
// and Reviewer copies never sync.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type workerProgressToolsFixture struct {
	tm    *team
	sink  *progressSink
	repo  string
	base  string
	job   protocol.Job
	wtDir string
}

func newWorkerProgressToolsFixture(t *testing.T, withJournal bool) *workerProgressToolsFixture {
	t.Helper()
	if !useSandboxStandinIfNestedDenied(t) {
		// Keep the serial fixture style of the progress tests: the sandbox
		// stand-in replaces a package global, so no t.Parallel here.
	}
	t.Setenv("GOCACHE", t.TempDir())
	repo := initRepoIn(t, t.TempDir())
	base := headSHA(t, repo)
	progress := &progressSink{memSink: &memSink{repo: repo, artifactRoot: t.TempDir()}}
	job := baseJob(repo)
	job.LocalRepo = repo
	job.Base = base
	job.Branch = "clickvibe/worker-progress-tools"
	job.Claim = "claim-worker-progress-tools"
	job.ProgressFormat = protocol.ProgressFormatV2
	job.Digest = strings.Repeat("d", 64)
	tm := &team{
		job: job, models: protocol.Models{ShellFallback: []string{"sh"}, TimeoutSeconds: 30},
		dir: t.TempDir(), repo: repo, sink: progress.memSink,
		session: protocol.RunSession(job.Claim), base: base, branch: job.Branch,
		members: map[string]*member{}, inbox: map[string][]msg{},
		progressSaver: progress, progressParent: context.Background(), progressStart: base,
	}
	if withJournal {
		tm.launch = newDurableJournal(tm)
	}
	t.Cleanup(func() {
		tm.finishProgress(true)
		tm.cleanup(context.Background())
	})
	return &workerProgressToolsFixture{tm: tm, sink: progress, repo: repo, base: base, job: job, wtDir: tm.dir}
}

func (f *workerProgressToolsFixture) addMember(t *testing.T, id, role string, reply bool) (*member, *toolSession, string) {
	t.Helper()
	wt, err := f.tm.worktree(t.Context(), f.base, id)
	if err != nil {
		t.Fatal(err)
	}
	m := &member{id: id, role: role, wt: wt, start: f.base, syncedBase: f.base, deleg: 1,
		task: "change the checkout", argv: []string{"sh"}}
	f.tm.mu.Lock()
	f.tm.members[id] = m
	f.tm.mu.Unlock()
	return m, newSession(t.Context(), f.tm, m, reply), wt
}

func workerProgressCommit(t *testing.T, wt, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wt, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, wt, "add", name)
	privateGitTestRun(t, wt, "-c", "user.name=Worker", "-c", "user.email=worker@example.org",
		"-c", "commit.gpgsign=false", "commit", "-qm", msg)
	return privateGitTestRun(t, wt, "rev-parse", "HEAD")
}

func waitWorkerProgressSaves(t *testing.T, sink *progressSink, want int) []progressSave {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		saves := sink.savesSnapshot()
		if len(saves) >= want {
			return saves
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker progress saves: got %d, want %d (%+v)", len(saves), want, saves)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitWorkerProgressHead(t *testing.T, tm *team, m *member, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		tm.mu.Lock()
		got := m.sync.head
		tm.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("confirmed progress head = %q, want %q", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitWorkerProgressNote(t *testing.T, sink *memSink, substr string) protocol.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, ev := range eventsOfKind(t, sink, "note") {
			if strings.Contains(ev.Text, substr) {
				return ev
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no note containing %q; kinds=%v", substr, sink.kinds())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func assertWorkerProgressSavesUnchanged(t *testing.T, sink *progressSink, want int) {
	t.Helper()
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if got := len(sink.savesSnapshot()); got != want {
			t.Fatalf("unexpected worker progress save: got %d, want %d", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := len(sink.savesSnapshot()); got != want {
		t.Fatalf("unexpected worker progress save: got %d, want %d", got, want)
	}
}

func requireWorkerProgressSnapshot(t *testing.T, save progressSave, repo, session, base, digest string) protocol.ProgressCommitMeta {
	t.Helper()
	meta := save.meta
	if save.repo != repo {
		t.Fatalf("progress save repo = %q, want %q", save.repo, repo)
	}
	if err := protocol.ProgressCommitMetaValid(meta); err != nil {
		t.Fatalf("saved progress metadata is not a valid snapshot: %v (%+v)", err, meta)
	}
	if meta.Start != base || meta.Base != base || meta.Candidate != "" || meta.Target != "" || meta.Digest != digest {
		t.Fatalf("saved snapshot = %+v, want Start/Base %s, no Candidate/Target, digest %s", meta, base, digest)
	}
	if len(meta.Sources) != 0 {
		t.Fatalf("v2 worker snapshot carries v1 sources: %+v", meta.Sources)
	}
	for _, w := range meta.Workers {
		if w.Session != session || !protocol.ValidID(w.Member) || w.Delegation == 0 || w.Start != base || w.HandedBack {
			t.Fatalf("worker source = %+v, want session %s, its round start %s and not handed back", w, session, base)
		}
	}
	return meta
}

func workerProgressWorkers(t *testing.T, meta protocol.ProgressCommitMeta) map[string]protocol.ProgressWorker {
	t.Helper()
	out := make(map[string]protocol.ProgressWorker, len(meta.Workers))
	for _, w := range meta.Workers {
		if _, dup := out[w.Member]; dup {
			t.Fatalf("duplicate worker source in %+v", meta.Workers)
		}
		out[w.Member] = w
	}
	return out
}

func postLegacyCommand(t *testing.T, s *toolSession, params string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest("POST", "/",
		strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/clickvibe/command","params":`+params+`}`)))
	if rec.Code != 202 {
		t.Fatalf("legacy command report rejected: %d %s", rec.Code, rec.Body.String())
	}
}

func execToolArgs(t *testing.T, command string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// One native shell command that makes two consecutive commits and then fails
// with uncommitted changes: the shared end snapshot closes evidence once and
// observes the latest reachable committed head, never the dirty worktree.
// Success, failure, a non-shell native tool and an unchanged state are all
// covered through the real tool report handler.
func TestWorkerProgressToolReturnNativeCommitsEvidenceAndSnapshotReuse(t *testing.T) {
	f := newWorkerProgressToolsFixture(t, true)
	m, s, wt := f.addMember(t, "dev", "worker", false)

	native642ReportTool(t, s, `{"stage":"started","tool":"bash","call_id":"n1","source":"pi-extension","args":{"command":"make change"}}`)
	if len(f.sink.savesSnapshot()) != 0 {
		t.Fatal("a started report must not observe worker commits")
	}
	head1 := workerProgressCommit(t, wt, "one.txt", "one\n", "one")
	native642ReportTool(t, s, `{"stage":"completed","tool":"bash","call_id":"n1","source":"pi-extension","args":{"command":"make change"},"result":{"content":[{"type":"text","text":"ok"}]},"is_error":false}`)
	waitWorkerProgressHead(t, f.tm, m, head1)
	saves := waitWorkerProgressSaves(t, f.sink, 1)
	meta1 := requireWorkerProgressSnapshot(t, saves[0], f.repo, f.tm.session, f.base, f.job.Digest)
	workers := workerProgressWorkers(t, meta1)
	if len(workers) != 1 || workers["dev"].Head != head1 {
		t.Fatalf("first native save workers = %+v, want dev at %s", meta1.Workers, head1)
	}
	summaries := native642SummariesFor(t, f.sink.memSink, "dev")
	if len(summaries) != 1 || summaries[0].Outcome != "ok" {
		t.Fatalf("completed native tool evidence = %+v, want one ok record", summaries)
	}
	var end nativeCheckoutSnapshot
	if err := json.Unmarshal([]byte(native642Body(t, f.tm, summaries[0], "bodies/checkout-end.json")), &end); err != nil {
		t.Fatal(err)
	}
	if end.Head != head1 || end.Status != "" || end.StatusErr != "" {
		t.Fatalf("evidence end snapshot = %+v, want clean %s", end, head1)
	}

	// Two consecutive commits before a failed exit, leaving uncommitted work
	// behind: the saved source is the second commit and the dirty files stay
	// outside every saved commit.
	native642ReportTool(t, s, `{"stage":"started","tool":"bash","call_id":"n2","source":"pi-extension","args":{"command":"make change && exit 7"}}`)
	head2 := workerProgressCommit(t, wt, "two.txt", "two\n", "two")
	if err := os.WriteFile(filepath.Join(wt, "draft.txt"), []byte("uncommitted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "two.txt"), []byte("two\nplus uncommitted edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	native642ReportTool(t, s, `{"stage":"failed","tool":"bash","call_id":"n2","source":"pi-extension","args":{"command":"make change && exit 7"},"result":{"content":[{"type":"text","text":"assertion failed"}]},"is_error":true}`)
	waitWorkerProgressHead(t, f.tm, m, head2)
	saves = waitWorkerProgressSaves(t, f.sink, 2)
	meta2 := requireWorkerProgressSnapshot(t, saves[1], f.repo, f.tm.session, f.base, f.job.Digest)
	if got := workerProgressWorkers(t, meta2)["dev"]; got.Head != head2 || got.Start != f.base {
		t.Fatalf("failed native save worker = %+v, want head %s", got, head2)
	}
	f.tm.mu.Lock()
	clean := m.sync.clean
	f.tm.mu.Unlock()
	if clean {
		t.Fatal("a dirty worktree was confirmed as clean")
	}
	if got := privateGitTestRun(t, wt, "rev-list", "--count", f.base+".."+head2); got != "2" {
		t.Fatalf("commits between base and saved head = %s, want 2", got)
	}
	if got := privateGitTestRun(t, wt, "ls-tree", "--name-only", head2, "--", "draft.txt"); got != "" {
		t.Fatal("uncommitted file entered the saved commit")
	}
	if got := privateGitTestRun(t, wt, "show", head2+":two.txt"); got != "two" {
		t.Fatalf("uncommitted edit entered the saved commit: %q", got)
	}
	status := privateGitTestRun(t, wt, "status", "--porcelain")
	if !strings.Contains(status, "draft.txt") || !strings.Contains(status, "two.txt") {
		t.Fatalf("observation changed the dirty worktree: %q", status)
	}
	summaries = native642SummariesFor(t, f.sink.memSink, "dev")
	if len(summaries) != 2 || summaries[1].Outcome != "fail" || !strings.Contains(summaries[1].Cause, "assertion failed") {
		t.Fatalf("failed native tool evidence = %+v", summaries)
	}
	if err := json.Unmarshal([]byte(native642Body(t, f.tm, summaries[1], "bodies/checkout-end.json")), &end); err != nil {
		t.Fatal(err)
	}
	if end.Head != head2 || !strings.Contains(end.Status, "draft.txt") {
		t.Fatalf("failed evidence end snapshot = %+v, want dirty %s", end, head2)
	}

	// HEAD and status unchanged: another return never resends.
	native642ReportTool(t, s, `{"stage":"completed","tool":"read","call_id":"n3","source":"pi-extension","args":{"path":"two.txt"},"result":{"content":[{"type":"text","text":"two"}]},"is_error":false}`)
	assertWorkerProgressSavesUnchanged(t, f.sink, 2)

	// A non-shell native tool return also observes; its end snapshot is clean
	// and becomes the next confirmed version.
	native642ReportTool(t, s, `{"stage":"started","tool":"write","call_id":"n4","source":"pi-extension","args":{"path":"three.txt","content":"three\n"}}`)
	if err := os.Remove(filepath.Join(wt, "draft.txt")); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, wt, "checkout", "--", "two.txt")
	head3 := workerProgressCommit(t, wt, "three.txt", "three\n", "three")
	native642ReportTool(t, s, `{"stage":"completed","tool":"write","call_id":"n4","source":"pi-extension","args":{"path":"three.txt","content":"three\n"},"result":{"content":[{"type":"text","text":"written"}]},"is_error":false}`)
	waitWorkerProgressHead(t, f.tm, m, head3)
	saves = waitWorkerProgressSaves(t, f.sink, 3)
	meta3 := requireWorkerProgressSnapshot(t, saves[2], f.repo, f.tm.session, f.base, f.job.Digest)
	if got := workerProgressWorkers(t, meta3)["dev"]; got.Head != head3 {
		t.Fatalf("non-shell native save worker = %+v, want head %s", got, head3)
	}
	f.tm.mu.Lock()
	clean = m.sync.clean
	f.tm.mu.Unlock()
	if !clean {
		t.Fatal("clean worktree was not confirmed clean")
	}
	if got := len(native642SummariesFor(t, f.sink.memSink, "dev")); got != 4 {
		t.Fatalf("closed native evidence records = %d, want one per return (4)", got)
	}
}

// cv_exec executes real shell commands in the worker's own checkout: two
// commits followed by a failed exit with uncommitted edits sync the latest
// committed head before any cv_done, and a later clean success updates it.
// The tool result keeps its original failure, one return saves once, and a
// receipt replay never observes again.
func TestWorkerProgressToolReturnExecCommitsBeforeFailedExitAndSuccess(t *testing.T) {
	f := newWorkerProgressToolsFixture(t, false)
	m, s, wt := f.addMember(t, "dev", "worker", false)

	failCmd := `printf 'one\n' > one.txt && git add one.txt && ` +
		`git -c user.name=Worker -c user.email=worker@example.org -c commit.gpgsign=false commit -qm one && ` +
		`printf 'two\n' > two.txt && git add two.txt && ` +
		`git -c user.name=Worker -c user.email=worker@example.org -c commit.gpgsign=false commit -qm two && ` +
		`printf 'wip\n' > draft.txt && printf 'edited\n' >> one.txt && echo original-failure >&2 && exit 7`
	failArgs := execToolArgs(t, failCmd)
	reply := s.call("x1", "cv_exec", failArgs)
	if !reply.IsError || !strings.Contains(reply.Content[0]["text"], "original-failure") {
		t.Fatalf("failed cv_exec return changed: %+v", reply)
	}
	head2 := privateGitTestRun(t, wt, "rev-parse", "HEAD")
	waitWorkerProgressHead(t, f.tm, m, head2)
	saves := waitWorkerProgressSaves(t, f.sink, 1)
	meta := requireWorkerProgressSnapshot(t, saves[0], f.repo, f.tm.session, f.base, f.job.Digest)
	workers := workerProgressWorkers(t, meta)
	if len(workers) != 1 || workers["dev"].Head != head2 {
		t.Fatalf("failed cv_exec save workers = %+v, want dev at %s", meta.Workers, head2)
	}
	if got := privateGitTestRun(t, wt, "rev-list", "--count", f.base+".."+head2); got != "2" {
		t.Fatalf("saved range has %s commits, want both consecutive commits", got)
	}
	if got := privateGitTestRun(t, wt, "show", head2+":one.txt"); got != "one" {
		t.Fatalf("uncommitted edit entered saved commit: %q", got)
	}
	if got := privateGitTestRun(t, wt, "ls-tree", "--name-only", head2, "--", "draft.txt"); got != "" {
		t.Fatal("uncommitted file entered saved commit")
	}
	if status := privateGitTestRun(t, wt, "status", "--porcelain"); !strings.Contains(status, "draft.txt") || !strings.Contains(status, "one.txt") {
		t.Fatalf("observation disturbed uncommitted work: %q", status)
	}
	f.tm.mu.Lock()
	clean := m.sync.clean
	f.tm.mu.Unlock()
	if clean {
		t.Fatal("dirty failed-exit checkout was confirmed clean")
	}

	okCmd := `git checkout -- one.txt && rm -f draft.txt && printf 'three\n' > three.txt && git add three.txt && ` +
		`git -c user.name=Worker -c user.email=worker@example.org -c commit.gpgsign=false commit -qm three && test -z "$(git status --porcelain)"`
	okArgs := execToolArgs(t, okCmd)
	okReply := s.call("x2", "cv_exec", okArgs)
	if okReply.IsError {
		t.Fatalf("successful cv_exec failed: %+v", okReply)
	}
	head3 := privateGitTestRun(t, wt, "rev-parse", "HEAD")
	waitWorkerProgressHead(t, f.tm, m, head3)
	saves = waitWorkerProgressSaves(t, f.sink, 2)
	meta = requireWorkerProgressSnapshot(t, saves[1], f.repo, f.tm.session, f.base, f.job.Digest)
	if got := workerProgressWorkers(t, meta)["dev"]; got.Head != head3 {
		t.Fatalf("successful cv_exec save worker = %+v, want head %s", got, head3)
	}
	f.tm.mu.Lock()
	clean = m.sync.clean
	f.tm.mu.Unlock()
	if !clean {
		t.Fatal("clean success was not confirmed clean")
	}

	replay := s.call("x2", "cv_exec", okArgs)
	if replay.Content[0]["text"] != okReply.Content[0]["text"] {
		t.Fatalf("receipt replay changed: %+v", replay)
	}
	assertWorkerProgressSavesUnchanged(t, f.sink, 2)
}

// Ordinary cv_* tools share the same return point: both a refused request
// and a successful call observe the executing worker's commit exactly once
// per return.
func TestWorkerProgressToolReturnCoversCVToolSuccessAndFailure(t *testing.T) {
	f := newWorkerProgressToolsFixture(t, false)
	m, s, wt := f.addMember(t, "dev", "worker", false)

	head1 := workerProgressCommit(t, wt, "one.txt", "one\n", "one")
	refused := s.call("c1", "cv_inbox", json.RawMessage(`{"unexpected":true}`))
	if !refused.IsError || !strings.Contains(refused.Content[0]["text"], "unexpected tool argument") {
		t.Fatalf("expected a refused cv tool call: %+v", refused)
	}
	waitWorkerProgressHead(t, f.tm, m, head1)
	saves := waitWorkerProgressSaves(t, f.sink, 1)
	meta := requireWorkerProgressSnapshot(t, saves[0], f.repo, f.tm.session, f.base, f.job.Digest)
	if got := workerProgressWorkers(t, meta)["dev"]; got.Head != head1 {
		t.Fatalf("failed cv tool save worker = %+v, want head %s", got, head1)
	}

	head2 := workerProgressCommit(t, wt, "two.txt", "two\n", "two")
	if ok := s.call("c2", "cv_inbox", json.RawMessage(`{}`)); ok.IsError {
		t.Fatalf("cv_inbox failed: %+v", ok)
	}
	waitWorkerProgressHead(t, f.tm, m, head2)
	saves = waitWorkerProgressSaves(t, f.sink, 2)
	meta = requireWorkerProgressSnapshot(t, saves[1], f.repo, f.tm.session, f.base, f.job.Digest)
	if got := workerProgressWorkers(t, meta)["dev"]; got.Head != head2 {
		t.Fatalf("successful cv tool save worker = %+v, want head %s", got, head2)
	}
}

// The legacy command notification used by wrapper CLIs observes on its
// completed and failed returns, never on started.
func TestWorkerProgressLegacyCommandCallbackObservesCompletions(t *testing.T) {
	f := newWorkerProgressToolsFixture(t, false)
	m, s, wt := f.addMember(t, "dev", "worker", false)

	head1 := workerProgressCommit(t, wt, "one.txt", "one\n", "one")
	postLegacyCommand(t, s, `{"command":"make change","stage":"started"}`)
	assertWorkerProgressSavesUnchanged(t, f.sink, 0)
	postLegacyCommand(t, s, `{"command":"make change","stage":"completed","output":"ok"}`)
	waitWorkerProgressHead(t, f.tm, m, head1)
	saves := waitWorkerProgressSaves(t, f.sink, 1)
	meta := requireWorkerProgressSnapshot(t, saves[0], f.repo, f.tm.session, f.base, f.job.Digest)
	if got := workerProgressWorkers(t, meta)["dev"]; got.Head != head1 {
		t.Fatalf("legacy completed save worker = %+v, want head %s", got, head1)
	}

	head2 := workerProgressCommit(t, wt, "two.txt", "two\n", "two")
	if err := os.WriteFile(filepath.Join(wt, "draft.txt"), []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	postLegacyCommand(t, s, `{"command":"make change","stage":"failed","output":"timeout"}`)
	waitWorkerProgressHead(t, f.tm, m, head2)
	saves = waitWorkerProgressSaves(t, f.sink, 2)
	meta = requireWorkerProgressSnapshot(t, saves[1], f.repo, f.tm.session, f.base, f.job.Digest)
	if got := workerProgressWorkers(t, meta)["dev"]; got.Head != head2 {
		t.Fatalf("legacy failed save worker = %+v, want head %s", got, head2)
	}
}

// Discussion reply rounds and non-worker copies (Lead/Reviewer) never sync,
// even when their own private checkout has commits.
func TestWorkerProgressToolReturnSkipsReplyAndNonWorkerCopies(t *testing.T) {
	f := newWorkerProgressToolsFixture(t, false)

	for _, role := range []string{"lead", "reviewer"} {
		_, s, wt := f.addMember(t, role, role, false)
		head := workerProgressCommit(t, wt, role+".txt", role+"\n", role)
		if reply := s.call("t1", "cv_inbox", json.RawMessage(`{}`)); reply.IsError {
			t.Fatalf("%s cv_inbox failed: %+v", role, reply)
		}
		postLegacyCommand(t, s, `{"command":"git commit","stage":"completed","output":"ok"}`)
		native642ReportTool(t, s, `{"stage":"completed","tool":"bash","call_id":"`+role+`1","source":"pi-extension","args":{"command":"git commit"},"result":{"content":[{"type":"text","text":"ok"}]},"is_error":false}`)
		if got := privateGitTestRun(t, wt, "rev-parse", "HEAD"); got != head {
			t.Fatalf("%s fixture commit missing", role)
		}
	}

	replyMember, replySession, replyWT := f.addMember(t, "disc", "worker", true)
	replyHead := workerProgressCommit(t, replyWT, "discussion.txt", "scratch\n", "discussion trial")
	if reply := replySession.call("r1", "cv_inbox", json.RawMessage(`{}`)); reply.IsError {
		t.Fatalf("reply cv_inbox failed: %+v", reply)
	}
	postLegacyCommand(t, replySession, `{"command":"git commit","stage":"completed","output":"ok"}`)
	if got := privateGitTestRun(t, replyWT, "rev-parse", "HEAD"); got != replyHead {
		t.Fatal("discussion fixture commit missing")
	}
	if got := f.tm.members[replyMember.id]; got != replyMember {
		t.Fatal("discussion member missing")
	}
	assertWorkerProgressSavesUnchanged(t, f.sink, 0)
}

// Each worker return observes only that session's executing clone; another
// worker's commit is neither attributed to it nor overwritten when the
// second worker later syncs.
func TestWorkerProgressToolReturnObservesExecutingWorkersOwnClone(t *testing.T) {
	f := newWorkerProgressToolsFixture(t, false)
	ma, sa, wta := f.addMember(t, "wa", "worker", false)
	mb, sb, wtb := f.addMember(t, "wb", "worker", false)
	headA := workerProgressCommit(t, wta, "a.txt", "a\n", "a")
	headB := workerProgressCommit(t, wtb, "b.txt", "b\n", "b")

	if reply := sa.call("a1", "cv_inbox", json.RawMessage(`{}`)); reply.IsError {
		t.Fatalf("wa cv_inbox failed: %+v", reply)
	}
	waitWorkerProgressHead(t, f.tm, ma, headA)
	saves := waitWorkerProgressSaves(t, f.sink, 1)
	meta := requireWorkerProgressSnapshot(t, saves[0], f.repo, f.tm.session, f.base, f.job.Digest)
	workers := workerProgressWorkers(t, meta)
	if len(workers) != 1 || workers["wa"].Head != headA || workers["wa"].Start != f.base {
		t.Fatalf("first worker save = %+v, want only wa at %s", meta.Workers, headA)
	}

	if reply := sb.call("b1", "cv_inbox", json.RawMessage(`{}`)); reply.IsError {
		t.Fatalf("wb cv_inbox failed: %+v", reply)
	}
	waitWorkerProgressHead(t, f.tm, mb, headB)
	saves = waitWorkerProgressSaves(t, f.sink, 2)
	meta = requireWorkerProgressSnapshot(t, saves[1], f.repo, f.tm.session, f.base, f.job.Digest)
	workers = workerProgressWorkers(t, meta)
	if len(workers) != 2 || workers["wa"].Head != headA || workers["wb"].Head != headB {
		t.Fatalf("second worker save = %+v, want wa %s and wb %s", meta.Workers, headA, headB)
	}
}

// A failed progress upload keeps the original tool failure and the previous
// confirmed progress version untouched; the tool return is never masked.
func TestWorkerProgressToolReturnUploadFailureKeepsOriginalError(t *testing.T) {
	f := newWorkerProgressToolsFixture(t, false)
	f.sink.onSave = func(context.Context, string, protocol.ProgressCommitMeta, string) error {
		return errors.New("upload proxy failed")
	}
	m, s, wt := f.addMember(t, "dev", "worker", false)

	cmd := `printf 'one\n' > one.txt && git add one.txt && ` +
		`git -c user.name=Worker -c user.email=worker@example.org -c commit.gpgsign=false commit -qm one && ` +
		`echo original-failure >&2 && exit 7`
	reply := s.call("u1", "cv_exec", execToolArgs(t, cmd))
	if !reply.IsError || !strings.Contains(reply.Content[0]["text"], "original-failure") {
		t.Fatalf("failed cv_exec return was masked: %+v", reply)
	}
	if strings.Contains(reply.Content[0]["text"], "upload proxy failed") {
		t.Fatalf("upload failure leaked into the tool result: %+v", reply)
	}
	waitWorkerProgressSaves(t, f.sink, 1)
	note := waitWorkerProgressNote(t, f.sink.memSink, "development progress save failed")
	if !strings.Contains(note.Text, "upload") || !strings.Contains(note.Text, "upload proxy failed") {
		t.Fatalf("failure diagnostic lacks the upload phase and cause: %q", note.Text)
	}
	f.tm.mu.Lock()
	confirmed := m.sync.head
	f.tm.mu.Unlock()
	if confirmed != "" {
		t.Fatalf("failed upload advanced the confirmed head to %q", confirmed)
	}
	if got := privateGitTestRun(t, wt, "rev-parse", "HEAD"); got == f.base {
		t.Fatal("worker commit missing in its own checkout")
	}
}
