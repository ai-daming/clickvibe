package server

// Acceptance coverage for the #642 query side: existing log list rows stay
// concise; detail expansion of a journal summary exposes associations,
// explicit gaps and per-file original availability through the existing
// original manifest/download path. Covers concurrent same-rel records,
// long multi-segment output with a verifiable middle, missing/corrupt
// originals, and reads after the live workspace/online files are gone.

import (
	"context"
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
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func journalTestHandler(t *testing.T, s *Server) http.Handler {
	t.Helper()
	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	s.EnableConsoleLogin()
	return s.Handler("exec-secret", "admin", "pw", conn)
}

func journalTestGet(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.SetBasicAuth("admin", "pw")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func journalTestDetail(t *testing.T, h http.Handler, project, issue, serverID string) struct {
	Event   p.Event           `json:"event"`
	Origin  *p.LogOrigin      `json:"origin"`
	Journal *p.LogJournal     `json:"journal"`
	Atts    []p.LogAttachment `json:"attachments"`
} {
	t.Helper()
	q := url.Values{"project": {project}, "issue": {issue}, "id": {serverID}}
	rec := journalTestGet(t, h, "/api/logs/event?"+q.Encode())
	if rec.Code != http.StatusOK {
		t.Fatalf("locate %s answered %d: %s", serverID, rec.Code, rec.Body.String())
	}
	var out struct {
		Event   p.Event           `json:"event"`
		Origin  *p.LogOrigin      `json:"origin"`
		Journal *p.LogJournal     `json:"journal"`
		Atts    []p.LogAttachment `json:"attachments"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode locate %s: %v: %s", serverID, err, rec.Body.String())
	}
	return out
}

func journalTestLogSummary(t *testing.T, s *Server, claim, authoredID string, sum p.JournalSummary, at time.Time) {
	t.Helper()
	b, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	ev := p.Event{
		ID: authoredID, Agent: sum.Member, Role: sum.Role, Kind: p.JournalKind,
		Delegation: sum.Delegation, Session: sum.Session,
		Text: string(b), Time: at.UTC().Format(time.RFC3339Nano),
	}
	if err := s.Log(context.Background(), claim, ev); err != nil {
		t.Fatalf("log journal %s: %v", authoredID, err)
	}
}

func journalTestLogOriginal(t *testing.T, s *Server, claim, authoredID, member, role string, deleg int, digest string, at time.Time) {
	t.Helper()
	ev := p.Event{
		ID: authoredID, Agent: member, Role: role, Kind: p.OriginalKind,
		Delegation: deleg, To: digest, Text: p.OriginalRel(digest),
		Time: at.UTC().Format(time.RFC3339Nano),
	}
	if err := s.Log(context.Background(), claim, ev); err != nil {
		t.Fatalf("log original %s: %v", authoredID, err)
	}
}

func journalTestStage(t *testing.T, adir, data string) string {
	t.Helper()
	digest, _ := stageOriginal(t, adir, data)
	return digest
}

func journalTestDigest(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func journalTestFile(t *testing.T, h http.Handler, downloadURL string) string {
	t.Helper()
	rec := journalTestGet(t, h, downloadURL)
	if rec.Code != http.StatusOK {
		t.Fatalf("download %s answered %d: %s", downloadURL, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestJournalDetailReadsAssociationsGapsAndOriginals(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	claim, project, issue, adir := j.Claim, pr.Name, j.Issue.ID, s.artifactDir(pr.Name, j.Issue.ID)
	session := p.RunSession(claim)
	inst := "run-instance-1"
	base := time.Date(2025, 7, 1, 10, 0, 0, 0, time.UTC)
	h := journalTestHandler(t, s)

	// Two concurrent same-name tool occurrences under the same member and
	// delegation: identical identity and rel names, distinct sequence and
	// content. They must pair by each record's own files.
	args1, args2 := `{"command":"go test ./...","cwd":"/work/first"}`, `{"command":"go test ./...","cwd":"/work/second"}`
	res1, res2 := "first occurrence result", "second occurrence result"
	dArgs1, dArgs2 := journalTestStage(t, adir, args1), journalTestStage(t, adir, args2)
	dRes1, dRes2 := journalTestStage(t, adir, res1), journalTestStage(t, adir, res2)
	for i, tc := range []struct {
		seq, launch int
		args, res   string
		dArgs, dRes string
	}{{1, 1, args1, res1, dArgs1, dRes1}, {2, 2, args2, res2, dArgs2, dRes2}} {
		at := base.Add(time.Duration(i) * time.Second)
		sum := p.JournalSummary{
			Version: 1, Kind: "tool", Session: session, Instance: inst,
			Member: "dev", Role: "worker", Delegation: 1, Launch: tc.launch,
			StartedAt: at.Format(time.RFC3339Nano), EndedAt: at.Add(time.Second).Format(time.RFC3339Nano),
			Outcome: "ok",
			Files: []p.JournalEntry{
				{Rel: "bodies/args.json", Digest: tc.dArgs, Size: int64(len(tc.args))},
				{Rel: "bodies/result.txt", Digest: tc.dRes, Size: int64(len(tc.res))},
			},
		}
		journalTestLogOriginal(t, s, claim, fmt.Sprintf("tool-%d-args", tc.seq), "dev", "worker", 1, tc.dArgs, at.Add(10*time.Millisecond))
		journalTestLogOriginal(t, s, claim, fmt.Sprintf("tool-%d-result", tc.seq), "dev", "worker", 1, tc.dRes, at.Add(20*time.Millisecond))
		journalTestLogSummary(t, s, claim, fmt.Sprintf("tool-%d-summary", tc.seq), sum, at.Add(30*time.Millisecond))
	}
	// Repeated identical messages: same bytes/digest, distinct occurrences.
	msg := `{"from":"lead","to":"dev","text":"build it"}`
	dMsg := journalTestStage(t, adir, msg)
	for i, seq := range []int{3, 7} {
		at := base.Add(time.Duration(10+i) * time.Second)
		sum := p.JournalSummary{
			Version: 1, Kind: "message", Session: session, Instance: inst,
			Member: "dev", Role: "worker", Delegation: 1, Launch: seq,
			StartedAt: at.Format(time.RFC3339Nano), EndedAt: at.Add(time.Second).Format(time.RFC3339Nano),
			Outcome: "delivered",
			Files:   []p.JournalEntry{{Rel: "bodies/message.json", Digest: dMsg, Size: int64(len(msg))}},
		}
		journalTestLogOriginal(t, s, claim, fmt.Sprintf("message-%d-body", seq), "dev", "worker", 1, dMsg, at.Add(10*time.Millisecond))
		journalTestLogSummary(t, s, claim, fmt.Sprintf("message-%d-summary", seq), sum, at.Add(20*time.Millisecond))
	}

	// A long check output spanning several zstd segments with a marker in
	// the middle, plus explicit stderr, exit report and a named gap.
	middle := "MIDDLE-MARKER-642"
	longStdout := "check-start\n" + strings.Repeat("HEAD-BLOCK-", 30000) + middle +
		strings.Repeat("TAIL-BLOCK-", 30000) + "\ncheck-end"
	dOut := stageCompressedOriginal(t, adir, longStdout, 64<<10)
	stderr := "stderr: check failed with exit status 1"
	report := `{"exit_code":1,"duration_ms":1234,"signal":""}`
	dErr := journalTestStage(t, adir, stderr)
	dReport := journalTestStage(t, adir, report)
	checkAt := base.Add(20 * time.Second)
	checkSum := p.JournalSummary{
		Version: 1, Kind: "check", Session: session, Instance: inst,
		Member: "dev", Role: "worker", Delegation: 1, Launch: 4,
		StartedAt: checkAt.Format(time.RFC3339Nano), EndedAt: checkAt.Add(2 * time.Second).Format(time.RFC3339Nano),
		Outcome: "failed", Cause: "command exited 1",
		Gaps: []string{"stdout was streamed live; no full-file checksum captured"},
		Files: []p.JournalEntry{
			{Rel: "bodies/stdout.raw", Digest: dOut, Size: int64(len(longStdout))},
			{Rel: "bodies/stderr.raw", Digest: dErr, Size: int64(len(stderr))},
			{Rel: "bodies/report.json", Digest: dReport, Size: int64(len(report))},
		},
	}
	journalTestLogOriginal(t, s, claim, "check-4-stdout", "dev", "worker", 1, dOut, checkAt.Add(time.Second))
	journalTestLogOriginal(t, s, claim, "check-4-stderr", "dev", "worker", 1, dErr, checkAt.Add(1100*time.Millisecond))
	journalTestLogOriginal(t, s, claim, "check-4-report", "dev", "worker", 1, dReport, checkAt.Add(1200*time.Millisecond))
	journalTestLogSummary(t, s, claim, "check-4-summary", checkSum, checkAt.Add(1300*time.Millisecond))

	// An interrupted lifecycle record: explicit structured Outcome and
	// Gaps, without depending on any recovery wording.
	interruptedAt := base.Add(30 * time.Second)
	interruptedSum := p.JournalSummary{
		Version: 1, Kind: "lifecycle", Session: session, Instance: inst,
		Member: "dev", Role: "worker", Delegation: 1, Launch: 5,
		StartedAt: interruptedAt.Format(time.RFC3339Nano), Outcome: "interrupted",
		Gaps: []string{"the worker process exited before reporting final state", "custom diagnostic wording is preserved verbatim"},
	}
	journalTestLogSummary(t, s, claim, "lifecycle-5-summary", interruptedSum, interruptedAt.Add(time.Second))

	// Missing/unarchived and damaged originals must be explicit states,
	// never success and never a download link.
	presentBytes := "bytes exist but no original event was logged"
	dUnindexed := journalTestStage(t, adir, presentBytes)
	dAbsent := journalTestDigest("never staged or logged")
	dDamaged := journalTestStage(t, adir, "segment bytes will go missing")
	journalTestLogOriginal(t, s, claim, "dest-1-damaged", "dev", "worker", 1, dDamaged, base.Add(40*time.Second))
	if err := os.RemoveAll(filepath.Join(adir, p.OriginalsRoot, dDamaged)); err != nil {
		t.Fatal(err)
	}
	dCorrupt := journalTestStage(t, adir, "manifest will be replaced")
	journalTestLogOriginal(t, s, claim, "dest-1-corrupt", "dev", "worker", 1, dCorrupt, base.Add(41*time.Second))
	if err := os.WriteFile(filepath.Join(adir, p.OriginalsRoot, dCorrupt, p.OriginalManifestName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	destAt := base.Add(42 * time.Second)
	destSum := p.JournalSummary{
		Version: 1, Kind: "scene", Session: session, Instance: inst,
		Member: "dev", Role: "worker", Delegation: 1, Launch: 6,
		StartedAt: destAt.Format(time.RFC3339Nano), Outcome: "failed",
		Gaps: []string{"some files could not be archived"},
		Files: []p.JournalEntry{
			{Rel: "unindexed.txt", Digest: dUnindexed, Size: int64(len(presentBytes))},
			{Rel: "absent.bin", Digest: dAbsent, Size: 12},
			{Rel: "damaged.bin", Digest: dDamaged, Size: 26},
			{Rel: "corrupt.bin", Digest: dCorrupt, Size: 23},
		},
	}
	journalTestLogSummary(t, s, claim, "scene-6-summary", destSum, destAt.Add(10*time.Millisecond))

	// Existing concise event list: a plain command event must stay intact.
	cmdText := strings.Repeat("command output ", 100)
	cmd := p.Event{ID: "cmd-plain", Agent: "dev", Role: "worker", Kind: "command", Text: cmdText, Session: session,
		Time: base.Add(50 * time.Second).Format(time.RFC3339Nano)}
	if err := s.Log(context.Background(), claim, cmd); err != nil {
		t.Fatal(err)
	}
	// Server event IDs are hashed with the claim; map authored IDs back.
	sid := func(authored string) string { return hash(claim, authored) }

	// --- Detail projections -------------------------------------------------
	tool1, tool2 := journalTestDetail(t, h, project, issue, sid("tool-1-summary")), journalTestDetail(t, h, project, issue, sid("tool-2-summary"))
	for _, d := range []struct {
		label string
		got   struct {
			Event   p.Event           `json:"event"`
			Origin  *p.LogOrigin      `json:"origin"`
			Journal *p.LogJournal     `json:"journal"`
			Atts    []p.LogAttachment `json:"attachments"`
		}
		launch int
		args   string
		dArgs  string
		dRes   string
	}{{"first", tool1, 1, args1, dArgs1, dRes1}, {"second", tool2, 2, args2, dArgs2, dRes2}} {
		if d.got.Journal == nil || d.got.Journal.Kind != "tool" || d.got.Journal.Launch != d.launch ||
			d.got.Journal.Session != session || d.got.Journal.Member != "dev" || d.got.Journal.Role != "worker" ||
			d.got.Journal.Delegation != 1 || d.got.Journal.Instance != inst || d.got.Journal.Outcome != "ok" {
			t.Fatalf("%s tool journal projection wrong: %+v", d.label, d.got.Journal)
		}
		if len(d.got.Journal.Files) != 2 {
			t.Fatalf("%s tool files: %+v", d.label, d.got.Journal.Files)
		}
		byRel := map[string]p.LogJournalFile{}
		for _, f := range d.got.Journal.Files {
			byRel[f.Rel] = f
		}
		argsFile := byRel["bodies/args.json"]
		if argsFile.Digest != d.dArgs || argsFile.Status != "online" || argsFile.DownloadURL == "" {
			t.Fatalf("%s args file: %+v", d.label, argsFile)
		}
		if got := journalTestFile(t, h, argsFile.DownloadURL); got != d.args {
			t.Fatalf("%s args download = %q, want %q", d.label, got, d.args)
		}
		if resFile := byRel["bodies/result.txt"]; resFile.Digest != d.dRes || resFile.Status != "online" || resFile.DownloadURL == "" {
			t.Fatalf("%s result file: %+v", d.label, resFile)
		}
	}
	if tool1.Journal.Files[0].Digest == tool2.Journal.Files[0].Digest {
		t.Fatal("same-name concurrent commands were not distinguished by record")
	}

	msg1 := journalTestDetail(t, h, project, issue, sid("message-3-summary"))
	msg2 := journalTestDetail(t, h, project, issue, sid("message-7-summary"))
	for _, d := range []struct {
		seq int
		got struct {
			Event   p.Event           `json:"event"`
			Origin  *p.LogOrigin      `json:"origin"`
			Journal *p.LogJournal     `json:"journal"`
			Atts    []p.LogAttachment `json:"attachments"`
		}
	}{{3, msg1}, {7, msg2}} {
		if d.got.Journal == nil || d.got.Journal.Kind != "message" || d.got.Journal.Launch != d.seq || len(d.got.Journal.Files) != 1 {
			t.Fatalf("message seq %d projection: %+v", d.seq, d.got.Journal)
		}
		f := d.got.Journal.Files[0]
		if f.Rel != "bodies/message.json" || f.Digest != dMsg || f.Status != "online" || f.DownloadURL == "" {
			t.Fatalf("message seq %d file: %+v", d.seq, f)
		}
	}

	check := journalTestDetail(t, h, project, issue, sid("check-4-summary"))
	if check.Journal == nil || check.Journal.Kind != "check" || check.Journal.Outcome != "failed" ||
		check.Journal.Cause != "command exited 1" || len(check.Journal.Gaps) != 1 ||
		check.Journal.Gaps[0] != checkSum.Gaps[0] || len(check.Journal.Files) != 3 {
		t.Fatalf("check journal projection: %+v", check.Journal)
	}
	byRel := map[string]p.LogJournalFile{}
	for _, f := range check.Journal.Files {
		byRel[f.Rel] = f
	}
	out := byRel["bodies/stdout.raw"]
	if out.Digest != dOut || out.Status != "online" || out.DownloadURL == "" {
		t.Fatalf("check stdout file: %+v", out)
	}
	for rel, want := range map[string]string{"bodies/stderr.raw": stderr, "bodies/report.json": report} {
		f := byRel[rel]
		if f.Status != "online" || f.DownloadURL == "" {
			t.Fatalf("check %s file: %+v", rel, f)
		}
		if got := journalTestFile(t, h, f.DownloadURL); got != want {
			t.Fatalf("check %s download = %q, want %q", rel, got, want)
		}
	}
	m, err := openOriginalManifest(adir, dOut)
	if err != nil || len(m.Segments) < 2 {
		t.Fatalf("long check output must span multiple segments: %+v %v", m, err)
	}
	if got := journalTestFile(t, h, out.DownloadURL); got != longStdout {
		t.Fatalf("long stdout download mismatch (%d vs %d bytes)", len(got), len(longStdout))
	}
	// The middle segment is reachable and verifiable directly (HTTP Range
	// on the verified original), not only through the head/tail snippet.
	at := strings.Index(longStdout, middle)
	if at < 0 {
		t.Fatal("middle marker missing from fixture")
	}
	start, end := at-10, at+len(middle)+10
	req := httptest.NewRequest(http.MethodGet, out.DownloadURL, nil)
	req.SetBasicAuth("admin", "pw")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("middle range answered %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != longStdout[start:end+1] || !strings.Contains(got, middle) {
		t.Fatalf("middle range mismatch: %q", got)
	}

	interrupted := journalTestDetail(t, h, project, issue, sid("lifecycle-5-summary"))
	if interrupted.Journal == nil || interrupted.Journal.Kind != "lifecycle" ||
		interrupted.Journal.Outcome != "interrupted" || interrupted.Journal.EndedAt != "" ||
		len(interrupted.Journal.Gaps) != 2 || interrupted.Journal.Gaps[0] != interruptedSum.Gaps[0] ||
		interrupted.Journal.Gaps[1] != interruptedSum.Gaps[1] {
		t.Fatalf("interrupted lifecycle projection: %+v", interrupted.Journal)
	}

	dest := journalTestDetail(t, h, project, issue, sid("scene-6-summary"))
	if dest.Journal == nil || len(dest.Journal.Files) != 4 {
		t.Fatalf("destination scene projection: %+v", dest.Journal)
	}
	wantStatus := map[string]string{
		"unindexed.txt": "missing", "absent.bin": "missing",
		"damaged.bin": "missing", "corrupt.bin": "corrupt",
	}
	for _, f := range dest.Journal.Files {
		if f.Status != wantStatus[f.Rel] {
			t.Fatalf("file %s status=%q want %q", f.Rel, f.Status, wantStatus[f.Rel])
		}
		if f.DownloadURL != "" {
			t.Fatalf("unavailable file %s still has download url %q", f.Rel, f.DownloadURL)
		}
	}

	// Plain command detail stays as before: no journal projection.
	plain := journalTestDetail(t, h, project, issue, sid("cmd-plain"))
	if plain.Journal != nil || plain.Event.Text != cmdText {
		t.Fatalf("plain command detail changed: journal=%+v", plain.Journal)
	}

	// --- Existing concise list rows stay concise ---------------------------
	pageRec := journalTestGet(t, h, "/api/logs?page=1&limit=100&project="+url.QueryEscape(project)+
		"&issue="+url.QueryEscape(issue)+"&kind=journal&agent=dev")
	if pageRec.Code != http.StatusOK {
		t.Fatalf("journal list answered %d: %s", pageRec.Code, pageRec.Body.String())
	}
	var raw struct {
		Events   []map[string]json.RawMessage `json:"events"`
		Complete bool                         `json:"complete"`
	}
	if err := json.Unmarshal(pageRec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode journal list: %v", err)
	}
	if !raw.Complete || len(raw.Events) != 7 {
		t.Fatalf("journal list complete=%v events=%d", raw.Complete, len(raw.Events))
	}
	for _, item := range raw.Events {
		if _, has := item["journal"]; has {
			t.Fatalf("list item must stay concise without journal detail: %v", item)
		}
		if string(item["text_omitted"]) != "true" {
			t.Fatalf("list item should omit full body: %v", item)
		}
		if len(item["summary"]) == 0 || len(item["origin"]) == 0 {
			t.Fatalf("list item lost summary/origin: %v", item)
		}
	}

	// Export manifest dedupes identical original content to one digest and
	// the bundle carries one byte-exact original per digest.
	manifestRec := journalTestGet(t, h, "/api/logs/export/manifest?page=1&limit=100&project="+url.QueryEscape(project)+
		"&issue="+url.QueryEscape(issue)+"&kind=original&agent=dev")
	if manifestRec.Code != http.StatusOK {
		t.Fatalf("manifest answered %d: %s", manifestRec.Code, manifestRec.Body.String())
	}
	var manifest p.LogExportManifest
	if err := json.Unmarshal(manifestRec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	seen := map[string]int{}
	msgEventIDs := 0
	for _, o := range manifest.Originals {
		seen[o.Digest]++
		if o.Digest == dMsg {
			msgEventIDs = len(o.EventIDs)
		}
	}
	for d, n := range seen {
		if n != 1 {
			t.Fatalf("manifest repeats original %s %d times", d, n)
		}
	}
	if seen[dMsg] != 1 || msgEventIDs < 2 {
		t.Fatalf("repeated message original not deduped to one record with both events: count=%d events=%d", seen[dMsg], msgEventIDs)
	}
	// The content store has one directory per digest.
	ents, err := os.ReadDir(filepath.Join(adir, p.OriginalsRoot, dMsg))
	if err != nil || len(ents) == 0 {
		t.Fatalf("one original directory expected: %v %v", ents, err)
	}
}

func TestJournalDetailAfterArchiveAndWorkspaceCleanup(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, r := ready(t, s)
	claim, project, issue, adir := j.Claim, pr.Name, j.Issue.ID, s.artifactDir(pr.Name, j.Issue.ID)
	session := p.RunSession(claim)
	inst := "run-instance-cleanup"
	base := time.Date(2025, 8, 1, 9, 0, 0, 0, time.UTC)
	h := journalTestHandler(t, s)

	middle := "AFTER-CLEANUP-MIDDLE-642"
	longReport := "report-start\n" + strings.Repeat("A", 180000) + middle + strings.Repeat("Z", 180000) + "\nreport-end"
	dLong := stageCompressedOriginal(t, adir, longReport, 64<<10)
	at := base
	sum := p.JournalSummary{
		Version: 1, Kind: "check", Session: session, Instance: inst,
		Member: "dev", Role: "worker", Delegation: 1, Launch: 1,
		StartedAt: at.Format(time.RFC3339Nano), EndedAt: at.Add(time.Second).Format(time.RFC3339Nano),
		Outcome: "failed", Cause: "exit status 1",
		Gaps:  []string{"one optional report was not produced"},
		Files: []p.JournalEntry{{Rel: "bodies/stdout.raw", Digest: dLong, Size: int64(len(longReport))}},
	}
	journalTestLogOriginal(t, s, claim, "cleanup-check-1-stdout", "dev", "worker", 1, dLong, at.Add(10*time.Millisecond))
	journalTestLogSummary(t, s, claim, "cleanup-check-1-summary", sum, at.Add(20*time.Millisecond))

	// Simulate the member workspace being a scratch directory that the
	// Runner/Team removes when the round ends; only the Server's archive
	// and original store survive.
	workspace := filepath.Join(t.TempDir(), "worker-workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "scratch.log"), []byte("ephemeral"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Finish and archive the issue, then reclaim its online event files as
	// a real sweep would after the online window.
	if err := s.Finish(context.Background(), claim, r); err != nil {
		t.Fatalf("finish: %v", err)
	}
	clockBase := s.now()
	s.now = func() time.Time { return clockBase.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if err := os.RemoveAll(workspace); err != nil {
		t.Fatal(err)
	}
	serverID := hash(claim, "cleanup-check-1-summary")
	if _, err := os.Stat(filepath.Join(s.logdir(project, issue), serverID+".json")); !os.IsNotExist(err) {
		t.Fatalf("live online event file should be gone after sweep: %v", err)
	}

	// List stays concise, pointing at the archived body.
	pageRec := journalTestGet(t, h, "/api/logs?page=1&limit=100&project="+url.QueryEscape(project)+
		"&issue="+url.QueryEscape(issue)+"&kind=journal&agent=dev")
	if pageRec.Code != http.StatusOK {
		t.Fatalf("post-cleanup list answered %d: %s", pageRec.Code, pageRec.Body.String())
	}
	var page p.LogPage
	if err := json.Unmarshal(pageRec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if !page.Complete || len(page.Events) != 1 {
		t.Fatalf("post-cleanup list wrong: complete=%v events=%d", page.Complete, len(page.Events))
	}
	item := page.Events[0]
	if item.ID != serverID || !item.TextOmitted || item.Summary == "" || item.Origin == nil {
		t.Fatalf("post-cleanup list item not concise/located: %+v", item)
	}
	if item.Origin.Storage != "archive" && item.Origin.Storage != "segment" {
		t.Fatalf("post-cleanup origin storage=%q", item.Origin.Storage)
	}

	// Detail and originals still resolve from the archive + original store.
	detail := journalTestDetail(t, h, project, issue, serverID)
	if detail.Journal == nil || detail.Journal.Outcome != "failed" ||
		len(detail.Journal.Gaps) != 1 || detail.Journal.Gaps[0] != sum.Gaps[0] ||
		len(detail.Journal.Files) != 1 {
		t.Fatalf("post-cleanup journal detail wrong: %+v", detail.Journal)
	}
	f := detail.Journal.Files[0]
	if f.Rel != "bodies/stdout.raw" || f.Digest != dLong || f.Status != "online" || f.DownloadURL == "" {
		t.Fatalf("post-cleanup journal file wrong: %+v", f)
	}
	if got := journalTestFile(t, h, f.DownloadURL); got != longReport {
		t.Fatalf("post-cleanup original mismatch (%d vs %d)", len(got), len(longReport))
	}
	// The middle is still verifiable after cleanup.
	mid := strings.Index(longReport, middle)
	req := httptest.NewRequest(http.MethodGet, f.DownloadURL, nil)
	req.SetBasicAuth("admin", "pw")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", mid-5, mid+len(middle)+5))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || !strings.Contains(rec.Body.String(), middle) {
		t.Fatalf("post-cleanup middle range answered %d: %q", rec.Code, rec.Body.String())
	}

	// Rebuilding the projection from authoritative originals keeps the same
	// detail and compact list.
	if _, err := s.RebuildLogIndex(context.Background()); err != nil {
		t.Fatalf("rebuild index: %v", err)
	}
	again := journalTestDetail(t, h, project, issue, serverID)
	if again.Journal == nil || len(again.Journal.Files) != 1 ||
		again.Journal.Files[0].Status != "online" || again.Journal.Files[0].DownloadURL != f.DownloadURL {
		t.Fatalf("post-rebuild journal detail changed: %+v", again.Journal)
	}
}
