package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestWorkerProgressReclaimsAdoptionOutsideFullSnapshot(t *testing.T) {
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
	log := func(j p.Job, e p.Event) {
		t.Helper()
		e.Session = p.RunSession(j.Claim)
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	save := func(j p.Job, repo string, meta p.ProgressCommitMeta, expected string) string {
		t.Helper()
		version := parallelProgressCommit(t, repo, meta, meta.Parents())
		bundle := progressBundleBytes(t, repo, "refs/clickvibe/bundle", version, j.Base)
		upload := progressUploadFor(t, j, meta, version, expected)
		upload.Progress.Start = meta.Start
		w := httptest.NewRecorder()
		acc639Handler(t, s).ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
		if w.Code != http.StatusOK {
			t.Fatalf("save Worker progress: HTTP %d %s", w.Code, w.Body)
		}
		return version
	}

	first := claim()
	repo := progressClone(t, pr, first.Base)
	head := progressCommitFile(t, repo, "draft.txt", "unfinished test")
	gitTest(t, repo, "checkout", "--detach", first.Base)
	divergent := progressCommitFile(t, repo, "other.txt", "unrelated draft")
	meta := p.ProgressCommitMeta{Base: first.Base, Start: first.Base, Digest: first.Digest}
	names := []string{"chain", "exact", "no-assign", "no-done", "answer-only", "empty-done", "cross-session", "cross-round",
		"wrong-origin", "wrong-head", "no-adopt", "origin-not-in-handback", "handback-not-in-adoption", "adoption-not-in-candidate"}
	continuationCount := len(names)
	for len(names) < p.ProgressMaxSources-1 {
		names = append(names, "filler-"+strconv.Itoa(len(names)))
	}
	for _, name := range names {
		worker := p.ProgressWorker{Session: p.RunSession(first.Claim), Member: name, Delegation: 1, Start: first.Base, Head: head}
		if name == "origin-not-in-handback" {
			worker.Head = divergent
		}
		log(first, p.Event{ID: "assign-" + name, Kind: "assign", Agent: "lead", Role: "lead", To: name, Delegation: 1})
		if name == "cross-session" {
			log(first, p.Event{ID: "done-" + name, Kind: "done", Agent: name, Role: "worker", Delegation: 1,
				Commits: []string{head}, WorkerDigest: first.Digest})
		}
		meta.Workers = append(meta.Workers, worker)
	}
	firstVersion := save(first, repo, meta, "")
	expire(first)

	second := claim()
	repo = fetchLifecycleProgress(t, s, second)
	firstOrigin := meta.Workers[0].Source()
	gitTest(t, repo, "checkout", "--detach", head)
	bridgeHead := progressCommitFile(t, repo, "bridge.txt", "first continuation")
	bridge := p.ProgressWorker{Session: p.RunSession(second.Claim), Member: "bridge", Delegation: 1, Start: head, Head: bridgeHead, HandedBack: true}
	log(second, p.Event{ID: "assign-bridge", Kind: "assign", Agent: "lead", Role: "lead", To: bridge.Member, Delegation: 1, WorkerSource: &firstOrigin})
	log(second, p.Event{ID: "done-bridge", Kind: "done", Agent: bridge.Member, Role: "worker", Delegation: 1,
		Commits: []string{bridgeHead}, WorkerDigest: second.Digest})
	continuations := append([]p.ProgressWorker{bridge}, meta.Workers[1:continuationCount]...)
	meta.Workers = append(meta.Workers, bridge)
	secondVersion := save(second, repo, meta, firstVersion)
	expire(second)

	third := claim()
	if got, ok := third.WorkerProgressFor(secondVersion, firstOrigin); !ok || got.CoveredBy != bridge.Source() {
		t.Fatalf("expected CoveredBy link before resuming the bridge: %+v (%v)", got, ok)
	}
	repo = fetchLifecycleProgress(t, s, third)
	gitTest(t, repo, "checkout", "--detach", bridgeHead)
	handback := progressCommitFile(t, repo, "finished.txt", "verified continuation")
	gitTest(t, repo, "merge", "--no-ff", "-m", "include the unrelated draft too", divergent)
	adopted := gitTest(t, repo, "rev-parse", "HEAD")
	gitTest(t, repo, "checkout", "--detach", handback)
	alternateAdoption := progressCommitFile(t, repo, "alternate.txt", "adoption absent from current candidate")
	gitTest(t, pr.Path, "fetch", "--no-tags", repo, alternateAdoption)
	gitTest(t, repo, "checkout", "--detach", adopted)
	meta.Candidate = progressCommitFile(t, repo, "candidate.txt", "candidate includes the recorded adoption")
	for _, worker := range continuations {
		name, source := worker.Member, worker.Source()
		assign := p.Event{ID: "assign-" + name, Kind: "assign", Agent: "lead", Role: "lead", To: name, Delegation: 1, WorkerSource: &source}
		done := p.Event{ID: "done-" + name, Kind: "done", Agent: name, Role: "worker", Delegation: 1,
			Commits: []string{handback}, WorkerDigest: third.Digest}
		adopt := p.Event{ID: "adopt-" + name, Kind: "adopt", Agent: "team", Role: "system", To: name, Delegation: 1,
			WorkerSource: &source, Commits: []string{handback}, Candidate: adopted}
		switch name {
		case "answer-only":
			done.Kind, done.WorkerDigest = "message", ""
		case "empty-done":
			done.Commits, adopt.Commits = nil, nil
		case "cross-session":
			adopt.Commits = []string{head}
		case "cross-round":
			done.Delegation++
		case "wrong-origin":
			wrong := meta.Workers[len(meta.Workers)-2].Source()
			assign.WorkerSource = &wrong
		case "wrong-head":
			adopt.Commits = []string{bridgeHead}
		case "handback-not-in-adoption":
			adopt.Candidate = bridgeHead
		case "adoption-not-in-candidate":
			adopt.Candidate = alternateAdoption
		}
		if name != "no-assign" {
			log(third, assign)
		}
		if name != "no-done" && name != "cross-session" {
			log(third, done)
		}
		if name != "no-adopt" {
			log(third, adopt)
		}
	}
	fullVersion := save(third, repo, meta, secondVersion)
	expire(third)
	host.issues[0].Body = "subsequent requirement changes are checked separately"

	fourth := claim()
	repo = fetchLifecycleProgress(t, s, fourth)
	fetched, err := parseProgressCommit(t.Context(), repo, fullVersion)
	if err != nil {
		t.Fatal(err)
	}
	if len(fetched.Workers) != 32 || fetched.Candidate != meta.Candidate || fourth.Digest == third.Digest {
		t.Fatalf("expected the same full snapshot and integrated candidate with a new issue digest: %+v", fetched)
	}
	for _, worker := range fetched.Workers {
		got, ok := fourth.WorkerProgressFor(fullVersion, worker.Source())
		want := ""
		switch worker.Member {
		case "chain", "bridge", "exact":
			want = adopted
		}
		if !ok || got.AdoptedBy != want || worker.AdoptedBy != "" || worker.HandedBack != (worker.Member == "bridge") {
			t.Errorf("reclaimed %s: summary %+v (%v), want adoption %q with original handback fields: %+v", worker.Member, got, ok, want, worker)
		}
	}
}
