package team

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestLeadInvestigationCannotAdvanceDelivery(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	tm := &team{repo: repo, dir: dir, branch: "clickvibe/scratch", base: headSHA(t, repo)}
	defer tm.cleanup(context.Background())
	wt, err := tm.worktree(t.Context(), tm.base, "lead")
	if err != nil {
		t.Fatal(err)
	}
	if b, e := exec.Command("git", "-C", wt, "-c", "user.name=dev", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "experiment").CombinedOutput(); e != nil {
		t.Fatal(e, string(b))
	}
	if ref, e := revParse(t.Context(), repo, "refs/heads/"+tm.branch); e != nil || ref != tm.base {
		t.Fatalf("lead experiment changed delivery branch %q (%v)", ref, e)
	}
}

func TestCheckLogRetainsActualCommandAndFailure(t *testing.T) {
	repo := initRepo(t)
	sink := &memSink{repo: repo}
	tm := &team{repo: repo, dir: t.TempDir(), job: baseJob(repo), base: headSHA(t, repo), sink: sink}
	tm.job.Project.Checks = [][]string{{"sh", "-c", "echo ok; exit 0"}, {"sh", "-c", "printf 'start%10000s' foo; printf '%s%s' 'build failed at ' 'src/routes.go token=notpublic'; echo 'compiler error' >&2; exit 2"}}
	err := tm.checks(t.Context(), repo)
	if err == nil || !strings.Contains(err.Error(), "build failed at src/routes.go") || !strings.Contains(err.Error(), "exit status 2") || !strings.Contains(err.Error(), "compiler error") || strings.Contains(err.Error(), "notpublic") {
		t.Fatalf("lost useful failure or leaked value: %v", err)
	}
	if !sink.hasEvent("check", "src/routes.go") || sink.hasEvent("check", "notpublic") || !sink.hasEvent("check", tm.base) {
		t.Fatalf("incorrect evidence %+v", sink.events)
	}
}

func TestSyncPreservesLeadScratchAndShowsCleanCandidate(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/investigate"
	leadOriginal := filepath.Join(os.Getenv("GOCACHE"), "lead-original")
	lead := fakeModel(t, dir, "lead", `if [ "$n" = 1 ];then echo scratch > base.txt; echo "$PWD" > "`+leadOriginal+`";fi
 if [ "$n" = 3 ];then grep -q '^candidate$' base.txt || exit 6; grep -q scratch "$(cat "`+leadOriginal+`")/base.txt" || exit 7;fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"change base"}]}}`,
		`{"name":"cv_integrate","arguments":{}}`,
		`{"name":"cv_review","arguments":{}}`})
	worker := fakeModel(t, dir, "w", "echo candidate > base.txt", []string{`{"name":"cv_done","arguments":{"summary":"changed base"}}`})
	review := fakeModel(t, dir, "review", "grep -q '^candidate$' base.txt || exit 8; echo reviewer-experiment > base.txt", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	j.Project.Checks = nil
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: review}
	result, err := Run(t.Context(), j, models, dir, sink)
	if err != nil || result.Status != "ready" {
		t.Fatalf("%v %+v", err, result)
	}
	if got, err := exec.Command("git", "-C", repo, "show", result.Head+":base.txt").Output(); err != nil || string(got) != "candidate\n" {
		t.Fatalf("reviewer experiment entered delivery: %s, %v", got, err)
	}
	if _, err := os.Stat(leadOriginal); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveMemberOutput(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	sink := &memSink{repo: repo}
	tm := &team{repo: repo, dir: dir, job: baseJob(repo), sink: sink}
	tm.job.ArtifactDir = t.TempDir()
	m := &member{id: "dev", role: "worker"}
	path := filepath.Join(dir, "artifacts", m.id, "ui", "截图.png")
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		t.Fatal(e)
	}
	data := []byte("png\x00content")
	if e := os.WriteFile(path, data, 0600); e != nil {
		t.Fatal(e)
	}
	if err := tm.archiveOutputs(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if !sink.hasEvent("artifact", "ui/截图.png") {
		t.Fatal(sink.events)
	}
	if err := tm.archiveOutputs(t.Context(), m); err != nil || len(sink.events) != 1 {
		t.Fatalf("unchanged report logged again: %v %v", err, sink.events)
	}
	if e := os.WriteFile(path, []byte("overwritten"), 0600); e != nil {
		t.Fatal(e)
	}
	archived, err := os.ReadFile(filepath.Join(tm.job.ArtifactDir, sink.events[0].To))
	if err != nil || string(archived) != string(data) {
		t.Fatal(err, string(archived))
	}
	if err := tm.archiveOutputs(t.Context(), m); err != nil || len(sink.events) != 2 || sink.events[0].To == sink.events[1].To {
		t.Fatalf("replacement report missing: %v %v", err, sink.events)
	}
	if e := os.Symlink(filepath.Join(repo, "base.txt"), path+".link"); e != nil {
		t.Fatal(e)
	}
	if e := tm.archiveOutputs(t.Context(), m); e == nil {
		t.Fatal("must not archive external symlinks")
	}
}

