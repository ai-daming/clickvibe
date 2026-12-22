package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestProgressAcrossLeaseAndDelivery(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, true)
	ctx := t.Context()
	type change struct {
		p.ProgressSummary
		started bool
	}
	updates := make(chan change, 30)
	s.OnProgress(func(project, id string, summary p.ProgressSummary, started bool) {
		if project != pr.Name || id != "opaque" {
			t.Errorf("wrong progress destination: %q %q", project, id)
		}
		updates <- change{summary, started}
	})
	j, result := ready(t, s)
	h := execH(s)
	check := func(status string, live, action bool) p.ProgressSummary {
		t.Helper()
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil || it.Status != status || it.Progress == nil || it.Progress.NeedsAction != action {
			t.Fatalf("item %s: %+v %v, progress %+v", status, it, err, it.Progress)
		}
		rep := decodeCollaboration(t, collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID).Body.Bytes())
		if live && (rep.Progress == nil || !rep.Progress.Equal(*it.Progress)) || !live && rep.Progress != nil {
			t.Fatalf("collaboration disagrees with item: %+v vs %+v", rep.Progress, it.Progress)
		}
		if status != "starting" {
			timeout := time.After(3 * time.Second)
			for {
				select {
				case u := <-updates:
					if u.started == live && u.ProgressSummary.Equal(*it.Progress) {
						return *it.Progress
					}
				case <-timeout:
					t.Fatalf("did not publish %s: %+v", status, it.Progress)
				}
			}
		}
		return *it.Progress
	}
	s.setSnapshot(j.Claim, strings.NewReader(snapFixture), "private", "pass")
	if initial := check("starting", true, false); initial.ActiveAt != "" {
		t.Fatalf("pre-start tick advertised work: %+v", initial)
	}
	if len(updates) != 0 {
		t.Fatal("a claim alone announced work")
	}
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	check("running", true, false)
	if w := tickPost(h, "private", j.Claim, snapFixture); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	v := check("running", true, false)
	if v.ActiveAt == "" {
		t.Fatal(v)
	}
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "ask", Text: "private-discussion", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	answer := check("running", true, true)
	raw, _ := json.Marshal(answer)
	for _, hidden := range []string{"private-discussion", j.Claim, j.Branch, j.Head} {
		if hidden != "" && strings.Contains(string(raw), hidden) {
			t.Fatalf("unsafe progress: %s", raw)
		}
	}
	s.setQuestion(j.Claim, "ask", "")
	check("running", true, false)
	cs, err := s.comments(ctx, j.Claim)
	if err != nil {
		t.Fatal(err)
	}
	result.FeedbackDigest = p.FeedbackDigest(p.Transcript(cs))
	if err := s.Finish(ctx, j.Claim, result); err != nil {
		t.Fatal(err)
	}
	check("approval", false, true)
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: result.Head}); err != nil {
		t.Fatal(err)
	}
	check("closed", false, false)
}

func TestProgressQueueVerificationAndExpiredLease(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	_, j, _, _ := parkTwo(t, f, pr, s)
	it, err := s.Item(t.Context(), pr.Name, j.Issue.ID)
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if err != nil || it.Status != "starting" || it.Progress == nil || !it.Progress.Equal(progress(p.Item{Status: "queue"}, nil, time.Time{}, d.Rounds)) {
		t.Fatalf("queue verification must not announce development: %+v, %v", it.Progress, err)
	}
	s.now = func() time.Time { return time.Now().Add(2 * ttl) }
	rep := decodeCollaboration(t, collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID).Body.Bytes())
	if rep.Progress != nil || rep.ActiveSession != "" || rep.Snapshot != nil {
		t.Fatalf("expired lease still displayed: %+v", rep)
	}
}

func TestProgressSlowSubscriberCoalescesWithoutBlocking(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	entered, release := make(chan struct{}), make(chan struct{})
	updates := make(chan p.ProgressSummary, 2)
	s.OnProgress(func(_, _ string, summary p.ProgressSummary, _ bool) {
		select {
		case <-entered:
			updates <- summary
		default:
			close(entered)
			<-release
		}
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no initial progress")
	}
	done := make(chan error, 1)
	go func() {
		s.setSnapshot(j.Claim, strings.NewReader(snapFixture), "private", "pass")
		s.setQuestion(j.Claim, "", "ask")
		done <- s.Act(t.Context(), p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause"})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("progress subscriber blocked the lease or manual action")
	}
	close(release)
	select {
	case got := <-updates:
		if !got.Equal(progress(p.Item{Status: "paused"}, nil, time.Time{}, nil)) {
			t.Fatalf("older activity displaced the pause: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("last transition lost")
	}
}

func TestProgressOnlyFreshSamplesAdvanceActivity(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.now = func() time.Time { return now }
	get := func() p.ProgressSummary {
		t.Helper()
		it, err := s.Item(t.Context(), pr.Name, j.Issue.ID)
		if err != nil || it.Progress == nil {
			t.Fatalf("missing progress: %v", err)
		}
		return *it.Progress
	}
	s.setSnapshot(j.Claim, strings.NewReader(snapFixture), "", "")
	first := get()
	now = now.Add(20 * time.Second)
	for _, body := range []string{"", "null", "{broken"} {
		if w := tickPost(execH(s), "private", j.Claim, body); w.Code != 200 {
			t.Fatal(w.Code)
		}
		if got := get(); !got.Equal(first) {
			t.Fatalf("renewal without a sample invented activity: %+v vs %+v", got, first)
		}
	}
	var err error
	s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := get(); got.Stage != first.Stage || got.ActiveAt != "" {
		t.Fatalf("restart before first tick: %+v", got)
	}
}

func TestProgressAutomaticWaitBecomesHumanStop(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	s.hosts[pr.Name] = &waitPublish{fixture: f, fail: maxWaitCount + 1}
	j, result := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, result); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(t.Context(), pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" || it.Progress == nil || it.Progress.NeedsAction {
		t.Fatalf("automatic retry presented as approval: %+v %v", it.Progress, err)
	}
	advanceClock(t, s, 73*time.Minute)
	for n := 2; n <= maxWaitCount; n++ {
		if job, err := s.Claim(t.Context()); err != nil || job.Claim != "" {
			t.Fatal(job, err)
		}
		d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
		if d.Hold == "paused" || d.Wait == nil || d.Wait.Count != n {
			t.Fatalf("attempt %d should keep the automatic wait: hold=%q wait=%+v", n, d.Hold, d.Wait)
		}
		advanceClock(t, s, waitBackoff(n, "publish")+time.Second)
	}
	updates := make(chan p.ProgressSummary, 2)
	s.OnProgress(func(_, _ string, summary p.ProgressSummary, _ bool) { updates <- summary })
	if job, err := s.Claim(t.Context()); err != nil || job.Claim != "" {
		t.Fatal("spent automatic wait should pause", job, err)
	}
	it, err = s.Item(t.Context(), pr.Name, j.Issue.ID)
	if err != nil || it.Status != "paused" || it.Progress == nil || !it.Progress.NeedsAction {
		t.Fatalf("exhausted wait must ask for a decision: %+v %v", it.Progress, err)
	}
	select {
	case got := <-updates:
		if !got.Equal(*it.Progress) {
			t.Fatalf("Feishu and Web disagree about the pause: %+v vs %+v", got, it.Progress)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing notification when a retry exhausts the budget without a lease")
	}
}
