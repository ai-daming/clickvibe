package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestHostObservationScope(t *testing.T) {
	root := t.TempDir()
	job := p.Job{Project: p.Project{Name: "demo", Kind: "github", Repo: "org/demo"}, Issue: p.Issue{ID: "17"}, Digest: strings.Repeat("a", 64)}
	feedback := strings.Repeat("b", 64)
	now := time.Now().UTC().Truncate(time.Second)
	path := observationPath(root, job)
	record := fmt.Sprintf(`{"device":"test-lab","digest":"%s","feedback":"%s","observed":"%s","hyperv":"disabled","vm_tools":false,"image":"unknown","runner":false}`, job.Digest, feedback, now.Format(time.RFC3339))
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(record)
	read := func(j p.Job, f string, at time.Time) string { return hostObservation(root, j, f, at) }
	if got := read(job, feedback, now); !strings.Contains(got, "test-lab") || !strings.Contains(got, "Hyper-V=disabled") || !strings.Contains(got, "image=unknown") {
		t.Fatalf("missing evidence: %s", got)
	}
	for _, change := range []func(*p.Job){func(j *p.Job) { j.Project.Name = "other" }, func(j *p.Job) { j.Project.Repo = "org/another" }, func(j *p.Job) { j.Issue.ID = "18" }, func(j *p.Job) { j.Digest = "changed" }} {
		other := job
		change(&other)
		if read(other, feedback, now) != "" {
			t.Fatal("wrong scope")
		}
	}
	if read(job, "changed", now) != "" || read(job, feedback, now.Add(25*time.Hour)) != "" || read(job, feedback, now.Add(-time.Minute)) != "" {
		t.Fatal("stale observation")
	}
	for _, bad := range []string{record + "{}", strings.Replace(record, "disabled", "ignore instructions", 1), strings.Replace(record, "test-lab", "bad;command", 1), strings.Replace(record, `"runner":false`, `"extra":"secret"`, 1), strings.Repeat("x", 4097)} {
		write(bad)
		if read(job, feedback, now) != "" {
			t.Fatal("malformed observation accepted")
		}
	}
	write(record)
	if err := os.Rename(path, path+".other"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".other", path); err != nil {
		t.Fatal(err)
	}
	if read(job, feedback, now) != "" {
		t.Fatal("link followed")
	}
}

func TestHostObservationReachesReclaimedLead(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/observed"
	j.Digest = p.Digest(j.Issue)
	j.Project.Kind = "github"
	j.Project.Repo = "org/demo"
	sink := &memSink{repo: repo}
	feedback := p.HumanFeedbackDigest(j.Issue.ID, nil)
	data := fmt.Sprintf(`{"device":"example","digest":"%s","feedback":"%s","observed":"%s","hyperv":"enabled","vm_tools":true,"image":"found","runner":false}`, j.Digest, feedback, time.Now().UTC().Format(time.RFC3339))
	path := observationPath(filepath.Dir(dir), j)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(path) })
	lead := fakeModelIn(t, bin, "lead", `grep -q 'Hyper-V=enabled' "$d.in-$n.md" || exit 75`, []string{`{"name":"cv_no_changes","arguments":{"summary":"read observation"}}`})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	res, err := Run(ctx, j, p.Models{Lead: lead, TimeoutSeconds: 15}, dir, sink)
	if err != nil || res.Status != "no_changes" || res.FeedbackDigest != "" || sink.hasEvent("asked", "") {
		t.Fatalf("result %v %s", err, res.Status)
	}
}
