package team

// Regression tests for the per-request fallback switch record (#645): a
// request whose launch is a fallback attempt cites Attempt,
// PreviousProvider, PreviousModel and SwitchReason; a first attempt and a
// recovery rescan leave every switch field unset — unknown, never
// invented.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	usz "github.com/klauspost/compress/zstd"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestUsageFactsFirstAttemptHasNoSwitchFields(t *testing.T) {
	t.Parallel()
	fixture := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-pi","timestamp":"2026-12-22T00:00:00.000Z","cwd":"/work"}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"working"}],"provider":"zai","model":"glm-test","usage":{"input":12,"output":3},"stopReason":"stop","responseId":"resp_1"}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/slug/2026-12-22_sess.jsonl", []byte(fixture))
	spool := t.TempDir()
	if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"pi", "-p"}, state), nil); err != nil {
		t.Fatal(err)
	}
	facts, _, ev := requireFact(t, spool)
	if len(facts) != 1 {
		t.Fatalf("one fact expected, got %d", len(facts))
	}
	f := facts[0]
	if ev.Attempt != 0 || f.Attempt != 0 || f.PreviousProvider != "" || f.PreviousModel != "" || f.SwitchReason != "" {
		t.Fatalf("first attempt must carry no switch fields: ev=%+v fact=%+v", ev.Attempt, f)
	}
}

func TestUsageFactsFallbackAttemptCarriesSwitch(t *testing.T) {
	t.Parallel()
	fixture := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-pi","timestamp":"2026-12-22T00:00:00.000Z","cwd":"/work"}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"working"}],"provider":"zai","model":"glm-fallback","usage":{"input":7,"output":2},"stopReason":"stop","responseId":"resp_fb"}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/slug/2026-12-22_sess.jsonl", []byte(fixture))
	spool := t.TempDir()
	plan := planNativeCapture([]string{"pi", "--provider", "zhipu", "--model", "glm-5.3"}, state)
	plan.Attempt = 2
	plan.PreviousProvider = "zhipu"
	plan.PreviousModel = "glm-5.3"
	plan.SwitchReason = "rate_limit: exit status 1 429: rate limited"
	if _, err := spoolNativeCapture(spool, plan, nil); err != nil {
		t.Fatal(err)
	}
	facts, _, ev := requireFact(t, spool)
	if len(facts) != 1 {
		t.Fatalf("one fact expected, got %d", len(facts))
	}
	f := facts[0]
	if ev.Attempt != 2 || f.Attempt != 2 || f.PreviousProvider != "zhipu" || f.PreviousModel != "glm-5.3" || !strings.HasPrefix(f.SwitchReason, "rate_limit") {
		t.Fatalf("fallback switch facts missing: ev.Attempt=%d fact=%+v", ev.Attempt, f)
	}
	// The switched-to request keeps its own provider/model identity: the
	// previous candidate is cited separately, never substituted.
	if f.Provider != "zai" || f.Model != "glm-fallback" {
		t.Fatalf("request identity clobbered by switch record: %+v", f)
	}
}

