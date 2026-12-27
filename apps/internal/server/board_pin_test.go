package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestBoardQuotedSortAndVisibility(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	jd := claimFor(t, e, "demo")
	jb := claimFor(t, e, "beta")
	observeTeamSnapshot(t, e, jd.Claim, teamSnapshotWith(
		p.MemberSnapshot{ID: "api", Role: "worker", State: "running"},
	))

	// Post 25 demo posts so p00 and p01 fall past the default 20-post window.
	posts := make([]p.Post, 25)
	for i := range 25 {
		posts[i] = boardPost(t, e, jd.Claim, "api", "worker", fmt.Sprintf("p%02d", i), fmt.Sprintf("body %02d", i))
	}
	// Duplicate quote within one post must count once toward p00.
	boardPost(t, e, jd.Claim, "api", "worker", "c1", "cite p00 dup", posts[0].ID, posts[0].ID)
	// Cite p00 a second time from demo and once from beta.
	boardPost(t, e, jd.Claim, "api", "worker", "c2", "cite p00 and p01", posts[0].ID, posts[1].ID)
	betaCite := boardPost(t, e, jb.Claim, "api", "worker", "cb", "beta cites p00", posts[0].ID)

	// Default read misses p00/p01 because 28 posts exist and none are pinned.
	def := boardRead(t, e, jd.Claim, "api", "worker", "", nil)
	if len(def) != 20 {
		t.Fatalf("expected 20 default posts, got %d", len(def))
	}
	for _, post := range def {
		if post.ID == posts[0].ID {
			t.Fatal("unpinned p00 should be beyond default first 20 posts")
		}
	}

	// sort="quoted" surfaces p00 (3 visible quotes) and p01 (1 visible quote) first.
	quoted := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Sort: p.BoardSortQuoted, Limit: 5})
	if len(quoted) != 5 {
		t.Fatalf("expected 5 quoted posts, got %d", len(quoted))
	}
	if quoted[0].ID != posts[0].ID || quoted[0].QuoteCount != 3 {
		t.Fatalf("top quoted post mismatch: %+v", quoted[0])
	}
	if quoted[1].ID != posts[1].ID || quoted[1].QuoteCount != 1 {
		t.Fatalf("second quoted post mismatch: %+v", quoted[1])
	}
	// Ties at quote_count=0 fall back to ingestion descending (newest first).
	if quoted[2].ID != betaCite.ID || quoted[2].QuoteCount != 0 {
		t.Fatalf("tie-break post mismatch: %+v", quoted[2])
	}
	if quoted[4].NextBefore != "" {
		t.Fatalf("quoted sort must not emit a timeline cursor: %+v", quoted[4])
	}

	// Read archive captures filter.sort and all served post IDs.
	reads := archivedBoardReads(t, e.root)
	lastRead := reads[len(reads)-1]
	if lastRead.Filter == nil || lastRead.Filter.Sort != p.BoardSortQuoted || len(lastRead.PostIDs) != 5 || lastRead.PostIDs[0] != posts[0].ID {
		t.Fatalf("board read archive mismatch: %+v", lastRead)
	}

	// Invalid sort, quoted+before, and id+sort/pinned all fail without archiving reads.
	readCount := len(reads)
	for _, req := range []p.BoardRequest{
		{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{Sort: "hot"}},
		{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{Sort: p.BoardSortQuoted, Before: posts[0].ID}},
		{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: posts[0].ID, Sort: p.BoardSortNewest}},
		{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: posts[0].ID, Pinned: true}},
	} {
		if _, err := e.s.Board(t.Context(), jd.Claim, req); err == nil {
			t.Fatalf("expected error for %+v", req.Filter)
		}
	}
	if got := len(archivedBoardReads(t, e.root)); got != readCount {
		t.Fatalf("failed reads must not archive: %d vs %d", got, readCount)
	}

	// Removing beta removes beta's post and drops beta's citation from p00's quote_count.
	s2, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	e.s = s2
	observeTeamSnapshot(t, e, jd.Claim, teamSnapshotWith(p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}))
	after := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Sort: p.BoardSortQuoted, Limit: 5})
	if after[0].ID != posts[0].ID || after[0].QuoteCount != 2 {
		t.Fatalf("expected beta quote removed from count (want 2), got %+v", after[0])
	}
	for _, post := range after {
		if post.Project == "beta" {
			t.Fatalf("unhosted beta post leaked: %+v", post)
		}
	}
}

