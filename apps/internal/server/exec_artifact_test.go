package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func artifactRequest(method, kind, digest, rel, event, claim string, body io.Reader) *http.Request {
	q := url.Values{"kind": {kind}, "digest": {digest}, "path": {rel}, "event": {event}}
	r := httptest.NewRequest(method, execPath+"artifact?"+q.Encode(), body)
	r.Header.Set("Authorization", "Bearer exec-secret")
	r.Header.Set("X-ClickVibe-Claim", claim)
	return r
}

func TestExecArtifactAndOriginalReachConsoleAndReclaimedTeam(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v", err)
	}
	h := acc639Handler(t, s)
	httpServer := httptest.NewServer(h)
	defer httpServer.Close()
	runnerDir := t.TempDir()
	c := node.NewClient(httpServer.URL, "exec-secret", j.Claim, runnerDir)
	object := "reviewable contents\x00"
	original := strings.Repeat("a large journal entry\n", 16384)
	objectDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(object)))
	originalDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(original)))
	session := p.RunSession(j.Claim)
	events := []struct {
		ev           p.Event
		body, digest string
	}{
		{p.Event{Kind: "artifact", ID: "obj", Session: session, Agent: "dev", Role: "worker", Text: "acceptance/report.txt"}, object, objectDigest},
		{p.Event{Kind: p.OriginalKind, ID: "orig", Session: session, Agent: "dev", Role: "worker"}, original, originalDigest},
	}
	for _, test := range events {
		for range 2 {
			dg, err := c.ArchiveArtifact(t.Context(), test.ev, strings.NewReader(test.body), "")
			if err != nil || dg != test.digest {
				t.Fatalf("archive %s: %s %v", test.ev.Kind, dg, err)
			}
		}
		if pending, err := artifactPendingReadonly(s.artifactDir(j.Project.Name, j.Issue.ID), test.digest); err != nil || pending {
			t.Fatalf("acknowledged publish still pending: %v %v", pending, err)
		}
	}
	review := p.Review{Round: 1, Decision: "approve", Message: "report verified",
		Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001", Object: "acceptance/report.txt", ObjectDigest: objectDigest}
	if err := c.RecordReview(t.Context(), review); err != nil {
		t.Fatalf("review record: %v", err)
	}
	if err := s.dropLease(j.Claim); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(t.Context())
	if err != nil || next.Claim == "" || next.Claim == j.Claim || len(next.Rounds) != 1 || next.Rounds[0].ObjectDigest != objectDigest {
		t.Fatalf("reclaim did not carry exact review object: %+v %v", next.Rounds, err)
	}
	c2 := node.NewClient(httpServer.URL, "exec-secret", next.Claim, t.TempDir())
	for _, test := range events {
		var got bytes.Buffer
		if err := c2.FetchArtifact(t.Context(), test.ev.Kind, test.digest, &got); err != nil || got.String() != test.body {
			t.Fatalf("reclaimed %s read %d bytes: %v", test.ev.Kind, got.Len(), err)
		}
	}
	reviewLog := acc639Get(t, h, "/api/logs/review?project=demo&issue=opaque")
	if reviewLog.Code != 200 || !strings.Contains(reviewLog.Body.String(), objectDigest) {
		t.Fatalf("review console: %d %s", reviewLog.Code, reviewLog.Body)
	}
	collaboration := acc639Get(t, h, "/api/logs/collaboration?project=demo&issue=opaque")
	if collaboration.Code != 200 || !strings.Contains(collaboration.Body.String(), objectDigest) {
		t.Fatalf("collaboration: %d %s", collaboration.Code, collaboration.Body)
	}
	bundle := acc639ReadBundle(t, acc639Get(t, h, "/api/logs/export/bundle?project=demo&issue=opaque"))
	for _, test := range events {
		if got := string(bundle[p.OriginalRel(test.digest)]); got != test.body {
			t.Fatalf("bundle %s contains %d bytes", test.ev.Kind, len(got))
		}
	}
	if got := strings.Count(string(bundle["logs.ndjson"]), `"to":"`+originalDigest+`"`); got != 1 {
		t.Fatalf("original event occurred %d times", got)
	}
}