func TestJournalSpoolNativeSetsAttemptAndSwitch(t *testing.T) {
	t.Parallel()
	tm, _, _ := journalTeam(t)
	state, _ := fakeState(t, "pi")
	j := &durableJournal{t: tm}
	if err := j.SpoolNative(ident(1, 2), []string{"pi", "--provider", "zhipu", "--model", "glm-5.3"}, state, nil,
		launchSwitch{PreviousProvider: "zhipu", PreviousModel: "glm-5.3", SwitchReason: "rate_limit: 429"}); err != nil {
		t.Fatalf("native spool: %v", err)
	}
	var ev nativeEvidence
	body, err := os.ReadFile(filepath.Join(j.SpoolDir(ident(1, 2)), nativeEvidenceName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Attempt != 2 || ev.PreviousProvider != "zhipu" || ev.PreviousModel != "glm-5.3" || !strings.HasPrefix(ev.SwitchReason, "rate_limit") {
		t.Fatalf("evidence switch facts missing: %+v", ev)
	}
}

// TestWorkerFallbackSwitchUsageRecord drives the real round loop: the
// primary worker fails with a rate limit, the round fails over to the
// fallback, and the fallback launch's archived usage.json cites the
// failed provider/model and the bounded switch cause — read back through
// the same summary event and original store the Server reads.
func TestWorkerFallbackSwitchUsageRecord(t *testing.T) {
	t.Parallel()
	bin, _ := newFixtureDir(t)
	repo := initRepoIn(t, t.TempDir())
	runtimeDir := t.TempDir()

	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	primaryWorker := append(failingModelScript(t, bin, "worker-primary", zhipu1308Msg(resetAt), 1),
		"--provider", "zhipu", "--model", "glm-5.3")
	fallbackWorker := fakePiUsageWorker(t, bin)
	lead := fakeModelIn(t, bin, "lead-fb", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"do work"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"finished after fallback worker"}}`,
	})
	models := protocol.Models{
		Lead:            lead,
		Worker:          primaryWorker,
		WorkerFallbacks: [][]string{fallbackWorker},
		Reviewer:        []string{"true"},
		TimeoutSeconds:  30,
	}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/fb-usage"
	j.Digest = "d-fb-usage"
	sink := &memSink{repo: repo, artifactRoot: t.TempDir()}

	res, err := Run(t.Context(), j, models, runtimeDir, sink)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if res.Status != "no_changes" {
		t.Fatalf("expected no_changes, got %+v", res)
	}
	if n := scriptCount(t, bin, "worker-primary"); n != 1 {
		t.Fatalf("expected primary worker invoked once, got %d", n)
	}
	if n := scriptCount(t, bin, "pi"); n != 1 {
		t.Fatalf("expected pi fallback invoked once, got %d", n)
	}

	// The fallback launch's summary carries Attempt=2 and cites its
	// usage.json; its archived body holds the switch record.
	sink.mu.Lock()
	var summaries []protocol.JournalSummary
	for _, e := range sink.events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) == nil && js.Attempt == 2 && js.CLI == "pi" {
			summaries = append(summaries, js)
		}
	}
	sink.mu.Unlock()
	if len(summaries) != 1 {
		t.Fatalf("one attempt-2 pi launch summary expected, got %d", len(summaries))
	}
	js := summaries[0]
	if js.Outcome != LaunchOK {
		t.Fatalf("fallback launch should be ok, got %s (%s)", js.Outcome, js.Cause)
	}
	var usageDigest string
	for _, en := range js.Files {
		if en.Rel == protocol.JournalUsageName {
			usageDigest = en.Digest
		}
	}
	if usageDigest == "" {
		t.Fatalf("usage.json not archived on the fallback launch: %+v", js.Files)
	}
	body, err := readArchivedOriginal(sink.artifactRoot, usageDigest)
	if err != nil {
		t.Fatalf("read archived usage.json: %v", err)
	}
	var rec usageRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("parse archived usage.json: %v", err)
	}
	if rec.Counts.Requests != 1 || rec.Counts.Reported != 1 {
		t.Fatalf("unexpected counts: %+v", rec.Counts)
	}
	if len(rec.Facts) != 1 {
		t.Fatalf("one fact expected, got %d", len(rec.Facts))
	}
	f := rec.Facts[0]
	if f.Attempt != 2 || f.PreviousProvider != "zhipu" || f.PreviousModel != "glm-5.3" {
		t.Fatalf("switch record missing on archived fact: %+v", f)
	}
	if !strings.Contains(f.SwitchReason, "quota_window") {
		t.Fatalf("switch reason should name the failure kind: %q", f.SwitchReason)
	}
	// The switch record never clobbers the request's own identity.
	if f.Provider != "zai" || f.Model != "glm-fallback" {
		t.Fatalf("request identity clobbered by switch record: %+v", f)
	}
}

// readArchivedOriginal reassembles a staged original from the sink's
// artifact store: one zstd segment per index, decoded in order.
func readArchivedOriginal(root, digest string) ([]byte, error) {
	var out []byte
	for i := 0; ; i++ {
		b, err := os.ReadFile(filepath.Join(root, protocol.OriginalRel(digest), protocol.OriginalSegmentFile(i)))
		if err != nil {
			if i > 0 {
				return out, nil
			}
			return nil, err
		}
		dec, err := usz.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		seg, err := io.ReadAll(dec)
		if err != nil {
			return nil, err
		}
		out = append(out, seg...)
	}
}

// fakePiUsageWorker is a fallback worker whose argv names the pi CLI, so
// the raw-stream fallback parses its stdout: one pi envelope with real
// usage, then the conclusion tool call.
func fakePiUsageWorker(t *testing.T, bin string) []string {
	t.Helper()
	path := filepath.Join(bin, "pi")
	sh := `#!/bin/sh
cat > /dev/null
echo x >> %q
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"done via pi fallback"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo '{"type":"message","message":{"role":"assistant","provider":"zai","model":"glm-fallback","api":"openai-completions","stopReason":"stop","responseId":"resp_fb","usage":{"input":7,"output":2,"totalTokens":9}}}'
`
	sh = fmt.Sprintf(sh, filepath.Join(bin, "pi.count"))
	if err := os.WriteFile(path, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{path, "--provider", "zhipu", "--model", "glm-5.3-fb"}
}
