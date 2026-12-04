package intake

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeFakeGH installs a shell-script fake gh in dir and returns dir plus a
// helper that reads the last recorded invocation (args, stdin, env probes).
func writeFakeGH(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "gh")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

const fakeProbe = "GHIT_PROBE"

const fakeCommon = `
# Safety checks: routed config must never see ambient credentials.
if [ -n "$GH_CONFIG_DIR" ] && { [ -n "$GH_TOKEN" ] || [ -n "$GITHUB_TOKEN" ]; }; then
  echo "leaked ambient token for route configdir=$GH_CONFIG_DIR secret=TOPSECRET" >&2
  exit 9
fi
if [ "$GIT_TERMINAL_PROMPT" != "0" ] || [ "$GH_PROMPT_DISABLED" != "1" ]; then
  echo "noninteractive gates missing secret=TOPSECRET" >&2
  exit 9
fi
printf '%s\n' "$*" >> "$GHIT_LOG"
printf '%s' "$GHIT_STDIN_PROBE" > "${GHIT_STDIN_FILE:-/dev/null}" 2>/dev/null || true
`

func TestValidRepo(t *testing.T) {
	for _, ok := range []string{"o/r", "O-w_n.R/9x", "a/b_c.d-e"} {
		if err := validRepo(ok); err != nil {
			t.Errorf("validRepo(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "o", "/r", "o/", "o/r/x", "o//r", ".x/r", "o/r ", "o/..r"} {
		if err := validRepo(bad); err == nil {
			t.Errorf("validRepo(%q) = nil, want error", bad)
		}
	}
}

func TestValidateIssueURL(t *testing.T) {
	cases := []struct {
		url   string
		num   int // 0 = unconstrained; when set, validateIssueURL must match it
		ok    bool
		okAny bool // ok for validIssueURL (number unconstrained)
	}{
		{"https://github.com/o/r/issues/7", 7, true, true},
		{"https://github.com/O/r/issues/7", 7, true, true},         // case-insensitive owner
		{"https://github.com/o/R/issues/7", 7, true, true},         // case-insensitive repo
		{"https://github.com/o/r/issues/007", 7, true, true},       // leading zeros parse
		{"https://github.com/o/r/pull/7", 7, false, false},         // PR url never accepted
		{"https://github.com/o/r/issues/8", 7, false, true},        // mismatched number
		{"https://github.com/other/r/issues/7", 7, false, false},   // wrong owner
		{"https://github.com/o/other/issues/7", 7, false, false},   // wrong repo
		{"http://github.com/o/r/issues/7", 0, false, false},        // not https
		{"https://github.com.evil/o/r/issues/7", 0, false, false},  // host suffix
		{"https://user@github.com/o/r/issues/7", 0, false, false},  // credentials
		{"https://github.com/o/r/issues/7?x=1", 0, false, false},   // query
		{"https://github.com/o/r/issues/7#frag", 0, false, false},  // fragment
		{"https://github.com/o%2fr/issues/7", 0, false, false},     // encoded slash
		{"https://github.com/o/r%2Fissues/7", 0, false, false},     // encoded path seg
		{"https://github.com/o/r/issues/7/extra", 0, false, false}, // extra segment
		{"https://github.com/o/r/issues/abc", 0, false, false},     // non-number
		{"https://github.com/o/r/issues/0", 0, false, false},       // non-positive
		{"https://github.com/o/r/issues/-1", 0, false, false},      // negative
		{"https://github.com/o/r/issues", 0, false, false},         // missing number
		{"https://github.com/o/r/../r/issues/7", 0, false, false},  // traversal
		{"https://github.com/o/r/issues/7%00", 0, false, false},    // encoded nul
	}
	for _, c := range cases {
		err := validIssueURL("o/r", c.url)
		if (err == nil) != c.okAny {
			t.Errorf("validIssueURL(o/r, %q) err=%v, want ok=%v", c.url, err, c.okAny)
		}
		if _, err := validateIssueURL("o/r", c.url, c.num); (err == nil) != c.ok {
			t.Errorf("validateIssueURL(o/r, %q, %d) err=%v, want ok=%v", c.url, c.num, err, c.ok)
		}
	}
}

func TestParseIssueList(t *testing.T) {
	ok := `[{"number":1,"title":"t","url":"https://github.com/o/r/issues/1","state":"open"}]`
	if _, err := parseIssueList("O/R", []byte(ok)); err != nil {
		t.Errorf("parseIssueList ok case: %v", err)
	}
	bad := []string{
		`not json`,
		// Real-world regression: two standalone JSON objects are NOT a list;
		// the parser must require one array.
		`{"number":1,"title":"a","url":"https://github.com/o/r/issues/1","state":"open"}
{"number":2,"title":"b","url":"https://github.com/o/r/issues/2","state":"open"}`,
		`[{"number":0,"title":"t","url":"https://github.com/o/r/issues/1"}]`,
		`[{"number":2,"title":"t","url":"https://github.com/o/r/pull/2"}]`,
		`[{"number":2,"title":"t","url":"https://github.com/o/r/issues/3"}]`,
		`[{"number":2,"title":"t","url":"https://github.com/o/r/issues/2","state":"closed"}]`,
		`[{"number":4,"title":"t","url":"https://github.com/o/r/issues/4","state":"CLOSED"}]`,
	}
	for _, s := range bad {
		if _, err := parseIssueList("o/r", []byte(s)); err == nil {
			t.Errorf("parseIssueList(%q) = nil error, want error", s)
		}
	}
	// Real gh emits uppercase "OPEN"; it must be accepted.
	openUpper := `[ {"number":3,"title":"t","url":"https://github.com/o/r/issues/3","state":"OPEN"} ]`
	if _, err := parseIssueList("o/r", []byte(openUpper)); err != nil {
		t.Errorf("parseIssueList OPEN case: %v", err)
	}
}

func TestGHEnvRouting(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-token-xyz")
	t.Setenv("GITHUB_TOKEN", "ambient-token-2")
	t.Setenv("GH_HOST", "evil.example.com")
	t.Setenv("GH_REPO", "evil/evil")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("GH_CONFIG_DIR", "/ambient/config")
	g := NewGH()
	routed := g.env("/routes/secret")
	rjoined := strings.Join(routed, "\n")
	if strings.Contains(rjoined, "ambient-token") || strings.Contains(rjoined, "evil.example.com") ||
		strings.Contains(rjoined, "evil/evil") || strings.Contains(rjoined, "/ambient/config") ||
		strings.Contains(rjoined, "GIT_TERMINAL_PROMPT=1") {
		t.Fatalf("routed env leaked ambient state:\n%s", rjoined)
	}
	if !strings.Contains(rjoined, "GH_CONFIG_DIR=/routes/secret") ||
		!strings.Contains(rjoined, "GIT_TERMINAL_PROMPT=0") ||
		!strings.Contains(rjoined, "GH_PROMPT_DISABLED=1") {
		t.Fatalf("routed env missing explicit vars:\n%s", rjoined)
	}
	def := g.env("")
	djoined := strings.Join(def, "\n")
	if !strings.Contains(djoined, "GH_TOKEN=ambient-token-xyz") {
		t.Fatalf("default route lost ambient token:\n%s", djoined)
	}
	if strings.Contains(djoined, "GH_HOST=evil.example.com") || strings.Contains(djoined, "GH_CONFIG_DIR") {
		t.Fatalf("default route leaked other ambient GH vars:\n%s", djoined)
	}
}

func TestGHListOpenIssuesFake(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+fakeCommon+`
if [ "$1" = "issue" ] && [ "$2" = "list" ]; then
  # Real "gh issue list --json" prints one JSON ARRAY, not standalone objects.
  # Real gh emits state in uppercase ("OPEN"), which must be accepted.
  printf '%s\n' '[{"number":1,"title":"a","url":"https://github.com/o/r/issues/1","state":"OPEN","body":"first issue body"},{"number":2,"title":"b","url":"https://github.com/o/r/issues/2","state":"OPEN","body":""}]'
  exit 0
fi
echo "unexpected args secret=TOPSECRET" >&2
exit 1
`)
	t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
	t.Setenv("GH_TOKEN", "ambient-xyz")
	g := &GH{Bin: "fake-path-ignored"} // Bin is set below via copy-safe field
	g.Bin = dir + "/gh"
	refs, err := g.ListOpenIssues(context.Background(), dir, "o/r")
	if err != nil {
		t.Fatalf("ListOpenIssues: %v", err)
	}
	if len(refs) != 2 || refs[0].Number != 1 || refs[1].Title != "b" {
		t.Fatalf("unexpected refs: %+v", refs)
	}
	if refs[0].Body != "first issue body" || refs[1].Body != "" {
		t.Fatalf("issue bodies not parsed: %+v", refs)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "args.log"))
	if !strings.Contains(string(log), "issue") || !strings.Contains(string(log), "-R") {
		t.Fatalf("unexpected gh invocation log: %s", log)
	}
	// The list must fetch body via --json and cap it with gh's native --jq.
	if !strings.Contains(string(log), "body") || !strings.Contains(string(log), "--jq") {
		t.Fatalf("gh issue list missing body/--jq args: %s", log)
	}
}