func TestExecArtifactRefusesMalformedOversizeAndStale(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h := acc639Handler(t, s)
	body := "contents"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	put := func(key, dg, rel, value string) *httptest.ResponseRecorder {
		r := artifactRequest(http.MethodPut, "artifact", dg, rel, "ev", key, strings.NewReader(value))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	check := func(w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code || strings.Contains(w.Body.String(), j.Claim) || strings.Contains(w.Body.String(), s.root) {
			t.Fatalf("HTTP %d want %d: %s", w.Code, code, w.Body)
		}
	}
	check(put(j.Claim, strings.ToUpper(digest), "report", body), 400)
	check(put(j.Claim, digest, "../report", body), 400)
	check(put(j.Claim, digest, "report", "different bytes"), 422)
	r := artifactRequest(http.MethodPut, "artifact", digest, "report", "ev", j.Claim, strings.NewReader(body))
	r.ContentLength = p.MaxArtifactBytes + 1
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	check(w, 413)
	check(put("unknown", digest, "report", body), 409)
	check(put(j.Claim, digest, "report", body), 200)
	adir := s.artifactDir(j.Project.Name, j.Issue.ID)
	first, err := os.Stat(filepath.Join(adir, digest))
	if err != nil {
		t.Fatal(err)
	}
	check(put(j.Claim, digest, "other-path", body), 200)
	second, err := os.Stat(filepath.Join(adir, digest))
	if err != nil || !os.SameFile(first, second) {
		t.Fatalf("upload rewrote identical stored data: %v", err)
	}
	if !flagExists(adir, digest, "report", p.RunSession(j.Claim), "ev") || !flagExists(adir, digest, "other-path", p.RunSession(j.Claim), "ev") {
		t.Fatal("different publication paths must each be protected")
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "ev", Kind: "artifact", To: digest, Text: "report", Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	if flagExists(adir, digest, "report", p.RunSession(j.Claim), "ev") || !flagExists(adir, digest, "other-path", p.RunSession(j.Claim), "ev") {
		t.Fatal("only a matching event may clear its protection")
	}
	s.leases.Lock()
	s.active[j.Claim].Until = s.now().Add(-time.Second)
	s.leases.Unlock()
	expired := put(j.Claim, digest, "report", body)
	check(expired, 409)
	if expired.Header().Get("X-ClickVibe-Lease-Expired") != "1" {
		t.Fatal("expired claim did not advertise tick recovery")
	}
	if err := s.dropLease(j.Claim); err != nil {
		t.Fatal(err)
	}
	revoked := put(j.Claim, digest, "report", body)
	check(revoked, 409)
	if revoked.Header().Get("X-ClickVibe-Lease-Expired") != "" {
		t.Fatal("revoked claim advertised renewal")
	}
	if raw, err := os.ReadFile(filepath.Join(adir, digest)); err != nil || string(raw) != body {
		t.Fatalf("stored artifact damaged: %s %v", raw, err)
	}
}

func flagExists(adir, digest, rel, session, id string) bool {
	_, err := os.Stat(filepath.Join(adir, ".pending", p.ArtifactPendingName(digest, rel, session, id)))
	return err == nil
}

type expireAfterRead struct {
	io.Reader
	expire func()
}

func (r expireAfterRead) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if err == io.EOF {
		r.expire()
	}
	return n, err
}

func TestExecArtifactChecksLeaseAgainAfterUpload(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	body := "lease changed while reading"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	r := artifactRequest("PUT", p.OriginalKind, digest, p.OriginalRel(digest), "ev", j.Claim,
		expireAfterRead{strings.NewReader(body), func() {
			s.leases.Lock()
			defer s.leases.Unlock()
			s.active[j.Claim].Until = s.now().Add(-time.Second)
		}})
	w := httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, r)
	if w.Code != 409 || w.Header().Get("X-ClickVibe-Lease-Expired") != "1" {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), p.OriginalRel(digest))); !os.IsNotExist(err) {
		t.Fatalf("inactive claim installed content: %v", err)
	}
}