func TestBoardPinPersistencePaginationAndVisibility(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	e.s.now = func() time.Time { return now }

	jd := claimFor(t, e, "demo")
	jb := claimFor(t, e, "beta")
	observeTeamSnapshot(t, e, jd.Claim, teamSnapshotWith(
		p.MemberSnapshot{ID: "api", Role: "worker", State: "running"},
	))

	posts := make([]p.Post, 25)
	for i := range 25 {
		posts[i] = boardPost(t, e, jd.Claim, "api", "worker", fmt.Sprintf("p%02d", i), fmt.Sprintf("msg %02d", i))
	}
	betaPost := boardPost(t, e, jb.Claim, "api", "worker", "b1", "beta pinned secret")

	// Pin p00 first, then p01 later, then betaPost latest.
	pinned0, err := e.s.PinPost(t.Context(), posts[0].ID, true)
	if err != nil || !pinned0.Pinned || pinned0.PinnedAt == "" {
		t.Fatalf("pin p00 failed: %+v %v", pinned0, err)
	}
	// Re-pinning p00 is idempotent and keeps original pinned_at.
	now = now.Add(time.Second)
	rePinned0, err := e.s.PinPost(t.Context(), posts[0].ID, true)
	if err != nil || rePinned0.PinnedAt != pinned0.PinnedAt {
		t.Fatalf("idempotent pin changed pinned_at: %+v vs %+v (%v)", rePinned0, pinned0, err)
	}
	pinned1, err := e.s.PinPost(t.Context(), posts[1].ID, true)
	if err != nil || !pinned1.Pinned {
		t.Fatalf("pin p01 failed: %+v %v", pinned1, err)
	}
	now = now.Add(time.Second)
	if _, err := e.s.PinPost(t.Context(), betaPost.ID, true); err != nil {
		t.Fatalf("pin betaPost failed: %v", err)
	}

	// Default read puts pinned posts first (most recently pinned first), with lossless pagination across all 26 posts.
	page1 := boardRead(t, e, jd.Claim, "api", "worker", "", nil)
	if len(page1) != 20 {
		t.Fatalf("expected 20 posts on page 1, got %d", len(page1))
	}
	if page1[0].ID != betaPost.ID || page1[1].ID != posts[1].ID || page1[2].ID != posts[0].ID {
		t.Fatalf("pinned order mismatch: %s, %s, %s", page1[0].ID, page1[1].ID, page1[2].ID)
	}
	if !page1[0].Pinned || !page1[1].Pinned || !page1[2].Pinned || page1[3].Pinned {
		t.Fatalf("pinned flags mismatch on page 1")
	}
	page2 := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Before: page1[19].NextBefore})
	if len(page2) != 6 || page2[5].NextBefore != "" {
		t.Fatalf("expected 6 posts on page 2, got %d (cursor %q)", len(page2), page2[len(page2)-1].NextBefore)
	}
	seen := map[string]bool{}
	for _, post := range append(page1, page2...) {
		if seen[post.ID] {
			t.Fatalf("duplicate post across pagination: %s", post.ID)
		}
		seen[post.ID] = true
	}
	if len(seen) != 26 {
		t.Fatalf("expected 26 unique posts across pagination, got %d", len(seen))
	}

	// Verify pinned posts returned by default read are archived in board_reads.
	reads := archivedBoardReads(t, e.root)
	if len(reads) < 2 || len(reads[len(reads)-2].PostIDs) != 20 || reads[len(reads)-2].PostIDs[0] != betaPost.ID {
		t.Fatalf("pinned posts must be recorded in board_reads: %+v", reads)
	}

	// sort="newest" keeps strict chronological order (betaPost is newest, then p24..p06).
	newest := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Sort: p.BoardSortNewest, Limit: 3})
	if len(newest) != 3 || newest[0].ID != betaPost.ID || newest[1].ID != posts[24].ID || newest[2].ID != posts[23].ID {
		t.Fatalf("strict newest order mismatch: %+v", newest)
	}

	// pinned=true returns only pinned posts, and rejects an unpinned cursor.
	pinnedOnly := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Pinned: true})
	if len(pinnedOnly) != 3 || pinnedOnly[0].ID != betaPost.ID || pinnedOnly[1].ID != posts[1].ID || pinnedOnly[2].ID != posts[0].ID {
		t.Fatalf("pinned filter mismatch: %+v", pinnedOnly)
	}
	if _, err := e.s.Board(t.Context(), jd.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{Pinned: true, Before: posts[24].ID}}); err == nil {
		t.Fatal("unpinned cursor must fail with pinned=true")
	}

	// pinned=true + sort="quoted" orders pinned posts by visible quote count desc.
	boardPost(t, e, jd.Claim, "api", "worker", "qc", "cite p00", posts[0].ID)
	pq := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Pinned: true, Sort: p.BoardSortQuoted})
	if len(pq) != 3 || pq[0].ID != posts[0].ID || pq[0].QuoteCount != 1 {
		t.Fatalf("pinned+quoted mismatch: %+v", pq)
	}

	// Server restart preserves pin state.
	sRestart, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	sRestart.now = func() time.Time { return now }
	// After removing beta, betaPost is filtered cleanly with no error or leak.
	webPosts, err := sRestart.Posts(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(webPosts) != 26 || webPosts[0].ID != posts[1].ID || !webPosts[0].Pinned || webPosts[1].ID != posts[0].ID || !webPosts[1].Pinned {
		t.Fatalf("web posts after restart and project removal mismatch: len=%d first=%+v", len(webPosts), webPosts[0])
	}
	for _, wp := range webPosts {
		if wp.Project == "beta" {
			t.Fatalf("removed project pinned post leaked to web: %+v", wp)
		}
	}
	// Pinning/unpinning an unhosted post returns os.ErrNotExist identically to a missing post.
	_, missingErr := sRestart.PinPost(t.Context(), "no-such-post", true)
	_, hiddenErr := sRestart.PinPost(t.Context(), betaPost.ID, false)
	if !errors.Is(missingErr, os.ErrNotExist) || !errors.Is(hiddenErr, os.ErrNotExist) || hiddenErr.Error() != missingErr.Error() {
		t.Fatalf("missing vs hidden pin errors must match os.ErrNotExist: %v / %v", missingErr, hiddenErr)
	}
	// Invalid ID fails clearly.
	if _, err := sRestart.PinPost(t.Context(), "bad id", true); err == nil {
		t.Fatal("invalid id must fail PinPost")
	}

	// Unpinning p01 clears it and keeps p00 pinned.
	unpinned, err := sRestart.PinPost(t.Context(), posts[1].ID, false)
	if err != nil || unpinned.Pinned || unpinned.PinnedAt != "" {
		t.Fatalf("unpin failed: %+v %v", unpinned, err)
	}
	e.s = sRestart
	observeTeamSnapshot(t, e, jd.Claim, teamSnapshotWith(p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}))
	afterUnpin := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Pinned: true})
	if len(afterUnpin) != 1 || afterUnpin[0].ID != posts[0].ID {
		t.Fatalf("expected only p00 pinned after unpin, got %+v", afterUnpin)
	}
}

