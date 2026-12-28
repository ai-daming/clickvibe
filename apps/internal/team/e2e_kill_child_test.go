package team

// Child process of the #637 end-to-end regression (the driver lives in
// apps/internal/node/e2e_journal_kill_test.go). The regression needs a real
// Team run inside a separate OS process so the driver can SIGKILL the whole
// process mid-launch and prove the durable journal keeps what was already
// on disk — something an in-process test can never observe on itself.
//
// Two child modes, selected by E2E_CHILD:
//
//   - launch: a real Run whose Lead CLI is a fixture codex that writes a
//     native session file, emits a raw stdout line and then blocks. The
//     driver kills this process. The production default durable journal is
//     attached; no journal option is passed.
//   - recover: a real Run resumed on the same claim directory. Journal
//     construction recovers whatever a killed run left behind; the stub
//     Lead finishes immediately so the run itself adds only its own fresh
//     launches. CV_E2E_FAIL_ORIGINALS makes the sink refuse every original
//     event except the digests the driver allows in CV_E2E_ALLOW_DIGESTS —
//     the archive-unavailable path, with its partial form exercising the
//     replay-safe ledger.
//
// The sandbox stand-in is the same environmental accommodation the rest of
// the team suite uses on this host (the kernel refuses bwrap's
// unprivileged namespaces); the child never sets CV_E2E_* variables for the
// fixture, because scrubEnv drops CV_* from the member environment — the
// fixture reads E2E_* variables instead.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestE2EJournalChild(t *testing.T) {
	mode := os.Getenv("E2E_CHILD")
	if mode == "" {
		t.Skip("child-only entry point; the driver runs this binary with E2E_CHILD set")
	}
	claim := os.Getenv("CV_E2E_CLAIM")
	if claim == "" {
		t.Fatal("CV_E2E_CLAIM is required")
	}
	withoutNamespaceSandbox(t)
	repo, bin, _ := launchFixture(t)
	sink := &e2eFileSink{
		path: os.Getenv("CV_E2E_EVENTS"),
		repo: repo,
	}
	// The driver pins exactly which original digests may pass; an empty
	// "fail" value lets every original event through.
	if v := os.Getenv("CV_E2E_ALLOW_DIGESTS"); os.Getenv("CV_E2E_FAIL_ORIGINALS") != "" {
		sink.allow = map[string]bool{}
		for _, d := range strings.Split(v, ",") {
			if d != "" {
				sink.allow[d] = true
			}
		}
	}
	models := p.Models{Worker: []string{"true"}, Reviewer: []string{"true"}, MaxWorkers: 2, TimeoutSeconds: 60}
	if mode == "launch" {
		models.Lead = e2eCodexFixture(t, bin)
		models.TimeoutSeconds = 900
	} else {
		models.Lead = piFakeModel(t, bin, "lead", "", []string{
			`{"name":"cv_no_changes","arguments":{"summary":"nothing"}}`,
		})
	}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/e2e-journal-637"
	j.Digest = "d-e2e-journal-637"
	sink.artifactRoot = os.Getenv("CV_E2E_STORE")
	if sink.artifactRoot == "" {
		t.Fatal("CV_E2E_STORE is required")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The production default: no journal option, the durable journal
		// (and its crash recovery) attaches itself.
		_, _ = Run(context.Background(), j, models, claim, sink)
	}()
	select {
	case <-done:
		// launch mode normally ends only by the driver's kill; any early
		// return still leaves a consistent state for the driver to inspect.
	case <-time.After(15 * time.Minute):
		t.Fatal("child run did not end")
	}
}

