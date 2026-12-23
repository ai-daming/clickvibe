package node

// The production re-dispatch regression for #637: the Server mints a new
// claim (token and directory) for every dispatch, so a claim whose team
// died — a strong kill mid-launch, a runner host crash — has no resumption
// to recover its unarchived per-launch journals. Before this fix the sweep
// kept such a claim forever but never handed its spools off, and the
// issue's original store silently lacked the evidence. Now the sweep, under
// the dead claim's own spool lock, drives the team's own recovery engine:
// only bytes already on disk travel, the CLI is never re-run, the events
// are durably spooled into the claim's pending store for the drain, and
// the Server's same-ID dedupe keeps a replayed round from double-counting.
//
// One joined chain on the real production wiring:
//
//  1. dead claim: a real Team launch (fixture codex) is SIGKILLed
//     mid-launch; the old claim keeps its open spool and surviving private
//     CLI state directory; the artifact store record exists as Execute
//     wrote it.
//  2. re-dispatch: a new claim runs a full team — its own journals archive
//     normally and nothing of the old claim's identity mixes in.
//  3. sweep: the dead claim's spools are handed off under the lock, the
//     events land as pending files, and the claim stays for the drain; an
//     active claim (held spool lock) is never touched.
//  4. archive unavailable: a refusing sink keeps every spool unarchived
//     and the claim alive; the next sweep retries and completes.
//  5. drain: the real drain delivers every event exactly once; readback
//     through the store's manifest contract is byte-identical to the
//     source bytes; a second sweep-drain round adds nothing.
//  6. sweep: with everything delivered, the dead claim is reclaimed and
//     the store still serves the bytes.
//
// The child process and its fixture CLI live in
// apps/internal/team/e2e_kill_child_test.go; the sandbox stand-in is the
// same documented environmental accommodation as the rest of the suite
// (this host's kernel refuses bwrap's unprivileged namespaces).

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/ai-daming/clickvibe/apps/internal/artifactstore"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func redispatchClaimName(t *testing.T, letter byte) string {
	t.Helper()
	name := strings.Repeat(string(letter), 48)
	if !validClaimName(name) {
		t.Fatal("test claim name must satisfy the claim format")
	}
	return name
}

