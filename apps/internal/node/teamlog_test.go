package node

// Per-session team.log: the parent never opens a shared teams.log and never
// depends on a log handle across a hot upgrade; the team process itself
// records safe lifecycle and failure facts into its claim directory's
// team.log while it holds the spool lock, through the obs boundary. These
// tests pin the isolation, the degradation, the simple size bound and the
// redaction; the sweep cooperation — an active team's log survives a real
// upgrade, a dead team's log is recycled with its claim directory — is
// pinned by the real-subprocess upgrade test in upgrade_test.go.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// parseTeamLog reads the session's NDJSON log; every non-empty line must
// be one JSON record.
func parseTeamLog(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("team.log: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("team.log line is not one JSON record: %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func wantField(t *testing.T, rec map[string]any, key, want string) {
	t.Helper()
	if got, ok := rec[key].(string); !ok || got != want {
		t.Fatalf("team.log %s = %v, want %q (%v)", key, rec[key], want, rec)
	}
}

func TestTeamLogIsolatedPerSession(t *testing.T) {
	const token = "s3cr3t-service-token"
	claim := strings.Repeat("ab", 24)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	runtime := t.TempDir()
	c := Config{Server: srv.URL, Runtime: runtime}
	j := p.Job{Claim: claim, Project: p.Project{Name: "demo", Path: t.TempDir()}, Issue: p.Issue{ID: "42"}}
	err := Execute(context.Background(), c, token, j, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		return p.Result{Status: "no_changes"}, nil
	})
	if err != nil {
		t.Fatalf("the run must succeed: %v", err)
	}
	if _, e := os.Stat(filepath.Join(runtime, "teams.log")); !os.IsNotExist(e) {
		t.Fatalf("the parent must not write a shared teams.log: %v", e)
	}
	recs := parseTeamLog(t, filepath.Join(runtime, claim, "team.log"))
	if len(recs) < 2 {
		t.Fatalf("team.log must hold the lifecycle records: %d", len(recs))
	}
	wantField(t, recs[0], "msg", "team started")
	wantField(t, recs[0], "component", "runner")
	wantField(t, recs[0], "project", "demo")
	wantField(t, recs[0], "issue", "42")
	wantField(t, recs[0], "session", p.RunSession(claim))
	finished := recs[len(recs)-1]
	wantField(t, finished, "msg", "team finished")
	wantField(t, finished, "component", "runner")
	wantField(t, finished, "status", "no_changes")
	if dur, ok := finished["duration_ms"].(float64); !ok || dur < 0 {
		t.Fatalf("team finished must carry duration_ms, got %v", finished["duration_ms"])
	}
	raw, _ := os.ReadFile(filepath.Join(runtime, claim, "team.log"))
	for _, secret := range []string{token, claim} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("team.log leaked %q: %s", secret, raw)
		}
	}
}

func TestTeamLogIsolatedPerSessionSecrets(t *testing.T) {
	const token = "s3cr3t-service-token"
	const chatBody = "private-chat-body"
	const modelPrompt = "model-prompt"
	claim := strings.Repeat("cd", 24)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	runtime := t.TempDir()
	c := Config{Server: srv.URL, Runtime: runtime}
	j := p.Job{Claim: claim, Project: p.Project{Name: "demo", Path: t.TempDir()}, Issue: p.Issue{ID: "42"}}
	err := Execute(context.Background(), c, token, j, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		// The raw run failure is untrusted end to end: the boom line and the
		// next line both carry private chat and a model prompt, next to the
		// claim, the token and an internal URL. None of the raw content may
		// reach the process log; the record keeps only the fixed operation
		// category.
		return p.Result{}, errors.New("boom " + claim + " " + token + " https://user:pwd@host/internal " + chatBody + " " + modelPrompt + "\nsecond raw line " + chatBody + " " + modelPrompt)
	})
	if err == nil {
		t.Fatal("the run failure must surface to the caller")
	}
	recs := parseTeamLog(t, filepath.Join(runtime, claim, "team.log"))
	finished := recs[len(recs)-1]
	wantField(t, finished, "msg", "team finished")
	wantField(t, finished, "status", "failed")
	// The untrusted cause is recorded only as the fixed operation category,
	// and the safe facts — status, bounded duration — stay queryable.
	wantField(t, finished, "err", "team execution failed")
	if dur, ok := finished["duration_ms"].(float64); !ok || dur < 0 {
		t.Fatalf("team finished must carry duration_ms, got %v", finished["duration_ms"])
	}
	raw, _ := os.ReadFile(filepath.Join(runtime, claim, "team.log"))
	var process bytes.Buffer
	obs.New(&process, "runner", token).Error("runner stopped", "err", err)
	raw = append(raw, process.Bytes()...)
	for _, secret := range []string{token, claim, "user:pwd", "host/internal", "boom", chatBody, modelPrompt, "second raw line"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("team.log leaked %q: %s", secret, raw)
		}
	}
}

