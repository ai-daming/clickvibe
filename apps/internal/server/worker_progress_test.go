package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestWorkerProgressClaimAcrossMachines(t *testing.T) {
	t.Parallel()
	s, host, pr, _ := setup(t, false)
	server := httptest.NewServer(acc639Handler(t, s))
	t.Cleanup(server.Close)
	claim := func() p.Job {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, execPath+"claim/work", nil)
		r.Header.Set("Authorization", "Bearer exec-secret")
		r.Header.Set(p.ProgressCapabilityHeader, p.ProgressFormatV2)
		w := httptest.NewRecorder()
		server.Config.Handler.ServeHTTP(w, r)
		var j p.Job
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &j) != nil || j.Claim == "" {
			t.Fatalf("ordinary claim: HTTP %d %s", w.Code, w.Body)
		}
		return j
	}
	expire := func(j p.Job) {
		s.leases.Lock()
		defer s.leases.Unlock()
		s.active[j.Claim].Until = s.now().Add(-time.Second)
	}
	log := func(j p.Job, e p.Event) p.Event {
		t.Helper()
		e.Session = p.RunSession(j.Claim)
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	save := func(j p.Job, repo string, meta p.ProgressCommitMeta, expected string) string {
		t.Helper()
		version := parallelProgressCommit(t, repo, meta, meta.Parents())
		bundle := progressBundleBytes(t, repo, "refs/clickvibe/bundle", version, j.Base)
		upload := progressUploadFor(t, j, meta, version, expected)
		upload.Progress.Start = meta.Start
		w := httptest.NewRecorder()
		server.Config.Handler.ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
		if w.Code != http.StatusOK {
			t.Fatalf("save progress: HTTP %d %s", w.Code, w.Body)
		}
		return version
	}
	fetch := func(j p.Job, version string) (string, p.ProgressCommitMeta) {
		t.Helper()
		if j.Progress == nil || j.Progress.Version != version {
			t.Fatalf("claim snapshot: %+v, want %s", j.Progress, version)
		}
		repo := t.TempDir()
		gitTest(t, repo, "init")
		gitTest(t, repo, "-c", "http.extraHeader=Authorization: Bearer exec-secret",
			"-c", "http.extraHeader=X-ClickVibe-Claim: "+j.Claim,
			"fetch", "--no-tags", server.URL+execPath+"git", j.Progress.Ref+":"+j.Progress.Ref)
		if got := gitTest(t, repo, "rev-parse", j.Progress.Ref); got != version {
			t.Fatalf("fetched %s, want %s", got, version)
		}
		meta, err := parseProgressCommit(t.Context(), repo, version)
		if err != nil {
			t.Fatal(err)
		}
		return repo, meta
	}
	summary := func(j p.Job, version string, want p.WorkerProgressSummary) {
		t.Helper()
		if got, ok := j.WorkerProgressFor(version, want.Source); !ok || got != want {
			t.Fatalf("source %+v: got %+v (%t), want %+v", want.Source, got, ok, want)
		}
	}

	first := claim()
	repo := progressClone(t, pr, first.Base)
	meta := p.ProgressCommitMeta{Start: first.Base, Base: first.Base, Digest: first.Digest}
	for _, id := range []string{"a", "b", "c", "d", "e", "legacy"} {
		gitTest(t, repo, "checkout", "--detach", first.Base)
		head := progressCommitFile(t, repo, id+".txt", id)
		task := "implement " + id
		if id == "a" {
			task += " with ghp_abcdef123456"
		}
		log(first, p.Event{ID: "assign-" + id, Kind: "assign", Agent: "lead", Role: "lead", To: id, Delegation: 1, Text: task})
		worker := p.ProgressWorker{Session: p.RunSession(first.Claim), Member: id, Delegation: 1, Start: first.Base, Head: head}
		if id != "b" {
			done := p.Event{ID: "done-" + id, Kind: "done", Agent: id, Role: "worker", Delegation: 1, Commits: []string{head}, WorkerDigest: first.Digest}
			if id == "legacy" {
				done.WorkerDigest = ""
			}
			log(first, done)
			worker.HandedBack = true
		}
		meta.Workers = append(meta.Workers, worker)
	}
	a, b, c, d, e, legacy := meta.Workers[0], meta.Workers[1], meta.Workers[2], meta.Workers[3], meta.Workers[4], meta.Workers[5]
	firstVersion := save(first, repo, meta, "")
	expire(first)
	host.issues[0].Body = "goal with an additional requirement"
	second := claim()
	repo, meta = fetch(second, firstVersion)
	if first.Digest == second.Digest {
		t.Fatal("new claim must use the edited requirement")
	}
	originalA := p.WorkerProgressSummary{Source: a.Source(), Task: p.Diagnostic("implement a with ghp_abcdef123456"), ApplicableDigest: first.Digest}
	if strings.Contains(originalA.Task, "ghp_abcdef123456") {
		t.Fatalf("task secret was not redacted: %q", originalA.Task)
	}
	summary(second, firstVersion, originalA)
	summary(second, firstVersion, p.WorkerProgressSummary{Source: b.Source(), Task: "implement b"})
	summary(second, firstVersion, p.WorkerProgressSummary{Source: legacy.Source(), Task: "implement legacy"})

	oldB, oldC, oldD, oldA, oldE := b.Source(), c.Source(), d.Source(), a.Source(), e.Source()
	stop := log(second, p.Event{ID: "withdraw-historical-c", Kind: "stop", Agent: "lead", Role: "lead", To: c.Member, WorkerSource: &oldC})
	continued := log(second, p.Event{ID: "continue-b", Kind: "assign", Agent: "lead", Role: "lead", To: b.Member, Delegation: 1, WorkerSource: &oldB, Text: "continue b"})
	log(second, p.Event{ID: "answer-b", Kind: "message", Agent: b.Member, Role: "worker", To: "lead", Delegation: 1, Text: "an answer, with no handback"})
	log(second, p.Event{ID: "continue-d", Kind: "assign", Agent: "lead", Role: "lead", To: d.Member, Delegation: 1, WorkerSource: &oldD, Text: "continue d"})
	log(second, p.Event{ID: "failed-d", Kind: "failure", Agent: d.Member, Role: "worker", Delegation: 1, Text: "merge conflict"})
	log(second, p.Event{ID: "assign-new-c", Kind: "assign", Agent: "lead", Role: "lead", To: c.Member, Delegation: 1, Text: "new c"})
	gitTest(t, repo, "checkout", "--detach", meta.Start)
	newC := progressCommitFile(t, repo, "new-c.txt", "new c")
	done := p.Event{ID: "done-new-c", Kind: "done", Agent: c.Member, Role: "worker", Session: p.RunSession(second.Claim),
		Delegation: 1, Commits: []string{newC}, WorkerDigest: strings.Repeat("f", 64)}
	if err := s.Log(t.Context(), second.Claim, done); err == nil || !strings.Contains(err.Error(), "not issued") {
		t.Fatalf("unissued handback version: %v", err)
	}
	done.WorkerDigest = second.Digest
	log(second, done)
	newESource := p.WorkerSource{Session: p.RunSession(second.Claim), Member: e.Member, Delegation: 1}
	log(second, p.Event{ID: "continue-e", Kind: "assign", Agent: "lead", Role: "lead", To: e.Member, Delegation: 1, WorkerSource: &oldE, Text: "continue e"})
	gitTest(t, repo, "checkout", "--detach", e.Head)
	newE := progressCommitFile(t, repo, "new-e.txt", "continued e")
	log(second, p.Event{ID: "done-new-e", Kind: "done", Agent: e.Member, Role: "worker", Delegation: 1,
		Commits: []string{newE}, WorkerDigest: second.Digest})

	invalid := stop
	invalid.ID = "withdraw-unclaimed-source"
	missing := oldC
	missing.Delegation++
	invalid.WorkerSource = &missing
	if err := s.Log(t.Context(), second.Claim, invalid); err == nil || !strings.Contains(err.Error(), "not recovered") {
		t.Fatalf("unclaimed source accepted: %v", err)
	}
	mutated := continued
	mutated.WorkerSource = &oldC
	if err := s.Log(t.Context(), second.Claim, mutated); err == nil || !strings.Contains(err.Error(), "ID conflict") {
		t.Fatalf("changed source replay online: %v", err)
	}

	gitTest(t, repo, "checkout", "--detach", a.Head)
	gitTest(t, repo, "merge", "--no-ff", "-m", "adopt the continued e", newE)
	meta.Candidate, meta.Digest = gitTest(t, repo, "rev-parse", "HEAD"), second.Digest
	meta.Workers[0].AdoptedBy = a.Head
	log(second, p.Event{ID: "adopt-a", Kind: "adopt", Agent: "team", Role: "system", To: a.Member, WorkerSource: &oldA, Commits: []string{a.Head}, Candidate: a.Head})
	log(second, p.Event{ID: "adopt-new-e", Kind: "adopt", Agent: "team", Role: "system", To: e.Member, Delegation: 1,
		WorkerSource: &oldE, Commits: []string{newE}, Candidate: meta.Candidate})
	t.Run("collaboration attributes recovered operations", func(t *testing.T) {
		w := collaborationGet(t, s, "admin", "pass", pr.Name, second.Issue.ID)
		if w.Code != http.StatusOK {
			t.Fatalf("collaboration: HTTP %d %s", w.Code, w.Body)
		}
		report := decodeCollaboration(t, w.Body.Bytes())
		current := p.RunSession(second.Claim)
		members := make(map[[2]string]collabMember)
		for _, m := range report.Members {
			members[[2]string{m.Session, m.ID}] = m
		}
		if m, exists := members[[2]string{current, a.Member}]; exists {
			t.Errorf("direct adoption created a member in the active session: %+v", m)
		}
		for _, tc := range []struct {
			source    p.WorkerSource
			stopped   bool
			commit    string
			candidate string
		}{
			{source: oldA, commit: a.Head, candidate: a.Head},
			{source: oldC, stopped: true},
			{source: p.WorkerSource{Session: current, Member: c.Member, Delegation: 1}},
			{source: oldE},
			{source: newESource, commit: newE, candidate: meta.Candidate},
		} {
			m := members[[2]string{tc.source.Session, tc.source.Member}]
			if m.Active != (tc.source.Session == current) || len(m.Rounds) != 1 ||
				m.Rounds[0].Round != tc.source.Delegation || m.Rounds[0].Stopped != tc.stopped {
				t.Errorf("source %+v: unexpected membership or withdrawal: %+v", tc.source, m)
			}
			if tc.commit == "" {
				if len(m.Adoptions) != 0 {
					t.Errorf("source %+v: unexpected adoptions: %+v", tc.source, m.Adoptions)
				}
			} else if len(m.Adoptions) != 1 || m.Adoptions[0].Round != tc.source.Delegation ||
				m.Adoptions[0].Candidate != tc.candidate || !slices.Equal(m.Adoptions[0].Commits, []string{tc.commit}) {
				t.Errorf("source %+v: expected adoption of %s into %s, got %+v", tc.source, tc.commit, tc.candidate, m.Adoptions)
			}
		}
	})
	wantCandidate := meta.Candidate
	meta.Workers = append(meta.Workers, p.ProgressWorker{
		Session: p.RunSession(second.Claim), Member: c.Member, Delegation: 1, Start: meta.Start, Head: newC, HandedBack: true,
	}, p.ProgressWorker{
		Session: newESource.Session, Member: e.Member, Delegation: 1, Start: e.Head, Head: newE, HandedBack: true, AdoptedBy: meta.Candidate,
	})
	secondVersion := save(second, repo, meta, firstVersion)

	arch := issueArchive{Project: pr.Name, Issue: second.Issue.ID, Phase: "compressed", Prints: map[string]string{}}
	if err := os.MkdirAll(s.iaDir(pr.Name, second.Issue.ID), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.packOnline(pr.Name, second.Issue.ID, s.logdir(pr.Name, second.Issue.ID), s.now(), &arch); err != nil {
		t.Fatal(err)
	}
	expire(second)
	if err := s.Log(t.Context(), second.Claim, continued); err != nil {
		t.Fatalf("archived replay of original linked event: %v", err)
	}
	if err := s.Log(t.Context(), second.Claim, mutated); err == nil || !strings.Contains(err.Error(), "ID conflict") {
		t.Fatalf("changed source replay archived: %v", err)
	}
	third := claim()
	repo, meta = fetch(third, secondVersion)
	if meta.Candidate != wantCandidate || meta.Workers[0].AdoptedBy != a.Head || meta.Workers[7].AdoptedBy != wantCandidate {
		t.Fatalf("adoption missing after the next fetch: %+v", meta)
	}
	for _, worker := range meta.Workers[:6] {
		if got := gitTest(t, repo, "show", worker.Head+":"+worker.Member+".txt"); got != worker.Member {
			t.Fatalf("lost Worker contents after another machine change: %q", got)
		}
	}
	summary(third, secondVersion, originalA)
	summary(third, secondVersion, p.WorkerProgressSummary{Source: b.Source(), Task: "implement b"})
	summary(third, secondVersion, p.WorkerProgressSummary{Source: c.Source(), Task: "implement c", Withdrawn: true})
	summary(third, secondVersion, p.WorkerProgressSummary{Source: d.Source(), Task: "implement d"})
	summary(third, secondVersion, p.WorkerProgressSummary{Source: e.Source(), Task: "implement e", CoveredBy: newESource})
	summary(third, secondVersion, p.WorkerProgressSummary{Source: legacy.Source(), Task: "implement legacy"})
	summary(third, secondVersion, p.WorkerProgressSummary{Source: meta.Workers[6].Source(), Task: "new c", ApplicableDigest: second.Digest})
	summary(third, secondVersion, p.WorkerProgressSummary{Source: newESource, Task: "continue e", ApplicableDigest: second.Digest})
	if _, ok := third.WorkerProgressFor(firstVersion, b.Source()); ok {
		t.Fatal("summary visible for the previous snapshot version")
	}
}

func TestWorkerProgressVerifiedContinuationWithoutNewCommit(t *testing.T) {
	t.Parallel()
	s, host, pr, _ := setup(t, false)
	claim := func() p.Job {
		t.Helper()
		return progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	}
	expire := func(j p.Job) {
		s.leases.Lock()
		defer s.leases.Unlock()
		s.active[j.Claim].Until = s.now().Add(-time.Second)
	}
	log := func(t *testing.T, j p.Job, e p.Event) {
		t.Helper()
		e.Session = p.RunSession(j.Claim)
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	save := func(t *testing.T, j p.Job, repo string, meta p.ProgressCommitMeta, expected string) (string, *httptest.ResponseRecorder) {
		t.Helper()
		version := parallelProgressCommit(t, repo, meta, meta.Parents())
		bundle := progressBundleBytes(t, repo, "refs/clickvibe/bundle", version, j.Base)
		upload := progressUploadFor(t, j, meta, version, expected)
		upload.Progress.Start = meta.Start
		w := httptest.NewRecorder()
		acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
		return version, w
	}

	first := claim()
	repo := progressClone(t, pr, first.Base)
	draft := p.ProgressWorker{Session: p.RunSession(first.Claim), Member: "draft", Delegation: 1, Start: first.Base,
		Head: progressCommitFile(t, repo, "draft.txt", "test to verify")}
	other := draft
	other.Member = "other"
	log(t, first, p.Event{ID: "assign-draft", Kind: "assign", Agent: "lead", Role: "lead", To: draft.Member, Delegation: 1})
	log(t, first, p.Event{ID: "assign-other", Kind: "assign", Agent: "lead", Role: "lead", To: other.Member, Delegation: 1})
	meta := p.ProgressCommitMeta{Base: first.Base, Start: first.Base, Digest: first.Digest, Workers: []p.ProgressWorker{draft, other}}
	firstVersion, w := save(t, first, repo, meta, "")
	if w.Code != http.StatusOK {
		t.Fatalf("save draft: HTTP %d %s", w.Code, w.Body)
	}
	expire(first)

	second := claim()
	if second.Progress == nil || second.Progress.Version != firstVersion {
		t.Fatalf("claim did not recover the draft: %+v", second.Progress)
	}
	repo = fetchLifecycleProgress(t, s, second)
	gitTest(t, repo, "checkout", "--detach", second.Progress.Start)
	gitTest(t, repo, "merge", "--ff", "--no-edit", draft.Head)
	start := gitTest(t, repo, "rev-parse", "HEAD")
	earlierHead := progressCommitFile(t, repo, "earlier.txt", "earlier round edits")
	gitTest(t, repo, "checkout", "--detach", start)
	divergentHead := progressCommitFile(t, repo, "divergent.txt", "different round edits")
	session := p.RunSession(second.Claim)
	for i, round := range []struct {
		id     string
		origin p.WorkerSource
		head   string
	}{
		{"different-source", other.Source(), earlierHead},
		{"divergent", draft.Source(), divergentHead},
		{"earlier", draft.Source(), earlierHead},
	} {
		log(t, second, p.Event{ID: "assign-" + round.id, Kind: "assign", Agent: "lead", Role: "lead",
			To: draft.Member, Delegation: i + 1, WorkerSource: &round.origin})
		meta.Workers = append(meta.Workers, p.ProgressWorker{Session: session, Member: draft.Member, Delegation: i + 1, Start: start, Head: round.head})
	}
	otherRound, divergent, earlier := meta.Workers[2], meta.Workers[3], meta.Workers[4]
	earlierVersion, w := save(t, second, repo, meta, firstVersion)
	if w.Code != http.StatusOK {
		t.Fatalf("save the earlier rounds: HTTP %d %s", w.Code, w.Body)
	}
	gitTest(t, repo, "checkout", "--detach", start)
	gitTest(t, repo, "merge", "--ff", "--no-edit", earlier.Head)
	start = gitTest(t, repo, "rev-parse", "HEAD")
	resumed := p.ProgressWorker{Session: session, Member: draft.Member, Delegation: 4,
		Start: start, Head: start, HandedBack: true}
	original := draft.Source()
	log(t, second, p.Event{ID: "assign-resumed", Kind: "assign", Agent: "lead", Role: "lead", To: resumed.Member, Delegation: resumed.Delegation,
		WorkerSource: &original, Text: "verify the draft"})
	// Team captures against the lead base, so the clean Worker still hands back its starting commit.
	log(t, second, p.Event{ID: "done-resumed", Kind: "done", Agent: resumed.Member, Role: "worker", Delegation: resumed.Delegation,
		Commits: []string{start}, WorkerDigest: second.Digest})

	empty := p.ProgressWorker{Session: resumed.Session, Member: "empty", Delegation: 1,
		Start: start, Head: start, HandedBack: true}
	log(t, second, p.Event{ID: "assign-empty", Kind: "assign", Agent: "lead", Role: "lead", To: empty.Member, Delegation: 1})
	log(t, second, p.Event{ID: "done-empty", Kind: "done", Agent: empty.Member, Role: "worker", Delegation: 1,
		WorkerDigest: second.Digest})
	for _, tc := range []struct {
		name    string
		kind    string
		commits []string
		digest  string
	}{
		{name: "wrong-head", kind: "done", commits: []string{meta.Start}, digest: second.Digest},
		{name: "empty-head", kind: "done", commits: []string{""}, digest: second.Digest},
		{name: "answer-only", kind: "message", commits: []string{start}},
		{name: "missing-evidence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := resumed
			invalid.Member = tc.name
			invalid.Delegation = 1
			log(t, second, p.Event{ID: "assign-" + tc.name, Kind: "assign", Agent: "lead", Role: "lead", To: invalid.Member, Delegation: invalid.Delegation})
			if tc.kind != "" {
				log(t, second, p.Event{ID: "result-" + tc.name, Kind: tc.kind, Agent: invalid.Member, Role: "worker",
					Delegation: invalid.Delegation, Commits: tc.commits, WorkerDigest: tc.digest})
			}
			rejected := meta
			rejected.Workers = append(slices.Clone(meta.Workers), invalid)
			_, w := save(t, second, repo, rejected, earlierVersion)
			if w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "Worker handoff does not match the recorded result") {
				t.Fatalf("save invalid handoff: HTTP %d %s", w.Code, w.Body)
			}
		})
	}

	meta.Workers = append(meta.Workers, resumed, empty)
	secondVersion, w := save(t, second, repo, meta, earlierVersion)
	if w.Code != http.StatusOK {
		t.Fatalf("save verified continuation: HTTP %d %s", w.Code, w.Body)
	}
	expire(second)

	third := claim()
	if third.Progress == nil || third.Progress.Version != secondVersion {
		t.Fatalf("claim did not recover the verified continuation: %+v", third.Progress)
	}
	for _, worker := range []p.ProgressWorker{resumed, empty} {
		got, ok := third.WorkerProgressFor(secondVersion, worker.Source())
		if !ok || got.ApplicableDigest != third.Digest {
			t.Errorf("reclaimed handoff %q: %+v (%t), want applicable digest %s", worker.Member, got, ok, third.Digest)
		}
	}
	for _, worker := range []p.ProgressWorker{draft, earlier, other, otherRound, divergent} {
		want := p.WorkerSource{}
		if worker == draft || worker == earlier {
			want = resumed.Source()
		}
		got, ok := third.WorkerProgressFor(secondVersion, worker.Source())
		if !ok || got.CoveredBy != want {
			t.Errorf("reclaimed draft %+v: %+v (%t), want covered by %+v", worker.Source(), got, ok, want)
		}
	}

	// Team withdraws the selected handoff and the predecessors confirmed by this claim.
	for _, item := range third.WorkerProgress {
		if item.Source == resumed.Source() || item.CoveredBy == resumed.Source() {
			source := item.Source
			log(t, third, p.Event{ID: "withdraw-" + source.Session + "-" + source.Member + "-" + strconv.Itoa(source.Delegation),
				Kind: "stop", Agent: "lead", Role: "lead", To: source.Member, WorkerSource: &source})
		}
	}
	expire(third)
	host.issues[0].Body = "a subsequent requirement change"
	fourth := claim()
	if fourth.Digest == third.Digest || fourth.Progress == nil || fourth.Progress.Version != secondVersion {
		t.Fatalf("claim did not recover the snapshot with the changed requirement: %+v", fourth.Progress)
	}
	for _, worker := range meta.Workers {
		wantWithdrawn := worker == resumed || worker == draft || worker == earlier
		if got, ok := fourth.WorkerProgressFor(secondVersion, worker.Source()); !ok || got.Withdrawn != wantWithdrawn {
			t.Errorf("reclaimed withdrawal %+v: %+v (%t), want withdrawn %t", worker.Source(), got, ok, wantWithdrawn)
		}
	}
}

func TestWorkerProgressLegacyArchivedFingerprint(t *testing.T) {
	t.Parallel()
	event := p.Event{Agent: "lead", Role: "lead", Kind: "assign", To: "a", Text: "original", Delegation: 1}
	legacy := `{"Agent":"lead","Role":"lead","Kind":"assign","To":"a","Text":"original","Session":"","Delegation":1,"ReviewRound":0,"Candidate":"","Commits":null,"Member":null}`
	if got, want := eventFingerprint(event), hash(legacy); got != want {
		t.Fatalf("legacy fingerprint = %s, want %s", got, want)
	}
}
