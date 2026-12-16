package main

// Behavioral SIGHUP verification of the Git merge queue's live capacity and
// batch settings: one real daemon process serves the whole scenario on the
// same PID against two temporary bare remotes (two repositories, two lanes).
// Every integration check blocks on a per-group barrier file, so check
// admission is observed exactly from the barrier log:
//
//   - with both lanes holding one formed group each, a node budget of
//         git_merge_queue_max_checks=1 admits exactly one check;
//   - an invalid reload (budget 0) is rejected and admits nothing;
//   - raising the budget to 2 via SIGHUP admits the second lane's check with
//     no release, proving the committed snapshot wakes blocked demand;
//   - lowering back to 1 holds every later admission until draining falls
//     strictly below the cap: one release is not enough, only a fully
//     drained gate admits the next waiter;
//   - a joint reload raises the second lane's parallel window (1→2, so its
//     next advance forms two groups where one lane raise formed one) and the
//     first lane's batch size (1→2, so the lane's next group carries two
//     entries in one candidate and one landing pushes both onto the remote,
//     while the absorbed entry never runs a solo check).
//
// The lane demand is unmanaged merge-queue entries seeded directly into the
// store, so admission, draining and batch formation run without any GitHub
// traffic. One managed task per repository drives each lane's submitter;
// the managed landing of the first repository's task is the batch landing,
// proving the real queue publishes the reloaded batch into the real remote.
// The second repository's issue endpoint is not part of the fake gh
// fixture, so its managed entry is released only at the end and its
// expected publish-gate refusal is asserted as a bounded negative: the
// remote never receives it.
//
// Barrier names are the candidate worktree's sorted change files joined
// with '+': with batch size 1 and one group per advance the names are
// exactly the per-entry files, and the reloaded batch group of the first
// lane is "q1+q5". The in-package suite (mergequeue queue_live_test)
// exhaustively covers the boundary variants against stubs; this harness
// only asserts that the serve() wiring really reaches check admission,
// draining and batch formation end to end through SIGHUP.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	capRepoB = "fixture/other"
	capBase  = "main"
)

// capGroup maps one barrier name to the landing it proves: the remote whose
// main branch must contain the group's reviewed heads as ancestors. A
// refused group carries the managed entry whose publish the fixture's issue
// endpoint refuses; its completion must land nothing.
type capGroup struct {
	remote  string
	heads   []string
	refused bool
}

type capFixture struct {
	smokeConfig
	root, ghHome, callLog, barriers string
	originA, originB                string
	laneA, laneB                    string
	heads                           map[string]string // branch -> reviewed head SHA
	groups                          map[string]capGroup
}

