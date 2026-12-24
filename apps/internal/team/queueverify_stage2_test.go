package team

// The real queue-verification path on the unified sandbox boundary (Windows
// Runner stage 2, #904 C): QueueVerify runs the configured project check on
// the exact synthesized commit through sandboxCommand, the check subprocess
// is this test binary itself (no shell, no Unix fixture), and the recorded
// evidence is the real execution. The case runs unchanged on every platform
// and is executed on real Windows separately.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// queueVerifyCheckMarker marks the self-launched check subprocess. A
// positional argument (never a flag) keeps the go-test flag parser intact.
const queueVerifyCheckMarker = "queue-verify-check-probe"

func queueVerifyCheckRequested() bool {
	for _, a := range os.Args {
		if a == queueVerifyCheckMarker {
			return true
		}
	}
	return false
}

// TestQueueVerifyCheckSubprocess is the check the queue verification runs.
// In the normal suite it returns immediately; as the check subprocess it
// asserts, from inside the synthesized checkout: the merged files are the
// ones the synthesis claims, no credential or model-call entry point
// reached the process, the granted temporary directory is writable, and the
// authorized build-cache addition is present. Exit zero is the pass.
func TestQueueVerifyCheckSubprocess(t *testing.T) {
	if !queueVerifyCheckRequested() {
		return
	}
	// The check runs on the exact synthesized commit: both parents'
	// content must be visible in the working copy.
	assertQueueCheckFile(t, "cand.txt", "candidate\n")
	assertQueueCheckFile(t, "par.txt", "parallel\n")

	// Credentials and model-call entry points never reach a check.
	for _, key := range []string{"CV_SECRET_QV", "CLICKVIBE_TOKEN_QV", "ANTHROPIC_API_KEY"} {
		if _, ok := os.LookupEnv(key); ok {
			t.Fatalf("credential %s reached the check subprocess", key)
		}
	}

	// The granted check temporary directory is writable; nothing outside
	// the granted writable set is needed.
	tmp := os.TempDir()
	probe := filepath.Join(tmp, "cv-queue-verify-probe")
	if err := os.WriteFile(probe, []byte("w"), 0o600); err != nil {
		t.Fatalf("check temporary directory not writable: %v", err)
	}
	_ = os.Remove(probe)

	// The authorized build-cache addition composed with the filtered base
	// environment arrived as one piece.
	if os.Getenv("GOCACHE") == "" {
		t.Fatal("check env lost the authorized GOCACHE addition")
	}
}

func assertQueueCheckFile(t *testing.T, name, want string) {
	t.Helper()
	got, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("the synthesized checkout does not hold %s: %v", name, err)
	}
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", name, got, want)
	}
}

