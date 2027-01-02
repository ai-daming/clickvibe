package node

// Executable end-to-end regression for #637 on the real production wiring:
// a fixture codex CLI runs inside a real Team launch (team.Run with the
// production default durable journal) in a separate OS process, and the
// driver SIGKILLs that whole Runner/Team process mid-launch — killing the
// process, not only the CLI, so the normal defer-based cleanup never runs.
//
// One joined chain, every phase on the same claim directory:
//
//  1. launch + strong kill: the durable journal keeps the prompt and the
//     partial raw stream on disk while the CLI runs, and the pre-exec
//     source association names the surviving private CLI state directory.
//  2. archive unavailable: a resumed run on the claim cannot confirm its
//     handoff (the sink refuses original events); the real sweep keeps the
//     claim and the spool.
//  3. restart / replay with a partial handoff: the ledger proves the
//     replay-safe boundary — exactly one original event travels before the
//     refusals start.
//  4. restored archive: recovery hands off the interrupted fragments byte
//     exactly (the interrupted summary names the recovered native files),
//     every event ID exists exactly once across all phases, and the spool
//     ends so the sweep may reclaim.
//  5. repeat replay: another restart on the finished claim adds nothing —
//     no re-logged events, no re-run CLI.
//  6. real sweep reclaims the claim; the archived originals stay
//     downloadable from the store and equal the source bytes the fixture
//     wrote — after the private run directory is gone.
//
// The child process and its fixture CLI live in
// apps/internal/team/e2e_kill_child_test.go; the sandbox stand-in there is
// the same documented environmental accommodation as the rest of the team
// suite (this host's kernel refuses bwrap's unprivileged namespaces).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
	"github.com/klauspost/compress/zstd"
)