// TestTeamFailureClassAllowsOnlySafeCategories pins the whole whitelist:
// a run's error reaches the record only as the fixed operation category,
// plus the allowed context deadline, cancel and revoked classifications —
// never any wording of the raw error.
func TestTeamFailureClassAllowsOnlySafeCategories(t *testing.T) {
	for in, want := range map[error]string{
		context.DeadlineExceeded:                 "team execution failed: context deadline exceeded",
		context.Canceled:                         "team execution failed: context canceled",
		fmt.Errorf("wrapped: %w", ErrRevoked):    "team execution failed: claim revoked",
		fmt.Errorf("boom: %w", context.Canceled): "team execution failed: context canceled",
		errors.New("boom private chat body"):     "team execution failed",
	} {
		if got := teamFailureClass(in); got != want {
			t.Fatalf("teamFailureClass(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestTeamLogDegradesWhenUnavailable(t *testing.T) {
	dir := t.TempDir()
	// An unwritable team.log — here: the path is a directory — must degrade
	// to a discarded logger, never block or panic the team.
	if err := os.Mkdir(filepath.Join(dir, "team.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	log, closer := openTeamLog(dir, "tok", strings.Repeat("ab", 24))
	log.Info("team started", "project", "demo")
	if err := closer.Close(); err != nil {
		t.Fatalf("closing a degraded team log must not fail the team: %v", err)
	}
}

// gunzipFile decompresses one archive fully for the continuity checks.
func gunzipFile(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open archive %s: %v", path, err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("archive %s is not gzip: %v", path, err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read archive %s: %v", path, err)
	}
	return b
}

// TestTeamLogRotationBoundedCompressedHistory: writes crossing the cap
// rotate into compressed archives instead of dropping diagnostics; the
// live log stays bounded, at most keep histories survive and the whole
// stream — oldest archive to live log — is byte-for-byte continuous.
func TestTeamLogRotationBoundedCompressedHistory(t *testing.T) {
	dir := t.TempDir()
	const capBytes, keep = 200, 3
	l, err := newTeamLog(dir, strings.Repeat("ab", 24), capBytes, keep, gzipFile)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer l.Close()
	var written []byte
	for i := 0; i < 10; i++ {
		// Unique chunks: continuity can only hold if the archives are
		// concatenated oldest first (highest number to lowest) and the
		// live log last, so order mistakes cannot cancel out.
		chunk := append([]byte(fmt.Sprintf("%06d:", i)), bytes.Repeat([]byte("x"), 54)...)
		n, err := l.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("write %d: n=%d err=%v", i, n, err)
		}
		written = append(written, chunk...)
	}
	if info, err := os.Stat(filepath.Join(dir, teamLogName)); err != nil || info.Size() > capBytes {
		t.Fatalf("the live log must stay bounded: %v %v", info, err)
	}
	var parts [][]byte
	count := 0
	for i := keep + 2; i >= 1; i-- {
		path := filepath.Join(dir, fmt.Sprintf("%s.%d.gz", teamLogName, i))
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, gunzipFile(t, path))
		count++
	}
	if count == 0 || count > keep {
		t.Fatalf("archive count %d must be between 1 and keep=%d", count, keep)
	}
	raw, err := os.ReadFile(filepath.Join(dir, teamLogName))
	if err != nil {
		t.Fatal(err)
	}
	parts = append(parts, raw)
	if got := bytes.Join(parts, nil); !bytes.Equal(got, written) {
		t.Fatalf("the log stream must be continuous: got %d bytes, want %d", len(got), len(written))
	}
}

// TestTeamLogRotationFailureKeepsWriting: a failing compression defers the
// rotation with one bounded note, never loses or drops the stream, and a
// later successful retry recovers without touching foreign objects.
func TestTeamLogRotationFailureKeepsWriting(t *testing.T) {
	dir := t.TempDir()
	const capBytes, keep = 200, 2
	fail := true
	compress := func(src, dst string) error {
		if fail {
			return errors.New("boom compressor")
		}
		return gzipFile(src, dst)
	}
	l, err := newTeamLog(dir, strings.Repeat("cd", 24), capBytes, keep, compress)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer l.Close()
	// Only this low-level unit test injects its own diagnostic writer;
	// production notes go through obs.New into the live log itself.
	var fallback bytes.Buffer
	l.diag = &fallback
	chunk := bytes.Repeat([]byte("y"), 60)
	var written []byte
	for i := 0; i < 10; i++ {
		n, err := l.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("stuck write %d must succeed: n=%d err=%v", i, n, err)
		}
		written = append(written, chunk...)
	}
	if fallback.Len() == 0 || !strings.Contains(fallback.String(), "compress") {
		t.Fatalf("the deferred rotation must leave one queryable note: %q", fallback.String())
	}
	for _, secret := range []string{dir, strings.Repeat("cd", 24)} {
		if strings.Contains(fallback.String(), secret) {
			t.Fatalf("the note leaked %q: %q", secret, fallback.String())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, teamLogName+".1.gz")); !os.IsNotExist(err) {
		t.Fatalf("a failed rotation must not install an archive: %v", err)
	}
	fail = false
	for i := 0; i < 6; i++ {
		if _, err := l.Write(chunk); err != nil {
			t.Fatalf("recovered write %d: %v", i, err)
		}
		written = append(written, chunk...)
	}
	count := 0
	for i := 1; i <= keep; i++ {
		if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("%s.%d.gz", teamLogName, i))); err == nil {
			count++
		}
	}
	if count == 0 {
		t.Fatal("the recovered rotation must install archives")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, teamLogName))
	if !bytes.HasSuffix(written, raw) {
		t.Fatal("the stream must keep appending after recovery")
	}
}

