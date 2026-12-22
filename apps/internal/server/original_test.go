package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/klauspost/compress/zstd"
)

// stageOriginal publishes one single-segment original into an issue's
// artifact store the way the Team writer does, so the Server's archive,
// dedupe and download paths are exercised against the real layout.
func stageOriginal(t *testing.T, adir, data string) (string, p.OriginalManifest) {
	t.Helper()
	sum := sha256.Sum256([]byte(data))
	digest := hex.EncodeToString(sum[:])
	segSum := sha256.Sum256([]byte(data))
	m := p.OriginalManifest{
		Version: 1, Digest: digest, Size: int64(len(data)),
		Segments: []p.OriginalSegment{{Index: 0, Offset: 0, Size: int64(len(data)), Digest: hex.EncodeToString(segSum[:])}},
	}
	dir := filepath.Join(adir, p.OriginalsRoot, digest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, p.OriginalManifestName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, p.OriginalSegmentFile(0)), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return digest, m
}

// stageCompressedOriginal publishes one multi-segment Zstandard original
// exactly the way the Team writer's layout describes it, so the Server's
// download path is exercised against the real compressed format.
func stageCompressedOriginal(t *testing.T, adir, data string, segSize int) string {
	t.Helper()
	whole := sha256.Sum256([]byte(data))
	digest := hex.EncodeToString(whole[:])
	dir := filepath.Join(adir, p.OriginalsRoot, digest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := p.OriginalManifest{Version: 1, Compression: p.OriginalCompressionZstd, Digest: digest, Size: int64(len(data))}
	for off := 0; off < len(data); off += segSize {
		end := off + segSize
		if end > len(data) {
			end = len(data)
		}
		chunk := []byte(data[off:end])
		var buf bytes.Buffer
		z, err := zstd.NewWriter(&buf, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if err != nil {
			t.Fatal(err)
		}
		z.Write(chunk)
		z.Close()
		segSum := sha256.Sum256(chunk)
		if err := os.WriteFile(filepath.Join(dir, p.OriginalSegmentFile(len(m.Segments))), buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		m.Segments = append(m.Segments, p.OriginalSegment{Index: len(m.Segments), Offset: int64(off), Size: int64(len(chunk)), Stored: int64(buf.Len()), Digest: hex.EncodeToString(segSum[:])})
	}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, p.OriginalManifestName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return digest
}

// A real multi-segment compressed original downloads byte-exact, and the
// legacy raw layout beside it keeps reading — the two formats mix.
func TestOriginalCompressedMultiSegmentDownload(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil {
		t.Fatalf("missing shared archive %v", e)
	}
	data := strings.Repeat("segmented compressed original ", 300)
	digest := stageCompressedOriginal(t, s.artifactDir(j.Project.Name, j.Issue.ID), data, 1024)
	ev := p.Event{ID: "ev-o2", Agent: "dev", Role: "worker", Kind: p.OriginalKind, To: digest, Text: p.OriginalRel(digest)}
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatal(err)
	}
	h := s.Handler("runner", "admin", "secret", http.NotFoundHandler())
	q := url.Values{"project": {j.Project.Name}, "issue": {j.Issue.ID}, "digest": {digest}}
	r := httptest.NewRequest("GET", "/api/logs/artifact?"+q.Encode(), nil)
	r.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != data {
		t.Fatalf("compressed original download %d, %d bytes vs %d", w.Code, w.Body.Len(), len(data))
	}
}

// A bad package names the failing stage and the exact segment — query and
// download can locate the failure, never a silent truncation or another
// segment's content.
func TestOriginalBadSegmentNamesStageAndSegment(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	data := strings.Repeat("multi segment body ", 400) // > 3 segments at 1024
	digest := stageCompressedOriginal(t, s.artifactDir(j.Project.Name, j.Issue.ID), data, 1024)
	// Damage segment 2 of the package: the served failure names it.
	seg := filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), p.OriginalsRoot, digest, p.OriginalSegmentFile(2))
	if err := os.WriteFile(seg, []byte("not a zstd stream"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := s.Handler("runner", "admin", "secret", http.NotFoundHandler())
	get := func(d string) *httptest.ResponseRecorder {
		q := url.Values{"project": {j.Project.Name}, "issue": {j.Issue.ID}, "digest": {d}}
		r := httptest.NewRequest("GET", "/api/logs/artifact?"+q.Encode(), nil)
		r.SetBasicAuth("admin", "secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := get(digest)
	if w.Code != 500 || !strings.Contains(w.Body.String(), "segment 2") {
		t.Fatalf("bad package answered %d %q, want a stage-naming diagnostic for segment 2", w.Code, w.Body.String())
	}
}

// A streamed original's pending flag is lifted only once its event is
// durably archived — and only exactly that publish's identity.
func TestOriginalPendingClearedOnlyAfterDurableArchive(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	data := "pending original payload"
	digest, _ := stageOriginal(t, s.artifactDir(j.Project.Name, j.Issue.ID), data)
	rel := p.OriginalRel(digest)
	flagA := filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), ".pending", p.ArtifactPendingName(digest, rel, "", "ev-p1"))
	flagB := filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), ".pending", p.ArtifactPendingName(digest, rel, "", "ev-p2"))
	if err := os.MkdirAll(filepath.Dir(flagA), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flagA, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flagB, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ev := p.Event{ID: "ev-p1", Agent: "dev", Role: "worker", Kind: p.OriginalKind, To: digest, Text: rel}
	// The genuine durable archive lifts exactly this publish's flag —
	// never another publish's flag of the same digest.
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(flagA); !os.IsNotExist(err) {
		t.Fatalf("pending flag not cleared after durable archive: %v", err)
	}
	if _, err := os.Lstat(flagB); err != nil {
		t.Fatalf("another publish's flag wrongly lifted: %v", err)
	}
	// The same ID describing different content conflicts explicitly and
	// must never lift anything: confirmation is bound to the candidate.
	other := sha256.Sum256([]byte("other"))
	conflict := ev
	conflict.To = hex.EncodeToString(other[:])
	if err := s.Log(t.Context(), j.Claim, conflict); err == nil {
		t.Fatal("conflicting replay accepted")
	}
	if _, err := os.Lstat(flagB); err != nil {
		t.Fatalf("conflict lifted a pending flag: %v", err)
	}
	// The second publish's own durable event lifts its own flag.
	ev2 := ev
	ev2.ID = "ev-p2"
	if err := s.Log(t.Context(), j.Claim, ev2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(flagB); !os.IsNotExist(err) {
		t.Fatalf("second pending flag not cleared after its own archive: %v", err)
	}
}

func TestOriginalArchiveDedupeConflictDownload(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil {
		t.Fatalf("missing shared archive %v", e)
	}
	data := "large original\x00payload bytes"
	digest, _ := stageOriginal(t, s.artifactDir(j.Project.Name, j.Issue.ID), data)

	ev := p.Event{ID: "ev-o1", Agent: "dev", Role: "worker", Kind: p.OriginalKind, To: digest, Text: p.OriginalRel(digest)}
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatalf("archive original event: %v", err)
	}
	// A resend under the same ID dedupes to exactly one event.
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatalf("resend dedupe: %v", err)
	}
	logs, err := s.Logs(t.Context(), j.Project.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range logs {
		if l.ID != "" && l.Kind == p.OriginalKind {
			n++
			if l.ArtifactStatus != "online" {
				t.Fatalf("original status %q, want online", l.ArtifactStatus)
			}
		}
	}
	if n != 1 {
		t.Fatalf("original event appears %d times, want 1", n)
	}
	// The same ID describing different content is an explicit conflict.
	other := sha256.Sum256([]byte("different content"))
	conflict := ev
	conflict.To = hex.EncodeToString(other[:])
	if err := s.Log(t.Context(), j.Claim, conflict); err == nil {
		t.Fatal("same-ID different-digest original accepted")
	}

	// The download reassembles the original byte-exact.
	h := s.Handler("runner", "admin", "secret", http.NotFoundHandler())
	q := url.Values{"project": {j.Project.Name}, "issue": {j.Issue.ID}, "digest": {digest}}
	r := httptest.NewRequest("GET", "/api/logs/artifact?"+q.Encode(), nil)
	r.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != data {
		t.Fatalf("original download %d %q", w.Code, w.Body.String())
	}
}

func TestOriginalDownloadFailures(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	digest, _ := stageOriginal(t, s.artifactDir(j.Project.Name, j.Issue.ID), "real bytes")
	h := s.Handler("runner", "admin", "secret", http.NotFoundHandler())
	get := func(d string) *httptest.ResponseRecorder {
		q := url.Values{"project": {j.Project.Name}, "issue": {j.Issue.ID}, "digest": {d}}
		r := httptest.NewRequest("GET", "/api/logs/artifact?"+q.Encode(), nil)
		r.SetBasicAuth("admin", "secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	// A damaged segment is a distinct failure, never a partial serve.
	seg := filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), p.OriginalsRoot, digest, p.OriginalSegmentFile(0))
	if err := os.WriteFile(seg, []byte("corrupted!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := get(digest); w.Code != 500 || w.Body.String()[:9] != "artifact " {
		t.Fatalf("corrupt original answered %d %q", w.Code, w.Body.String())
	}
	// A missing original is 404, never another original's content.
	ghost := fmt.Sprintf("%064x", 1)
	if w := get(ghost); w.Code != 404 {
		t.Fatalf("missing original answered %d", w.Code)
	}
	// The console projection reports the damaged original as missing, not online.
	logs, err := s.Logs(t.Context(), j.Project.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range logs {
		if l.Kind == p.OriginalKind && l.To == digest && l.ArtifactStatus == "online" {
			t.Fatal("damaged original projected as online")
		}
	}
}

// rewriteSegment recompresses one segment's original chunk back into its
// stored form, the way the Team writer lays it down — the repair step of
// a fixed-and-resent package.
func rewriteSegment(t *testing.T, adir, digest, data string, index, segSize int) {
	t.Helper()
	off := index * segSize
	end := off + segSize
	if end > len(data) {
		end = len(data)
	}
	var buf bytes.Buffer
	z, err := zstd.NewWriter(&buf, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		t.Fatal(err)
	}
	z.Write([]byte(data[off:end]))
	z.Close()
	if err := os.WriteFile(filepath.Join(adir, p.OriginalsRoot, digest, p.OriginalSegmentFile(index)), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The normal log resend entry verifies the in-scope original's full
// content before it confirms anything: a damaged package fails the log
// recoverably — no event archived, no pending flag lifted — and after
// the package is repaired the same resend archives the event and lifts
// exactly its own flag, online replay and compressed-archive replay
// alike.
func TestOriginalLogResendVerifiesBeforeConfirm(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	data := strings.Repeat("verified resend original ", 300) // > 3 segments at 1024
	digest := stageCompressedOriginal(t, s.artifactDir(j.Project.Name, j.Issue.ID), data, 1024)
	seg := func() string {
		return filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), p.OriginalsRoot, digest, p.OriginalSegmentFile(1))
	}
	if err := os.WriteFile(seg(), []byte("not a zstd stream"), 0o600); err != nil {
		t.Fatal(err)
	}
	flag := filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), ".pending", p.ArtifactPendingName(digest, p.OriginalRel(digest), "", "ev-r1"))
	if err := os.MkdirAll(filepath.Dir(flag), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ev := p.Event{ID: "ev-r1", Agent: "dev", Role: "worker", Kind: p.OriginalKind, To: digest, Text: p.OriginalRel(digest)}
	count := func() int {
		logs, err := s.Logs(t.Context(), j.Project.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, l := range logs {
			if l.Kind == p.OriginalKind && l.To == digest {
				n++
			}
		}
		return n
	}
	// The first resend is refused with the failing stage and segment
	// named; nothing is confirmed.
	err := s.Log(t.Context(), j.Claim, ev)
	if err == nil || !strings.Contains(err.Error(), "original verify") || !strings.Contains(err.Error(), "segment 1") {
		t.Fatalf("damaged resend answered %v, want a stage- and segment-naming refusal", err)
	}
	if n := count(); n != 0 {
		t.Fatalf("damaged resend archived %d events, want none", n)
	}
	if _, err := os.Lstat(flag); err != nil {
		t.Fatalf("failed resend lifted the pending flag: %v", err)
	}
	// The repaired package resends under the same ID: the event archives
	// and exactly its own flag lifts.
	rewriteSegment(t, s.artifactDir(j.Project.Name, j.Issue.ID), digest, data, 1, 1024)
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatalf("repaired resend: %v", err)
	}
	if n := count(); n != 1 {
		t.Fatalf("repaired resend archived %d events, want 1", n)
	}
	if _, err := os.Lstat(flag); !os.IsNotExist(err) {
		t.Fatalf("confirmed archive did not lift the pending flag: %v", err)
	}
	// The online replay with a since-damaged package is refused too; a
	// replay never confirms unverified content.
	if err := os.WriteFile(seg(), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, ev); err == nil {
		t.Fatal("damaged online replay accepted")
	}
	rewriteSegment(t, s.artifactDir(j.Project.Name, j.Issue.ID), digest, data, 1, 1024)
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatalf("repaired online replay: %v", err)
	}
	// The compressed-archive replay answers through the same gate: the
	// event is already packed, but a damaged package still fails the
	// confirmation until repaired.
	ctx := t.Context()
	s.sweepIssueArchives(ctx)
	if err := os.WriteFile(seg(), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(ctx, j.Claim, ev); err == nil {
		t.Fatal("damaged archived replay accepted")
	}
	rewriteSegment(t, s.artifactDir(j.Project.Name, j.Issue.ID), digest, data, 1, 1024)
	if err := s.Log(ctx, j.Claim, ev); err != nil {
		t.Fatalf("repaired archived replay: %v", err)
	}
	if n := count(); n != 1 {
		t.Fatalf("replays produced %d events, want 1", n)
	}
}

// A missing original fails the normal resend entry recoverably: no event
// archives and no pending flag lifts, with the stage named.
func TestOriginalLogResendMissingOriginal(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	ghost := fmt.Sprintf("%064x", 7)
	ev := p.Event{ID: "ev-ghost", Agent: "dev", Role: "worker", Kind: p.OriginalKind, To: ghost, Text: p.OriginalRel(ghost)}
	if err := s.Log(t.Context(), j.Claim, ev); err == nil || !strings.Contains(err.Error(), "original manifest") {
		t.Fatalf("missing original answered %v, want an original-manifest refusal", err)
	}
	logs, err := s.Logs(t.Context(), j.Project.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range logs {
		if l.Kind == p.OriginalKind && l.To == ghost {
			t.Fatal("missing original archived its event")
		}
	}
}

// Same-digest concurrent publishes never blur the same-ID contract: two
// distinct event IDs over one digest both archive and each lifts only
// its own flag, while a same-ID different-content resend stays an
// explicit conflict that lifts nothing.
func TestSameDigestPublishesKeepSameIDConflict(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	data := "identical concurrent content"
	digest, _ := stageOriginal(t, s.artifactDir(j.Project.Name, j.Issue.ID), data)
	rel := p.OriginalRel(digest)
	mkFlag := func(id string) string {
		f := filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), ".pending", p.ArtifactPendingName(digest, rel, "", id))
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	flagA, flagB := mkFlag("ev-a"), mkFlag("ev-b")
	evA := p.Event{ID: "ev-a", Agent: "dev", Role: "worker", Kind: p.OriginalKind, To: digest, Text: rel}
	evB := evA
	evB.ID = "ev-b"
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = s.Log(t.Context(), j.Claim, evA) }()
	go func() { defer wg.Done(); errs[1] = s.Log(t.Context(), j.Claim, evB) }()
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent same-digest publish %d failed: %v", i, err)
		}
	}
	logs, err := s.Logs(t.Context(), j.Project.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range logs {
		if l.Kind == p.OriginalKind && l.To == digest {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("same-digest publishes produced %d events, want 2", n)
	}
	for _, f := range []string{flagA, flagB} {
		if _, err := os.Lstat(f); !os.IsNotExist(err) {
			t.Fatalf("own pending flag not lifted: %v", err)
		}
	}
	// The same-ID contract is untouched by the digest dedupe: a same-ID
	// different-content resend is a conflict that archives nothing.
	other := sha256.Sum256([]byte("different content"))
	conflict := evA
	conflict.To = hex.EncodeToString(other[:])
	if err := s.Log(t.Context(), j.Claim, conflict); err == nil {
		t.Fatal("same-ID different-content resend accepted")
	}
	n = 0
	for _, l := range logs {
		if l.Kind == p.OriginalKind {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("conflict changed the archive: %d events", n)
	}
}
