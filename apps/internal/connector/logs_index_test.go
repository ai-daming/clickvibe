package connector

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// logIndexDesk is an opt-in extended Desk used to exercise the index,
// search, export, locate and index-operation HTTP wiring without
// changing the legacy mockDesk fallback tests.
type logIndexDesk struct {
	*mockDesk
	touched    []string
	pageFn     func(context.Context, protocol.LogQuery) (protocol.LogPage, error)
	searchFn   func(context.Context, protocol.LogQuery) (protocol.LogPage, error)
	locateFn   func(context.Context, protocol.LogOriginalRef) (protocol.LogOriginal, error)
	exportFn   func(context.Context, protocol.LogQuery) (protocol.LogExport, error)
	manifestFn func(context.Context, protocol.LogQuery) (protocol.LogExportManifest, error)
	openFn     func(context.Context, protocol.LogOriginalRef) (protocol.LogOriginalStream, error)
	rebuildFn  func(context.Context) (protocol.LogIndexStatus, error)
	status     protocol.LogIndexStatus
}

func newLogIndexDesk() *logIndexDesk {
	return &logIndexDesk{mockDesk: newMockDesk()}
}

func (d *logIndexDesk) touch(what string) { d.touched = append(d.touched, what) }

func (d *logIndexDesk) LogsQuery(ctx context.Context, q protocol.LogQuery) ([]protocol.Event, error) {
	d.touch("legacy")
	return d.mockDesk.LogsQuery(ctx, q)
}

func (d *logIndexDesk) LogsPage(ctx context.Context, q protocol.LogQuery) (protocol.LogPage, error) {
	d.touch("page")
	if d.pageFn == nil {
		return protocol.LogPage{}, errors.New("unexpected LogsPage")
	}
	return d.pageFn(ctx, q)
}

func (d *logIndexDesk) SearchLogs(ctx context.Context, q protocol.LogQuery) (protocol.LogPage, error) {
	d.touch("search")
	if d.searchFn == nil {
		return d.LogsPage(ctx, q)
	}
	return d.searchFn(ctx, q)
}

func (d *logIndexDesk) LocateLogOriginal(ctx context.Context, ref protocol.LogOriginalRef) (protocol.LogOriginal, error) {
	d.touch("locate")
	if d.locateFn == nil {
		return protocol.LogOriginal{}, os.ErrNotExist
	}
	return d.locateFn(ctx, ref)
}

func (d *logIndexDesk) ExportLogs(ctx context.Context, q protocol.LogQuery) (protocol.LogExport, error) {
	d.touch("export")
	if d.exportFn == nil {
		return protocol.LogExport{}, errors.New("unexpected ExportLogs")
	}
	return d.exportFn(ctx, q)
}

func (d *logIndexDesk) ExportManifest(ctx context.Context, q protocol.LogQuery) (protocol.LogExportManifest, error) {
	d.touch("manifest")
	if d.manifestFn == nil {
		return protocol.LogExportManifest{}, errors.New("unexpected ExportManifest")
	}
	return d.manifestFn(ctx, q)
}

func (d *logIndexDesk) OpenLogOriginal(ctx context.Context, ref protocol.LogOriginalRef) (protocol.LogOriginalStream, error) {
	d.touch("open")
	if d.openFn == nil {
		return protocol.LogOriginalStream{}, errors.New("unexpected OpenLogOriginal")
	}
	return d.openFn(ctx, ref)
}

func (d *logIndexDesk) RebuildLogIndex(ctx context.Context) (protocol.LogIndexStatus, error) {
	d.touch("rebuild")
	if d.rebuildFn == nil {
		return protocol.LogIndexStatus{}, errors.New("unexpected RebuildLogIndex")
	}
	return d.rebuildFn(ctx)
}

func (d *logIndexDesk) LogIndexStatus(ctx context.Context) protocol.LogIndexStatus {
	d.touch("status")
	return d.status
}

func indexTestServer(t *testing.T, d *logIndexDesk) (*httptest.Server, *client) {
	t.Helper()
	h, err := New(d, testConfig(t, ""))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, newClient(t, srv)
}

func logTestDigest() string { return strings.Repeat("a", 64) }

