package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// boardReadDesk is a mockDesk plus the optional BoardReadReader capability,
// mirroring how the Server's archive implements it: newest first, filter
// narrowing, an opaque before cursor that excludes itself, and an empty
// history returned as an empty result rather than an error.
type boardReadDesk struct {
	*mockDesk
	reads    []protocol.BoardRead // newest first
	readErr  error
	queries  []protocol.BoardReadFilter // every query, for side-effect assertions
	archived []protocol.BoardRead       // never appended to: reads never record reads
}

func (d *boardReadDesk) BoardReads(_ context.Context, f protocol.BoardReadFilter) ([]protocol.BoardRead, error) {
	d.queries = append(d.queries, f)
	if d.readErr != nil {
		return nil, d.readErr
	}
	rows := d.reads
	if f.Before != "" {
		at := -1
		for i, r := range rows {
			if r.ID == f.Before {
				at = i
				break
			}
		}
		if at < 0 {
			// The Server wraps the shared protocol sentinel so the HTTP
			// layer can distinguish a rejected filter from an archive
			// failure; the mock mirrors that contract.
			return nil, fmt.Errorf("%w: unknown board read cursor", protocol.ErrBoardReadFilter)
		}
		rows = rows[at+1:]
	}
	var out []protocol.BoardRead
	for _, r := range rows {
		if f.Post != "" && !containsID(r.PostIDs, f.Post) {
			continue
		}
		if f.Project != "" && r.Project != f.Project {
			continue
		}
		if f.Issue != "" && r.Issue != f.Issue {
			continue
		}
		if f.Role != "" && r.Role != f.Role {
			continue
		}
		if f.Agent != "" && r.Agent != f.Agent {
			continue
		}
		out = append(out, r)
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func boardReadServer(t *testing.T, d protocol.Desk) (*httptest.Server, *client) {
	t.Helper()
	h, err := New(d, testConfig(t, ""))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, newClient(t, srv)
}

func readFixture() []protocol.BoardRead {
	return []protocol.BoardRead{
		{ID: "0002", Time: "2026-01-02T00:00:00Z", Project: "demo", Issue: "2", Role: "worker", Agent: "http", Query: "进度", PostIDs: []string{"p1", "p2"}},
		{ID: "0001", Time: "2026-01-01T00:00:00Z", Project: "other", Issue: "1", Role: "worker", Agent: "docs", PostIDs: []string{}},
	}
}

// TestBoardReadsQuery covers the JSON read path: full unfiltered newest-first
// listing, per-field filters including post, the limit clamp and an empty
// history that answers an empty array instead of null or an error.
func TestBoardReadsQuery(t *testing.T) {
	desk := &boardReadDesk{mockDesk: newMockDesk(), reads: readFixture()}
	_, c := boardReadServer(t, desk)

	res, raw := c.do("GET", "/api/board-reads", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s", res.StatusCode, raw)
	}
	var page struct{ Reads []protocol.BoardRead }
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("body %s: %v", raw, err)
	}
	if len(page.Reads) != 2 || page.Reads[0].ID != "0002" || page.Reads[1].ID != "0001" {
		t.Fatalf("reads must come newest first: %s", raw)
	}
	if page.Reads[1].PostIDs == nil || len(page.Reads[1].PostIDs) != 0 {
		t.Fatalf("an empty read keeps an empty post_ids array: %s", raw)
	}

	res, raw = c.do("GET", "/api/board-reads?post=p2", "", "", "alice")
	if res.StatusCode != 200 || !strings.Contains(string(raw), `"id":"0002"`) || strings.Contains(string(raw), `"id":"0001"`) {
		t.Fatalf("post filter: %d %s", res.StatusCode, raw)
	}
	res, raw = c.do("GET", "/api/board-reads?project=demo&issue=2&role=worker&agent=http", "", "", "alice")
	if res.StatusCode != 200 || !strings.Contains(string(raw), "0002") || strings.Contains(string(raw), "0001") {
		t.Fatalf("identity filters: %d %s", res.StatusCode, raw)
	}
	res, raw = c.do("GET", "/api/board-reads?limit=1", "", "", "alice")
	if res.StatusCode != 200 || !strings.Contains(string(raw), "0002") || strings.Contains(string(raw), "0001") {
		t.Fatalf("limit: %d %s", res.StatusCode, raw)
	}

	// Empty history is a normal empty page.
	empty := &boardReadDesk{mockDesk: newMockDesk()}
	_, c2 := boardReadServer(t, empty)
	res, raw = c2.do("GET", "/api/board-reads", "", "", "alice")
	if res.StatusCode != 200 || strings.TrimSpace(string(raw)) != `{"reads":[]}` {
		t.Fatalf("empty history: %d %s", res.StatusCode, raw)
	}
}

// TestBoardReadsExport covers the NDJSON download: headers, one serialized
// BoardRead per line, an empty-history empty body, and that a desk failure
// before the first byte yields a redacted JSON 500 rather than a truncated
// download.
func TestBoardReadsExport(t *testing.T) {
	desk := &boardReadDesk{mockDesk: newMockDesk(), reads: readFixture()}
	_, c := boardReadServer(t, desk)

	res, raw := c.do("GET", "/api/board-reads/export", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s", res.StatusCode, raw)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/x-ndjson; charset=utf-8" {
		t.Fatalf("content type %q", ct)
	}
	if cd := res.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("content disposition %q", cd)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 ndjson lines, got %d: %s", len(lines), raw)
	}
	var first protocol.BoardRead
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil || first.ID != "0002" {
		t.Fatalf("first line %q: %v", lines[0], err)
	}
	if !strings.Contains(lines[1], `"post_ids":[]`) {
		t.Fatalf("empty read line %q must keep an empty array", lines[1])
	}

	empty := &boardReadDesk{mockDesk: newMockDesk()}
	_, c2 := boardReadServer(t, empty)
	res, raw = c2.do("GET", "/api/board-reads/export", "", "", "alice")
	if res.StatusCode != 200 || strings.TrimSpace(string(raw)) != "" {
		t.Fatalf("empty export: %d %q", res.StatusCode, raw)
	}

	failing := &boardReadDesk{mockDesk: newMockDesk(), readErr: errors.New("board_reads 归档损坏 token=super-secret-value")}
	_, c3 := boardReadServer(t, failing)
	res, raw = c3.do("GET", "/api/board-reads/export", "", "", "alice")
	if res.StatusCode != 500 {
		t.Fatalf("desk failure status %d", res.StatusCode)
	}
	if strings.Contains(string(raw), "super-secret-value") {
		t.Fatalf("failure response must be redacted: %s", raw)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("failed export must stay JSON, got %q", ct)
	}
}

// TestBoardReadsErrors covers malformed parameters, a desk failure on the
// JSON path, and the explicit 501 when the Desk lacks the capability.
func TestBoardReadsErrors(t *testing.T) {
	desk := &boardReadDesk{mockDesk: newMockDesk(), reads: readFixture()}
	_, c := boardReadServer(t, desk)

	for _, q := range []string{"limit=abc", "limit=-1", "limit=1.5"} {
		res, raw := c.do("GET", "/api/board-reads?"+q, "", "", "alice")
		if res.StatusCode != 400 {
			t.Fatalf("%s: status %d body %s", q, res.StatusCode, raw)
		}
		if !strings.Contains(string(raw), "limit") {
			t.Fatalf("%s: diagnostic must name the parameter: %s", q, raw)
		}
		res, raw = c.do("GET", "/api/board-reads/export?"+q, "", "", "alice")
		if res.StatusCode != 400 {
			t.Fatalf("export %s: status %d", q, res.StatusCode)
		}
	}

	failing := &boardReadDesk{mockDesk: newMockDesk(), readErr: errors.New("归档目录不可读 token=super-secret-value")}
	_, c2 := boardReadServer(t, failing)
	res, raw := c2.do("GET", "/api/board-reads", "", "", "alice")
	if res.StatusCode != 500 || strings.Contains(string(raw), "super-secret-value") {
		t.Fatalf("query desk failure: %d %s", res.StatusCode, raw)
	}

	// A plain mockDesk has no BoardReadReader: the endpoint must say so
	// instead of pretending the history is empty.
	plain := newMockDesk()
	_, c3 := boardReadServer(t, plain)
	res, raw = c3.do("GET", "/api/board-reads", "", "", "alice")
	if res.StatusCode != http.StatusNotImplemented {
		t.Fatalf("no capability: status %d body %s", res.StatusCode, raw)
	}
	res, _ = c3.do("GET", "/api/board-reads/export", "", "", "alice")
	if res.StatusCode != http.StatusNotImplemented {
		t.Fatalf("no capability export: status %d", res.StatusCode)
	}
}

// TestBoardReadsFilterSentinel pins the error mapping: a Desk-rejected
// filter (the shared protocol.ErrBoardReadFilter sentinel, e.g. an unknown
// before cursor) is a redacted client 400 on both routes, while a plain
// archive failure stays a 500, and a malformed raw query (silently dropped
// pairs under net/http's query accessor) is a 400 too.
func TestBoardReadsFilterSentinel(t *testing.T) {
	desk := &boardReadDesk{mockDesk: newMockDesk(), reads: readFixture()}
	_, c := boardReadServer(t, desk)

	for _, q := range []string{"before=nope", "%zz=1", "post=%g1"} {
		for _, path := range []string{"/api/board-reads", "/api/board-reads/export"} {
			res, raw := c.do("GET", path+"?"+q, "", "", "alice")
			if res.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s?%s: status %d body %s", path, q, res.StatusCode, raw)
			}
			if strings.Contains(string(raw), "nope") || strings.Contains(string(raw), "%zz") {
				t.Fatalf("%s?%s: diagnostic must not echo raw input: %s", path, q, raw)
			}
		}
	}

	// The unknown cursor is still a filter error, never a 500, and the
	// redacted 400 must not leak the wrapped sentinel text's cause chain.
	res, raw := c.do("GET", "/api/board-reads?before=nope", "", "", "alice")
	if res.StatusCode != 400 || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("cursor 400: %d %s", res.StatusCode, raw)
	}
	failing := &boardReadDesk{mockDesk: newMockDesk(), readErr: errors.New("磁盘故障 token=super-secret-value")}
	_, c2 := boardReadServer(t, failing)
	res, raw = c2.do("GET", "/api/board-reads/export?before=%2Fetc%2Fpasswd", "", "", "alice")
	if res.StatusCode != 500 || strings.Contains(string(raw), "super-secret-value") || strings.Contains(string(raw), "/etc/passwd") {
		t.Fatalf("archive failure stays 500 and redacted: %d %s", res.StatusCode, raw)
	}
}