// TestTeamLogRotationRefusesForeignObjects: a symlink or hard link in the
// rotation path is never moved, replaced or overwritten; the rotation is
// deferred with a note naming the stage and the live log stays intact.
func TestTeamLogRotationRefusesForeignObjects(t *testing.T) {
	dir := t.TempDir()
	const capBytes, keep = 200, 3
	foreign := filepath.Join(dir, teamLogName+".2.gz")
	if err := os.WriteFile(filepath.Join(dir, "foreign"), []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := storageTestLink(t, filepath.Join(dir, "foreign"), foreign); err != nil {
		t.Fatal(err)
	}
	l, err := newTeamLog(dir, "claim", capBytes, keep, gzipFile)
	if err != nil {
		t.Fatalf("open must still work: %v", err)
	}
	defer l.Close()
	var fallback bytes.Buffer
	l.diag = &fallback
	for i := 0; i < 8; i++ {
		n, err := l.Write(bytes.Repeat([]byte("z"), 60))
		if err != nil || n != 60 {
			t.Fatalf("write %d: n=%d err=%v", i, n, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "foreign"))
	if err != nil || string(b) != "keep me" {
		t.Fatalf("the foreign object must stay untouched: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, teamLogName+".1.gz")); !os.IsNotExist(err) {
		t.Fatalf("no archive may be installed beside a foreign object: %v", err)
	}
	if !strings.Contains(fallback.String(), "regular file") {
		t.Fatalf("the note must name the foreign object stage: %q", fallback.String())
	}
}

func TestTeamLogNeverCopiesServerBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private-conversation Cookie: sid=secret-cookie", 422)
	}))
	defer srv.Close()
	dir := t.TempDir()
	client := NewClient(srv.URL, "service-token", "my-claim", dir)
	log, closer := openTeamLog(dir, "service-token", "my-claim")
	client.bgLog = log
	if err := client.Log(t.Context(), p.Event{ID: "queued", Kind: "start"}); err != nil {
		t.Fatal(err)
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, teamLogName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("HTTP 422")) || bytes.Contains(b, []byte("private-conversation")) || bytes.Contains(b, []byte("secret-cookie")) {
		t.Fatalf("need status, no body: %s", b)
	}
}

func TestTeamLogWriteFailureAndReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, teamLogName)
	first := bytes.Repeat([]byte("x"), teamLogCap-1)
	if err := os.WriteFile(path, first, 0600); err != nil {
		t.Fatal(err)
	}
	log, closer := openTeamLog(dir, "tok", "claim")
	log.Info("another entry")
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() > teamLogCap {
		t.Fatalf("reopened log exceeded bound: %v %v", info, err)
	}
	// The crossed cap must have rotated into the newest compressed
	// history, carrying the original bytes, instead of dropping them.
	if got := gunzipFile(t, filepath.Join(dir, teamLogName+".1.gz")); !bytes.Equal(got, first) {
		t.Fatalf("the archive must carry the pre-rotation bytes: %d vs %d", len(got), len(first))
	}
	log, closer = openTeamLog(t.TempDir(), "tok", "claim")
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	log.Warn("writer closed")
}

// TestTeamLogRotationNoteReachesProductionEntryLog pins the production
// contract: the real entry point openTeamLog — the same call Execute's
// team process makes, wired through obs.New — records a rotation's
// stage, time and actually reclaimed bytes as one obs record inside the
// new team.log itself. The team process's stderr is not inherited
// anywhere readable, so the note must be findable in the log file,
// redacted and without any raw path, claim or token.
func TestTeamLogRotationNoteReachesProductionEntryLog(t *testing.T) {
	const token = "s3cr3t-service-token"
	claim := strings.Repeat("ef", 24)
	dir := t.TempDir()
	big := bytes.Repeat([]byte("p"), teamLogCap)
	if err := os.WriteFile(filepath.Join(dir, teamLogName), big, 0600); err != nil {
		t.Fatal(err)
	}
	log, closer := openTeamLog(dir, token, claim)
	log.Info("team started", "project", "demo")
	if err := closer.Close(); err != nil {
		t.Fatalf("closing the rotated team log must not fail: %v", err)
	}
	recs := parseTeamLog(t, filepath.Join(dir, teamLogName))
	var note map[string]any
	for _, rec := range recs {
		if msg, _ := rec["msg"].(string); strings.Contains(msg, "rotated") && strings.Contains(msg, "reclaimed") {
			note = rec
			break
		}
	}
	if note == nil {
		t.Fatalf("the production entry must leave the rotation note in the new team.log: %v", recs)
	}
	wantField(t, note, "component", "runner")
	if ts, ok := note["time"].(string); !ok || ts == "" {
		t.Fatalf("the rotation note must carry the time: %v", note)
	}
	if got := gunzipFile(t, filepath.Join(dir, teamLogName+".1.gz")); !bytes.Equal(got, big) {
		t.Fatalf("the archive must carry the pre-rotation bytes: %d vs %d", len(got), len(big))
	}
	started := false
	for _, rec := range recs {
		if rec["msg"] == "team started" {
			started = true
		}
	}
	if !started {
		t.Fatal("the note must not degrade the team run")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, teamLogName))
	for _, secret := range []string{token, claim, dir} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("team.log leaked %q", secret)
		}
	}
}