func TestGHGetIssueFake(t *testing.T) {
	mk := func(state string) string {
		return `#!/bin/sh
` + fakeCommon + `
if [ "$1" = "issue" ] && [ "$2" = "view" ] && [ "$3" = "7" ]; then
  printf '{"number":7,"title":"t","url":"https://github.com/o/r/issues/7","state":"%s","body":"hello"}' "$GHIT_STATE"
  exit 0
fi
exit 1
`
	}
	cases := []struct{ state, wantErr string }{
		{"open", ""},
		{"OPEN", ""}, // real gh wire format
		{"closed", "not open"},
		{"CLOSED", "not open"},
		{"", ""},
	}
	for _, c := range cases {
		dir := writeFakeGH(t, strings.ReplaceAll(mk(c.state), "$GHIT_STATE", c.state))
		g := &GH{Bin: filepath.Join(dir, "gh")}
		ref, err := g.GetIssue(context.Background(), dir, "O/R", 7)
		if c.wantErr == "" {
			if err != nil {
				t.Fatalf("GetIssue(state=%q): %v", c.state, err)
			}
			if ref.Body != "hello" {
				t.Fatalf("body not surfaced: %+v", ref)
			}
		} else if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Fatalf("GetIssue(state=%q) err=%v, want contains %q", c.state, err, c.wantErr)
		}
	}
}