func TestBoardPinFailurePathsPreserveData(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	post := boardPost(t, e, j.Claim, "api", "worker", "p1", "important pitfall")

	// Replace board_pins.json with a directory to force persistence failure.
	pinsPath := filepath.Join(e.root, "board_pins.json")
	if err := os.Mkdir(pinsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.PinPost(t.Context(), post.ID, true); err == nil {
		t.Fatal("expected persistence error when board_pins.json is a directory")
	}
	// Remove the obstructing directory and confirm existing board post is intact.
	if err := os.Remove(pinsPath); err != nil {
		t.Fatal(err)
	}
	posts, err := e.s.Posts(t.Context(), "")
	if err != nil || len(posts) != 1 || posts[0].ID != post.ID || posts[0].Text != "important pitfall" || posts[0].Pinned {
		t.Fatalf("existing board data corrupted after failed pin: %+v %v", posts, err)
	}

	// Corrupt JSON in board_pins.json surfaces an explicit error instead of silently dropping pins.
	if err := os.WriteFile(pinsPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Posts(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "parse board pins") {
		t.Fatalf("expected parse error for corrupt board_pins.json, got %v", err)
	}
	if _, err := e.s.PinPost(t.Context(), post.ID, true); err == nil || !strings.Contains(err.Error(), "parse board pins") {
		t.Fatalf("expected parse error on PinPost with corrupt file, got %v", err)
	}
}

func TestBoardPinHTTPAuthAndContract(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	j := claimFor(t, e, "demo")
	post := boardPost(t, e, j.Claim, "api", "worker", "p1", "pin me")

	desk, err := connector.New(e.s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	e.s.EnableConsoleLogin()
	h := e.s.Handler("runner-secret", "admin", "pw", desk)
	doReq := func(method, path, body, ct, secFetch string, auth bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if secFetch != "" {
			req.Header.Set("Sec-Fetch-Site", secFetch)
		}
		if auth {
			req.SetBasicAuth("admin", "pw")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// Unauthenticated request rejected with 401.
	if w := doReq("POST", "/api/posts/pin", fmt.Sprintf(`{"id":%q,"pinned":true}`, post.ID), "application/json", "same-origin", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated pin status: %d (%s)", w.Code, w.Body.String())
	}
	// Runner Bearer token is also rejected with 401 on admin pin route.
	bearerReq := httptest.NewRequest("POST", "/api/posts/pin", bytes.NewBufferString(fmt.Sprintf(`{"id":%q,"pinned":true}`, post.ID)))
	bearerReq.Header.Set("Content-Type", "application/json")
	bearerReq.Header.Set("Authorization", "Bearer runner-secret")
	bw := httptest.NewRecorder()
	h.ServeHTTP(bw, bearerReq)
	if bw.Code != http.StatusUnauthorized {
		t.Fatalf("runner bearer pin status: %d (%s)", bw.Code, bw.Body.String())
	}
	// Cross-site request rejected with 403.
	if w := doReq("POST", "/api/posts/pin", fmt.Sprintf(`{"id":%q,"pinned":true}`, post.ID), "application/json", "cross-site", true); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site pin status: %d (%s)", w.Code, w.Body.String())
	}
	// Non-JSON rejected with 415.
	if w := doReq("POST", "/api/posts/pin", "id=p1&pinned=true", "application/x-www-form-urlencoded", "same-origin", true); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-json pin status: %d (%s)", w.Code, w.Body.String())
	}
	// Wrong method returns 405 Allow: POST.
	if w := doReq("GET", "/api/posts/pin", "", "", "same-origin", true); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
		t.Fatalf("GET pin status: %d allow=%q", w.Code, w.Header().Get("Allow"))
	}
	// Malformed bodies / missing pinned / unknown field / invalid ID return 400.
	for _, body := range []string{
		`{`,
		fmt.Sprintf(`{"id":%q}`, post.ID),
		fmt.Sprintf(`{"id":%q,"pinned":true,"extra":1}`, post.ID),
		`{"id":"bad id","pinned":true}`,
		fmt.Sprintf(`{"id":%q,"pinned":true} trailing`, post.ID),
	} {
		if w := doReq("POST", "/api/posts/pin", body, "application/json", "same-origin", true); w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d (%s)", body, w.Code, w.Body.String())
		}
	}
	// Missing post returns 404.
	if w := doReq("POST", "/api/posts/pin", `{"id":"missing","pinned":true}`, "application/json", "same-origin", true); w.Code != http.StatusNotFound {
		t.Fatalf("missing pin status: %d (%s)", w.Code, w.Body.String())
	}

	// Valid pin succeeds and persists in GET /api/posts.
	w := doReq("POST", "/api/posts/pin", fmt.Sprintf(`{"id":%q,"pinned":true}`, post.ID), "application/json", "same-origin", true)
	if w.Code != http.StatusOK {
		t.Fatalf("valid pin status: %d (%s)", w.Code, w.Body.String())
	}
	var pinResp struct {
		Post p.Post `json:"post"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pinResp); err != nil || !pinResp.Post.Pinned || pinResp.Post.ID != post.ID || pinResp.Post.PinnedAt == "" {
		t.Fatalf("unexpected pin response: %s (%v)", w.Body.String(), err)
	}
	// GET /api/posts reflects pinned=true.
	gw := doReq("GET", "/api/posts", "", "", "", true)
	if gw.Code != http.StatusOK || !strings.Contains(gw.Body.String(), `"pinned":true`) {
		t.Fatalf("GET /api/posts missing pinned post: %d %s", gw.Code, gw.Body.String())
	}

	// Valid unpin clears pin state.
	uw := doReq("POST", "/api/posts/pin", fmt.Sprintf(`{"id":%q,"pinned":false}`, post.ID), "application/json", "same-origin", true)
	if uw.Code != http.StatusOK {
		t.Fatalf("valid unpin status: %d (%s)", uw.Code, uw.Body.String())
	}
	var unpinResp struct {
		Post p.Post `json:"post"`
	}
	if err := json.Unmarshal(uw.Body.Bytes(), &unpinResp); err != nil || unpinResp.Post.Pinned || unpinResp.Post.PinnedAt != "" {
		t.Fatalf("unexpected unpin response: %s (%v)", uw.Body.String(), err)
	}
}