func TestNativeCommandProgress(t *testing.T) {
	repo := initRepo(t)
	sink := &memSink{repo: repo}
	base := headSHA(t, repo)
	tm := &team{repo: repo, dir: t.TempDir(), base: base, members: map[string]*member{}, sink: sink}
	defer tm.cleanup(context.Background())
	wt, err := tm.worktree(t.Context(), base, "w")
	if err != nil {
		t.Fatal(err)
	}
	m := &member{id: "w", role: "worker", wt: wt}
	tm.members["w"] = m
	session := newSession(t.Context(), tm, m, false)
	tm.inbox = map[string][]msg{"w": {{From: "lead", Text: "private feedback"}}}
	if err := os.WriteFile(filepath.Join(wt, "draft"), []byte("wip"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"command":"go test ./...","stage":"started"}`, `{"command":"go test ./...","stage":"failed","output":"timeout token=notpublic"}`} {
		rec := httptest.NewRecorder()
		session.handler().ServeHTTP(rec, httptest.NewRequest("POST", "/", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/clickvibe/command","params":`+raw+`}`)))
		if rec.Header().Get("ClickVibe-Inbox") != "pending" || len(tm.inbox["w"]) != 1 || strings.Contains(rec.Body.String(), "private feedback") {
			t.Fatal("busy member needs an inbox hint, without consuming or broadcasting the message")
		}
		if rec.Code != 202 {
			t.Fatal(rec.Code)
		}
	}
	text, err := tm.queryTeam("w", "", nil)
	if err != nil || !strings.Contains(text, "dirty") || !strings.Contains(text, headSHA(t, repo)) || !strings.Contains(text, "failed") || !strings.Contains(text, "timeout") || !strings.Contains(text, "go test") || strings.Contains(text, "notpublic") || !sink.hasEvent("command", "timeout") || sink.hasEvent("command", "notpublic") {
		t.Fatalf("progress %v %q", err, text)
	}
}

func TestCommandForShelllessWrapperOnly(t *testing.T) {
	repo := initRepo(t)
	base := headSHA(t, repo)
	tm := &team{repo: repo, dir: t.TempDir(), branch: "clickvibe/scratch", base: base, sink: &memSink{repo: repo}}
	defer tm.cleanup(context.Background())
	wt, err := tm.worktree(t.Context(), base, "lead")
	if err != nil {
		t.Fatal(err)
	}
	m := &member{id: "lead", role: "lead", wt: wt, argv: []string{"custom-wrapper"}}
	call := func(raw string) (string, error) {
		return newSession(t.Context(), tm, m, false).invoke("cv_exec", []byte(raw))
	}
	const req = `{"command":"test -w \"$CV_ARTIFACT_DIR\" && test -w \"$TMPDIR\" && pwd"}`
	if _, err := call(req); err == nil {
		t.Fatal("unconfigured wrapper allowed")
	}
	if err := json.Unmarshal([]byte(`{"shell_fallback":["custom-wrapper","pi","codex","claude"]}`), &tm.models); err != nil {
		t.Fatal(err)
	}
	if out, err := call(req); err != nil || !strings.Contains(out, filepath.Base(wt)) || strings.Contains(out, filepath.Base(repo)) {
		t.Fatalf("wrapper cannot run in own checkout: %q %v", out, err)
	}
	if out, err := call(`{"command":"echo 'failed assertion token=hiddenvalue'; exit 7"}`); err == nil || !strings.Contains(err.Error(), "failed assertion") || strings.Contains(out+err.Error(), "hiddenvalue") {
		t.Fatal(out, err)
	}
	for _, name := range []string{"pi", "codex", "claude", "other"} {
		m.argv = []string{name, "--tools", "read"}
		if _, err := call(req); err == nil {
			t.Fatalf("extra execution path for %s", name)
		}
	}
}

func TestInvestigationCanConcludeOnOriginalAfterScratch(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/investigate-only"
	lead := fakeModel(t, dir, "lead", `if [ "$n" = 1 ]; then echo repro > temp-repro; else test ! -e temp-repro || exit 14; fi`, []string{
		`{"name":"cv_no_changes","arguments":{"summary":"tested with scratch"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"verified original"}}`,
	})
	r, err := Run(t.Context(), job, protocol.Models{Lead: lead}, dir, &memSink{repo: repo})
	if err != nil || r.Status != "no_changes" || r.Summary != "verified original" {
		t.Fatalf("%v %+v", err, r)
	}
	if ref, err := revParse(t.Context(), repo, "refs/heads/"+job.Branch); err != nil || ref != "" {
		t.Fatal(ref, err)
	}
}