func logPageFixture() protocol.LogPage {
	base := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	digest := logTestDigest()
	return protocol.LogPage{
		Events: []protocol.LogItem{
			{
				Event:       protocol.Event{Project: "demo", Issue: "opaque", ID: "e1", Time: base.Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "model_out", Session: "s1", Profile: &protocol.Profile{ID: "prof1"}},
				Summary:     "preview needle",
				TextOmitted: true,
				Origin:      &protocol.LogOrigin{Storage: "segment", Phase: "compressed", Segment: "seg-000002.json.zst"},
			},
			{
				Event:   protocol.Event{Project: "demo", Issue: "opaque", ID: "e2", Time: base.Add(time.Second).Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "artifact", To: digest, Text: "delivery/a.txt"},
				Summary: "published",
				Origin:  &protocol.LogOrigin{Storage: "artifact", Phase: "online", Digest: digest, Path: "delivery/a.txt", Size: 10, DownloadURL: protocol.LogArtifactURL("demo", "opaque", digest)},
				Attachments: []protocol.LogAttachment{{
					Digest: digest, Kind: "artifact", Path: "delivery/a.txt", Size: 10,
					DownloadURL: protocol.LogArtifactURL("demo", "opaque", digest),
				}},
			},
		},
		NextCursor: "next-page",
		Coverage:   protocol.LogCoverage{Snapshot: "snap-1", Through: base.Add(time.Minute)},
		Complete:   false,
		Incomplete: []protocol.LogGap{{Scope: "issue:demo/opaque", Reason: "部分归档尚未索引"}},
	}
}