func TestE2EJournalStrongKillChain(t *testing.T) {
	root := t.TempDir()
	runtime := filepath.Join(root, "runtime")
	store := filepath.Join(root, "store")
	claim := filepath.Join(runtime, strings.Repeat("ab", 24)) // a claim name the sweep recognizes
	if err := os.MkdirAll(claim, 0o700); err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(root, "gate")
	stop := filepath.Join(root, "stop")
	fixlog := filepath.Join(root, "fixture.log")
	t.Cleanup(func() { os.WriteFile(stop, nil, 0o600) }) // the blocked fixture always stops

	childEnv := func(extra ...string) []string {
		return append(os.Environ(), append([]string{
			"CV_E2E_CLAIM=" + claim,
			"CV_E2E_STORE=" + store,
			"E2E_FIXLOG=" + fixlog,
			"E2E_GATE=" + gate,
			"E2E_STOP=" + stop,
		}, extra...)...)
	}

	// ---- Phase 1: real Team launch, SIGKILL mid-stream. ----
	eventsA := filepath.Join(root, "events-a.jsonl")
	launchCmd := storageJournalCommand(t, buildTeamTestBinary(t),
		"-test.run", "^TestE2EJournalChild$", "-test.timeout", "20m")
	launchCmd.Env = childEnv("E2E_CHILD=launch", "CV_E2E_EVENTS="+eventsA)
	launchCmd.Stderr = os.Stderr
	if err := launchCmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	t.Cleanup(func() {
		if !killed && launchCmd.Process != nil {
			stopStorageProcess(launchCmd)
			launchCmd.Wait()
		}
	})

	// The durable boundary to prove: while the CLI is still running, the
	// prompt and the partial raw stream are already on disk and the source
	// association is recorded. The spool directory name carries a
	// session-scoped prefix; find it by the suffix the dispatch identity
	// fixes.
	var sp string
	waitFor(t, 60*time.Second, "the launch to spool its fragments", func() error {
		entries, err := os.ReadDir(filepath.Join(claim, p.JournalRoot))
		if err != nil {
			return err
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), "lead-d0-l1-a1") {
				sp = filepath.Join(claim, p.JournalRoot, e.Name())
			}
		}
		if sp == "" {
			return fmt.Errorf("no lead launch spool yet")
		}
		var meta p.JournalSummary
		if err := readJSON(filepath.Join(sp, p.JournalMetaName), &meta); err != nil {
			return err
		}
		if meta.NativeSource == "" || meta.Member != "lead" || meta.CLI != "codex" {
			return fmt.Errorf("partial meta incomplete: %+v", meta)
		}
		out, err := os.ReadFile(filepath.Join(sp, "bodies", "stdout.raw"))
		if err != nil || !strings.Contains(string(out), "partial stream from the fixture codex") {
			return fmt.Errorf("stdout fragment not on disk yet: %v %q", err, out)
		}
		if _, err := os.Stat(filepath.Join(sp, "bodies", "input.txt")); err != nil {
			return err
		}
		if _, err := os.Stat(gate); err != nil {
			return err
		}
		return nil
	})
	// The native session file the fixture already wrote survives under the
	// recorded private CLI state directory.
	var meta p.JournalSummary
	if err := readJSON(filepath.Join(sp, p.JournalMetaName), &meta); err != nil {
		t.Fatal(err)
	}
	sourceNative := filepath.Join(meta.NativeSource, "sessions", "2026", "rollout-e2e.jsonl")
	sourceBytes, err := os.ReadFile(sourceNative)
	if err != nil {
		t.Fatalf("the fixture's native session file must exist before the kill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sp, p.JournalOpenName)); err != nil {
		t.Fatalf("the spool must still be open before the kill: %v", err)
	}
	if lines := countLines(t, fixlog); lines != 1 {
		t.Fatalf("fixture invoked %d times before the kill, want 1", lines)
	}

	// The kill: the whole process group, SIGKILL — no defer, no graceful
	// handoff, exactly the boundary the journal must survive.
	stopStorageProcess(launchCmd)
	err = launchCmd.Wait()
	killed = true
	if !storageProcessKilled(err) {
		t.Fatalf("the runner/team process must die by forced termination, got %v", err)
	}
	os.WriteFile(stop, nil, 0o600)
	if _, err := os.Stat(filepath.Join(sp, "bodies", "stdout.raw")); err != nil {
		t.Fatalf("the captured stream must survive the strong kill: %v", err)
	}

	// ---- Phase 2: archive unavailable — the resumed run cannot confirm
	// its handoff, and the real sweep keeps the claim. ----
	eventsB := filepath.Join(root, "events-b.jsonl")
	runChild(t, childEnv("E2E_CHILD=recover", "CV_E2E_EVENTS="+eventsB, "CV_E2E_FAIL_ORIGINALS=1"))
	if _, err := os.Stat(sp); err != nil {
		t.Fatalf("an unconfirmed spool must be kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sp, p.JournalOpenName)); err != nil {
		t.Fatalf("the interrupted spool must stay open while unconfirmed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sp, p.JournalArchivedName)); !os.IsNotExist(err) {
		t.Fatalf("a refused handoff must not write the archived marker: %v", err)
	}
	// The real sweep (the production function the Runner's loop runs, with
	// the production remover) must keep the claim: the native session
	// evidence exists nowhere confirmed yet.
	ageClaim(t, claim)
	var notes []string
	sweepRuntime(Config{Runtime: runtime, journalPublisher: func(context.Context, p.Event, io.Reader, string) (string, error) { return "", syscall.EIO }}, time.Now(), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(claim); err != nil {
		t.Fatalf("the real sweep must keep an unarchived claim: %v (notes %v)", err, notes)
	}

	snapshot := hashSpool(t, sp)
	byDigest := map[string]string{} // digest -> rel
	for rel, dig := range snapshot {
		byDigest[dig] = rel
	}

	// ---- Phase 3: replay with a partial handoff. The first spool file's
	// original event is confirmed; the rest are refused. ----
	eventsB2 := filepath.Join(root, "events-b2.jsonl")
	// Exactly one captured file may pass: whatever order the recovery sees
	// the spools in, the killed launch's prompt is confirmed and the rest
	// are refused — the replay-safe ledger's partial handoff.
	runChild(t, childEnv("E2E_CHILD=recover", "CV_E2E_EVENTS="+eventsB2,
		"CV_E2E_FAIL_ORIGINALS=1", "CV_E2E_ALLOW_DIGESTS="+snapshot["bodies/input.txt"]))
	if _, err := os.Stat(sp); err != nil {
		t.Fatalf("a partially confirmed spool must be kept: %v", err)
	}
	// The replay-safe boundary: however far the partial handoff got, its
	// confirmed events carry the digests of exactly the bytes the spool
	// held, and the spool stays for the rest.
	partial := readEvents(t, eventsB2)
	partialConfirmed := 0
	for _, e := range partial {
		if e.Kind != p.OriginalKind || e.To != snapshot["bodies/input.txt"] {
			continue
		}
		partialConfirmed++
	}
	if partialConfirmed != 1 {
		var got []string
		for _, e := range partial {
			id, to := e.ID, e.To
			if len(id) > 12 {
				id = id[:12]
			}
			if len(to) > 12 {
				to = to[:12]
			}
			got = append(got, fmt.Sprintf("%s id=%s to=%s text=%q", e.Kind, id, to, e.Text))
		}
		t.Fatalf("the partial replay must confirm exactly the prompt once, got %d; events: %v", partialConfirmed, got)
	}
	var ledger p.JournalLedger
	if err := readJSON(filepath.Join(sp, p.JournalLedgerName), &ledger); err != nil || len(ledger.Entries) != 1 || ledger.Entries[0].Rel != "bodies/input.txt" {
		b, _ := os.ReadFile(filepath.Join(sp, p.JournalLedgerName))
		t.Fatalf("the ledger must hold exactly the confirmed prompt: %v %s", err, b)
	}

	// ---- Phase 4: restored archive. Recovery hands off the rest. ----
	eventsC := filepath.Join(root, "events-c.jsonl")
	runChild(t, childEnv("E2E_CHILD=recover", "CV_E2E_EVENTS="+eventsC))
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatalf("a confirmed spool must be removed: %v", err)
	}
	if _, err := os.Stat(meta.NativeSource); !os.IsNotExist(err) {
		t.Fatalf("the confirmed handoff releases the cli-* scratch it archived from: %v", err)
	}
	events := readEvents(t, eventsB, eventsB2, eventsC)
	// The Server dedups by standing event ID: a repeat with the same ID and
	// the same body is a dedup, a repeat with a different body is a conflict.
	seen := map[string]string{}
	for _, e := range events {
		if old, ok := seen[e.ID]; ok {
			if old != e.Text {
				t.Fatalf("event %s was re-recorded with a different body (ID conflict)\nold: %s\nnew: %s", e.ID, old, e.Text)
			}
			continue
		}
		seen[e.ID] = e.Text
	}
	// The interrupted summary: same identity, honest outcome, the recovered
	// native files named.
	var summary *p.JournalSummary
	for _, e := range events {
		if e.Kind != p.JournalKind {
			continue
		}
		var js p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) != nil || js.Instance != meta.Instance {
			continue // the resumed runs' own launches carry their own instance
		}
		summary = &js
	}
	if summary == nil {
		t.Fatalf("no interrupted summary for the killed launch; events %+v", kinds(events))
	}
	if summary.Outcome != team.LaunchInterrupted || summary.EndedAt != "" {
		t.Fatalf("the summary must not pretend the launch finished: %+v", summary)
	}
	recovered := false
	for _, g := range summary.Gaps {
		if strings.Contains(g, "recovered from the private CLI state directory") {
			recovered = true
		}
	}
	if !recovered {
		t.Fatalf("the recovered native files must be named: %+v", summary.Gaps)
	}
	// Every captured file travels exactly once, and its event digest is the
	// digest of exactly the bytes the spool held after the kill.
	originals := map[string]string{} // digest -> rel
	for _, e := range events {
		if e.Kind != p.OriginalKind {
			continue
		}
		rel, ok := lookupFile(summary, e.To)
		if !ok {
			continue // another run's own fresh launches
		}
		if _, dup := originals[e.To]; dup {
			// A ledger-guarded handoff never re-logs an original event: any
			// second occurrence would be a double-count.
			t.Fatalf("file %s handed off twice", rel)
		}
		originals[e.To] = rel
		// The interrupted launch's meta.json is rewritten into its
		// archive-boundary form before handoff — native_source is dropped
		// after recovery consumed it and causes pass the scrub — so its
		// stored digest is the digest of the archived copy, deliberately not
		// the digest of the killed spool's local copy. Every other file must
		// still match the spool byte-exact.
		if rel != p.JournalMetaName && snapshot[rel] != e.To {
			t.Fatalf("file %s: event digest %s, spool digest %s", rel, e.To, snapshot[rel])
		}
	}
	if _, ok := originals[snapshot["bodies/input.txt"]]; !ok {
		t.Fatal("the prompt must travel to the store")
	}
	if _, ok := originals[snapshot["bodies/stdout.raw"]]; !ok {
		t.Fatal("the raw stream must travel to the store")
	}
	if _, ok := originals[hash(t, sourceBytes)]; !ok {
		t.Fatal("the native session file must travel to the store")
	}
	// Byte equality through the real store readback (manifest, per-segment
	// digests, decompression) against the source bytes.
	storeBytes := readStoreOriginal(t, store, hash(t, sourceBytes))
	if !bytes.Equal(storeBytes, sourceBytes) {
		t.Fatalf("store reassembly differs from the source: %d vs %d bytes", len(storeBytes), len(sourceBytes))
	}

	// ---- Phase 5: repeat replay on the finished claim adds nothing. ----
	eventsC2 := filepath.Join(root, "events-c2.jsonl")
	runChild(t, childEnv("E2E_CHILD=recover", "CV_E2E_EVENTS="+eventsC2))
	for _, e := range readEvents(t, eventsC2) {
		if e.Kind == p.OriginalKind {
			if rel, ok := lookupFile(summary, e.To); ok {
				t.Fatalf("the repeat replay re-logged %s", rel)
			}
		}
		if e.Kind == p.JournalKind {
			var js p.JournalSummary
			if json.Unmarshal([]byte(e.Text), &js) == nil && js.Instance == meta.Instance {
				t.Fatalf("the repeat replay re-logged the interrupted summary: %+v", js)
			}
		}
	}
	if lines := countLines(t, fixlog); lines != 1 {
		t.Fatalf("the fixture CLI must never be re-run by recovery: %d invocations", lines)
	}

	// ---- Phase 6: the real sweep reclaims the finished claim; the store
	// still serves the bytes. ----
	// The interrupted-handoff rounds logged their summary events through
	// the sweep's sink, so the claim holds pending recovery events — the
	// drain owns those, and in production it delivers them between sweep
	// rounds. Deliver them the way the Runner's loop does, then the same
	// sweep that kept the claim while the events were pending reclaims
	// the finished claim.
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
	err = NewClient(srv.URL, "tok", filepath.Base(claim), runtime).drain(dctx)
	dcancel()
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	ageClaim(t, claim)
	notes = nil
	sweepRuntime(Config{Runtime: runtime}, time.Now(), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(claim); !os.IsNotExist(err) {
		t.Fatalf("the archived claim must be reclaimable: %v (notes %v)", err, notes)
	}
	if _, err := os.Stat(meta.NativeSource); !os.IsNotExist(err) {
		t.Fatalf("the private CLI state directory goes with the claim: %v", err)
	}
	again := readStoreOriginal(t, store, hash(t, sourceBytes))
	if !bytes.Equal(again, sourceBytes) {
		t.Fatal("after the private run directory is reclaimed, the store must still serve the exact source bytes")
	}
}

func runChild(t *testing.T, env []string) {
	t.Helper()
	cmd := exec.Command(buildTeamTestBinary(t), "-test.run", "^TestE2EJournalChild$", "-test.timeout", "10m")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("recover child failed: %v\n%s", err, out)
	}
}

// buildTeamTestBinary compiles the team package's test binary — it is
// the separate OS process the regression can strong-kill and restart.
// Every consumer launches the exact same child entry point, so the file's
// call sites share one process-scoped build instead of paying the identical
// toolchain link per call: under the hosted race budget (Issue #1190) six
// cold links pushed the package toward its fixed timeout. The binary file
// is never mutated after the build — the regressions kill processes, not
// the file — and TestMain removes the shared build root after the run.
var (
	sharedTeamTestBinaryOnce sync.Once
	sharedTeamTestBinaryDir  string
	sharedTeamTestBinaryPath string
	sharedTeamTestBinaryErr  error
)

func buildTeamTestBinary(t *testing.T) string {
	t.Helper()
	sharedTeamTestBinaryOnce.Do(func() {
		dir, err := os.MkdirTemp("", "cv-team-e2e-bin-")
		if err != nil {
			sharedTeamTestBinaryErr = err
			return
		}
		sharedTeamTestBinaryDir = dir
		exe := filepath.Join(dir, "team.e2e.test")
		cmd := exec.Command("go", "test", "-c", "-o", exe, "../team")
		if out, err := cmd.CombinedOutput(); err != nil {
			sharedTeamTestBinaryErr = fmt.Errorf("build team test binary: %v\n%s", err, out)
			return
		}
		sharedTeamTestBinaryPath = exe
	})
	if sharedTeamTestBinaryErr != nil {
		t.Fatalf("team test binary: %v", sharedTeamTestBinaryErr)
	}
	return sharedTeamTestBinaryPath
}

// cleanupSharedTeamTestBinary removes the shared build root after the
// package's tests have run; TestMain calls it so no binary outlives the
// process.
func cleanupSharedTeamTestBinary() {
	if sharedTeamTestBinaryDir != "" {
		os.RemoveAll(sharedTeamTestBinaryDir)
	}
}

func waitFor(t *testing.T, within time.Duration, what string, cond func() error) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		err := cond()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: %v", what, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func ageClaim(t *testing.T, claim string) {
	t.Helper()
	old := time.Now().Add(-2 * time.Hour)
	lock := filepath.Join(claim, "spool.lock")
	if _, err := os.Stat(lock); os.IsNotExist(err) {
		// team.Run alone never holds the claim's spool lock; the sweep only
		// needs its mtime to be past the grace bound.
		os.WriteFile(lock, nil, 0o600)
	}
	for _, p := range []string{claim, lock} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
}

