package server

// Issue #1194: the parent JournalSummary event's own citation list is a
// private-reference projection surface. Wave A denies the admin-only
// credential-selection original's bytes, but the summary body — served by
// the list snippet, the detail expansion, search, the legacy full read and
// every export — still names the private slot's rel and digest. These
// regressions go through the real HTTP entries: an ordinary caller never
// receives the private citation in any serialized view, while the admin
// caller and the stored event keep the authoritative summary, the private
// slot stays cited even when its bytes never landed, and every ordinary
// neighbouring original keeps its projection, URL and export entry.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// jp1194Archive archives one launch's journal originals in a fixed order —
// the private selection citation first, so the bounded list snippet reaches
// it — each with its own OriginalKind event, the selection behind the
// persisted write-time admin marker, the others ordinary.
func jp1194Archive(t *testing.T, s *Server, job p.Job, sum p.JournalSummary, files map[string][]byte) map[string]string {
	t.Helper()
	digests := map[string]string{}
	adir := s.artifactDir(job.Project.Name, job.Issue.ID)
	cited := []p.JournalEntry{}
	for _, rel := range []string{p.CredentialSelectionName, p.JournalUsageName, "model_out"} {
		body, ok := files[rel]
		if !ok {
			continue
		}
		digest, m := stageOriginal(t, adir, string(body))
		digests[rel] = digest
		if rel == p.CredentialSelectionName {
			if err := persistOriginalVisibility(adir, digest, m); err != nil {
				t.Fatal(err)
			}
		}
		cited = append(cited, p.JournalEntry{Rel: rel, Digest: digest, Size: int64(len(body))})
		ev := p.Event{ID: "jp-orig-" + rel, Agent: sum.Member, Role: sum.Role, Kind: p.OriginalKind, To: digest, Text: p.OriginalRel(digest)}
		if err := s.Log(t.Context(), job.Claim, ev); err != nil {
			t.Fatal(err)
		}
	}
	sum.Files = cited
	body, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	e := p.Event{ID: "jp-jrnl-1", Agent: sum.Member, Role: sum.Role, Kind: p.JournalKind, Text: string(body)}
	if err := s.Log(t.Context(), job.Claim, e); err != nil {
		t.Fatal(err)
	}
	return digests
}

func jp1194Env(t *testing.T) (*Server, string, string, map[string]string, http.Handler, http.Handler, string) {
	t.Helper()
	s, f, _, _ := setup(t, false)
	job, _ := finishIssue(t, s, f)
	pr, iss := job.Project.Name, job.Issue.ID
	files := map[string][]byte{
		p.CredentialSelectionName: []byte(`{"version":1,"kind":"launch","credential":{"provider":"p","handle":"jp"}}`),
		p.JournalUsageName:        []byte(`{"version":1,"requests":2,"reported":2}`),
		"model_out":               []byte("jp model output"),
	}
	digests := jp1194Archive(t, s, job, p.JournalSummary{
		Version: 1, Session: "s1", Member: "w", Outcome: "ok",
	}, files)
	// The page query brings the log index up to date; every indexed read
	// below goes through it. The index identifies events by their managed
	// row ID, not the authored ID.
	page, err := s.LogsPage(t.Context(), p.LogQuery{Project: pr, Issue: iss, Page: 1, Limit: 100})
	if err != nil {
		t.Fatalf("index page: %v", err)
	}
	journalID := ""
	for _, it := range page.Events {
		if it.Event.Kind == p.JournalKind {
			journalID = it.ID
		}
	}
	if journalID == "" {
		t.Fatal("index page has no journal summary row")
	}
	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	h := acc639Handler(t, s)
	return s, pr, iss, digests, conn, h, journalID
}