func decodeTestJSON(t *testing.T, raw []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

// TestLogsIndexPageWiring: an explicit index request page=1 triggers the
// index reader, returns the page envelope with omitted-body metadata and
// a locator, and never touches the legacy full-body scan.
func TestLogsIndexPageWiring(t *testing.T) {
	t.Parallel()
	d := newLogIndexDesk()
	var gotQ protocol.LogQuery
	d.pageFn = func(_ context.Context, q protocol.LogQuery) (protocol.LogPage, error) {
		gotQ = q
		return logPageFixture(), nil
	}
	_, c := indexTestServer(t, d)
	until := time.Date(2025, 3, 2, 0, 0, 0, 0, time.UTC)
	res, raw := c.do("GET", "/api/logs?project=demo&issue=opaque&page=1&limit=2&until="+until.Format(time.RFC3339Nano), "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("index page: %d %s", res.StatusCode, raw)
	}
	if gotQ.Page != 1 || gotQ.Limit != 2 || !gotQ.Until.Equal(until) || gotQ.Project != "demo" || gotQ.Issue != "opaque" {
		t.Fatalf("index query not passed through: %+v", gotQ)
	}
	if len(d.touched) != 1 || d.touched[0] != "page" {
		t.Fatalf("explicit index page must use only LogsPage, got %v", d.touched)
	}
	var page protocol.LogPage
	decodeTestJSON(t, raw, &page)
	if len(page.Events) != 2 || page.NextCursor != "next-page" ||
		page.Coverage.Snapshot != "snap-1" || page.Coverage.Through.IsZero() ||
		page.Complete || len(page.Incomplete) != 1 {
		t.Fatalf("page envelope changed: %+v", page)
	}
	first := page.Events[0]
	if first.ID != "e1" || first.Kind != "model_out" || first.Text != "" || !first.TextOmitted ||
		first.Summary != "preview needle" || first.Origin == nil || first.Origin.Storage != "segment" || first.Origin.Segment != "seg-000002.json.zst" {
		t.Fatalf("list item must be metadata/summary with explicit omitted text: %+v", first)
	}
	second := page.Events[1]
	if second.Profile != nil && second.Profile.ID != "" || second.Candidate != "" || len(second.Attachments) != 1 || second.Attachments[0].Digest != logTestDigest() {
		t.Fatalf("second item attachments: %+v", second)
	}
}

// TestLogsLegacyFormsPreserved: requests with only old parameters
// (including limit) keep the legacy full-body JSON/NDJSON and never call
// the index reader.
func TestLogsLegacyFormsPreserved(t *testing.T) {
	t.Parallel()
	d := newLogIndexDesk()
	base := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	d.events = []protocol.Event{
		{Project: "demo", ID: "x1", Time: base.Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "command", Text: "full legacy body", Session: "s1"},
		{Project: "demo", ID: "x2", Time: base.Add(time.Second).Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "command", Text: "newest legacy body", Session: "s1"},
	}
	_, c := indexTestServer(t, d)
	res, raw := c.do("GET", "/api/logs?project=demo&issue=&kind=command&limit=1", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("legacy logs with limit: %d %s", res.StatusCode, raw)
	}
	var shape map[string]json.RawMessage
	decodeTestJSON(t, raw, &shape)
	if _, ok := shape["coverage"]; ok {
		t.Fatalf("legacy response must not grow index fields: %s", raw)
	}
	var legacy struct {
		Events []protocol.Event `json:"events"`
	}
	decodeTestJSON(t, raw, &legacy)
	if len(legacy.Events) != 1 || legacy.Events[0].ID != "x2" || legacy.Events[0].Text != "newest legacy body" {
		t.Fatalf("legacy limit must return newest full body: %+v", legacy.Events)
	}
	if len(d.touched) != 1 || d.touched[0] != "legacy" {
		t.Fatalf("legacy old request form must use LogsQuery, got %v", d.touched)
	}

	d.touched = nil
	res, raw = c.do("GET", "/api/logs/export?project=demo&issue=&limit=1", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("legacy export: %d %s", res.StatusCode, raw)
	}
	if res.Header.Get("X-ClickVibe-Logs-Mode") != "" {
		t.Fatalf("legacy export must not claim index mode: %q", res.Header.Get("X-ClickVibe-Logs-Mode"))
	}
	var exported protocol.Event
	if err := json.Unmarshal(bytes.TrimSpace(raw), &exported); err != nil {
		t.Fatalf("legacy export NDJSON: %v %s", err, raw)
	}
	if exported.ID != "x2" || exported.Text != "newest legacy body" {
		t.Fatalf("legacy export body changed: %+v", exported)
	}
	if len(d.touched) != 1 || d.touched[0] != "legacy" {
		t.Fatalf("legacy export must use LogsQuery, got %v", d.touched)
	}
}

// TestLogsSearchCanceledIsExplicitIncomplete: a canceled body search that
// produced a scoped gap returns that incomplete page (never complete),
// while a bare cancellation maps to the distinct canceled status.
func TestLogsSearchCanceledIsExplicitIncomplete(t *testing.T) {
	t.Parallel()
	d := newLogIndexDesk()
	base := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	d.searchFn = func(_ context.Context, q protocol.LogQuery) (protocol.LogPage, error) {
		if q.Text != "needle" {
			t.Fatalf("search term lost: %+v", q)
		}
		return protocol.LogPage{
			Events:     []protocol.LogItem{{Event: protocol.Event{Project: "demo", Issue: "opaque", ID: "hit1", Time: base.Format(time.RFC3339Nano), Kind: "command"}, Summary: "needle in body", TextOmitted: true, Origin: &protocol.LogOrigin{Storage: "segment", Segment: "seg-000001.json.zst"}}},
			Coverage:   protocol.LogCoverage{Snapshot: "snap-search", Through: base},
			Complete:   false,
			Incomplete: []protocol.LogGap{{Scope: "search", Reason: "搜索已取消"}},
		}, context.Canceled
	}
	_, c := indexTestServer(t, d)
	res, raw := c.do("GET", "/api/logs?project=demo&issue=opaque&q=needle", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("canceled search with explicit gap must return its incomplete page, got %d %s", res.StatusCode, raw)
	}
	var page protocol.LogPage
	decodeTestJSON(t, raw, &page)
	if page.Complete || len(page.Incomplete) != 1 || page.Incomplete[0].Scope != "search" || page.Incomplete[0].Reason != "搜索已取消" {
		t.Fatalf("canceled search must stay explicitly incomplete: %+v", page)
	}
	if len(page.Events) != 1 || page.Events[0].ID != "hit1" || page.Events[0].Summary != "needle in body" {
		t.Fatalf("partial search hits changed: %+v", page.Events)
	}
	if len(d.touched) != 1 || d.touched[0] != "search" {
		t.Fatalf("search must use SearchLogs, got %v", d.touched)
	}

	// Without an explicit gap the cancellation is a 499, never an empty
	// complete-looking result.
	d.searchFn = func(context.Context, protocol.LogQuery) (protocol.LogPage, error) {
		return protocol.LogPage{}, context.Canceled
	}
	res, raw = c.do("GET", "/api/logs?project=demo&issue=opaque&q=needle", "", "", "alice")
	if res.StatusCode != 499 {
		t.Fatalf("bare cancellation must be 499, got %d %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "取消") {
		t.Fatalf("cancellation diagnostic missing: %s", raw)
	}
}

// TestLogsIndexExportHeadersAndParity: index export streams the same
// full-body selection/order as ExportLogs with coverage and completeness
// headers, while manifest/bundle expose deduplicated originals.
func TestLogsIndexExportHeadersAndParity(t *testing.T) {
	t.Parallel()
	base := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	digest := logTestDigest()
	events := []protocol.Event{
		{Project: "demo", Issue: "opaque", ID: "e1", Time: base.Format(time.RFC3339Nano), Kind: "artifact", To: digest, Text: "delivery/a.txt"},
		{Project: "demo", Issue: "opaque", ID: "e2", Time: base.Add(time.Second).Format(time.RFC3339Nano), Kind: "artifact", To: digest, Text: "delivery/a.txt"},
	}
	res0 := protocol.LogExport{
		Events:     events,
		NextCursor: "older-1",
		Coverage:   protocol.LogCoverage{Snapshot: "snap-export", Through: base.Add(time.Minute)},
		Complete:   false,
		Incomplete: []protocol.LogGap{{Scope: "issue:demo/opaque", Reason: "部分分段不可读"}},
		Originals: []protocol.LogManifestOriginal{{
			Digest: digest, Kind: "artifact", Path: "delivery/a.txt", Project: "demo", Issue: "opaque",
			EventIDs: []string{"e1", "e2"}, DownloadURL: protocol.LogArtifactURL("demo", "opaque", digest),
		}},
	}
	d := newLogIndexDesk()
	var gotQ protocol.LogQuery
	d.exportFn = func(_ context.Context, q protocol.LogQuery) (protocol.LogExport, error) {
		gotQ = q
		return res0, nil
	}
	d.openFn = func(_ context.Context, ref protocol.LogOriginalRef) (protocol.LogOriginalStream, error) {
		if ref.Project != "demo" || ref.Issue != "opaque" || ref.Digest != digest {
			t.Fatalf("open ref lost scope: %+v", ref)
		}
		body := "verified-original-bytes"
		return protocol.LogOriginalStream{Ref: ref, Size: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	_, c := indexTestServer(t, d)

	res, raw := c.do("GET", "/api/logs/export?project=demo&issue=opaque&page=1&limit=2", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("index export: %d %s", res.StatusCode, raw)
	}
	if gotQ.Page != 1 || gotQ.Limit != 2 {
		t.Fatalf("export query lost page/limit: %+v", gotQ)
	}
	for k, want := range map[string]string{
		"Content-Type":                      "application/x-ndjson; charset=utf-8",
		"X-ClickVibe-Logs-Mode":             "index",
		"X-ClickVibe-Logs-Snapshot":         "snap-export",
		"X-ClickVibe-Logs-Complete":         "false",
		"X-ClickVibe-Logs-Next-Cursor":      "older-1",
		"X-ClickVibe-Logs-Incomplete":       "1",
		"X-ClickVibe-Logs-Coverage-Through": base.Add(time.Minute).UTC().Format(time.RFC3339Nano),
	} {
		if got := res.Header.Get(k); got != want {
			t.Fatalf("header %s = %q, want %q", k, got, want)
		}
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("index export lines = %d: %s", len(lines), raw)
	}
	for i, line := range lines {
		var e protocol.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("line %d NDJSON: %v", i, err)
		}
		if e.ID != events[i].ID || e.Text != events[i].Text {
			t.Fatalf("export line %d changed: %+v", i, e)
		}
	}
	if len(d.touched) != 1 || d.touched[0] != "export" {
		t.Fatalf("index export must use ExportLogs, got %v", d.touched)
	}

	// Manifest endpoint passes the exact manifest from the exporter.
	d.touched = nil
	wantManifest := protocol.LogManifestFromExport(res0)
	d.manifestFn = func(_ context.Context, q protocol.LogQuery) (protocol.LogExportManifest, error) {
		if q.Page != 1 || q.Limit != 2 {
			t.Fatalf("manifest query lost page/limit: %+v", q)
		}
		return wantManifest, nil
	}
	res, raw = c.do("GET", "/api/logs/export/manifest?project=demo&issue=opaque&page=1&limit=2", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("manifest: %d %s", res.StatusCode, raw)
	}
	var manifest protocol.LogExportManifest
	decodeTestJSON(t, raw, &manifest)
	if manifest.Coverage == nil || manifest.Coverage.Snapshot != "snap-export" || manifest.Complete ||
		len(manifest.Incomplete) != 1 || len(manifest.Events) != 2 || len(manifest.Originals) != 1 ||
		manifest.Originals[0].Digest != digest || len(manifest.Originals[0].EventIDs) != 2 {
		t.Fatalf("manifest content changed: %+v", manifest)
	}
	if len(d.touched) != 1 || d.touched[0] != "manifest" {
		t.Fatalf("manifest must use ExportManifest, got %v", d.touched)
	}

	// Bundle carries logs.ndjson, manifest.json and one deduplicated
	// original even though two events reference the same digest.
	d.touched = nil
	d.exportFn = func(context.Context, protocol.LogQuery) (protocol.LogExport, error) { return res0, nil }
	res, raw = c.do("GET", "/api/logs/export/bundle?project=demo&issue=opaque&page=1&limit=2", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("bundle: %d %s", res.StatusCode, raw)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/gzip" {
		t.Fatalf("bundle content type %q", ct)
	}
	files := readTarGz(t, raw)
	if _, ok := files["logs.ndjson"]; !ok {
		t.Fatalf("bundle misses logs.ndjson: %v", keysOf(files))
	}
	if b, ok := files["manifest.json"]; !ok {
		t.Fatalf("bundle misses manifest.json: %v", keysOf(files))
	} else {
		var m protocol.LogExportManifest
		decodeTestJSON(t, b, &m)
		if m.Coverage == nil || m.Coverage.Snapshot != "snap-export" || len(m.Originals) != 1 {
			t.Fatalf("bundle manifest: %+v", m)
		}
	}
	if string(files["originals/"+digest]) != "verified-original-bytes" {
		t.Fatalf("bundle original bytes: %q", files["originals/"+digest])
	}
	opens := 0
	for _, s := range d.touched {
		if s == "open" {
			opens++
		}
	}
	if opens != 1 {
		t.Fatalf("deduplicated original must be opened once, got %d (%v)", opens, d.touched)
	}
	bundleLines := strings.Split(strings.TrimSpace(string(files["logs.ndjson"])), "\n")
	if len(bundleLines) != 2 {
		t.Fatalf("bundle logs.ndjson lines = %d", len(bundleLines))
	}
}

func readTarGz(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("bundle gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	out := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("bundle tar: %v", err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("bundle entry %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = b
	}
	return out
}

func keysOf(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestLogsBundleOriginalFailureIsExplicit: a bad/missing original fails
// the bundle before any gzip/tar bytes are written, never as a silently
// shorter archive.
func TestLogsBundleOriginalFailureIsExplicit(t *testing.T) {
	t.Parallel()
	d := newLogIndexDesk()
	digest := logTestDigest()
	d.exportFn = func(context.Context, protocol.LogQuery) (protocol.LogExport, error) {
		return protocol.LogExport{
			Events:   []protocol.Event{{Project: "demo", Issue: "opaque", ID: "e1", Kind: "artifact", To: digest, Text: "delivery/a.txt"}},
			Coverage: protocol.LogCoverage{Snapshot: "snap-1"},
			Complete: true,
			Originals: []protocol.LogManifestOriginal{{
				Digest: digest, Kind: "artifact", Path: "delivery/a.txt", Project: "demo", Issue: "opaque",
			}},
		}, nil
	}
	d.openFn = func(context.Context, protocol.LogOriginalRef) (protocol.LogOriginalStream, error) {
		return protocol.LogOriginalStream{}, errors.New("原件校验失败: Authorization: Bearer SUPERSECRET")
	}
	_, c := indexTestServer(t, d)
	res, raw := c.do("GET", "/api/logs/export/bundle?project=demo&issue=opaque&page=1", "", "", "alice")
	if res.StatusCode != 500 {
		t.Fatalf("failed original must fail explicit 500, got %d %s", res.StatusCode, raw)
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("failure must be a JSON error, not a gzip containing a partial bundle: %q", ct)
	}
	if strings.Contains(string(raw), "SUPERSECRET") {
		t.Fatalf("diagnostic leaked a credential: %s", raw)
	}
	if !strings.Contains(string(raw), "原件校验失败") {
		t.Fatalf("diagnostic lost the bounded cause: %s", raw)
	}
}

// TestLogsEventLocateAndPermissions: the locate endpoint expands one
// event with origin/attachments; missing parameters are 400, missing or
// foreign events share one 404, and failures stay bounded/redacted.
func TestLogsEventLocateAndPermissions(t *testing.T) {
	t.Parallel()
	base := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	digest := logTestDigest()
	d := newLogIndexDesk()
	var gotRef protocol.LogOriginalRef
	d.locateFn = func(_ context.Context, ref protocol.LogOriginalRef) (protocol.LogOriginal, error) {
		gotRef = ref
		switch ref.ID {
		case "e1":
			return protocol.LogOriginal{
				Event:  protocol.Event{Project: "demo", Issue: "opaque", ID: "e1", Time: base.Format(time.RFC3339Nano), Kind: "artifact", To: digest, Text: "delivery/a.txt", ArtifactStatus: "online"},
				Origin: protocol.LogOrigin{Storage: "segment", Phase: "compressed", Segment: "seg-000003.json.zst", Size: 42},
				Attachments: []protocol.LogAttachment{{
					Digest: digest, Kind: "artifact", Path: "delivery/a.txt", Status: "online", Size: 42,
					DownloadURL: protocol.LogArtifactURL("demo", "opaque", digest),
				}},
			}, nil
		case "bad":
			return protocol.LogOriginal{}, errors.New("original segment 1 fails its digest; Authorization: Bearer SUPERSECRET")
		default:
			return protocol.LogOriginal{}, os.ErrNotExist
		}
	}
	_, c := indexTestServer(t, d)
	res, raw := c.do("GET", "/api/logs/event?project=demo&issue=opaque&id=e1", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("locate: %d %s", res.StatusCode, raw)
	}
	if gotRef.Project != "demo" || gotRef.Issue != "opaque" || gotRef.ID != "e1" {
		t.Fatalf("locate ref lost: %+v", gotRef)
	}
	var out protocol.LogOriginal
	decodeTestJSON(t, raw, &out)
	if out.Event.ID != "e1" || out.Event.Text != "delivery/a.txt" || out.Origin.Storage != "segment" ||
		out.Origin.Segment != "seg-000003.json.zst" || out.Origin.Size != 42 ||
		len(out.Attachments) != 1 || out.Attachments[0].Digest != digest {
		t.Fatalf("locate detail changed: %+v", out)
	}
	if len(d.touched) != 1 || d.touched[0] != "locate" {
		t.Fatalf("locate must use LocateLogOriginal, got %v", d.touched)
	}

	// Missing parameters: explicit 400 without echoing raw input.
	res, raw = c.do("GET", "/api/logs/event?project=demo&issue=opaque", "", "", "alice")
	if res.StatusCode != 400 || strings.Contains(string(raw), "opaque") {
		t.Fatalf("missing id must be 400 without echo: %d %s", res.StatusCode, raw)
	}

	// Foreign/missing share one generic 404 and leak no identity.
	res, raw = c.do("GET", "/api/logs/event?project=demo&issue=opaque&id=secret-id", "", "", "alice")
	if res.StatusCode != 404 || strings.Contains(string(raw), "secret-id") {
		t.Fatalf("missing event must be generic 404: %d %s", res.StatusCode, raw)
	}

	// Corrupt segment: explicit 500 with the redacted bounded cause.
	res, raw = c.do("GET", "/api/logs/event?project=demo&issue=opaque&id=bad", "", "", "alice")
	if res.StatusCode != 500 {
		t.Fatalf("corrupt original must be 500, got %d %s", res.StatusCode, raw)
	}
	if strings.Contains(string(raw), "SUPERSECRET") || !strings.Contains(string(raw), "fails its digest") {
		t.Fatalf("corrupt diagnostic must keep bounded cause and redact secret: %s", raw)
	}
}

// TestLogsLegacyLocateFallback: a Desk without the extended reader still
// locates an event through the legacy read, with attachments derived
// from the recorded artifact digest.
func TestLogsLegacyLocateFallback(t *testing.T) {
	t.Parallel()
	digest := logTestDigest()
	srv := newTestServer(t, func(d *mockDesk) {
		d.events = []protocol.Event{{
			Project: "demo", Issue: "opaque", ID: "a1", Time: time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
			Agent: "dev", Role: "worker", Kind: "artifact", To: digest, Text: "delivery/a.txt",
		}}
	}, "")
	client := newClient(t, srv)
	res, raw := client.do("GET", "/api/logs/event?project=demo&issue=opaque&id=a1", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("legacy locate: %d %s", res.StatusCode, raw)
	}
	var out protocol.LogOriginal
	decodeTestJSON(t, raw, &out)
	if out.Event.ID != "a1" || out.Event.Text != "delivery/a.txt" || len(out.Attachments) != 1 ||
		out.Attachments[0].Digest != digest || out.Attachments[0].DownloadURL != protocol.LogArtifactURL("demo", "opaque", digest) {
		t.Fatalf("legacy locate detail: %+v", out)
	}
	res, raw = client.do("GET", "/api/logs/event?project=demo&issue=opaque&id=nope", "", "", "alice")
	if res.StatusCode != 404 {
		t.Fatalf("legacy missing event: %d %s", res.StatusCode, raw)
	}
}

// TestLogsIndexErrorsAndFallback: malformed cursor and corrupt index
// failures are explicit; an older Desk falls back to legacy for metadata
// filters but never silently ignores a cursor/page/search.
func TestLogsIndexErrorsAndFallback(t *testing.T) {
	t.Parallel()
	d := newLogIndexDesk()
	d.pageFn = func(context.Context, protocol.LogQuery) (protocol.LogPage, error) {
		return protocol.LogPage{}, protocol.ErrLogCursor
	}
	_, c := indexTestServer(t, d)
	cursor := protocol.EncodeLogCursor(protocol.LogCursor{
		Snapshot: "s", At: time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano), ID: "e1",
	})
	res, raw := c.do("GET", "/api/logs?project=demo&cursor="+cursor, "", "", "alice")
	if res.StatusCode != 400 {
		t.Fatalf("cursor mismatch must be 400, got %d %s", res.StatusCode, raw)
	}
	if strings.Contains(string(raw), cursor) {
		t.Fatalf("cursor diagnostic echoed the raw token: %s", raw)
	}
	d.pageFn = func(context.Context, protocol.LogQuery) (protocol.LogPage, error) {
		return protocol.LogPage{}, errors.New("索引损坏: Authorization: Bearer SUPERSECRET")
	}
	res, raw = c.do("GET", "/api/logs?project=demo&page=1&limit=1", "", "", "alice")
	if res.StatusCode != 500 || strings.Contains(string(raw), "SUPERSECRET") || !strings.Contains(string(raw), "索引损坏") {
		t.Fatalf("corrupt index must be explicit redacted 500: %d %s", res.StatusCode, raw)
	}

	// Plain old Desk: metadata-only new filter falls back to legacy full
	// read; page/cursor/search cannot be silently ignored.
	srv := newTestServer(t, func(d *mockDesk) {
		d.events = []protocol.Event{{Project: "demo", ID: "old1", Time: "2025-03-01T10:00:00Z", Agent: "dev", Kind: "command", Text: "old body"}}
	}, "")
	old := newClient(t, srv)
	until := urlQueryValue("2025-03-02T00:00:00Z")
	res, raw = old.do("GET", "/api/logs?project=demo&issue=&until="+until, "", "", "alice")
	if res.StatusCode != 200 || !strings.Contains(string(raw), "old body") {
		t.Fatalf("old desk metadata filter fallback: %d %s", res.StatusCode, raw)
	}
	for _, path := range []string{
		"/api/logs?project=demo&page=1&limit=1",
		"/api/logs?project=demo&cursor=" + cursor,
		"/api/logs?project=demo&q=body",
		"/api/logs/export?project=demo&page=1&limit=1",
		"/api/logs/export/manifest?project=demo&page=1",
	} {
		res, raw = old.do("GET", path, "", "", "alice")
		if res.StatusCode != http.StatusNotImplemented || !strings.Contains(string(raw), "日志索引") {
			t.Fatalf("old desk index route %s must be explicit 501: %d %s", path, res.StatusCode, raw)
		}
	}
}

func urlQueryValue(s string) string {
	// time values contain ':' and '+', which are safe in this test's
	// query value context except for '+', so escape conservatively.
	return strings.ReplaceAll(s, "+", "%2B")
}

// TestLogsIndexStatusAndRebuild: the status/rebuild routes use the
// optional indexer, enforce the existing same-site JSON contract on the
// POST, and answer 501 when the deployment has no indexer.
func TestLogsIndexStatusAndRebuild(t *testing.T) {
	t.Parallel()
	base := time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	d := newLogIndexDesk()
	d.status = protocol.LogIndexStatus{State: "ready", Snapshot: "snap-1", Through: base, Diagnostic: ""}
	d.rebuildFn = func(context.Context) (protocol.LogIndexStatus, error) {
		return protocol.LogIndexStatus{State: "ready", Snapshot: "snap-2", Through: base.Add(time.Minute)}, nil
	}
	_, c := indexTestServer(t, d)
	res, raw := c.do("GET", "/api/logs/index/status", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("status: %d %s", res.StatusCode, raw)
	}
	var st protocol.LogIndexStatus
	decodeTestJSON(t, raw, &st)
	if st.State != "ready" || st.Snapshot != "snap-1" || !st.Through.Equal(base) {
		t.Fatalf("status changed: %+v", st)
	}
	res, raw = c.do("POST", "/api/logs/index/rebuild", "application/json", "{}", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("rebuild: %d %s", res.StatusCode, raw)
	}
	decodeTestJSON(t, raw, &st)
	if st.Snapshot != "snap-2" || !st.Through.Equal(base.Add(time.Minute)) {
		t.Fatalf("rebuild status changed: %+v", st)
	}
	// Same-site JSON contract stays on the new state-changing route.
	res, _ = c.do("POST", "/api/logs/index/rebuild", "text/plain", "{}", "alice")
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("rebuild wrong content type: %d", res.StatusCode)
	}
	req, err := http.NewRequest("POST", c.url+"/api/logs/index/rebuild", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("alice", "pw")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	res, err = c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site rebuild must be 403, got %d %s", res.StatusCode, raw)
	}

	plain := newTestServer(t, nil, "")
	old := newClient(t, plain)
	for _, path := range []string{"/api/logs/index/status"} {
		res, raw := old.do("GET", path, "", "", "alice")
		if res.StatusCode != http.StatusNotImplemented || !strings.Contains(string(raw), "日志索引") {
			t.Fatalf("unsupported status must be 501: %d %s", res.StatusCode, raw)
		}
	}
	res, raw = old.do("POST", "/api/logs/index/rebuild", "application/json", "{}", "alice")
	if res.StatusCode != http.StatusNotImplemented || !strings.Contains(string(raw), "日志索引") {
		t.Fatalf("unsupported rebuild must be 501: %d %s", res.StatusCode, raw)
	}
}

// TestLogsInvalidExtensionParams: invalid new query parameters are one
// bounded 400 across the log endpoints and never echo raw input.
func TestLogsInvalidExtensionParams(t *testing.T) {
	t.Parallel()
	_, c := logsServer(t, nil)
	for _, query := range []string{
		"until=tomorrow",
		"page=2",
		"cursor=not-a-cursor",
		"since=2025-03-02T00:00:00Z&until=2025-03-01T00:00:00Z",
	} {
		for _, endpoint := range []string{"/api/logs", "/api/logs/export", "/api/logs/export/manifest"} {
			res, raw := c.do("GET", endpoint+"?project=demo&issue=&"+query, "", "", "alice")
			if res.StatusCode != 400 {
				t.Fatalf("%s %s must be 400, got %d %s", endpoint, query, res.StatusCode, raw)
			}
			for _, leak := range []string{"tomorrow", "not-a-cursor"} {
				if strings.Contains(query, leak) && strings.Contains(string(raw), leak) {
					t.Fatalf("%s %s echoed raw input: %s", endpoint, query, raw)
				}
			}
		}
	}
	// Unscoped q is rejected; with a project it is a valid index request.
	res, raw := c.do("GET", "/api/logs?q=secret-needle", "", "", "alice")
	if res.StatusCode != 400 || strings.Contains(string(raw), "secret-needle") {
		t.Fatalf("unscoped q must be 400 without echo: %d %s", res.StatusCode, raw)
	}
}
