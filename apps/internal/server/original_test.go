package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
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

func TestOriginalArchiveDedupeConflictDownload(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, e := s.Claim(t.Context())
	if e != nil || j.ArtifactDir == "" {
		t.Fatalf("missing shared archive %v", e)
	}
	data := "large original\x00payload bytes"
	digest, _ := stageOriginal(t, j.ArtifactDir, data)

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
	digest, _ := stageOriginal(t, j.ArtifactDir, "real bytes")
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
	seg := filepath.Join(j.ArtifactDir, p.OriginalsRoot, digest, p.OriginalSegmentFile(0))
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