func hashSpool(t *testing.T, sp string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(sp, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(sp, path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = hash(t, b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func hash(t *testing.T, b []byte) string {
	t.Helper()
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func lookupFile(summary *p.JournalSummary, digest string) (string, bool) {
	for _, en := range summary.Files {
		if en.Digest == digest {
			return en.Rel, true
		}
	}
	return "", false
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func readEvents(t *testing.T, paths ...string) []p.Event {
	t.Helper()
	var out []p.Event
	for _, path := range paths {
		f, err := os.Open(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var e p.Event
			if err := json.Unmarshal(line, &e); err != nil {
				t.Fatalf("event line in %s: %v", path, err)
			}
			out = append(out, e)
		}
		f.Close()
	}
	return out
}

func kinds(events []p.Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Kind+":"+strconv.Itoa(len(e.Text)))
	}
	return out
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

// readStoreOriginal reassembles one stored original through the real
// manifest contract: per-segment stored size, decompression, per-segment
// digest, whole-file digest.
func readStoreOriginal(t *testing.T, adir, digest string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(adir, p.OriginalsRoot, digest, p.OriginalManifestName))
	if err != nil {
		t.Fatalf("store readback of %s: %v", digest, err)
	}
	var m p.OriginalManifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if err := m.Valid(); err != nil {
		t.Fatalf("manifest invalid for %s: %v", digest, err)
	}
	var out bytes.Buffer
	for _, seg := range m.Segments {
		sb, err := os.ReadFile(filepath.Join(adir, p.OriginalsRoot, digest, p.OriginalSegmentFile(seg.Index)))
		if err != nil {
			t.Fatal(err)
		}
		if m.Compression == p.OriginalCompressionZstd {
			if int64(len(sb)) != seg.Stored {
				t.Fatalf("segment %d stored %d bytes, manifest %d", seg.Index, len(sb), seg.Stored)
			}
			z, err := zstd.NewReader(bytes.NewReader(sb))
			if err != nil {
				t.Fatalf("segment %d does not decompress: %v", seg.Index, err)
			}
			var raw bytes.Buffer
			if _, err := io.Copy(&raw, z); err != nil {
				t.Fatalf("segment %d decompress: %v", seg.Index, err)
			}
			z.Close()
			sb = raw.Bytes()
		} else if int64(len(sb)) != seg.Size {
			t.Fatalf("segment %d size %d, manifest %d", seg.Index, len(sb), seg.Size)
		}
		sum := sha256.Sum256(sb)
		if int64(len(sb)) != seg.Size || hex.EncodeToString(sum[:]) != seg.Digest {
			t.Fatalf("segment %d digest mismatch", seg.Index)
		}
		out.Write(sb)
	}
	if hash(t, out.Bytes()) != digest {
		t.Fatalf("reassembled original %s does not hash to its digest", digest)
	}
	return out.Bytes()
}
