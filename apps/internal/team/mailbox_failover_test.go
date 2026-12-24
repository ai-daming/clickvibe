package team

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestMailboxFailoverCarry is the condensed readThenFailover branch of the
// steering audit (#735): a worker reads a steer message through cv_inbox and
// then fails over to its fallback model. The fallback's actual input must
// carry the read-but-uncovered requirement exactly once, in order.
func TestMailboxFailoverCarry(t *testing.T)  { testMailboxCarry(t, false) }
func TestMailboxWorkerRotation(t *testing.T) { testMailboxCarry(t, true) }
func testMailboxCarry(t *testing.T, rotate bool) {
	useSandboxStandinIfNestedDenied(t)
	repo, bin, dir := launchFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/mailbox-failover"
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" -eq 2 ]; then while ! test -e "`+bin+`/sealed"; do sleep 0.04; done; fi
if [ "$n" -eq 3 ]; then touch "`+bin+`/release"; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"verify"}]}}`,
		`{"name":"cv_talk","arguments":{"to":"w","message":"followup-627"}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"no change"}}`,
	})
	pre := `curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_talk","arguments":{"to":"lead","message":"almost done"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 25`
	pre += "\n" + `touch "` + bin + `/sealed"
while ! test -e "` + bin + `/release"; do sleep 0.04; done
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_inbox","arguments":{}}}' "$CLICKVIBE_MCP" | grep -q followup-627 || exit 27
`
	fail := pre + `echo '` + zhipu1308Msg(time.Now().Add(2*time.Hour)) + `' >&2
exit 1`
	m := protocol.Models{
		Lead:            lead,
		Worker:          append(fakeModelIn(t, bin, "w", fail, nil), "--model", "glm-5.3"),
		WorkerFallbacks: [][]string{fakeModelIn(t, bin, "fallback", "", []string{`{"name":"cv_done","arguments":{"summary":"verification ok"}}`})},
		Reviewer:        []string{"true"},
		TimeoutSeconds:  10,
	}
	path := "/fallback.lines.in-1.md"
	if rotate {
		path = "/rotation.lines.in-2.md"
		m.RotateContextKB = 1
		m.WorkerFallbacks = nil
		m.Worker = fakeModelIn(t, bin, "rotation", "if [ \"$n\" -eq 1 ]; then\n"+pre+"\nfi", []string{"", `{"name":"cv_done","arguments":{"summary":"done"}}`})
	}
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 18*time.Second)
	defer cancel()
	r, err := Run(ctx, j, m, dir, sink)
	if err != nil {
		t.Fatal(err, sink.kinds())
	}
	t.Logf("status=%s", r.Status)
	raw, err := os.ReadFile(bin + path)
	if err != nil {
		t.Fatal(err)
	}
	if rotate && (!strings.Contains(string(raw), "Context rotated") || !strings.Contains(string(raw), "# Task\n\nverify")) {
		t.Fatal("missing rotated worker task")
	}
	if n := strings.Count(string(raw), "followup-627"); n != 1 {
		t.Fatalf("next actual input mentions followup-627 %d times, want exactly 1", n)
	}
}
