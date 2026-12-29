package server

import (
	"context"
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
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func TestArchivedArtifactReclaim1018(t *testing.T) {
	s, host, pr, _ := setup(t, false)
	httpServer := httptest.NewServer(acc639Handler(t, s))
	t.Cleanup(httpServer.Close)
	first := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	old := node.NewClient(httpServer.URL, "exec-secret", first.Claim, t.TempDir())
	session := p.RunSession(first.Claim)
	meta := p.ProgressCommitMeta{Start: first.Base, Base: first.Base, Digest: first.Digest}
	coveredTip := first.Base
	for round := 1; round <= 9; round++ {
		member, start := "windows-vm-prototype", first.Base
		var head string
		switch {
		case round < 4:
			start = coveredTip
			coveredTip = progressChild(t, pr.Path, start, fmt.Sprintf("prototype %d", round))
			head = coveredTip
		case round == 4:
			start, head = coveredTip, coveredTip // this round only produced shared files
		default:
			member = fmt.Sprintf("dev-%d", round)
			head = progressChild(t, pr.Path, start, member)
		}
		meta.Workers = append(meta.Workers, p.ProgressWorker{Session: session, Member: member, Delegation: round, Start: start, Head: head})
	}
	publish := func(round int, id, path, body string) string {
		t.Helper()
		digest, err := old.ArchiveArtifact(t.Context(), p.Event{ID: id, Kind: "artifact", Agent: "windows-vm-prototype", Role: "worker",
			Session: session, Delegation: round, Text: path}, strings.NewReader(body), "")
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	for round := 1; round <= 4; round++ {
		digest := publish(round, fmt.Sprintf("manual-%d", round), "delivery/manual.md", fmt.Sprintf("manual version %d", round))
		if round == 4 {
			for i := 1; i <= 15; i++ {
				publish(round, fmt.Sprintf("raw-%d", i), fmt.Sprintf("tests/raw-%d.txt", i), fmt.Sprintf("raw record %d", i))
			}
		}
		worker := meta.Workers[round-1]
		var commits []string
		if worker.Head != worker.Start {
			commits = []string{worker.Head}
		}
		logProgressWorkerEvent(t, s, first, p.Event{ID: fmt.Sprintf("done-%d", round), Kind: "done", Agent: "windows-vm-prototype",
			Role: "worker", Delegation: round, Commits: commits, WorkerDigest: first.Digest})
		if round == 3 {
			if err := old.RecordReview(t.Context(), p.Review{Round: 1, Decision: "approve", Message: "manual verified", Digest: first.Digest,
				Reviewer: "builtin", Guidance: "aa110001", Object: "delivery/manual.md", ObjectDigest: digest}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Keep the Git snapshot at nine sources until the next claim reconciles it.
	ref, err := p.ProgressRef(first.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	version := parallelProgressCommit(t, pr.Path, meta, meta.Parents())
	gitTest(t, pr.Path, "update-ref", ref, version)
	if err := s.dropLease(first.Claim); err != nil {
		t.Fatal(err)
	}
	// Exercise recovery from the packed issue archive and compressed file store.
	packed := issueArchive{Project: pr.Name, Issue: first.Issue.ID, Phase: "compressed", Prints: map[string]string{}}
	if err := os.MkdirAll(s.iaDir(pr.Name, first.Issue.ID), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.packOnline(pr.Name, first.Issue.ID, s.logdir(pr.Name, first.Issue.ID), s.now(), &packed); err != nil {
		t.Fatal(err)
	}
	if err := s.compressOne(s.artifactDir(pr.Name, first.Issue.ID), hash("manual version 4")); err != nil {
		t.Fatal(err)
	}
	host.base = progressChild(t, pr.Path, coveredTip, "advance target")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+pr.Base, host.base)
	next := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if next.Progress == nil {
		t.Fatal("pending code work disappeared")
	}
	recovered, err := parseProgressCommit(t.Context(), pr.Path, next.Progress.Version)
	if err != nil || len(recovered.Workers) != 5 {
		t.Fatalf("recovered Git sources = %+v, %v", recovered.Workers, err)
	}
	for _, worker := range recovered.Workers {
		if worker.Member == "windows-vm-prototype" {
			t.Fatalf("archive source became pending code work: %+v", worker)
		}
	}
	if next.ArchivedArtifacts == nil || len(next.ArchivedArtifacts.Recent) > 6 {
		t.Fatalf("invalid claim preview: %+v", next.ArchivedArtifacts)
	}
	var latest, reviewed bool
	for _, item := range next.ArchivedArtifacts.Recent {
		latest = latest || item.Path == "delivery/manual.md" && item.Delegation == 4 && item.LatestHandback && item.ReviewRound == 0
		reviewed = reviewed || item.Path == "delivery/manual.md" && item.Delegation == 3 && !item.LatestHandback && item.ReviewRound == 1
	}
	if !latest || !reviewed {
		t.Fatalf("claim preview did not distinguish versions: %+v", next.ArchivedArtifacts.Recent)
	}
	client := node.NewClient(httpServer.URL, "exec-secret", next.Claim, t.TempDir())
	q := p.ArchivedArtifactQuery{Member: "windows-vm-prototype"}
	var files []p.ArchivedArtifact
	for {
		page, err := client.ListArchivedArtifacts(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, page.Artifacts...)
		if page.NextBefore == "" {
			break
		}
		q.Before = page.NextBefore
	}
	if len(files) != 19 {
		t.Fatalf("published versions = %d, want 19", len(files))
	}
	for id, want := range map[string]string{"manual-4": "manual version 4", "manual-3": "manual version 3", "raw-15": "raw record 15"} {
		var got strings.Builder
		if err := client.FetchArchivedArtifact(t.Context(), p.ArchiveEventID(first.Claim, id), &got); err != nil || got.String() != want {
			t.Fatalf("read %s = %q, %v", id, got.String(), err)
		}
	}
	// The fresh Runner has no work files from the former claim.
	// Drive the claimed job through an actual Lead session and its MCP tool.
	bin := progressTeamModelBin(t)
	lead := writeProgressTeamModel(t, bin, "archive-lead", fmt.Sprintf(`
query() {
  cids=$((cids+1))
  call "$1"
}
cat > "$counter.prompt" || exit 31
grep -q 'latest handback' "$counter.prompt" || exit 32
grep -q 'reviewed version (round 1, approve)' "$counter.prompt" || exit 33
if grep -q 'raw record 15' "$counter.prompt"; then exit 34; fi
query '{"name":"cv_team","arguments":{"archive":true,"member":"windows-vm-prototype","artifact":"delivery/manual.md"}}'
case "$out" in *%s*%s*) ;; *) exit 35 ;; esac
query '{"name":"cv_team","arguments":{"ref":"%s"}}'
case "$out" in *"manual version 4"*) ;; *) exit 36 ;; esac
query '{"name":"cv_team","arguments":{"ref":"%s"}}'
case "$out" in *"raw record 15"*) ;; *) exit 37 ;; esac
query '{"name":"cv_wait","arguments":{"platform":"windows/amd64","summary":"Verify on Windows after inspecting the archived records."}}'
`, p.ArchiveEventID(first.Claim, "manual-4"), p.ArchiveEventID(first.Claim, "manual-3"),
		p.ArchiveEventID(first.Claim, "manual-4"), p.ArchiveEventID(first.Claim, "raw-15")))
	cfg := node.Config{Server: httpServer.URL, Runtime: t.TempDir(), Models: p.Models{
		Lead: []string{lead}, TimeoutSeconds: 15,
	}}
	// End the scripted turn through the native handoff rather than leaving
	// the test waiting for a human reply. This is a simulated platform.
	next.Platforms = []string{"windows/amd64"}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if err := node.Execute(ctx, cfg, "exec-secret", next, team.Dispatch); err != nil {
		events, _ := s.Logs(t.Context(), pr.Name, first.Issue.ID)
		t.Fatalf("real Lead archive recovery: %v (%s)", err, progressEventTail(events, 12))
	}
}

func TestArchivedArtifactScopeAndReadFailures(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	otherProject := p.Project{Name: "other", Kind: "local", Path: testRepo(t), Base: pr.Base}
	s.projects[otherProject.Name] = otherProject
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v", err)
	}
	for _, other := range []p.Job{
		{Claim: token(), Project: pr, Issue: p.Issue{ID: "another"}},
		{Claim: token(), Project: otherProject, Issue: j.Issue},
	} {
		if err := s.admitClaim(t.Context(), other); err != nil {
			t.Fatal(err)
		}
	}
	otherIssueClaim := s.issueLeaseKey(pr.Name, "another")
	otherProjectClaim := s.issueLeaseKey(otherProject.Name, j.Issue.ID)
	h := acc639Handler(t, s)
	httpServer := httptest.NewServer(h)
	t.Cleanup(httpServer.Close)
	client := node.NewClient(httpServer.URL, "exec-secret", j.Claim, t.TempDir())
	publish := func(id, body string) string {
		t.Helper()
		digest, err := client.ArchiveArtifact(t.Context(), p.Event{ID: id, Kind: "artifact", Agent: "w", Role: "worker",
			Delegation: 1, Text: "delivery/same-name.md"}, strings.NewReader(body), "")
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	good := publish("good", "good contents")
	damaged := publish("damaged", "version to corrupt")
	missing := publish("missing", "version to remove")
	private, err := client.ArchiveArtifact(t.Context(), p.Event{ID: "private", Kind: p.OriginalKind, Agent: "w", Role: "worker"},
		strings.NewReader("private original"), "")
	if err != nil {
		t.Fatal(err)
	}
	unpublished := hash("pending contents")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, artifactRequest(http.MethodPut, "artifact", unpublished, "delivery/pending.txt", "pending", j.Claim, strings.NewReader("pending contents")))
	if w.Code != http.StatusOK {
		t.Fatalf("upload-only: %d %s", w.Code, w.Body)
	}
	// The write path of older Runners accepted this event shape. Its content
	// must never be discoverable or readable through the reference.
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "traversal", Kind: "artifact", Agent: "w", Role: "worker",
		Text: "../delivery/same-name.md", To: good, Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}

	get := func(claim, secret string, q url.Values, status int, message string) {
		t.Helper()
		q.Set("kind", "artifact")
		r := httptest.NewRequest(http.MethodGet, execPath+"artifact?"+q.Encode(), nil)
		r.Header.Set("Authorization", "Bearer "+secret)
		r.Header.Set("X-ClickVibe-Claim", claim)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status || !strings.Contains(w.Body.String(), message) ||
			strings.Contains(w.Body.String(), j.Claim) || strings.Contains(w.Body.String(), s.root) {
			t.Fatalf("HTTP %d want %d containing %q, got %q", w.Code, status, message, w.Body.String())
		}
	}
	ref := func(id string) url.Values { return url.Values{"ref": {p.ArchiveEventID(j.Claim, id)}} }
	get(j.Claim, "exec-secret", ref("good"), http.StatusOK, "good contents")
	get(j.Claim, "wrong", ref("good"), http.StatusUnauthorized, "authentication required")
	get(otherIssueClaim, "exec-secret", ref("good"), http.StatusNotFound, "reference not found")
	get(otherProjectClaim, "exec-secret", ref("good"), http.StatusNotFound, "reference not found")
	for _, id := range []string{"forged", "traversal", "private", "pending"} {
		get(j.Claim, "exec-secret", ref(id), http.StatusNotFound, "reference not found")
	}
	get(j.Claim, "exec-secret", url.Values{"ref": {"../good"}}, http.StatusBadRequest, "invalid artifact")
	get(j.Claim, "exec-secret", url.Values{"ref": {p.ArchiveEventID(j.Claim, "good")}, "digest": {damaged}}, http.StatusNotFound, "reference not found")
	get(j.Claim, "exec-secret", url.Values{"digest": {private}}, http.StatusForbidden, "no shared publication")
	get(j.Claim, "exec-secret", url.Values{"digest": {unpublished}}, http.StatusForbidden, "no shared publication")
	get(otherProjectClaim, "exec-secret", url.Values{"digest": {good}}, http.StatusForbidden, "no shared publication")
	get(j.Claim, "exec-secret", url.Values{"digest": {good}, "path": {"../good"}}, http.StatusBadRequest, "current claim")
	adir := s.artifactDir(pr.Name, j.Issue.ID)
	if err := os.Remove(filepath.Join(adir, missing)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, damaged), []byte("wrong data"), 0600); err != nil {
		t.Fatal(err)
	}
	for id, cause := range map[string]string{"missing": "file missing", "damaged": "corrupt", "pending": "reference not found"} {
		var data strings.Builder
		err := client.FetchArchivedArtifact(t.Context(), p.ArchiveEventID(j.Claim, id), &data)
		if err == nil || !strings.Contains(err.Error(), cause) || data.Len() != 0 {
			t.Fatalf("read %s returned %q, %v", id, data.String(), err)
		}
	}
	page, err := client.ListArchivedArtifacts(t.Context(), p.ArchivedArtifactQuery{Member: "w"})
	if err != nil || len(page.Artifacts) != 3 {
		t.Fatalf("archive listing = %+v, %v", page, err)
	}
	if err := s.dropLease(j.Claim); err != nil {
		t.Fatal(err)
	}
	get(j.Claim, "exec-secret", ref("good"), http.StatusConflict, "claim is not active")
	if err := client.FetchArchivedArtifact(t.Context(), p.ArchiveEventID(j.Claim, "good"), io.Discard); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("stale client read: %v", err)
	}
}

func TestArchiveDiscoveryDoesNotGuessReviewSource(t *testing.T) {
	id := func(name string) string { return p.ArchiveEventID("claim", name) }
	digest := digest64(t, "same bytes")
	events := []p.Event{
		{ID: id("published-a"), Kind: "artifact", Agent: "a", Session: p.RunSession("one"), Delegation: 1, Text: "report", To: digest},
		{ID: id("done-a"), Kind: "done", Agent: "a", Session: p.RunSession("one"), Delegation: 1},
		{ID: id("published-b"), Kind: "artifact", Agent: "b", Session: p.RunSession("one"), Delegation: 1, Text: "report", To: digest},
		{ID: id("stopped-a"), Kind: "stop", To: "a", Session: p.RunSession("one"), Delegation: 1},
	}
	got := projectIssueArtifacts(events, []p.Review{{Round: 1, Decision: "approve", Object: "report", ObjectDigest: digest}})
	if len(got) != 2 || got[0].HandedBack || got[0].ReviewRound != 0 || !got[1].HandedBack || !got[1].Withdrawn || !got[1].LatestHandback || got[1].ReviewRound != 0 {
		t.Fatalf("ambiguous or withdrawn evidence promoted: %+v", got)
	}
}

func TestArchiveDiscoveryFollowsRecordedContinuation(t *testing.T) {
	ref := func(id string) string { return p.ArchiveEventID("claim", id) }
	oldSession, newSession := p.RunSession("old"), p.RunSession("new")
	original := p.WorkerSource{Session: oldSession, Member: "author", Delegation: 1}
	v1, v2 := hash("first version"), hash("second version")
	events := []p.Event{
		{ID: ref("v1"), Kind: "artifact", Agent: "author", Session: oldSession, Delegation: 1, Text: "report", To: v1},
		{ID: ref("done-v1"), Kind: "done", Agent: "author", Session: oldSession, Delegation: 1},
		{ID: ref("assign"), Kind: "assign", To: "successor", Session: newSession, Delegation: 1, WorkerSource: &original},
		{ID: ref("v2"), Kind: "artifact", Agent: "successor", Session: newSession, Delegation: 1, Text: "report", To: v2},
		{ID: ref("done-v2"), Kind: "done", Agent: "successor", Session: newSession, Delegation: 1},
	}
	got := projectIssueArtifacts(events, []p.Review{
		{Round: 1, Decision: "changes", Object: "report", ObjectDigest: v1},
		{Round: 2, Decision: p.DecisionInvite, Object: "report", ObjectDigest: v2},
	})
	if len(got) != 2 || got[0].Ref != ref("v2") || !got[0].LatestHandback || got[0].ReviewRound != 0 || got[0].ReviewInvite != 2 ||
		got[1].Ref != ref("v1") || got[1].LatestHandback || got[1].ReviewRound != 1 || got[0].name != got[1].name {
		t.Fatalf("continuation and review history diverged: %+v", got)
	}
}

func TestArchivedArtifactClientVerifiesDownloadDigest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(p.ArtifactDigestHeader, hash("expected bytes"))
		_, _ = io.WriteString(w, "different bytes")
	}))
	t.Cleanup(server.Close)
	client := node.NewClient(server.URL, "exec-secret", "claim", t.TempDir())
	err := client.FetchArchivedArtifact(t.Context(), p.ArchiveEventID("old", "report"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "digest verification") {
		t.Fatalf("Runner accepted corrupt transfer: %v", err)
	}
}