func newCapFixture(t *testing.T) *capFixture {
	t.Helper()
	root := t.TempDir()
	fixture := &capFixture{
		smokeConfig: smokeConfig{
			path: filepath.Join(root, "config.json"), database: filepath.Join(root, "state", "daemon.sqlite"),
			nodeID: newFixtureNodeID(t, smokeNode),
		},
		root:     root,
		ghHome:   filepath.Join(root, "ghhome"),
		callLog:  filepath.Join(root, "checks.log"),
		barriers: filepath.Join(root, "barriers"),
		originA:  filepath.Join(root, "origin-a.git"),
		originB:  filepath.Join(root, "origin-b.git"),
		heads:    map[string]string{},
	}
	if err := os.MkdirAll(filepath.Join(fixture.ghHome, "comments"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fixture.barriers, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.ghHome, "issue_state"), []byte("open"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Repository A carries the managed task that lands (its issue is the one
	// the fake gh serves) plus four unmanaged lane entries; repository B
	// carries two unmanaged entries and the managed task whose publish is
	// expected to be refused. Every change adds one distinct file. The
	// candidate worktree inherits the landed base files, so group names are
	// the sorted candidate file set minus the extension: lane A's groups are
	// "q2" (its first advance), "q2+q3+q4" (the reloaded two-entry batch)
	// and "q1+q2+q3+q4+q5" (the final batch that lands the managed change);
	// lane B's raised window forms "q6+q8" and "q6+q7+q8".
	a := capInitRemote(t, root, "srca", fixture.originA, map[string]string{
		"approved": "q1.txt", "lane-a-1": "q2.txt", "lane-a-2": "q3.txt",
		"lane-a-3": "q4.txt", "lane-a-4": "q5.txt",
	})
	b := capInitRemote(t, root, "srcb", fixture.originB, map[string]string{
		"lane-b-1": "q6.txt", "lane-b-2": "q8.txt", "approved-b": "q7.txt",
	})
	for branch, head := range a {
		fixture.heads[branch] = head
	}
	for branch, head := range b {
		fixture.heads[branch] = head
	}
	fixture.groups = map[string]capGroup{
		"q2":             {remote: fixture.originA, heads: []string{a["lane-a-1"]}},
		"q2+q3+q4":       {remote: fixture.originA, heads: []string{a["lane-a-2"], a["lane-a-3"]}},
		"q1+q2+q3+q4+q5": {remote: fixture.originA, heads: []string{a["approved"], a["lane-a-4"]}},
		"q6":             {remote: fixture.originB, heads: []string{b["lane-b-1"]}},
		"q6+q8":          {remote: fixture.originB, heads: []string{b["lane-b-2"]}},
		"q6+q7+q8":       {remote: fixture.originB, refused: true},
	}
	fixture.laneA = mergequeue.Lane(liveQueueRepo, capBase, fixture.originA)
	fixture.laneB = mergequeue.Lane(capRepoB, capBase, fixture.originB)
	fixture.seed(t)
	fixture.writeConfig(t)
	capInstallFakeGH(t, root)
	return fixture
}

// capInitRemote creates one bare remote with a base main and one independent
// branch per change, each change adding its own file, and returns the branch
// heads.
func capInitRemote(t *testing.T, root, name, origin string, changes map[string]string) map[string]string {
	t.Helper()
	source := filepath.Join(root, name)
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, root, "init", "--bare", origin)
	runTestGit(t, source, "init", "-b", capBase)
	runTestGit(t, source, "config", "user.name", "ClickVibe Test")
	runTestGit(t, source, "config", "user.email", "clickvibe-test@example.invalid")
	runTestGit(t, source, "commit", "--allow-empty", "-m", "base")
	runTestGit(t, source, "push", origin, capBase)
	heads := map[string]string{}
	for branch, file := range changes {
		runTestGit(t, source, "checkout", capBase)
		runTestGit(t, source, "checkout", "-b", branch)
		if err := os.WriteFile(filepath.Join(source, file), []byte(branch+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, source, "add", file)
		runTestGit(t, source, "commit", "-m", "change "+branch)
		runTestGit(t, source, "push", origin, branch)
		heads[branch] = runTestGit(t, source, "rev-parse", "HEAD")
	}
	runTestGit(t, source, "checkout", capBase)
	return heads
}

// seed parks each managed task as a queued merge hand-off with its approval
// evidence pre-set (no feedback round trip) and enqueues the unmanaged lane
// entries ahead of the managed ones, so every lane advance under the startup
// batch size and parallel window first carries only unmanaged demand.
func (f *capFixture) seed(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	if err := os.MkdirAll(filepath.Dir(f.database), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(f.database, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Second)
	if _, err := db.GetOrStartCursor(ctx, liveQueueRepo, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetOrStartCursor(ctx, capRepoB, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, liveQueueRepo, now, []store.Task{{
		IssueKey: liveQueueRepo + "#1", Repo: liveQueueRepo, IssueNumber: 1,
		Title: "Queue capacity change", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, capRepoB, now, []store.Task{{
		IssueKey: capRepoB + "#2", Repo: capRepoB, IssueNumber: 2,
		Title: "Second repository change", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		repo   string
		number int
		branch string
	}{
		{liveQueueRepo, 1, "approved"},
		{capRepoB, 2, "approved-b"},
	} {
		origin := f.originA
		if m.repo == capRepoB {
			origin = f.originB
		}
		base := runTestGit(t, origin, "rev-parse", capBase)
		number := 20 + m.number
		seedQueuePR(t, f.ghHome, m.repo, m.branch, f.heads[m.branch], base, number)
		if err := db.Change(ctx, func(tx *store.Tx) error {
			task, err := tx.Task(capTaskID(m.repo, m.number))
			if err != nil {
				return err
			}
			head := f.heads[m.branch]
			task.ResumeState = store.Merging
			task.PRNumber, task.ReviewedBaseSHA = number, base
			task.Branch = m.branch
			task.ReviewedSHA, task.ApprovedSHA = head, head
			return tx.SaveTask(&task)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []struct {
		lane, taskID, branch string
	}{
		{f.laneA, "cap-lane-a-1", "lane-a-1"},
		{f.laneA, "cap-lane-a-2", "lane-a-2"},
		{f.laneA, "cap-lane-a-3", "lane-a-3"},
		{f.laneA, "cap-lane-a-4", "lane-a-4"},
		{f.laneB, "cap-lane-b-1", "lane-b-1"},
		{f.laneB, "cap-lane-b-2", "lane-b-2"},
	} {
		if _, err := db.EnqueueMerge(ctx, store.MergeQueueEntry{
			Lane: u.lane, TaskID: u.taskID, Ref: "refs/heads/" + u.branch,
			Head: f.heads[u.branch],
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *capFixture) writeConfig(t *testing.T) {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	f.baseURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	command := capCheckCommand(f.callLog, f.barriers)
	data, err := json.Marshal(map[string]any{
		"node_id": f.nodeID, "state_dir": filepath.Dir(f.database),
		"max_concurrent_tasks": 2, "git_merge_queue_max_checks": 1,
		"listen": fmt.Sprintf("127.0.0.1:%d", port),
		"repos": []any{
			map[string]any{
				"repo": liveQueueRepo, "enabled": true, "base_branch": capBase,
				"merge_policy": "manual", "github_comment_feedback": false,
				"git_merge_queue": map[string]any{
					"remote": f.originA, "check_command": command,
					"batch_size": 1, "parallel_checks": 1,
				},
			},
			map[string]any{
				"repo": capRepoB, "enabled": true, "base_branch": capBase,
				"merge_policy": "manual", "github_comment_feedback": false,
				"git_merge_queue": map[string]any{
					"remote": f.originB, "check_command": command,
					"batch_size": 1, "parallel_checks": 1,
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// capCheckCommand records each admitted check under its candidate's sorted
// change-file set and blocks on that group's barrier file, so releasing one
// barrier releases exactly one formed group.
func capCheckCommand(callLog, barriers string) string {
	return fmt.Sprintf(`first=$(ls q*.txt 2>/dev/null | sed 's/\.txt$//' | tr '\n' '+' | sed 's/+$//')
printf 'qcheck-start %%s\n' "$first" >> %s
while [ ! -f %s/"$first" ]; do sleep 0.05; done
printf 'qcheck-ok %%s\n' "$first" >> %s`, callLog, barriers, callLog)
}

func capInstallFakeGH(t *testing.T, root string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fakebin := filepath.Join(root, "fakebin")
	if err := os.MkdirAll(fakebin, 0o700); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestFakeGitHubAPI$ -- \"$@\"\n", executable)
	if err := os.WriteFile(filepath.Join(fakebin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakebin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(fakeGHHomeEnv, filepath.Join(root, "ghhome"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
}

// capTaskID mirrors the store's issue-key task identity.
func capTaskID(repo string, number int) string {
	sum := sha256.Sum256([]byte(strings.ToLower(fmt.Sprintf("%s#%d", repo, number))))
	return fmt.Sprintf("t-%x", sum[:16])
}

func contains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// capScan reads the barrier log: started group names in first-admission
// order and the set of completed checks. Only exact group names count, so
// daemon chatter can never resemble an admission record.
func capScan(t *testing.T, f *capFixture) ([]string, map[string]bool) {
	t.Helper()
	data, err := os.ReadFile(f.callLog)
	started := []string{}
	ok := map[string]bool{}
	if err != nil {
		return started, ok
	}
	for _, line := range strings.Split(string(data), "\n") {
		if name, found := strings.CutPrefix(line, "qcheck-start "); found {
			if _, known := f.groups[name]; known && !contains(started, name) {
				started = append(started, name)
			}
			continue
		}
		if name, found := strings.CutPrefix(line, "qcheck-ok "); found {
			if _, known := f.groups[name]; known {
				ok[name] = true
			}
		}
	}
	return started, ok
}

func capAlive(t *testing.T, child *smokeChild, pid int) bool {
	t.Helper()
	return !child.exited() && syscall.Kill(pid, 0) == nil
}

func capDump(t *testing.T, f *capFixture, child *smokeChild) string {
	t.Helper()
	log, _ := os.ReadFile(child.log)
	calls, _ := os.ReadFile(f.callLog)
	return "\ncalls:\n" + string(calls) + "\ndaemon log:\n" + string(log)
}

// capAwaitStartedExact waits until exactly want checks have been admitted
// and fails if a single poll ever shows more: over-admission is a capacity
// violation, not a slow test.
func capAwaitStartedExact(t *testing.T, f *capFixture, child *smokeChild, pid, want int) []string {
	t.Helper()
	deadline := time.Now().Add(liveFastLimit)
	for time.Now().Before(deadline) {
		started, _ := capScan(t, f)
		if len(started) > want {
			t.Fatalf("node admitted %d checks, capacity forbids more than %d: %v%s",
				len(started), want, started, capDump(t, f, child))
		}
		if len(started) == want {
			return started
		}
		if !capAlive(t, child, pid) {
			t.Fatalf("daemon exited while waiting for %d admitted checks%s", want, capDump(t, f, child))
		}
		time.Sleep(50 * time.Millisecond)
	}
	started, _ := capScan(t, f)
	t.Fatalf("exactly %d checks were not admitted within %s (have %d: %v)%s",
		want, liveFastLimit, len(started), started, capDump(t, f, child))
	return started
}

// capHold asserts for a bounded window that no check beyond want is ever
// admitted: the negative half of every capacity observation.
func capHold(t *testing.T, f *capFixture, child *smokeChild, pid, want int, within time.Duration, what string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		started, _ := capScan(t, f)
		if len(started) > want {
			t.Fatalf("%s: %d checks admitted, want at most %d: %v%s",
				what, len(started), want, started, capDump(t, f, child))
		}
		if !capAlive(t, child, pid) {
			t.Fatalf("%s: daemon exited early%s", what, capDump(t, f, child))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// capAwaitOK waits for one check to finish after its barrier is released.
func capAwaitOK(t *testing.T, f *capFixture, child *smokeChild, pid int, name string) {
	t.Helper()
	liveAwait(t, child, "check "+name+" to finish", liveFastLimit, func() bool {
		_, ok := capScan(t, f)
		return ok[name] && capAlive(t, child, pid)
	})
}

// capAncestor reports whether the remote's main already contains head.
func capAncestor(remote, head string) bool {
	return runTestGitOK(remote, "merge-base", "--is-ancestor", head, "refs/heads/"+capBase)
}

// capAwaitLanding waits until the remote's main contains every head of the
// group admitted under name: the landing that proves the queue published it.
func capAwaitLanding(t *testing.T, f *capFixture, child *smokeChild, pid int, name string) {
	t.Helper()
	group := f.groups[name]
	liveAwait(t, child, "landing of group "+name, liveSettleLimit, func() bool {
		if !capAlive(t, child, pid) {
			return false
		}
		for _, head := range group.heads {
			if !capAncestor(group.remote, head) {
				return false
			}
		}
		return true
	})
}

func capRelease(t *testing.T, f *capFixture, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.barriers, name), []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// capEntryQueued reports whether the lane holds the task's entry in the
// queued state, read-only while the daemon serves it.
func capEntryQueued(t *testing.T, database, lane, taskID string) bool {
	t.Helper()
	db, err := store.OpenReadOnly(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	entry, err := db.MergeQueueEntry(ctx, lane, taskID)
	return err == nil && entry.State == store.MergeQueued
}

// capTaskMerged reports whether the managed task has settled merged. Like
// capEntryQueued, a transient read failure is not evidence against the
// merge: the caller's bounded await simply keeps polling.
func capTaskMerged(t *testing.T, database, id string) bool {
	t.Helper()
	db, err := store.OpenReadOnly(database)
	if err != nil {
		return false
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	task, err := db.Task(ctx, id)
	return err == nil && task.State == store.Merged
}

// capRepoConfig reads the effective repository configuration the daemon
// currently serves for any repository.
func capRepoConfig(t *testing.T, ctx context.Context, baseURL, repo string) map[string]json.RawMessage {
	t.Helper()
	response, err := smokeGET(ctx, baseURL+"/api/v1/repos/"+repo+"/config", smokeToken)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("repo config GET %s: status %d, err %v, body %s", repo, response.StatusCode, err, body)
	}
	var payload struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("repo config decode %s: %v\n%s", repo, err, body)
	}
	return payload.Config
}

func capQueueTuning(t *testing.T, ctx context.Context, baseURL, repo string) (batch, parallel int) {
	t.Helper()
	config := capRepoConfig(t, ctx, baseURL, repo)
	var queue map[string]json.RawMessage
	if err := json.Unmarshal(config["git_merge_queue"], &queue); err != nil {
		t.Fatalf("git_merge_queue decode %s: %v\n%s", repo, err, string(config["git_merge_queue"]))
	}
	if err := json.Unmarshal(queue["batch_size"], &batch); err != nil {
		t.Fatalf("batch_size decode %s: %v", repo, err)
	}
	if err := json.Unmarshal(queue["parallel_checks"], &parallel); err != nil {
		t.Fatalf("parallel_checks decode %s: %v", repo, err)
	}
	return batch, parallel
}

// TestDaemonSIGHUPQueueCapacityAndBatchAdmission runs the whole capacity and
// batch scenario against one real daemon on one PID.
func TestDaemonSIGHUPQueueCapacityAndBatchAdmission(t *testing.T) {
	ctx := context.Background()
	fixture := newCapFixture(t)
	child := startSmokeChild(t, "daemon", "--config", fixture.path)
	pid := child.cmd.Process.Pid
	child.await(t, func(context.Context) bool {
		return fixtureNodeReady(ctx, fixture.baseURL, smokeToken, fixture.nodeID)
	})
	hold := func(want int, within time.Duration, what string) {
		capHold(t, fixture, child, pid, want, within, what)
	}
	await := func(want int) []string {
		return capAwaitStartedExact(t, fixture, child, pid, want)
	}
	release := func(name string) {
		capRelease(t, fixture, name)
		capAwaitOK(t, fixture, child, pid, name)
	}

	// Both managed submitters have enqueued their own entries before any
	// reload: the first lane windows are then read under the startup batch
	// size and parallel window of one, whatever the claim order was.
	liveAwait(t, child, "both managed entries enqueued", liveFastLimit, func() bool {
		return capEntryQueued(t, fixture.database, fixture.laneA, capTaskID(liveQueueRepo, 1)) &&
			capEntryQueued(t, fixture.database, fixture.laneB, capTaskID(capRepoB, 2))
	})

	// Both lanes form their first group (one entry each under the startup
	// batch size and parallel window). With the node budget at 1, exactly
	// one check runs and the other repository's demand stays blocked on the
	// shared node-wide gate.
	started := await(1)
	hold(1, 1500*time.Millisecond, "node budget 1 must hold the demand of both repositories")

	// A joint reload with an out-of-range budget is rejected as a whole and
	// must not change admission: the bounded single-line diagnostic names
	// the field and the blocked demand stays blocked.
	liveReload(t, child, fixture.path, `{"max_concurrent_tasks":2,"git_merge_queue_max_checks":0}`)
	liveAwait(t, child, "invalid queue budget rejects the reload", liveFastLimit, func() bool {
		line := liveSkippedReloadLine(t, child, "git_merge_queue_max_checks")
		return line != "" && len(line) < 300 && strings.Contains(line, "between 1 and 256")
	})
	hold(1, 1200*time.Millisecond, "a rejected reload must not admit pending checks")

	// Raising the budget to 2 via SIGHUP admits the second check without any
	// barrier release: the committed snapshot wakes the blocked demand of
	// whichever repository waited, under the same node-wide cap.
	liveReload(t, child, fixture.path, `{"max_concurrent_tasks":2,"git_merge_queue_max_checks":2}`)
	liveAwait(t, child, "raise reload to apply", liveFastLimit, func() bool {
		return liveLogCount(t, child, "config reload applied") >= 1 && capAlive(t, child, pid)
	})
	started = await(2)
	if len(started) != 2 {
		t.Fatalf("raise must keep the first admission and add exactly one: %v", started)
	}
	hold(2, 1200*time.Millisecond, "budget 2 must keep further demand blocked")

	// Lowering back to 1 stops every further admission; the running checks
	// are not revoked.
	liveReload(t, child, fixture.path, `{"max_concurrent_tasks":2,"git_merge_queue_max_checks":1}`)
	liveAwait(t, child, "lower reload to apply", liveFastLimit, func() bool {
		return liveLogCount(t, child, "config reload applied") >= 2 && capAlive(t, child, pid)
	})
	hold(2, 1200*time.Millisecond, "lowered budget must not revoke running checks nor admit new ones")

	// The joint reload raises the second lane's parallel window (its next
	// advance will form two groups where this reload's predecessor formed
	// one) and the first lane's batch size (its next group will carry two
	// entries). The node budget is restated: an omitted value would reset to
	// the startup default. Sparse queue edits without a check_command
	// preserve every field they omit.
	liveReload(t, child, fixture.path, fmt.Sprintf(`{"max_concurrent_tasks":2,"git_merge_queue_max_checks":1,
		"repos":[{"repo":%q,"git_merge_queue":{"batch_size":2}},
		         {"repo":%q,"git_merge_queue":{"parallel_checks":2}}]}`, liveQueueRepo, capRepoB))
	liveAwait(t, child, "batch and lane reload to apply", liveFastLimit, func() bool {
		batchA, parallelA := capQueueTuning(t, ctx, fixture.baseURL, liveQueueRepo)
		batchB, parallelB := capQueueTuning(t, ctx, fixture.baseURL, capRepoB)
		return liveLogCount(t, child, "config reload applied") >= 3 &&
			batchA == 2 && parallelA == 1 && batchB == 1 && parallelB == 2 &&
			capAlive(t, child, pid)
	})
	if capacity := liveNodeCapacity(ctx, fixture.baseURL); capacity != 2 {
		t.Fatalf("reload changed node capacity to %d, want 2", capacity)
	}

	// Releasing the first admitted check lands its group, but the freed
	// capacity only drains the running total to the lowered cap: the
	// landing task's next advance forms new demand that must stay held.
	release(started[0])
	capAwaitLanding(t, fixture, child, pid, started[0])
	hold(2, 1500*time.Millisecond, "one release must not admit below the lowered cap while a check still runs")

	// Releasing the second check drains the gate to zero: exactly one of the
	// pending groups is admitted, and the rest re-block at the lowered cap.
	release(started[1])
	group := fixture.groups[started[1]]
	if group.refused {
		t.Fatalf("the first released group must be an unmanaged lane entry, got refused %s", started[1])
	}
	capAwaitLanding(t, fixture, child, pid, started[1])
	started = await(3)
	hold(3, 1200*time.Millisecond, "draining to zero must admit exactly one waiter below the lowered cap")

	// Every remaining group settles one release at a time: the freed slot
	// admits exactly one pending demand, the rest stay held. The second
	// lane's raised window contributes two groups and the first lane's next
	// group is the reloaded two-entry batch. The managed second-repository
	// entry is refused by the landing gate and lands nothing.
	released := map[string]bool{started[0]: true, started[1]: true}
	for len(started) < 6 {
		next := ""
		for _, name := range started {
			if !released[name] {
				next = name
				break
			}
		}
		if next == "" {
			t.Fatalf("no releasable group among %v%s", started, capDump(t, fixture, child))
		}
		release(next)
		released[next] = true
		if fixture.groups[next].refused {
			// The landing gate refuses the managed entry (its issue endpoint
			// is not part of the fixture): bounded negative on the remote.
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if capAncestor(fixture.originB, fixture.heads["approved-b"]) {
					t.Fatalf("refused entry %s landed on the second remote", next)
				}
				time.Sleep(100 * time.Millisecond)
			}
		} else {
			capAwaitLanding(t, fixture, child, pid, next)
		}
		if len(started) < 6 {
			started = await(len(started) + 1)
			hold(len(started), 800*time.Millisecond, "the freed slot must admit exactly one pending group")
		}
	}

	// Settle the last admitted group.
	for _, name := range started {
		if released[name] {
			continue
		}
		release(name)
		released[name] = true
		if !fixture.groups[name].refused {
			capAwaitLanding(t, fixture, child, pid, name)
		}
	}

	// Final evidence: every expected group ran exactly once; the batch's
	// second entry never ran a solo check (batch size 2 absorbed it); the
	// remotes carry exactly the landed changes; the managed task merged
	// through the real queue landing on the same PID.
	started, _ = capScan(t, fixture)
	t.Logf("admitted groups: %v", started)
	wantStarted := []string{"q2", "q6", "q2+q3+q4", "q6+q8", "q6+q7+q8", "q1+q2+q3+q4+q5"}
	if len(started) != len(wantStarted) {
		t.Fatalf("admitted %d checks (%v), want exactly %v", len(started), started, wantStarted)
	}
	for _, name := range wantStarted {
		if !contains(started, name) {
			t.Fatalf("group %s never ran: %v", name, started)
		}
	}
	for _, solo := range []string{"q3", "q4", "q5", "q1", "q2+q3", "q3+q4", "q2+q3+q4+q5", "q1+q2+q3+q4"} {
		if contains(started, solo) {
			t.Fatalf("batch size 2 must absorb entries into one group, not admit %s solo: %v", solo, started)
		}
	}
	hold(6, time.Second, "no demand may remain after every group settled")
	for _, head := range []string{"approved", "lane-a-1", "lane-a-2", "lane-a-3", "lane-a-4"} {
		if !capAncestor(fixture.originA, fixture.heads[head]) {
			t.Fatalf("first remote main does not contain landed change %s", head)
		}
	}
	if !capAncestor(fixture.originB, fixture.heads["lane-b-1"]) ||
		!capAncestor(fixture.originB, fixture.heads["lane-b-2"]) {
		t.Fatal("second remote main does not contain its landed changes")
	}
	if capAncestor(fixture.originB, fixture.heads["approved-b"]) {
		t.Fatal("the refused managed entry must not land on the second remote")
	}
	// The landing the test observed is not the settlement: after the push,
	// the queue still reads back its candidate, and the managed finalization
	// closes the source issue through the fixture gh before the terminal
	// write commits. That settlement starts only after the landing and runs
	// several child processes, so its latency scales with machine load —
	// await the merged state instead of reading it once.
	liveAwait(t, child, "managed task to settle merged", liveSettleLimit, func() bool {
		return capAlive(t, child, pid) && capTaskMerged(t, fixture.database, capTaskID(liveQueueRepo, 1))
	})
	if !liveLogHas(t, child, "queue_landing_observed") {
		t.Fatal("daemon log lacks the queue landing observation")
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatalf("daemon %d did not serve the whole scenario on one PID", pid)
	}

	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	child.wait(t)
	if child.err != nil {
		t.Fatalf("daemon exit: %v", child.err)
	}
}