// TestTeamLogOpenAppendRefusesSwappedLive pins the runtime defence: a
// live log swapped for a symlink, a hard link or a special file after the
// logger opened must never be written through — openAppend refuses and
// the foreign target stays byte-for-byte intact, with a deferred note.
func TestTeamLogOpenAppendRefusesSwappedLive(t *testing.T) {
	victim := "keep me"
	for name, swap := range map[string]func(t *testing.T, dir string){
		"symlink": func(t *testing.T, dir string) {
			v := filepath.Join(dir, "victim")
			if err := os.WriteFile(v, []byte(victim), 0600); err != nil {
				t.Fatal(err)
			}
			if err := storageTestLink(t, v, filepath.Join(dir, teamLogName)); err != nil {
				t.Fatal(err)
			}
		},
		"hardlink": func(t *testing.T, dir string) {
			v := filepath.Join(dir, "victim")
			if err := os.WriteFile(v, []byte(victim), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(v, filepath.Join(dir, teamLogName)); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, dir string) {
			if err := storageTestSpecial(filepath.Join(dir, teamLogName), 0600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			l, err := newTeamLog(dir, "claim", 200, 3, gzipFile)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer l.Close()
			// The logger holds its own fd; the on-disk object is swapped
			// underneath it.
			root, err := os.OpenRoot(dir)
			must(t, err)
			defer root.Close()
			must(t, root.Remove(teamLogName))
			swap(t, dir)
			var fallback bytes.Buffer
			l.diag = &fallback
			if err := l.openAppend(); err == nil {
				t.Fatal("openAppend must refuse a swapped live log")
			}
			if b, err := os.ReadFile(filepath.Join(dir, "victim")); err == nil && string(b) != victim {
				t.Fatalf("the foreign victim must stay intact: %q", b)
			}
			// A rotation attempt on the swapped live log defers with a note
			// and installs nothing.
			if _, err := l.Write(bytes.Repeat([]byte("z"), 300)); err != nil {
				t.Fatalf("the write must not fail the caller: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, teamLogName+".1.gz")); !os.IsNotExist(err) {
				t.Fatalf("no archive may be installed beside a swapped live log: %v", err)
			}
		})
	}
}

// TestTeamLogRotationKeepsForeignGzipHistory: a same-name plain-text or
// foreign gzip history is not this system's object; the rotation verifies
// the gzip provenance before shifting and preserves the object untouched.
func TestTeamLogRotationKeepsForeignGzipHistory(t *testing.T) {
	dir := t.TempDir()
	const capBytes, keep = 200, 3
	foreign := filepath.Join(dir, teamLogName+".2.gz")
	// A valid gzip archive without this program's provenance marker.
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte("not ours"))
	zw.Close()
	if err := os.WriteFile(foreign, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	// A plain-text same-name object is equally foreign.
	text := filepath.Join(dir, teamLogName+".3.gz")
	if err := os.WriteFile(text, []byte("plain text, not gzip"), 0600); err != nil {
		t.Fatal(err)
	}
	l, err := newTeamLog(dir, "claim", capBytes, keep, gzipFile)
	if err != nil {
		t.Fatalf("open must still work: %v", err)
	}
	defer l.Close()
	var fallback bytes.Buffer
	l.diag = &fallback
	for i := 0; i < 8; i++ {
		if n, err := l.Write(bytes.Repeat([]byte("z"), 60)); err != nil || n != 60 {
			t.Fatalf("write %d: n=%d err=%v", i, n, err)
		}
	}
	if b, err := os.ReadFile(foreign); err != nil || !bytes.Equal(b, buf.Bytes()) {
		t.Fatalf("the foreign gzip history must stay untouched: %v", err)
	}
	if b, err := os.ReadFile(text); err != nil || string(b) != "plain text, not gzip" {
		t.Fatalf("the plain-text history must stay untouched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, teamLogName+".1.gz")); !os.IsNotExist(err) {
		t.Fatalf("no archive may be installed beside foreign histories: %v", err)
	}
	if !strings.Contains(fallback.String(), "deferred") {
		t.Fatalf("the note must name the deferred stage: %q", fallback.String())
	}
}

// TestTeamLogHistoryEvictionBeyondKeep: with keep=7 the rotation evicts
// the oldest compressed generation and never lets more than 7 archives
// accumulate.
func TestTeamLogHistoryEvictionBeyondKeep(t *testing.T) {
	dir := t.TempDir()
	const capBytes, keep = 200, 7
	l, err := newTeamLog(dir, "claim", capBytes, keep, gzipFile)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer l.Close()
	for i := 0; i < 40; i++ {
		if n, err := l.Write(bytes.Repeat([]byte("x"), 60)); err != nil || n != 60 {
			t.Fatalf("write %d: n=%d err=%v", i, n, err)
		}
	}
	count := 0
	for i := 1; i <= 40; i++ {
		path := filepath.Join(dir, fmt.Sprintf("%s.%d.gz", teamLogName, i))
		if _, err := os.Stat(path); err == nil {
			count++
			if i > keep {
				t.Fatalf("archive %d must have been evicted", i)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if count == 0 || count > keep {
		t.Fatalf("archive count %d must stay within keep=%d", count, keep)
	}
	if info, err := os.Stat(filepath.Join(dir, teamLogName)); err != nil || info.Size() > capBytes {
		t.Fatalf("the live log must stay bounded: %v %v", info, err)
	}
}

// TestTeamLogRotationFailureNoteReachesProductionEntryLog pins the
// production failure contract: the real entry openTeamLog — the same call
// Execute's team process makes — with the cap lowered and the compressor
// injected to fail, must leave one bounded, stage-named, redacted note
// inside the still-readable live team.log itself, keep appending to the
// held file past the failure, install no archive while the fault
// persists, and recover with a successful retry once it clears.
func TestTeamLogRotationFailureNoteReachesProductionEntryLog(t *testing.T) {
	const token = "s3cr3t-service-token"
	claim := strings.Repeat("ab", 24)
	dir := t.TempDir()
	log, closer := openTeamLog(dir, token, claim)
	logger, ok := closer.(*teamLogger)
	if !ok {
		t.Fatalf("the production closer must be the rotating logger: %T", closer)
	}
	defer logger.Close()
	logger.cap = 200
	fail := true
	logger.compress = func(src, dst string) error {
		if fail {
			return errors.New("boom compressor")
		}
		return gzipFile(src, dst)
	}
	chunk := "000000:" + strings.Repeat("x", 40)
	for i := 0; i < 6; i++ {
		log.Info(fmt.Sprintf("%06d:%s", i, strings.Repeat("x", 40)))
	}
	// The failure note must be findable in the live team.log itself — the
	// held fd keeps the note and later output readable past the failure.
	recs := parseTeamLog(t, filepath.Join(dir, teamLogName))
	var note map[string]any
	for _, rec := range recs {
		if msg, _ := rec["msg"].(string); strings.Contains(msg, "compressing") && strings.Contains(msg, "deferred") {
			note = rec
			break
		}
	}
	if note == nil {
		t.Fatalf("the live team.log must carry the failure stage note: %v", recs)
	}
	wantField(t, note, "component", "runner")
	if ts, ok := note["time"].(string); !ok || ts == "" {
		t.Fatalf("the failure note must carry the time: %v", note)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, teamLogName))
	for _, secret := range []string{token, claim, dir} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the failure note leaked %q", secret)
		}
	}
	if !bytes.Contains(raw, []byte(chunk)) {
		t.Fatal("the live log must keep the pre-failure records past the failed rotation")
	}
	if _, err := os.Stat(filepath.Join(dir, teamLogName+".1.gz")); !os.IsNotExist(err) {
		t.Fatalf("a failed rotation must not install an archive: %v", err)
	}
	// The fault clears; the retry must install the archive and keep the
	// stream on disk, readable both from the archive and the live log.
	fail = false
	recovered := "999999:" + strings.Repeat("y", 40)
	for i := 6; i < 8; i++ {
		log.Info(fmt.Sprintf("%06d:%s", i, strings.Repeat("x", 40)))
	}
	log.Info(recovered)
	var archived []byte
	for i := 1; i <= logger.keep; i++ {
		path := filepath.Join(dir, fmt.Sprintf("%s.%d.gz", teamLogName, i))
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		archived = append(archived, gunzipFile(t, path)...)
	}
	if archived == nil {
		t.Fatal("the retried rotation must install archives")
	}
	if !bytes.Contains(archived, []byte(chunk)) {
		t.Fatal("the retried rotation must archive the pre-retry stream")
	}
	if !bytes.Contains(archived, []byte("deferred")) {
		t.Fatal("the failure note must survive in the installed archive")
	}
	live, _ := os.ReadFile(filepath.Join(dir, teamLogName))
	if !bytes.Contains(live, []byte(recovered)) {
		t.Fatal("the live log must continue after the recovered rotation")
	}
}

// TestTeamLogHotUpgradeOldFdContinues pins the real hot-upgrade scene:
// the old version writes one shared runtime/teams.log and its upgrading
// process keeps the opened *os.File across the whole upgrade, while the
// new Team — the only writer of runtime/<claim>/team.log, guaranteed by
// the claim's spool.lock — rotates that per-claim log on its own. Both
// streams must stay traceable on disk: the old handle's chunks before and
// after the upgrade readable from the shared file, the new Team's
// pre-rotation bytes from the installed archive and the post-rotation
// bytes from the live log. A mere error-free Write return proves nothing:
// every byte must come back from disk.
func TestTeamLogHotUpgradeOldFdContinues(t *testing.T) {
	runtime := t.TempDir()
	const capBytes, keep = 200, 3
	shared, err := os.OpenFile(filepath.Join(runtime, "teams.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		t.Fatalf("open the shared legacy log: %v", err)
	}
	defer shared.Close()
	chunkA := append([]byte("AAAA:"), bytes.Repeat([]byte("a"), 54)...)
	if n, err := shared.Write(chunkA); err != nil || n != len(chunkA) {
		t.Fatalf("old handle write before the upgrade: n=%d err=%v", n, err)
	}
	claim := strings.Repeat("ab", 24)
	claimDir := filepath.Join(runtime, claim)
	if err := os.MkdirAll(claimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The new Team opens and rotates only its own claim directory's
	// team.log; it never touches the old process's shared fd.
	fresh, err := newTeamLog(claimDir, claim, capBytes, keep, gzipFile)
	if err != nil {
		t.Fatalf("new Team open: %v", err)
	}
	defer fresh.Close()
	pre := append([]byte("NNNN:"), bytes.Repeat([]byte("n"), capBytes)...)
	if n, err := fresh.Write(pre); err != nil || n != len(pre) {
		t.Fatalf("new Team pre-rotation write: n=%d err=%v", n, err)
	}
	chunkB := append([]byte("BBBB:"), bytes.Repeat([]byte("b"), 54)...)
	if n, err := shared.Write(chunkB); err != nil || n != len(chunkB) {
		t.Fatalf("old handle write after the upgrade: n=%d err=%v", n, err)
	}
	post := append([]byte("PPPP:"), bytes.Repeat([]byte("p"), 54)...)
	if n, err := fresh.Write(post); err != nil || n != len(post) {
		t.Fatalf("new Team post-rotation write: n=%d err=%v", n, err)
	}
	// The old handle's stream is traceable on disk across the upgrade.
	legacy, err := os.ReadFile(filepath.Join(runtime, "teams.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(legacy, chunkA) || !bytes.Contains(legacy, chunkB) {
		t.Fatalf("the shared legacy log must carry both the pre- and post-upgrade bytes: %d bytes on disk", len(legacy))
	}
	// The new Team's rotation content is traceable from the archive and
	// the live log.
	archived := gunzipFile(t, filepath.Join(claimDir, teamLogName+".1.gz"))
	if !bytes.Contains(archived, pre) {
		t.Fatal("the archive must carry the new Team's pre-rotation bytes")
	}
	live, err := os.ReadFile(filepath.Join(claimDir, teamLogName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(live, post) {
		t.Fatalf("the live log must carry the new Team's post-rotation bytes: %q", live)
	}
	if bytes.Contains(live, pre) {
		t.Fatal("the pre-rotation bytes must live only in the archive")
	}
}
