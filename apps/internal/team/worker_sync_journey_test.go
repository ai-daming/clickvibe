package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestWorkerSyncJourney exercises the full #691 journey through the real
// tool surface:
//
//	Worker A commits and shares its SHA → in-flight B's boundary cv_sync
//	(up-to-date no-op before any integration) → Lead cv_integrate([A]) →
//	B's advanced cv_sync rejects its untracked edit → B commits, cv_sync
//	merges A's code, reads it, cv_done → Lead cv_integrate([B])
//
// Assertions, in journey order:
//
//   - A's unintegrated commit is invisible to B: git cat-file cannot read
//     the shared SHA and a.txt is absent in B's private worktree.
//   - The pre-integration cv_sync of B and of dirty, still-uncommitted z
//     is an up-to-date no-op that reveals nothing about A's private work.
//   - After the Lead integrates A, the advanced baseline first rejects B's
//     untracked b-pre.txt with a diagnostic naming the file, and B's edit
//     survives the rejection untouched; once B commits, cv_sync merges the
//     baseline, A's commit becomes readable, and B reads a.txt. z does the
//     same on its own gate and reads A's actual a.txt contents.
//   - Isolation inspected after the successful sync: B's private clone has
//     no origin and no remote refs.
//   - Delivery: B's pre-sync and post-sync edits each land exactly once
//     alongside A's slice, the shared repository gains no ref writes
//     beyond the published delivery branch, and its HEAD never moves.
//   - Withdrawal: z's successful sync strictly precedes cv_stop, which
//     cleanly withdraws it mid-journey; the stop decision is logged, the
//     Lead is told the in-flight worker ended (the note's cause wording is
//     host-specific), and none of z's work reaches the published branch.
func TestWorkerSyncJourney(t *testing.T) {
	parallelSyncTest(t)
	repo, bin, dir := serialFixture(t)
	base := headSHA(t, repo)
	aSHA := filepath.Join(bin, "a.sha")
	bCloned := filepath.Join(bin, "b.cloned")
	syncBoundary := filepath.Join(bin, "b.sync-boundary.json")
	syncDirty := filepath.Join(bin, "b.sync-dirty.json")
	syncFinal := filepath.Join(bin, "b.sync-final.json")
	boundaryDone := filepath.Join(bin, "b.boundary.done")
	gate := filepath.Join(bin, "b.go")
	aSeen := filepath.Join(bin, "b.a-seen.txt")
	remoteOut := filepath.Join(bin, "b.remotes.txt")
	remoteRefs := filepath.Join(bin, "b.remote-refs.txt")
	branch := "clickvibe/journeysync"

	// One worker script for the whole pool: each member derives its slice
	// from its own dispatched id. A commits a.txt and publishes its SHA
	// before cv_done; B works through the boundary sync, gated wait, dirty
	// rejection, commit, successful sync, read of A's code and done; z
	// syncs successfully, then parks on a gate that never opens so the
	// Lead withdraws it with cv_stop mid-journey.
	wScript := filepath.Join(bin, "worker")
	never := filepath.Join(bin, "z.never")
	zSync := filepath.Join(bin, "z.sync-boundary.json")
	zSync2 := filepath.Join(bin, "z.sync-final.json")
	zBoundary := filepath.Join(bin, "z.boundary.done")
	zSynced := filepath.Join(bin, "z.synced")
	wSh := fmt.Sprintf(`#!/bin/sh
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
# every request in one MCP session carries a distinct id so the host
# never replays or drops a response as a duplicate
rid=100
mcp_call() { rid=$((rid+1)); curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$rid,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP"; }
sync_call() { mcp_call '{"name":"cv_sync","arguments":{}}'; }
done_call() { mcp_call "{\"name\":\"cv_done\",\"arguments\":{\"summary\":\"$1\"}}"; }
case "$id" in
a)
  # only commit once B's private clone exists, so the invisibility check
  # below is deterministic: A's commit can never already be in B's clone
  i=0; while [ ! -f %[15]q ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done
  [ -f %[15]q ] || exit 24
  echo from-A > a.txt
  git add a.txt && git commit -qm a || exit 25
  git rev-parse HEAD > %[1]q
  # B's boundary sync must land before anything integrates: A may only
  # finish once B has proven it, and B waits on A's SHA first — no cycle
  i=0; while [ ! -f %[4]q ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done
  [ -f %[4]q ] || exit 24
  done_call 'A landed' >/dev/null || exit 23
  echo 'A finished this turn.' ;;
b)
  # B's own private clone backs this worktree: mark it before A commits
  touch %[15]q
  echo pre-b > b-pre.txt
  i=0; while [ ! -s %[1]q ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done
  [ -s %[1]q ] || exit 24
  sha=$(cat %[1]q)
  # A's unintegrated commit is invisible in B's private clone
  git cat-file -e "$sha" 2>/dev/null && exit 27
  [ ! -e a.txt ] || exit 28
  # boundary: sync before the Lead integrates anything
  sync_call > %[2]q || exit 23
  case $(cat %[2]q) in *'"isError":true'*) exit 29 ;; esac
  touch %[4]q
  # the Lead has integrated A: wait for the gate, then expect rejection
  i=0; while [ ! -f %[5]q ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done
  [ -f %[5]q ] || exit 24
  sync_call > %[3]q || exit 23
  case $(cat %[3]q) in *'"isError":true'*) ;; *) exit 30 ;; esac
  grep -q b-pre %[3]q || exit 31
  [ "$(cat b-pre.txt)" = "pre-b" ] || exit 32
  git add b-pre.txt && git commit -qm pre || exit 25
  sync_call > %[6]q || exit 23
  case $(cat %[6]q) in *'"isError":true'*) exit 33 ;; esac
  git cat-file -e "$sha" 2>/dev/null || exit 34
  cat a.txt > %[7]q
  [ "$(cat b-pre.txt)" = "pre-b" ] || exit 32
  echo post-b > b-post.txt
  git add b-post.txt && git commit -qm post || exit 25
  done_call 'B landed on the synced baseline' >/dev/null || exit 23
  # isolation facts collected from inside the private clone, after sync
  git remote > %[8]q
  git for-each-ref refs/remotes > %[9]q
  echo 'B finished this turn.' ;;
z)
  # z's boundary runs on a dirty untracked file while the baseline is
  # still untouched; the done marker proves it completed before the Lead
  # integrates anything
  echo z > z.txt
  sync_call > %[10]q || exit 23
  case $(cat %[10]q) in *'"isError":true'*) exit 29 ;; esac
  touch %[12]q
  git add z.txt && git commit -qm z || exit 25
  i=0; while [ ! -f %[5]q ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done
  [ -f %[5]q ] || exit 24
  sync_call > %[11]q || exit 23
  case $(cat %[11]q) in *'"isError":true'*) exit 29 ;; esac
  [ "$(cat a.txt)" = "from-A" ] || exit 35
  touch %[13]q
  i=0; while [ ! -f %[14]q ] && [ $i -lt 1800 ]; do sleep 0.05; i=$((i+1)); done
  [ -f %[14]q ] || exit 24
  echo 'z finished this turn.' ;;
esac
`, aSHA, syncBoundary, syncDirty, boundaryDone, gate, syncFinal, aSeen, remoteOut, remoteRefs, zSync, zSync2, zBoundary, zSynced, never, bCloned)
	if err := os.WriteFile(wScript, []byte(wSh), 0o755); err != nil {
		t.Fatal(err)
	}

	// The Lead drives the journey in fixed action order. Each turn's guard
	// pins the cross-member ordering the journey requires, and because the
	// host captures a result only when the worker session ends — after any
	// in-script marker — the guards for the integrating turns poll cv_team
	// for the captured result summary instead of a file marker, so
	// cv_integrate can never see "no completed result". (cv_wait cannot be
	// used here: it waits for every active worker, and z parks mid-journey
	// until its withdrawal.) Turn 2 also waits for z's boundary marker, so
	// both boundary syncs are proven before any integration exists; turn 3
	// opens the shared gate and waits for B's captured result; turn 4 stops
	// z only after z's own successful sync is recorded.
	leadPre := fmt.Sprintf(`poll() { rid=100; i=0; while [ $i -lt 1200 ]; do
  rid=$((rid+1))
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$rid,\"method\":\"tools/call\",\"params\":{\"name\":\"cv_team\",\"arguments\":{\"member\":\"$1\"}}}" "$CLICKVIBE_MCP" 2>/dev/null | grep -qF "$2" && return 0
  sleep 0.05; i=$((i+1)); done; return 1; }
wait_file() { i=0; while [ ! -f "$1" ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done; [ -f "$1" ]; }
case "$n" in
2) wait_file %[1]q || exit 24
   poll a 'A landed' || exit 24 ;;
3) touch %[2]q
   poll b 'B landed on the synced baseline' || exit 24 ;;
4) wait_file %[3]q || exit 24 ;;
esac`, zBoundary, gate, zSynced)
	lead := fakeModelIn(t, bin, "lead", leadPre, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"slice a"},{"id":"b","task":"slice b"},{"id":"z","task":"maybe z"}]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["a"]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["b"]}}`,
		`{"name":"cv_stop","arguments":{"to":"z","summary":"not needed"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", `test -f a.txt && test -f b-pre.txt && test -f b-post.txt && test ! -e z.txt || exit 21`, []string{
		`{"name":"cv_approve","arguments":{"summary":"journey verified"}}`,
	})

	models := protocol.Models{Lead: lead, Worker: []string{wScript}, Reviewer: reviewer, TimeoutSeconds: 90}
	job := baseJob(repo)
	job.Base = base
	job.Branch = branch
	sink := &memSink{repo: repo}
	before := sharedRefs(t, repo)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v\nlast events:\n%s", err, eventTail(t, sink, 120))
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v\nlast events:\n%s", res, eventTail(t, sink, 120))
	}

	// --- the pre-integration sync of B and dirty z is an up-to-date no-op ---
	pre := readFile(t, syncBoundary)
	low := strings.ToLower(pre)
	if !strings.Contains(low, "up to date") {
		t.Fatalf("pre-integration cv_sync must report the up-to-date no-op, got: %s", pre)
	}
	if strings.Contains(low, "unavailable") {
		t.Fatalf("pre-integration cv_sync rejected as unavailable: %s", pre)
	}
	// The no-op reveals nothing about A's still-private work.
	if strings.Contains(pre, "from-A") || strings.Contains(pre, "a.txt") {
		t.Fatalf("pre-integration cv_sync leaked unintegrated work: %s", pre)
	}

	zPre := readFile(t, zSync)
	zLow := strings.ToLower(zPre)
	if !strings.Contains(zLow, "up to date") || strings.Contains(zLow, "unavailable") {
		t.Fatalf("dirty pre-integration cv_sync of z must be the up-to-date no-op, got: %s", zPre)
	}
	if strings.Contains(zPre, "from-A") {
		t.Fatalf("pre-integration cv_sync of z leaked unintegrated work: %s", zPre)
	}

	// --- the advanced baseline rejects the untracked edit cleanly ---
	dirty := readFile(t, syncDirty)
	if !strings.Contains(dirty, `"isError":true`) {
		t.Fatalf("cv_sync must reject a worktree with untracked changes, got: %s", dirty)
	}
	if !strings.Contains(dirty, "b-pre") {
		t.Fatalf("dirty-worktree rejection must name the offending path, got: %s", dirty)
	}

	// --- after the successful sync, B read A's real code ---
	final := readFile(t, syncFinal)
	if strings.Contains(final, `"isError":true`) {
		t.Fatalf("post-integration cv_sync failed: %s", final)
	}
	if got := strings.TrimSpace(readFile(t, aSeen)); got != "from-A" {
		t.Fatalf("worker B did not read A's integrated code after cv_sync: %q", got)
	}
	// z merged the same baseline behind its own gate and read A's code too.
	zFinal := readFile(t, zSync2)
	if strings.Contains(zFinal, `"isError":true`) {
		t.Fatalf("post-gate cv_sync of z failed: %s", zFinal)
	}

	// --- isolation, inspected after the successful sync ---
	if out := strings.TrimSpace(readFile(t, remoteOut)); out != "" {
		t.Fatalf("worker clone kept a remote (origin must never return): %q", out)
	}
	if out := strings.TrimSpace(readFile(t, remoteRefs)); out != "" {
		t.Fatalf("worker clone kept remote refs: %q", out)
	}

	// --- delivery: A's and B's slices each exactly once, z withdrawn ---
	after := sharedRefs(t, repo)
	if diff := refsDiff(before, after, "refs/heads/"+branch); diff != "" {
		t.Fatalf("cv_sync journey wrote shared refs outside the delivery branch:\n%s", diff)
	}
	if head := headSHA(t, repo); head != base {
		t.Fatalf("shared repo HEAD moved during the journey: %s -> %s", base, head)
	}
	for name, want := range map[string]string{"a.txt": "from-A\n", "b-pre.txt": "pre-b\n", "b-post.txt": "post-b\n"} {
		out, err := exec.Command("git", "-C", repo, "show", "refs/heads/"+branch+":"+name).Output()
		if err != nil || string(out) != want {
			t.Fatalf("published branch lacks %s (want %q, got %q): %v", name, want, out, err)
		}
		n, err := countCommits(t, repo, branch, name)
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("%s was packed %d times on the published branch, want exactly once", name, n)
		}
	}
	if out, err := exec.Command("git", "-C", repo, "show", "refs/heads/"+branch+":z.txt").Output(); err == nil {
		t.Fatalf("withdrawn worker z leaked into the published branch: %q", out)
	}

	// --- withdrawal: the stop decision and its effect reached the Lead ---
	if !sink.hasEvent("stop", "not needed") {
		t.Fatalf("cv_stop decision not logged: %v", sink.kinds())
	}
	if !sink.hasEvent("note", "worker z failed:") {
		t.Fatalf("in-flight withdrawal not reported to the Lead: %v\n%s", sink.kinds(), eventTail(t, sink, 60))
	}
}

// sharedRefs snapshots every ref of the shared repository so the test can
// prove the journey only ever writes the one published delivery branch.
func sharedRefs(t *testing.T, repo string) map[string]string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "for-each-ref", "--format=%(refname) %(objectname)").Output()
	if err != nil {
		t.Fatalf("for-each-ref: %v", err)
	}
	refs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		refs[parts[0]] = parts[1]
	}
	return refs
}

// refsDiff reports every ref added, removed or moved between two snapshots,
// ignoring exactly one allowed ref: the published delivery branch.
func refsDiff(before, after map[string]string, allow string) string {
	var lines []string
	for name, sha := range after {
		old, ok := before[name]
		if name == allow {
			continue
		}
		if !ok {
			lines = append(lines, "added "+name+" "+sha)
		} else if old != sha {
			lines = append(lines, "moved "+name+" "+old+" -> "+sha)
		}
	}
	for name, sha := range before {
		if _, ok := after[name]; !ok && name != allow {
			lines = append(lines, "removed "+name+" "+sha)
		}
	}
	return strings.Join(lines, "\n")
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func countCommits(t *testing.T, repo, branch, path string) (int, error) {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-list", "--count", "refs/heads/"+branch, "--", path).Output()
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}