func jp1194Ordinary(t *testing.T, conn http.Handler, target string) []byte {
	t.Helper()
	// The ordinary caller speaks to the connector desk directly: no Basic
	// pair, no admin stamp — exactly what the parent forwards for a
	// non-management console session.
	req := httptest.NewRequest("GET", target, nil)
	rec := httptest.NewRecorder()
	conn.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("ordinary GET %s answered %d: %.300s", target, rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

func jp1194Admin(t *testing.T, h http.Handler, target string) []byte {
	t.Helper()
	rec := acc639Get(t, h, target)
	if rec.Code != 200 {
		t.Fatalf("admin GET %s answered %d: %.300s", target, rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

func jp1194AssertHidden(t *testing.T, where string, raw []byte, digests map[string]string) {
	t.Helper()
	if strings.Contains(string(raw), p.CredentialSelectionName) {
		t.Fatalf("%s: ordinary view names the private slot rel", where)
	}
	if strings.Contains(string(raw), digests[p.CredentialSelectionName]) {
		t.Fatalf("%s: ordinary view carries the private digest", where)
	}
}

func jp1194AssertCited(t *testing.T, where string, raw []byte, digests map[string]string) {
	t.Helper()
	if !strings.Contains(string(raw), p.CredentialSelectionName) {
		t.Fatalf("%s: admin view lost the private slot rel", where)
	}
	if !strings.Contains(string(raw), digests[p.CredentialSelectionName]) {
		t.Fatalf("%s: admin view lost the private digest", where)
	}
}

// The detail expansion (/api/logs/event) projects the parent summary body
// and the nested journal Files: the ordinary caller keeps the ordinary
// originals with their download URLs and loses the private citation on
// both levels; the admin keeps the authoritative summary.
func Test1194ProjectionDetail(t *testing.T) {
	t.Parallel()
	_, pr, iss, digests, conn, h, journalID := jp1194Env(t)
	target := fmt.Sprintf("/api/logs/event?project=%s&issue=%s&id=%s", pr, iss, journalID)

	var ord p.LogOriginal
	if err := json.Unmarshal(jp1194Ordinary(t, conn, target), &ord); err != nil {
		t.Fatalf("ordinary detail json: %v", err)
	}
	jp1194AssertHidden(t, "ordinary detail text", []byte(ord.Event.Text), digests)
	if !strings.Contains(ord.Event.Text, digests[p.JournalUsageName]) || !strings.Contains(ord.Event.Text, digests["model_out"]) {
		t.Fatalf("ordinary detail lost the ordinary originals: %.300s", ord.Event.Text)
	}
	if ord.Journal == nil {
		t.Fatal("ordinary detail lost the journal projection")
	}
	if len(ord.Journal.Files) != 2 {
		t.Fatalf("ordinary journal files: %+v", ord.Journal.Files)
	}
	for _, fl := range ord.Journal.Files {
		if fl.Rel == p.CredentialSelectionName {
			t.Fatal("ordinary journal projection names the private slot")
		}
		if fl.DownloadURL == "" || fl.Status != "online" {
			t.Fatalf("ordinary journal file lost its projection: %+v", fl)
		}
	}

	adm := jp1194Admin(t, h, target)
	jp1194AssertCited(t, "admin detail", adm, digests)
	var ad p.LogOriginal
	if err := json.Unmarshal(adm, &ad); err != nil {
		t.Fatalf("admin detail json: %v", err)
	}
	if ad.Journal == nil || len(ad.Journal.Files) != 3 {
		t.Fatalf("admin journal files: %+v", ad.Journal)
	}
	var selURL string
	for _, fl := range ad.Journal.Files {
		if fl.Rel == p.CredentialSelectionName {
			selURL = fl.DownloadURL
		}
	}
	if selURL == "" {
		t.Fatal("admin journal projection lost the private download URL")
	}
}

// The legacy full list and the plain NDJSON export carry full bodies: the
// ordinary caller's texts never name the private citation, the admin's do.
func Test1194ProjectionLegacyListAndPlainExport(t *testing.T) {
	t.Parallel()
	_, pr, iss, digests, conn, h, _ := jp1194Env(t)
	base := fmt.Sprintf("project=%s&issue=%s", pr, iss)
	for _, path := range []string{"/api/logs?" + base, "/api/logs/export?" + base} {
		ord := jp1194Ordinary(t, conn, path)
		jp1194AssertHidden(t, "ordinary "+path, ord, digests)
		if !strings.Contains(string(ord), digests[p.JournalUsageName]) {
			t.Fatalf("ordinary %s lost the ordinary original", path)
		}
		jp1194AssertCited(t, "admin "+path, jp1194Admin(t, h, path), digests)
	}
}

// The indexed list summary (the bounded snippet) is projected too: a short
// summary whose snippet reaches the citation is recomputed from the
// redacted body for the ordinary caller, and stays the stored prefix for
// the admin.
func Test1194ProjectionListSnippet(t *testing.T) {
	t.Parallel()
	_, pr, iss, digests, conn, h, _ := jp1194Env(t)
	target := fmt.Sprintf("/api/logs?project=%s&issue=%s&page=1&limit=100", pr, iss)

	ordRaw := jp1194Ordinary(t, conn, target)
	jp1194AssertHidden(t, "ordinary list", ordRaw, digests)
	var page struct {
		Events []p.LogItem `json:"events"`
	}
	if err := json.Unmarshal(ordRaw, &page); err != nil {
		t.Fatalf("ordinary list json: %v", err)
	}
	var ordSum string
	for _, it := range page.Events {
		if it.Event.Kind == p.JournalKind {
			ordSum = it.Summary
		}
	}
	if ordSum == "" || strings.Contains(ordSum, p.CredentialSelectionName) ||
		strings.Contains(ordSum, digests[p.CredentialSelectionName][:32]) {
		t.Fatalf("ordinary list summary leaks the citation: %q", ordSum)
	}

	admRaw := jp1194Admin(t, h, target)
	jp1194AssertCited(t, "admin list", admRaw, digests)
}

// Search matches and excerpts the projected view: an ordinary caller
// searching for the private rel or digest gets no hit and no echo, the
// admin search still finds the summary.
func Test1194ProjectionSearch(t *testing.T) {
	t.Parallel()
	_, pr, iss, digests, conn, h, journalID := jp1194Env(t)
	for _, term := range []string{p.CredentialSelectionName, digests[p.CredentialSelectionName]} {
		base := fmt.Sprintf("/api/logs?project=%s&issue=%s&q=%s", pr, iss, term)
		ord := jp1194Ordinary(t, conn, base)
		jp1194AssertHidden(t, "ordinary search", ord, digests)
		if strings.Contains(string(ord), journalID) {
			t.Fatalf("ordinary search still returns the summary row: %.300s", ord)
		}
		adm := jp1194Admin(t, h, base)
		if !strings.Contains(string(adm), journalID) {
			t.Fatalf("admin search lost the summary hit: %.600s", adm)
		}
	}
}

// The manifest-only export and the bundle keep the private original out of
// an ordinary caller's manifest and archive; the admin bundle still carries
// every original with exact bytes.
func Test1194ProjectionManifestAndBundle(t *testing.T) {
	t.Parallel()
	_, pr, iss, digests, conn, h, _ := jp1194Env(t)
	target := fmt.Sprintf("/api/logs/export/manifest?project=%s&issue=%s&page=1&limit=100", pr, iss)
	ordRaw := jp1194Ordinary(t, conn, target)
	var om p.LogExportManifest
	if err := json.Unmarshal(ordRaw, &om); err != nil {
		t.Fatalf("ordinary manifest json: %v", err)
	}
	for _, o := range om.Originals {
		if o.Digest == digests[p.CredentialSelectionName] || o.DownloadURL == "" {
			t.Fatalf("ordinary manifest cites the private original or loses an ordinary one: %+v", o)
		}
	}
	if len(om.Originals) != 2 {
		t.Fatalf("ordinary manifest originals: %+v", om.Originals)
	}
	admRaw := jp1194Admin(t, h, target)
	var am p.LogExportManifest
	if err := json.Unmarshal(admRaw, &am); err != nil {
		t.Fatalf("admin manifest json: %v", err)
	}
	if len(am.Originals) != 3 {
		t.Fatalf("admin manifest originals: %+v", am.Originals)
	}

	bundleTarget := fmt.Sprintf("/api/logs/export/bundle?project=%s&issue=%s&page=1&limit=100", pr, iss)
	bundleOrd := jp1194Ordinary(t, conn, bundleTarget)
	jp1194AssertHidden(t, "ordinary bundle", bundleOrd, digests)
	ordNames := jp1194BundleNames(t, bundleOrd)
	if len(ordNames) != 2 || strings.Contains(strings.Join(ordNames, ","), digests[p.CredentialSelectionName]) {
		t.Fatalf("ordinary bundle originals: %v", ordNames)
	}

	bundleAdm := jp1194Admin(t, h, bundleTarget)
	admNames := jp1194BundleNames(t, bundleAdm)
	if len(admNames) != 3 {
		t.Fatalf("admin bundle originals: %v", admNames)
	}
	if got := jp1194BundleFile(t, bundleAdm, "originals/"+digests[p.CredentialSelectionName]); string(got) != `{"version":1,"kind":"launch","credential":{"provider":"p","handle":"jp"}}` {
		t.Fatalf("admin bundle private bytes: %q", got)
	}

}

func jp1194BundleNames(t *testing.T, raw []byte) []string {
	t.Helper()
	names, _ := jp1194ReadBundle(t, raw)
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, "originals/") {
			out = append(out, n)
		}
	}
	return out
}

func jp1194BundleFile(t *testing.T, raw []byte, name string) []byte {
	t.Helper()
	_, files := jp1194ReadBundle(t, raw)
	b, ok := files[name]
	if !ok {
		t.Fatalf("bundle misses %s", name)
	}
	return b
}

func jp1194ReadBundle(t *testing.T, raw []byte) ([]string, map[string][]byte) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("bundle gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	var names []string
	files := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("bundle tar: %v", err)
		}
		names = append(names, hdr.Name)
		if hdr.Name == "manifest.json" || strings.HasPrefix(hdr.Name, "originals/") {
			b, _ := io.ReadAll(tr)
			files[hdr.Name] = b
		}
	}
	return names, files
}