// e2eCodexFixture builds a fixture codex CLI the way a real CLI behaves at
// the moments the regression kills the run: it records its invocation,
// reads the whole prompt from stdin, writes its native session files
// (rollout transcript with tool call, tool result and usage; history), then
// emits one raw stdout line and blocks until E2E_STOP appears or its own
// bound expires — the bound is fixed in the script, so the blocked process
// always stops even if the driver dies before touching the stop file.
func e2eCodexFixture(t *testing.T, bin string) []string {
	t.Helper()
	// The managed model-launch environment is an explicit allowlist (#1015):
	// the fixture bakes its coordination paths in as literals instead of
	// relying on ambient host variables reaching the CLI process.
	fixlog, gate, stop := os.Getenv("E2E_FIXLOG"), os.Getenv("E2E_GATE"), os.Getenv("E2E_STOP")
	if fixlog == "" || gate == "" || stop == "" {
		t.Fatal("E2E_FIXLOG, E2E_GATE and E2E_STOP are required")
	}
	sh := `#!/bin/sh
fixlog="@FIXLOG@"
gate="@GATE@"
stop="@STOP@"
echo "codex-invoked argv:$*" >> "$fixlog"
prompt=$(mktemp)
cat > "$prompt"
if [ -n "$CODEX_HOME" ]; then
  mkdir -p "$CODEX_HOME/sessions/2026"
  {
    printf '%s\n' \
      '{"type":"session_meta","id":"e2e-rollout-1","model":"glm-5.3-flash","cli":"codex"}' \
      '{"type":"response_item","payload":{"type":"tool_call","name":"cv_read","arguments":"{\"path\":\"README.md\"}"}}' \
      '{"type":"response_item","payload":{"type":"tool_result","output":"ok"}}' \
      '{"type":"event_msg","payload":{"type":"token_count","usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}}'
    cat "$prompt"
  } > "$CODEX_HOME/sessions/2026/rollout-e2e.jsonl"
  printf '%s\n' '{"session_id":"e2e-rollout-1","ts":"2026-12-22T00:00:00Z"}' > "$CODEX_HOME/history.jsonl"
fi
printf 'partial stream from the fixture codex\n'
: > "$gate"
i=0
while [ ! -f "$stop" ] && [ "$i" -lt 12000 ]; do
  sleep 0.05
  i=$((i+1))
done
printf 'FINAL codex turn\n'
`
	sh = strings.NewReplacer("@FIXLOG@", fixlog, "@GATE@", gate, "@STOP@", stop).Replace(sh)
	script := filepath.Join(bin, "codex")
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// e2eFileSink is the child's protocol.Sink: every Log event travels out of
// the process as one JSON line, so the driver can verify exactly which
// events each recovery phase produced. failOriginalsAfter bounds how many
// original events succeed before the sink starts refusing them (0 refuses
// every original event; a negative value never refuses) — that is the
// archive-unavailable path, and its partial form exercises the replay-safe
// ledger. Everything else mirrors memSink's defaults.
type e2eFileSink struct {
	artifactRoot       string
	path               string
	repo               string
	failOriginalsAfter int

	mu    sync.Mutex
	file  *os.File
	allow map[string]bool
}

func (s *e2eFileSink) log(e p.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.Kind == p.OriginalKind && s.allow != nil && !s.allow[e.To] {
		return fmt.Errorf("archive unavailable")
	}
	if s.file == nil {
		f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		s.file = f
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = s.file.Write(append(b, '\n'))
	return err
}

func (s *e2eFileSink) Log(_ context.Context, e p.Event) error { return s.log(e) }

func (s *e2eFileSink) Base(ctx context.Context) (string, error) {
	return revParse(ctx, s.repo, "refs/heads/main")
}

func (s *e2eFileSink) Comments(context.Context) ([]p.Comment, error) { return nil, nil }

func (s *e2eFileSink) Issue(context.Context) (p.Issue, error) {
	return p.Issue{}, p.ErrIssueUnavailable
}

func (s *e2eFileSink) Comment(context.Context, p.Comment) error { return nil }

func (s *e2eFileSink) Spec(context.Context, string, string) error { return nil }

func (s *e2eFileSink) Propose(context.Context, p.Proposal) error { return nil }

func (s *e2eFileSink) Board(context.Context, p.BoardRequest) ([]p.Post, error) { return nil, nil }

func (s *e2eFileSink) ArchiveArtifact(ctx context.Context, e p.Event, src io.Reader, known string) (string, error) {
	return publishTestArtifact(s.artifactRoot, e, src, known, s.log)
}
func (s *e2eFileSink) FetchArtifact(context.Context, string, string, io.Writer) error {
	return os.ErrNotExist
}