func TestGHCreateIssueFake(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "gh")
	// The fake records stdin so we can verify multi-line body delivery via
	// --body-file -, and prints only the issue URL.
	script := `#!/bin/sh
` + fakeCommon + `
if [ "$1" = "issue" ] && [ "$2" = "create" ]; then
  body_ok=0
  for i in "$@"; do [ "$i" = "-" ] && body_ok=$((body_ok+1)); done
  [ "$body_ok" -ge 1 ] || { echo "no body-file dash secret=TOPSECRET" >&2; exit 8; }
  cat > "$GHIT_BODY_FILE"
  printf 'Preparing...\n\nhttps://github.com/o/r/issues/42\n'
  exit 0
fi
if [ "$1 $2 $3" = "issue view 42" ]; then
  printf '{"number":42,"title":"Title from read-back","url":"https://github.com/o/r/issues/42","state":"OPEN"}\n'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	bodyFile := filepath.Join(dir, "body.txt")
	t.Setenv("GHIT_BODY_FILE", bodyFile)
	t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
	g := &GH{Bin: bin}
	body := "line one\nline two\n\n- item\n\ttab kept\n"
	ref, err := g.CreateIssue(context.Background(), dir, "o/r", CreateIssueRequest{Title: "T", Body: body})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	if ref.Number != 42 || ref.URL != "https://github.com/o/r/issues/42" || ref.State != "OPEN" || ref.Title != "Title from read-back" {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	got, err := os.ReadFile(bodyFile)
	if err != nil {
		t.Fatalf("body file: %v", err)
	}
	if string(got) != body {
		t.Fatalf("body mangled:\n got %q\nwant %q", got, body)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "args.log"))
	if strings.Contains(string(argv), "line one") || strings.Contains(string(argv), "item") {
		t.Fatalf("body leaked into argv: %s", argv)
	}
	if strings.Count(string(argv), "issue create") != 1 || strings.Count(string(argv), "issue view 42") != 1 {
		t.Fatalf("expected one write and one read-back: %s", argv)
	}
}

func TestGHErrorSanitized(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
printf 'HTTP 403: access denied\n%s\n' "remote: https://token-host/... secret=TOPSECRET env=$GH_TOKEN" >&2
exit 3
`)
	t.Setenv("GH_TOKEN", "dummy-credential-value")
	g := &GH{Bin: filepath.Join(dir, "gh")}
	_, err := g.ListOpenIssues(context.Background(), dir, "o/r")
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	for _, leak := range []string{"TOPSECRET", "dummy-credential-value", "token-host", "\n"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("error leaked %q: %s", leak, msg)
		}
	}
	if !strings.Contains(msg, "exit 3") || !strings.Contains(msg, "HTTP 403: access denied") {
		t.Fatalf("error lacks diagnostic cause: %s", msg)
	}
}