func TestE2EJournalRedispatchHandsOffOldClaimSpools(t *testing.T) {
	root := t.TempDir()
	runtime := filepath.Join(root, "runtime")
	store := filepath.Join(root, "store")
	oldClaimDir := filepath.Join(runtime, redispatchClaimName(t, 'a'))
	newClaimDir := filepath.Join(runtime, redispatchClaimName(t, 'b'))
	if err := os.MkdirAll(oldClaimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(root, "gate")
	stop := filepath.Join(root, "stop")
	fixlog := filepath.Join(root, "fixture.log")
	t.Cleanup(func() { os.WriteFile(stop, nil, 0o600) }) // the blocked fixture always stops

	childEnv := func(claimDir string, extra ...string) []string {
		return append(os.Environ(), append([]string{
			"CV_E2E_CLAIM=" + claimDir,
			"CV_E2E_STORE=" + store,
			"E2E_FIXLOG=" + fixlog,
			"E2E_GATE=" + gate,
			"E2E_STOP=" + stop,
		}, extra...)...)
	}

	// ---- Phase 1: a real Team launch on the old claim, SIGKILLed
	// mid-stream. The dead claim keeps its open spool and the private CLI
	// state directory the fixture wrote its native session files into. ----
	os.Remove(gate)
	launchCmd := launchRedispatchChild(t, childEnv(oldClaimDir, "E2E_CHILD=launch",
		"CV_E2E_EVENTS="+filepath.Join(root, "events-old.jsonl")))
	var sp string
	var meta p.JournalSummary
	waitFor(t, 60*time.Second, "the old claim's launch to spool its fragments", func() error {
		entries, err := os.ReadDir(filepath.Join(oldClaimDir, p.JournalRoot))
		if err != nil {
			return err
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), "lead-d0-l1-a1") {
				sp = filepath.Join(oldClaimDir, p.JournalRoot, e.Name())
			}
		}
		if sp == "" {
			return fmt.Errorf("no lead launch spool yet")
		}
		if err := readJSON(filepath.Join(sp, p.JournalMetaName), &meta); err != nil {
			return err
		}
		if meta.NativeSource == "" {
			return fmt.Errorf("the source association is not recorded yet")
		}
		out, err := os.ReadFile(filepath.Join(sp, "bodies", "stdout.raw"))
		if err != nil || !strings.Contains(string(out), "partial stream from the fixture codex") {
			return fmt.Errorf("stdout fragment not on disk yet: %v", err)
		}
		if _, err := os.Stat(gate); err != nil {
			return err
		}
		return nil
	})
	sourceBytes, err := os.ReadFile(filepath.Join(meta.NativeSource, "sessions", "2026", "rollout-e2e.jsonl"))
	if err != nil {
		t.Fatalf("the fixture's native session file must exist before the kill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sp, p.JournalOpenName)); err != nil {
		t.Fatalf("the spool must still be open before the kill: %v", err)
	}
	killRedispatchChild(t, launchCmd)
	os.WriteFile(stop, nil, 0o600)
	// Digest snapshots while the spool still exists: a confirmed handoff
	// removes it.
	promptDigest := snapshotDigest(t, filepath.Join(sp, "bodies", "input.txt"))
	stdoutDigest := snapshotDigest(t, filepath.Join(sp, "bodies", "stdout.raw"))
	// The lifecycle facts the production Execute writes at start: the
	// claim's own spool lock.
	ageClaim(t, oldClaimDir)

	// ---- Phase 2: the re-dispatch. The Server minted a new claim; a full
	// team runs on it, its own journals archive normally, and nothing of
	// the old claim's identity mixes in. ----
	os.Remove(gate)
	if err := os.MkdirAll(newClaimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	eventsNew := filepath.Join(root, "events-new.jsonl")
	runChild(t, childEnv(newClaimDir, "E2E_CHILD=recover", "CV_E2E_EVENTS="+eventsNew))
	newEvents := readEvents(t, eventsNew)
	newSummaries := 0
	for _, e := range newEvents {
		if e.Kind != p.JournalKind {
			continue
		}
		var js p.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil {
			t.Fatalf("journal summary unreadable: %v", err)
		}
		newSummaries++
		if js.Instance == meta.Instance {
			t.Fatalf("the new claim must never reuse the old run's instance: %q", e.Text)
		}
	}
	if newSummaries == 0 {
		t.Fatal("the re-dispatched team must journal its own launches")
	}
	// Its handoffs confirmed, the new claim keeps no open spool of its own.
	if left, _ := journalUnarchived(newClaimDir); left {
		t.Fatal("the new claim's own journals must end archived")
	}

	// ---- Phase 3: the real sweep recovers the dead claim under its spool
	// lock. The events land as pending files; the claim stays for the
	// drain. ----
	var notes []string
	sweepRuntime(Config{Runtime: runtime}, time.Now(), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(oldClaimDir); err != nil {
		t.Fatalf("the dead claim must stay until the drain delivered the recovery events: %v (notes %v)", err, notes)
	}
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatalf("the sweep's recovery must end the spool: %v (notes %v)", err, notes)
	}
	pending, err := filepath.Glob(filepath.Join(oldClaimDir, "pending-*.json"))
	if err != nil || len(pending) == 0 {
		t.Fatalf("the recovery events must sit in the claim's pending store: %v %v", pending, err)
	}

	// ---- Phase 4: an archive unavailable at recovery time keeps every
	// spool and retries later — a separate claim, unit-wired. ----
	t.Run("archive failure retry", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), redispatchClaimName(t, 'c'))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		sp2 := seedInterruptedSpool(t, dir)
		ageClaim(t, dir)
		failSink := func(context.Context, p.Event, io.Reader, string) (string, error) { return "", syscall.EIO }
		var notes []string
		sweepRuntime(Config{Runtime: filepath.Dir(dir), journalPublisher: failSink}, time.Now(),
			func(n string) { notes = append(notes, n) })
		if _, err := os.Stat(filepath.Join(sp2, p.JournalArchivedName)); !os.IsNotExist(err) {
			t.Fatalf("a refusing sink must not end the spool: %v", err)
		}
		if _, err := os.Stat(filepath.Join(sp2, "bodies", "input.txt")); err != nil {
			t.Fatalf("a refused handoff must keep the bytes: %v", err)
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("a failed journal handoff must keep the claim: %v (notes %v)", err, notes)
		}
		// The failed round logged the summary through the sweep's sink, so
		// the claim holds a pending recovery event the drain owns; the
		// Runner's loop delivers it between sweep rounds. Deliver it the
		// way production does, then the same sweep path retries the
		// handoff and the events sit pending again.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/event") {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			var ev p.Event
			if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
				http.Error(w, "bad", http.StatusUnprocessableEntity)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Second)
		derr := NewClient(srv.URL, "tok", filepath.Base(dir), filepath.Dir(dir)).drain(dctx)
		dcancel()
		if derr != nil {
			t.Fatalf("drain: %v", derr)
		}
		// The retry, with delivery possible again: the same sweep path
		// completes the handoff and the events sit pending.
		sweepRuntime(Config{Runtime: filepath.Dir(dir)}, time.Now(), func(n string) { notes = append(notes, n) })
		if _, err := os.Stat(sp2); !os.IsNotExist(err) {
			t.Fatalf("the retry must complete the handoff and end the spool: %v (notes %v)", err, notes)
		}
		pending, err := filepath.Glob(filepath.Join(dir, "pending-*.json"))
		if err != nil || len(pending) == 0 {
			t.Fatalf("the retried recovery must spool its events: %v %v", pending, err)
		}
	})

	// ---- Phase 4b: an active claim is never taken over — a held spool
	// lock means a live team, and the sweep touches nothing. ----
	t.Run("active claim untouched", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), redispatchClaimName(t, 'd'))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		sp2 := seedInterruptedSpool(t, dir)
		ageClaim(t, dir)
		lock, err := Lock(filepath.Join(dir, "spool.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		var notes []string
		sweepRuntime(Config{Runtime: filepath.Dir(dir)}, time.Now(), func(n string) { notes = append(notes, n) })
		if _, err := os.Stat(filepath.Join(sp2, p.JournalOpenName)); err != nil {
			t.Fatalf("a live team's spool must stay open: %v (notes %v)", err, notes)
		}
		if pending, _ := filepath.Glob(filepath.Join(dir, "pending-*.json")); len(pending) != 0 {
			t.Fatalf("a live team's claim must not gain recovery events: %v", pending)
		}
	})

	// ---- Phase 5: the real drain delivers the recovery events exactly
	// once; the store readback is byte-identical; a second round adds
	// nothing. ----
	var mu sync.Mutex
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if strings.HasSuffix(r.URL.Path, "/artifact") {
			digest := r.URL.Query().Get("digest")
			d := filepath.Join(store, p.OriginalRel(digest))
			if err := os.MkdirAll(d, 0700); err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			m, err := artifactstore.StageOriginal(d, r.Body, p.OriginalSegmentSize)
			if err != nil || m.Digest != digest {
				t.Errorf("upload %s: %v", digest, err)
				w.WriteHeader(500)
				return
			}
			w.WriteHeader(200)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/event") {
			w.WriteHeader(204)
			return
		}
		var ev p.Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, "bad", 422)
			return
		}
		mu.Lock()
		seen[ev.ID]++
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer srv.Close()

	drain := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := NewClient(srv.URL, "tok", filepath.Base(oldClaimDir), runtime).drain(ctx); err != nil {
			t.Fatalf("drain: %v", err)
		}
	}
	events := collectPending(t, oldClaimDir) // what the drain is about to read
	drain()
	mu.Lock()
	dup := false
	for id, n := range seen {
		if n != 1 {
			t.Errorf("event %s delivered %d times", id, n)
			dup = true
		}
	}
	mu.Unlock()
	if dup {
		t.Fatal("the drain must deliver every recovery event exactly once")
	}
	var summary *p.JournalSummary
	for _, e := range events {
		if strings.Contains(e.Text, oldClaimDir) || strings.Contains(e.Text, filepath.Base(oldClaimDir)) {
			t.Fatalf("a recovery event must never carry the claim path or name: %s %q", e.Kind, e.Text)
		}
		if e.Kind != p.JournalKind {
			continue
		}
		var js p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) != nil || js.Instance != meta.Instance {
			continue
		}
		summary = &js
	}
	if summary == nil {
		t.Fatalf("no interrupted summary for the killed launch among %d events", len(events))
	}
	if summary.Outcome != "interrupted" || summary.EndedAt != "" {
		t.Fatalf("the recovery summary must not pretend the launch finished: %+v", summary)
	}
	travelled := map[string]string{} // digest -> rel
	for _, e := range events {
		if e.Kind != p.OriginalKind {
			continue
		}
		rel, ok := lookupFile(summary, e.To)
		if !ok {
			continue
		}
		if _, dup := travelled[e.To]; dup {
			t.Fatalf("file %s handed off twice", rel)
		}
		travelled[e.To] = rel
	}
	for _, want := range []struct{ name, digest string }{
		{"prompt", promptDigest},
		{"raw stream", stdoutDigest},
		{"native session file", hash(t, sourceBytes)},
	} {
		if _, ok := travelled[want.digest]; !ok {
			t.Fatalf("%s must travel to the store (files %+v)", want.name, summary.Files)
		}
	}
	// Byte equality through the real store readback, after the private
	// run directory is still present — and again after the reclaim below.
	storeBytes := readStoreOriginal(t, store, hash(t, sourceBytes))
	if !bytesEqual(storeBytes, sourceBytes) {
		t.Fatal("store reassembly differs from the source native bytes")
	}

	// A second sweep round before the pending files are gone must add
	// nothing: the spools are ended, the dedupe keeps the resend a no-op.
	var notes2 []string
	sweepRuntime(Config{Runtime: runtime}, time.Now(), func(n string) { notes2 = append(notes2, n) })
	if _, err := os.Stat(oldClaimDir); err != nil {
		t.Fatalf("undelivered pending events must keep the claim: %v (notes %v)", err, notes2)
	}
	drain()
	mu.Lock()
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("event %s delivered %d times after the second round", id, n)
		}
	}
	mu.Unlock()

	// ---- Phase 6: everything delivered — the sweep reclaims the dead
	// claim and the store still serves the bytes. ----
	ageClaim(t, oldClaimDir)
	sweepRuntime(Config{Runtime: runtime}, time.Now(), func(n string) { notes2 = append(notes2, n) })
	if _, err := os.Stat(oldClaimDir); !os.IsNotExist(err) {
		t.Fatalf("the delivered claim must be reclaimable: %v (notes %v)", err, notes2)
	}
	if _, err := os.Stat(meta.NativeSource); !os.IsNotExist(err) {
		t.Fatalf("the private CLI state directory goes with the claim: %v", err)
	}
	again := readStoreOriginal(t, store, hash(t, sourceBytes))
	if !bytesEqual(again, sourceBytes) {
		t.Fatal("after the claim is reclaimed, the store must still serve the exact source bytes")
	}
	if lines := countLines(t, fixlog); lines != 1 {
		t.Fatalf("recovery must never re-run the CLI: %d fixture invocations", lines)
	}
}