func TestExecDiagnosticsQueryAfterLeaseEnds(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.dropLease(j.Claim); err != nil {
		t.Fatal(err)
	}
	h := acc639Handler(t, s)
	report := func(claim, phase string) int {
		d := p.ExecutionDiagnostic{ID: strings.Repeat("a", 64), Phase: phase, Detail: "failed on /Users/person/runtime/" + j.Claim + "/team.log\n token=credential Bearer exec-secret"}
		b, _ := json.Marshal(d)
		r := httptest.NewRequest("POST", execPath+"diagnostic", bytes.NewReader(b))
		r.Header.Set("Authorization", "Bearer exec-secret")
		r.Header.Set("X-ClickVibe-Claim", claim)
		r.Header.Set("X-ClickVibe-Runner-ID", "0123456789abcdef")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for range 2 {
		if got := report(j.Claim, "team exit"); got != 200 {
			t.Fatalf("team diagnostic HTTP %d", got)
		}
		if got := report("", "claim"); got != 200 {
			t.Fatalf("runner diagnostic HTTP %d", got)
		}
	}
	if got := report("unknown", "team exit"); got != 409 {
		t.Fatalf("unknown diagnostic claim HTTP %d", got)
	}
	es, err := s.Logs(context.Background(), j.Project.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range es {
		if e.Kind != p.TeamDiagnosticKind {
			continue
		}
		count++
		if !strings.Contains(e.Text, "failed on") || strings.ContainsAny(e.Text, "\r\n") || strings.Contains(e.Text, j.Claim) || strings.Contains(e.Text, "credential") || strings.Contains(e.Text, "/Users/") {
			t.Fatalf("unredacted Team diagnostic: %s", e.Text)
		}
	}
	if count != 1 {
		t.Fatalf("team diagnostic count: %d", count)
	}
	w := acc639Get(t, h, "/api/diagnostics?runner_id=0123456789abcdef")
	var ds []p.ExecutionDiagnostic
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &ds) != nil || len(ds) != 1 || ds[0].Time == "" || strings.Contains(w.Body.String(), j.Claim) || strings.Contains(w.Body.String(), "credential") {
		t.Fatalf("runner diagnostics: %d %s", w.Code, w.Body)
	}
}

func TestExecArtifactRejectsLinkedArchiveAndRetriesBusyArchive(t *testing.T) {
	// Not parallel: this test directly holds the archive reflock and asserts
	// an immediate successful retry after releasing it. Under parallel sibling
	// load the post-unlock PUT intermittently saw 503, so keep the lock
	// lifetime assertion serial.
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h := acc639Handler(t, s)
	adir := s.artifactDir(j.Project.Name, j.Issue.ID)
	if err := os.MkdirAll(filepath.Dir(adir), 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	body := "late evidence"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	put := func() int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, artifactRequest("PUT", "artifact", digest, "report", "id", j.Claim, strings.NewReader(body)))
		return w.Code
	}
	if err := os.Symlink(outside, adir); err != nil {
		t.Fatal(err)
	}
	if code := put(); code != 500 {
		t.Fatalf("linked archive admitted: %d", code)
	}
	if files, err := os.ReadDir(outside); err != nil || len(files) != 0 {
		t.Fatalf("linked directory modified: %v %v", files, err)
	}
	if err := os.Remove(adir); err != nil {
		t.Fatal(err)
	}
	lock, err := holdReflock(adir)
	if err != nil {
		t.Fatal(err)
	}
	if code := put(); code != 503 {
		lock.Close()
		t.Fatalf("busy archive: %d", code)
	}
	lock.Close()
	if code := put(); code != 200 {
		t.Fatalf("retry after archive unlock: %d", code)
	}
}