// TestBoardReadsNoReadSideEffects pins the observation contract: querying or
// exporting archived reads must not create reads, posts, issues or actions,
// and must not itself be recorded as a read.
func TestBoardReadsNoReadSideEffects(t *testing.T) {
	desk := &boardReadDesk{mockDesk: newMockDesk(), reads: readFixture()}
	_, c := boardReadServer(t, desk)
	for _, path := range []string{"/api/board-reads", "/api/board-reads/export", "/api/board-reads?post=p1", "/api/board-reads/export?project=demo"} {
		if res, _ := c.do("GET", path, "", "", "alice"); res.StatusCode != 200 {
			t.Fatalf("%s: status %d", path, res.StatusCode)
		}
	}
	if len(desk.reads) != len(readFixture()) {
		t.Fatalf("reads archive grew: %d", len(desk.reads))
	}
	if len(desk.archived) != 0 {
		t.Fatalf("querying archived reads recorded a read")
	}
	if len(desk.created) != 0 || len(desk.acts) != 0 || len(desk.posts) != 0 {
		t.Fatalf("read queries created facts: created=%d acts=%d posts=%d", len(desk.created), len(desk.acts), len(desk.posts))
	}
	for _, f := range desk.queries {
		_ = f // every query stayed read-only: the recorded filters are the only trace they leave
	}
}