// launchRedispatchChild starts the team test binary's child entry point in
// its own session, exactly as the strong-kill regression does.
func launchRedispatchChild(t *testing.T, env []string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(buildTeamTestBinary(t), "-test.run", "^TestE2EJournalChild$", "-test.timeout", "20m")
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
	})
	return cmd
}

func killRedispatchChild(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	err := cmd.Wait()
	ws, ok := err.(*exec.ExitError)
	st, _ := ws.Sys().(syscall.WaitStatus)
	if !ok || !st.Signaled() || st.Signal() != syscall.SIGKILL {
		t.Fatalf("the runner/team process must die by SIGKILL, got %v", err)
	}
}

// seedInterruptedSpool builds the spool a strong kill leaves behind: an
// open marker, an attributable identity, a captured prompt — nothing more.
func seedInterruptedSpool(t *testing.T, claimDir string) string {
	t.Helper()
	sp := filepath.Join(claimDir, p.JournalRoot, "inst-old-lead-d0-l1-a1")
	if err := os.MkdirAll(filepath.Join(sp, "bodies"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, p.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	meta := p.JournalSummary{
		Version: 1, Session: p.RunSession(filepath.Base(claimDir)),
		Member: "lead", Role: "lead", Instance: "inst-old", CLI: "codex",
		Outcome: "interrupted",
		Files:   []p.JournalEntry{{Rel: "bodies/input.txt", Digest: "deadbeef", Size: 4}},
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, p.JournalMetaName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, "bodies", "input.txt"), []byte("prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	return sp
}

func snapshotDigest(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return hash(t, b)
}

// collectPending reads the pending events a claim still holds.
func collectPending(t *testing.T, claimDir string) []p.Event {
	t.Helper()
	files, err := os.ReadDir(claimDir)
	if err != nil {
		t.Fatal(err)
	}
	var out []p.Event
	for _, file := range files {
		if !pendingEntry(file.Name()) {
			continue
		}
		path := filepath.Join(claimDir, file.Name())
		if file.IsDir() {
			path = filepath.Join(path, "event.json")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var e p.Event
		if err := json.Unmarshal(b, &e); err != nil {
			t.Fatalf("pending event %s: %v", path, err)
		}
		out = append(out, e)
	}
	return out
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