func TestQueueVerifyRunsRealStage2Check(t *testing.T) {
	repo := initRepo(t)
	// initRepo isolates the environment at a fresh GOCACHE: that would send
	// this verification down the inherited, unmanaged path. The managed
	// cache below must be the one that reaches the check.
	t.Setenv("GOCACHE", "")
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tq")
	cand := commitFile(t, repo, "clickvibe/tq", "cand.txt", "candidate\n", "candidate")
	tip := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := queueJob(t, repo, "clickvibe/tq", cand, candBase, tip)

	// The check is this test binary itself, held to the subprocess case.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CV_TEST_QUEUE_EXE_DIR", filepath.Dir(exe))
	j.Project.Checks = [][]string{{exe, "-test.run=^TestQueueVerifyCheckSubprocess$", queueVerifyCheckMarker}}

	// Everything the check must not receive is present in the ambient
	// environment of the parent, so absence in the subprocess is the
	// isolation's own doing, not an accident of the fixture.
	t.Setenv("CV_SECRET_QV", "qv-credential-value")
	t.Setenv("CLICKVIBE_TOKEN_QV", "qv-token-value")
	t.Setenv("ANTHROPIC_API_KEY", "qv-model-key-value")

	cache := filepath.Join(t.TempDir(), "go-cache")
	l := gocache.Layout{Path: cache, Managed: true}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	sink := &memSink{repo: repo, artifactRoot: t.TempDir()}
	dir := t.TempDir()
	res, err := QueueVerify(gocache.WithCache(t.Context(), cache), j, protocol.Models{}, dir, sink)
	if err != nil {
		t.Fatalf("queue verify with a real check failed: %v", err)
	}
	if res.Status != "ready" || res.Head == "" || res.Head == cand {
		t.Fatalf("the synthesized candidate must be a new commit: %+v", res)
	}

	// The synthesis merges the dispatch tip with the candidate…
	if parents := gitOut2(t, repo, "log", "--format=%P", "-1", res.Head); parents != tip+" "+cand {
		t.Fatalf("unexpected synthesis parents: %q", parents)
	}
	// …the project repository gained the objects only: no branch moved.
	if b := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/tq"); b != cand {
		t.Fatalf("the verification moved the candidate branch: %s", b)
	}
	if m := gitOut2(t, repo, "rev-parse", "refs/heads/main"); m != tip {
		t.Fatalf("the verification moved the project branch: %s", m)
	}
	if state := gitOut2(t, repo, "cat-file", "-t", res.Head); state != "commit" {
		t.Fatalf("the synthesized commit must be imported into the repository: %s", state)
	}

	// The recorded evidence is the real execution of this very check on the
	// synthesized commit: one passed check record with a real exit status,
	// naming the synthesis as its commit.
	summaries, _ := journalKinds(sink)
	var js protocol.JournalSummary
	found := 0
	for _, e := range summaries {
		var s protocol.JournalSummary
		if json.Unmarshal([]byte(e.Text), &s) != nil || s.Kind != EvidenceCheck {
			continue
		}
		found++
		js = s
	}
	if found != 1 {
		t.Fatalf("one real check evidence record expected, got %d", found)
	}
	if js.Outcome != CheckPassed || js.Member != "@checks" || js.Cause != "" || len(js.Gaps) != 0 {
		t.Fatalf("check evidence is not a clean pass: %+v", js)
	}
	for _, en := range js.Files {
		if en.Rel != "bodies/report.json" {
			continue
		}
		body, _ := readPublishedOriginal(t, sink.artifactRoot, en.Digest)
		var rep checkReport
		if err := json.Unmarshal(body, &rep); err != nil {
			t.Fatalf("report json: %v (%s)", err, body)
		}
		if rep.Outcome != CheckPassed || rep.Started == nil || !*rep.Started {
			t.Fatalf("report must record a real, started pass: %+v", rep)
		}
		if rep.ExitCode == nil || *rep.ExitCode != 0 || rep.Signal != "" || rep.SignalNumber != nil {
			t.Fatalf("report exit status is not the subprocess's real zero exit: %+v", rep)
		}
		if rep.Commit != res.Head {
			t.Fatalf("the check evidence names %q, want the synthesized commit %s", rep.Commit, res.Head)
		}
		wantArgv := []string{(&team{}).redactCheckText(exe), "-test.run=^TestQueueVerifyCheckSubprocess$", queueVerifyCheckMarker}
		if !strings.Contains(wantArgv[0], "[redacted]") {
			t.Fatalf("redacted check path must retain [redacted]: %q", wantArgv[0])
		}
		if !strings.HasSuffix(wantArgv[0], string(filepath.Separator)+filepath.Base(exe)) {
			t.Fatalf("redacted check path must retain the executable basename: %q", wantArgv[0])
		}
		if len(rep.Argv) != len(wantArgv) || rep.Argv[0] != wantArgv[0] || rep.Argv[1] != wantArgv[1] || rep.Argv[2] != wantArgv[2] {
			t.Fatalf("report must name the redacted real check command: got %q, want %q", rep.Argv, wantArgv)
		}
		return
	}
	t.Fatalf("evidence record carries no report body: %+v", js.Files)
}