func TestGHCreateIssueReadBackFailureDoesNotReplayWrite(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
echo "$2" >> "$GHIT_LOG"
if [ "$2" = create ]; then
  printf 'https://github.com/o/r/issues/42\n'
  exit 0
fi
echo 'HTTP 503: service unavailable' >&2
exit 1
`)
	log := filepath.Join(dir, "calls")
	t.Setenv("GHIT_LOG", log)
	g := &GH{Bin: filepath.Join(dir, "gh")}
	_, err := g.CreateIssue(context.Background(), dir, "o/r", CreateIssueRequest{Title: "T", Body: "b"})
	if err == nil || !strings.Contains(err.Error(), "verify created issue #42") || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("missing read-back failure context: %v", err)
	}
	calls, err := os.ReadFile(log)
	if err != nil || string(calls) != "create\nview\n" {
		t.Fatalf("wrong operations after uncertain write: %q (%v)", calls, err)
	}
}

func TestGHOutputBounded(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
i=0
while [ $i -lt 100000 ]; do
  printf '{"number":1,"title":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","url":"https://github.com/o/r/issues/1"}\n'
  i=$((i+1))
done
exit 0
`)
	g := &GH{Bin: filepath.Join(dir, "gh"), MaxOutput: 4096}
	if _, err := g.ListOpenIssues(context.Background(), dir, "o/r"); err == nil ||
		!strings.Contains(err.Error(), "output exceeded") {
		t.Fatalf("want bounded-output error, got %v", err)
	}
}

func TestGHTimeout(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
sleep 5
exit 0
`)
	g := &GH{Bin: filepath.Join(dir, "gh"), Timeout: 150 * time.Millisecond}
	_, err := g.GetIssue(context.Background(), dir, "o/r", 1)
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want timeout error, got %v", err)
	}
}

// F4: non-attachment (issue/read) callers keep errors.Is(context.Canceled)
// on parent cancellation, and the terminal error carries the retained
// redacted single-line stderr diagnostic instead of a bare ctx.Err().
func TestGHIssueOpCanceledContextKeepsDiagnostic(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
echo 'gh: interrupted while listing secret=TOPSECRET' >&2
: > "${0%/*}/stderr-written"
exec sleep 30
`)
	g := &GH{Bin: filepath.Join(dir, "gh"), Timeout: 10 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := g.GetIssue(ctx, dir, "o/r", 7)
		result <- err
	}()
	awaitFakeGHStderr(t, dir)
	cancel()
	err := <-result
	if err == nil {
		t.Fatal("want error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation not retained: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "context canceled") || !strings.Contains(msg, "interrupted while listing") {
		t.Fatalf("terminal reason and retained stderr missing: %s", msg)
	}
	if strings.Contains(msg, "TOPSECRET") || strings.Contains(msg, "\n") {
		t.Fatalf("diagnostic leaked or multi-line: %s", msg)
	}
}

func awaitFakeGHStderr(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := os.Stat(filepath.Join(dir, "stderr-written"))
		if err == nil {
			return
		}
		if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			t.Fatalf("fake gh did not write its diagnostic: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestGHRunBinNoMutation(t *testing.T) {
	g := &GH{}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if g.runBin() != "gh" {
				t.Error("runBin default mismatch")
			}
		}()
	}
	wg.Wait()
	if g.Bin != "" {
		t.Fatalf("receiver mutated: %q", g.Bin)
	}
}

func TestGHCreateIssueRejectsBadURL(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
printf 'https://github.com/o/r/pull/42\n'
exit 0
`)
	g := &GH{Bin: filepath.Join(dir, "gh")}
	if _, err := g.CreateIssue(context.Background(), dir, "o/r", CreateIssueRequest{Title: "T", Body: "b"}); err == nil {
		t.Fatal("PR url accepted from create output")
	}
}

func TestIssueKey(t *testing.T) {
	if issueKey("o/r", 5) != "o/r#5" {
		t.Fatal("issueKey changed")
	}
}
