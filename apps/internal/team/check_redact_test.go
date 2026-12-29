package team

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// checkCredentialFixture is checkEvidenceFixture with a production-shaped
// claim directory: the 48-hex claim key is part of t.dir's path, and the job
// carries the same key, so the archive boundary can be tested against both
// the claim path and the bare claim key.
func checkCredentialFixture(t *testing.T) (*team, *memSink, *durableJournal, string, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("GOCACHE", t.TempDir())
	claim := strings.Repeat("ab", 24)
	dir := filepath.Join(root, claim)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	repo := initRepoIn(t, dir)
	sink := &memSink{repo: repo}
	tm := &team{
		dir: dir, repo: repo, sink: sink, session: "sess-check",
		members: map[string]*member{"@checks": {id: "@checks", role: "system"}},
		inbox:   map[string][]msg{},
	}
	sink.artifactRoot = t.TempDir()
	tm.job.Project.Base = "main"
	tm.job.Claim = claim
	tm.models = protocol.Models{TimeoutSeconds: 30}
	return tm, sink, &durableJournal{t: tm}, repo, claim
}

func TestCheckEvidenceFormalEntryIsolatesCredentialsAndRedactsArchive(t *testing.T) {
	tm, sink, journal, repo, claim := checkCredentialFixture(t)
	base := headSHA(t, repo)

	secrets := [][2]string{
		{"CV_SERVER_TOKEN", "CV-SERVER-SECRET-ALPHA"},
		{"CV_ADMIN_PASSWORD", "CV-ADMIN-SECRET-BETA"},
		{"CV_INTAKE_TOKEN", "CV-INTAKE-SECRET-GAMMA"},
		{"GH_TOKEN", "GH-TOKEN-SECRET-DELTA"},
		{"GITHUB_TOKEN", "GITHUB-TOKEN-SECRET-EPSILON"},
		{"GIT_ASKPASS", "/tmp/git-askpass-secret-zeta"},
		{"SSH_AUTH_SOCK", "/tmp/ssh-agent-secret-eta"},
		{"FEISHU_APP_SECRET", "FEISHU-APP-SECRET-THETA"},
		{"ANTHROPIC_API_KEY", "ANTHROPIC-API-KEY-IOTA"},
		{"OPENAI_API_KEY", "OPENAI-API-KEY-KAPPA"},
		{"DEEPSEEK_API_KEY", "DEEPSEEK-API-KEY-LAMBDA"},
		{"ZHIPU_CODING_API_KEY", "ZHIPU-CODING-API-KEY-MU"},
		{"PI_CODING_AGENT_DIR", "/tmp/pi-agent-private-nu"},
		{"CUSTOM_AUTH_TOKEN", "CUSTOM-AUTH-TOKEN-XI"},
		{"AWS_SECRET_ACCESS_KEY", "AWS-SECRET-ACCESS-KEY-OMICRON"},
	}
	for _, kv := range secrets {
		t.Setenv(kv[0], kv[1])
	}
	t.Setenv("CHECK_SUPPORTED_FLAG", "keep-me-visible")
	// Under the #1015 allowlisted base environment the check no longer
	// inherits arbitrary host configuration: ordinary Git build entries and
	// ad-hoc flags stay out with the credential entries, and git keeps its
	// authorized configuration only through the trusted-command boundary.
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "http.extraheader")
	t.Setenv("GIT_CONFIG_VALUE_0", "AUTHORIZATION: basic GIT-COUNT-SECRET-CHI")
	t.Setenv("GIT_TRACE_PACKET", "1")

	// The script prints the whole check environment between markers, then
	// echoes credential values and shapes literally. The returned stdout is
	// the raw stream contract; only the archived stream is redacted.
	script := `printf 'ENV-BEGIN\n'
env | sort
printf 'ENV-END\n'
printf 'LEAK-BEGIN\n'
printf 'claim-dir=%s\n' "$PWD"
printf 'claim-key=abababababababababababababababababababababababab\n'
printf 'literal-cv=%s\n' "CV-SERVER-SECRET-ALPHA"
printf 'literal-gh=%s\n' "GH-TOKEN-SECRET-DELTA"
printf 'literal-anthropic=%s\n' "ANTHROPIC-API-KEY-IOTA"
printf 'literal-feishu=%s\n' "FEISHU-APP-SECRET-THETA"
printf 'token=ghp_CheckArchiveSecret123\n'
printf 'Bearer abcdef.ghijkl-mnop\n'
printf 'arg=%s\n' "$1"
printf 'LEAK-END\n'
printf 'TAIL-MARKER\n'`
	argv := []string{"sh", "-c", script, "check", "token=ghp_ArgSecret456"}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "sess-check", Member: "@checks", Role: "system", Seq: 1, Inst: "inst-check"}
	out, err := tm.runCheckEvidence(context.Background(), argv, repo, journal, ident, checkEvidenceMeta(0, "review", base))
	if err != nil {
		t.Fatalf("formal check failed: %v", err)
	}
	if !strings.Contains(out, "ENV-BEGIN\n") || !strings.Contains(out, "token=ghp_CheckArchiveSecret123") ||
		!strings.Contains(out, "arg=token=ghp_ArgSecret456") {
		t.Fatalf("returned check output is not the raw stream: %q", out)
	}

	js, originals := checkEvidenceSummary(t, sink)
	if originals == 0 || js.Kind != EvidenceCheck || js.Member != "@checks" {
		t.Fatalf("check evidence not archived through the formal entry: %+v originals=%d", js, originals)
	}
	archived := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw"))
	reportBody := checkEvidenceBody(t, tm, js, "bodies/report.json")
	report := checkEvidenceReport(t, reportBody)

	envBlock := out
	if i := strings.Index(envBlock, "ENV-BEGIN\n"); i >= 0 {
		envBlock = envBlock[i+len("ENV-BEGIN\n"):]
		if j := strings.Index(envBlock, "ENV-END\n"); j >= 0 {
			envBlock = envBlock[:j]
		}
	} else {
		t.Fatalf("environment block missing from returned output: %q", out)
	}
	for _, kv := range secrets {
		name, val := kv[0], kv[1]
		if strings.Contains(envBlock, name+"=") || strings.Contains(envBlock, val) {
			t.Errorf("check subprocess environment leaked %s: %q", name, envBlock)
		}
		if strings.Contains(archived, val) {
			t.Errorf("archived output leaked value of %s", name)
		}
		if strings.Contains(string(reportBody), val) {
			t.Errorf("report metadata leaked value of %s", name)
		}
	}
	if strings.Contains(envBlock, "SSH_AUTH_SOCK=") || strings.Contains(envBlock, "GIT_ASKPASS=") ||
		strings.Contains(envBlock, "GIT_CONFIG_COUNT=") || strings.Contains(envBlock, "GIT_CONFIG_KEY_0=") ||
		strings.Contains(envBlock, "GIT_CONFIG_VALUE_0=") || strings.Contains(envBlock, "GIT_TRACE_PACKET=") ||
		strings.Contains(archived, "GIT-COUNT-SECRET-CHI") {
		t.Errorf("credential Git environment leaked: %q", envBlock)
	}
	for _, want := range []string{
		"TMPDIR=" + tm.dir + "/tmp/@checks",
		"CV_ARTIFACT_DIR=" + tm.dir + "/artifacts/@checks",
		"GOCACHE=" + os.Getenv("GOCACHE"),
		"PATH=",
	} {
		if !strings.Contains(envBlock, want) {
			t.Errorf("supported check environment missing %q in %q", want, envBlock)
		}
	}
	for _, gone := range []string{
		"CHECK_SUPPORTED_FLAG=keep-me-visible",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	} {
		if strings.Contains(envBlock, gone) {
			t.Errorf("check subprocess inherited unlisted host entry %s: %q", gone, envBlock)
		}
	}

	// The archived stream redacts only credential spans; every other byte,
	// including the long environment block and markers, is preserved.
	if strings.Contains(archived, tm.dir) || strings.Contains(archived, claim) {
		t.Errorf("archived output leaked the claim path/key")
	}
	for _, secret := range []string{
		"CV-SERVER-SECRET-ALPHA", "GH-TOKEN-SECRET-DELTA",
		"ANTHROPIC-API-KEY-IOTA", "FEISHU-APP-SECRET-THETA",
		"ghp_CheckArchiveSecret123", "ghp_ArgSecret456",
		"abcdef.ghijkl-mnop",
	} {
		if strings.Contains(archived, secret) {
			t.Errorf("archived output leaked %q", secret)
		}
	}
	for _, want := range []string{
		"ENV-BEGIN\n", "ENV-END\n", "LEAK-BEGIN\n", "LEAK-END\n", "TAIL-MARKER\n",
		"claim-dir=[claim]/repo\n",
		"claim-key=[claim]\n",
		"literal-cv=[redacted]\n",
		"literal-gh=[redacted]\n",
		"literal-anthropic=[redacted]\n",
		"literal-feishu=[redacted]\n",
		"token [redacted]\n",
		"Bearer [redacted]\n",
		"arg=token [redacted]\n",
		"TMPDIR=[claim]/tmp/@checks\n",
		"CV_ARTIFACT_DIR=[claim]/artifacts/@checks\n",
	} {
		if !strings.Contains(archived, want) {
			t.Errorf("archived output missing preserved span %q", want)
		}
	}
	if strings.Contains(string(reportBody), tm.dir) || strings.Contains(string(reportBody), claim) ||
		strings.Contains(report.Command, "ghp_") || !strings.Contains(report.Command, "[redacted]") {
		t.Errorf("report metadata not redacted: command=%q body=%s", report.Command, reportBody)
	}
	if report.Phase != "review" || report.Baseline != base || report.Outcome != CheckPassed || report.Member != "@checks" {
		t.Errorf("report correlation changed: %+v", report)
	}
	if report.StdoutBytes != int64(len(out)) || report.Started == nil || !*report.Started || report.ExitCode == nil || *report.ExitCode != 0 {
		t.Errorf("report observed facts changed: %+v", report)
	}
}

func TestCheckRedactorStreamingAcrossChunks(t *testing.T) {
	t.Setenv("CV_REDACT_UNIT_SECRET", "CV-UNIT-SECRET-123456")
	t.Setenv("GH_TOKEN", "GH-UNIT-TOKEN-abcdef")
	claim := strings.Repeat("cd", 24)
	tm := &team{dir: "/tmp/claim-dir-" + claim}
	tm.job.Claim = claim
	longValue := strings.Repeat("Z", 200)
	input := "HEAD\n" +
		"claimdir=" + tm.dir + "\n" +
		"claimkey=" + claim + "\n" +
		"env1=CV-UNIT-SECRET-123456\n" +
		"env2=GH-UNIT-TOKEN-abcdef\n" +
		"token=ghp_SplitToken123\n" +
		"Bearer abc.def-ghi\n" +
		"secret=abcd\n" +
		"password=abc\n" +
		"token   abcd\n" +
		"secret=" + longValue + "\n" +
		"standalone=ghp_BareToken456\n" +
		"standalone2=github_pat_XYZ789\n" +
		"keep=tokenizer task-runner disk-usage risk-free password_less\n" +
		"invalid=\xff\xfe binary bytes\n" +
		"utf8=中文日志：检查通过\n" +
		"filler=" + strings.Repeat("x", 300) + "\nTAIL\n"
	want := "HEAD\n" +
		"claimdir=[claim]\n" +
		"claimkey=[claim]\n" +
		"env1=[redacted]\n" +
		"env2=[redacted]\n" +
		"token [redacted]\n" +
		"Bearer [redacted]\n" +
		"secret [redacted]\n" +
		"password [redacted]\n" +
		"token [redacted]\n" +
		"secret [redacted]\n" +
		"standalone=[redacted]\n" +
		"standalone2=[redacted]\n" +
		"keep=tokenizer task-runner disk-usage risk-free password_less\n" +
		"invalid=\xff\xfe binary bytes\n" +
		"utf8=中文日志：检查通过\n" +
		"filler=" + strings.Repeat("x", 300) + "\nTAIL\n"

	runChunks := func(chunks [][]byte) string {
		var out bytes.Buffer
		r := newCheckRedactor(tm, func(b []byte) { out.Write(b) })
		for _, c := range chunks {
			r.Write(c)
		}
		r.Flush()
		return out.String()
	}
	if got := runChunks([][]byte{[]byte(input)}); got != want {
		t.Fatalf("one-shot redaction mismatch:\n got %q\nwant %q", got, want)
	}
	if got := string(checkRedactedBytes(tm, []byte(input))); got != want {
		t.Fatalf("checkRedactedBytes mismatch:\n got %q\nwant %q", got, want)
	}
	for _, size := range []int{1, 2, 3, 5, 7, 13, 64} {
		var chunks [][]byte
		for off := 0; off < len(input); off += size {
			end := off + size
			if end > len(input) {
				end = len(input)
			}
			chunks = append(chunks, []byte(input[off:end]))
		}
		if got := runChunks(chunks); got != want {
			t.Fatalf("chunk size %d redaction mismatch:\n got %q\nwant %q", size, got, want)
		}
	}
	// Every possible single split point, so secrets/keywords/values may sit
	// across the boundary in any position.
	for split := 1; split < len(input); split++ {
		got := runChunks([][]byte{[]byte(input[:split]), []byte(input[split:])})
		if got != want {
			t.Fatalf("split %d redaction mismatch:\n got %q\nwant %q", split, got, want)
		}
	}
}

func TestCheckRedactorWithholdsPartialSecretsLive(t *testing.T) {
	t.Setenv("CV_REDACT_LIVE_SECRET", "CV-LIVE-SECRET-987654")
	tm := &team{dir: "/tmp/claim-live-" + strings.Repeat("ef", 24)}
	tm.job.Claim = strings.Repeat("ef", 24)

	var out bytes.Buffer
	r := newCheckRedactor(tm, func(b []byte) { out.Write(b) })
	r.Write([]byte("head CV-LIVE-SE"))
	if strings.Contains(out.String(), "CV-LIVE") {
		t.Fatalf("partial exact secret leaked before completion: %q", out.String())
	}
	r.Write([]byte("CRET-987654 tail "))
	if strings.Contains(out.String(), "CV-LIVE") {
		t.Fatalf("completed exact secret leaked: %q", out.String())
	}
	r.Write([]byte("token=gh"))
	if strings.Contains(out.String(), "token=gh") || strings.Contains(out.String(), "gh") {
		t.Fatalf("partial pattern secret leaked: %q", out.String())
	}
	r.Write([]byte("p_SplitSecret77"))
	r.Flush()
	want := "head [redacted] tail token [redacted]"
	if out.String() != want {
		t.Fatalf("live redaction mismatch: got %q want %q", out.String(), want)
	}
}

func TestCheckEvidenceLiveFragmentsAreRedacted(t *testing.T) {
	// This literal occurs inside the redacted stderr original's digest.
	// The reader below must still open it under the recorded reference.
	t.Setenv("CV_COLLISION_SECRET", "1373")
	tm, sink, journal, repo, claim := checkCredentialFixture(t)
	t.Setenv("CV_LIVE_CHECK_SECRET", "LIVE-ENV-SECRET-777")
	base := headSHA(t, repo)
	ident := checkEvidenceIdent(9)
	if err := os.WriteFile(filepath.Join(repo, "live_token.txt"), []byte("token=ghp_LiveSecret123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "live_env.txt"), []byte("literal=LIVE-ENV-SECRET-777\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `head -c 10 live_token.txt
sleep 0.2
tail -c +11 live_token.txt
cat live_env.txt >&2
printf 'done\n'
: > ready
sleep 30`
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan checkRunResult, 1)
	go func() {
		out, err := tm.runCheckEvidence(ctx, []string{"sh", "-c", script}, repo, journal, ident, checkEvidenceMeta(0, "review", base))
		done <- checkRunResult{out, err}
	}()
	spool := journal.EvidenceDir(ident)
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, _ := os.ReadFile(filepath.Join(spool, "bodies", "stdout.raw"))
		errRaw, _ := os.ReadFile(filepath.Join(spool, "bodies", "stderr.raw"))
		if strings.Contains(string(raw), "[redacted]") && strings.Contains(string(errRaw), "[redacted]") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("redacted live fragments never appeared: stdout=%q stderr=%q", raw, errRaw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Nothing anywhere in the live spool may carry a secret, even while the
	// check is still running and before the final body is written.
	err := filepath.WalkDir(spool, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, secret := range []string{
			"ghp_", "LiveSecret123", "LIVE-ENV-SECRET-777", claim, tm.dir,
		} {
			if strings.Contains(string(b), secret) {
				t.Errorf("live spool %s leaked %q", path, secret)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	var res checkRunResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled check did not return")
	}
	if res.err == nil {
		t.Fatal("cancelled check must still fail")
	}
	if !strings.Contains(res.out, "token=ghp_LiveSecret123") {
		t.Fatalf("returned stdout changed (must stay raw): %q", res.out)
	}
	js, _ := checkEvidenceSummary(t, sink)
	archived := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw"))
	stderr := string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw"))
	if !strings.Contains(archived, "token [redacted]\n") || !strings.Contains(archived, "done\n") {
		t.Fatalf("archived stdout missing redacted/preserved spans: %q", archived)
	}
	if strings.Contains(archived, "ghp_") || strings.Contains(archived, "LiveSecret123") {
		t.Fatalf("archived stdout leaked credential: %q", archived)
	}
	if !strings.Contains(stderr, "literal=[redacted]\n") || strings.Contains(stderr, "LIVE-ENV-SECRET-777") {
		t.Fatalf("archived stderr wrong: %q", stderr)
	}
	if strings.Contains(string(checkEvidenceBody(t, tm, js, "bodies/report.json")), "ghp_") {
		t.Fatal("report leaked the check credential")
	}
}

func TestCheckEvidenceRedactedOriginalAcrossSegments(t *testing.T) {
	old := originalSegmentSize
	originalSegmentSize = 512
	t.Cleanup(func() { originalSegmentSize = old })

	tm, sink, journal, repo, _ := checkCredentialFixture(t)
	t.Setenv("CV_SEGMENT_CHECK_SECRET", "SEGMENT-ENV-SECRET-XYZ")
	base := headSHA(t, repo)
	ident := checkEvidenceIdent(10)
	// Place secrets before, across and after segment-size boundaries while
	// keeping the middle and tail markers recoverable.
	var b strings.Builder
	b.WriteString("SEG-HEAD\n")
	for i := 0; i < 6; i++ {
		b.WriteString(strings.Repeat("A", 240))
		b.WriteString(" token=ghp_SegmentSecret")
		b.WriteString(strings.Repeat("9", i))
		b.WriteString(" SEGMENT-ENV-SECRET-XYZ ")
		b.WriteString(strings.Repeat("B", 240))
		b.WriteString("\n")
		if i == 2 {
			b.WriteString("SEG-MIDDLE-MARKER\n")
		}
	}
	b.WriteString("SEG-TAIL\n")
	script := "printf '%s' " + roleIsolationQuote(b.String())
	out, err := tm.runCheckEvidence(context.Background(), []string{"sh", "-c", script}, repo, journal, ident, checkEvidenceMeta(0, "review", base))
	if err != nil {
		t.Fatalf("check failed: %v", err)
	}
	if !strings.Contains(out, "SEG-MIDDLE-MARKER") || !strings.Contains(out, "ghp_SegmentSecret") {
		t.Fatalf("returned stdout must stay full/raw: %d bytes", len(out))
	}
	js, _ := checkEvidenceSummary(t, sink)
	var entry *protocol.JournalEntry
	for i := range js.Files {
		if js.Files[i].Rel == "bodies/stdout.raw" {
			entry = &js.Files[i]
		}
	}
	if entry == nil {
		t.Fatal("stdout original missing from summary")
	}
	body, manifest := readPublishedOriginal(t, sinkArtifactRoot(t, tm), entry.Digest)
	if len(manifest.Segments) <= 1 {
		t.Fatalf("expected multiple original segments at size %d, got %d", originalSegmentSize, len(manifest.Segments))
	}
	archived := string(body)
	if !strings.Contains(archived, "SEG-HEAD\n") || !strings.Contains(archived, "SEG-MIDDLE-MARKER\n") || !strings.HasSuffix(archived, "SEG-TAIL\n") {
		t.Fatalf("reassembled redacted original lost preserved bytes")
	}
	if strings.Contains(archived, "ghp_SegmentSecret") || strings.Contains(archived, "SEGMENT-ENV-SECRET-XYZ") {
		t.Fatalf("reassembled original leaked credentials")
	}
	if strings.Count(archived, "token [redacted]") != 6 || strings.Count(archived, "[redacted]") < 12 {
		t.Fatalf("redaction spans incomplete across segments: %q", archived)
	}
	if int64(len(body)) != entry.Size {
		t.Fatalf("reassembled original size %d != recorded %d", len(body), entry.Size)
	}
}

func TestCheckEvidenceFailureRedactsReturnedErrorAndArchive(t *testing.T) {
	tm, sink, journal, repo, claim := checkCredentialFixture(t)
	t.Setenv("GH_TOKEN", "GH-FAIL-SECRET-123456")
	base := headSHA(t, repo)
	ident := checkEvidenceIdent(11)
	script := `printf 'CLAIM=%s\n' "$PWD" >&2
printf 'secret=GH-FAIL-SECRET-123456 token=ghp_FailSecret789\n' >&2
exit 5`
	out, err := tm.runCheckEvidence(context.Background(), []string{"sh", "-c", script}, repo, journal, ident, checkEvidenceMeta(1, "review", base))
	if err == nil {
		t.Fatal("failing check must still fail")
	}
	if out != "" {
		t.Fatalf("failing check stdout changed: %q", out)
	}
	for _, leak := range []string{tm.dir, claim, "GH-FAIL-SECRET-123456", "ghp_FailSecret789"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("returned error leaked %q: %v", leak, err)
		}
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckFailed {
		t.Fatalf("outcome changed: %+v", js)
	}
	archivedErr := string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw"))
	for _, leak := range []string{tm.dir, claim, "GH-FAIL-SECRET-123456", "ghp_FailSecret789"} {
		if strings.Contains(archivedErr, leak) {
			t.Fatalf("archived stderr leaked %q: %q", leak, archivedErr)
		}
	}
	if !strings.Contains(archivedErr, "CLAIM=[claim]/repo\n") || !strings.Contains(archivedErr, "token [redacted]") {
		t.Fatalf("archived stderr lost redacted/preserved spans: %q", archivedErr)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Outcome != CheckFailed || report.ExitCode == nil || *report.ExitCode != 5 {
		t.Fatalf("report exit facts changed: %+v", report)
	}
	if !strings.Contains(report.Cause, "[claim]") || !strings.Contains(report.Cause, "[exit 5]") {
		t.Fatalf("report cause not redacted or lost exit tag: %q", report.Cause)
	}
}

// CI metadata and Git editor commands can have values spelled like JSON
// booleans. Their names keep them out of the archive's exact-secret table.
func TestArchiveBoundaryKeepsJSONBooleansParseableUnderControlValuedEnv(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_REF_PROTECTED", "false")
	t.Setenv("GIT_EDITOR", "false")
	t.Setenv("GITHUB_TOKEN", "GH-CONTROL-ENV-SECRET-000000")
	scrub := archiveSecretsFor(t.TempDir(), strings.Repeat("ab", 24))
	for _, sec := range scrub {
		v := string(sec.old)
		if v == "true" || v == "false" {
			t.Fatalf("control value %q must not become an exact secret", v)
		}
	}
	body := `{"content":[{"type":"text","text":"ok"}],"isError":false,"nested":{"flag":true}}`
	out := scrubTextWith(scrub)(body)
	if out != body {
		t.Fatalf("JSON booleans must survive the boundary unchanged: %q", out)
	}
	if !strings.Contains(scrubTextWith(scrub)("tok "+os.Getenv("GITHUB_TOKEN")), "[redacted]") {
		t.Fatalf("a genuine credential value must still be redacted")
	}
}

// The metadata classification is by variable name, not by value: a metadata
// variable is excluded whatever literal it carries, and a credential-valued
// control word on an actual credential variable is still an exact secret —
// both in the archive boundary and in the failure-cause redactor.
func TestCIMetadataClassifiedByNameNotValue(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "ghp_MetadataLooksLikeAToken000000")
	t.Setenv("CV_ADMIN_PASSWORD", "true")
	t.Setenv("GITHUB_TOKEN", "false")
	scrub := scrubTextWith(archiveSecretsFor("", ""))
	if got := scrub("action=" + os.Getenv("GITHUB_ACTIONS")); strings.Contains(got, "[redacted]") {
		t.Fatalf("GITHUB_ACTIONS must be excluded by name whatever its value: %q", got)
	}
	if got := scrub("pw=" + os.Getenv("CV_ADMIN_PASSWORD")); got != "pw=[redacted]" {
		t.Fatalf("a control-word value on a real credential must be redacted: %q", got)
	}
	if got := scrub("tok=" + os.Getenv("GITHUB_TOKEN")); got != "tok=[redacted]" {
		t.Fatalf("a control-word value on GITHUB_TOKEN must be redacted: %q", got)
	}
	if got := redactSecrets("pw=" + os.Getenv("CV_ADMIN_PASSWORD")); got != "pw=[redacted]" {
		t.Fatalf("failure cause must redact a control-word credential value: %q", got)
	}
}

// With no control-word credential configured, an ordinary control word in a
// failure cause travels unchanged: the redactor keys on configured variable
// values and credential shapes, not on bare boolean words.
func TestRedactSecretsKeepsBareControlWordsWithoutCredentialEnv(t *testing.T) {
	t.Setenv("CV_ADMIN_PASSWORD", "")
	if got := redactSecrets("flag=true stay"); got != "flag=true stay" {
		t.Fatalf("failure cause must not treat a bare control word as a secret: %q", got)
	}
}

// A suite runs inside a live worker environment whose CLICKVIBE_* control
// flags ("1", "0") travel in os.Environ(). The steer flags are known
// non-secret controls, so their values never enter the exact-secret table:
// otherwise a one-character value would rewrite every digit of ordinary
// diagnostics ("HTTP 401" becoming "HTTP 40[redacted]") and inflate the
// bounded causes past their limits. A credential value on any other
// variable, whatever its length, stays an exact secret.
func TestRedactSecretsKeepsAmbientControlFlags(t *testing.T) {
	t.Setenv("CLICKVIBE_STEER", "1")
	t.Setenv("CV_STEER", "0")
	if got := redactSecrets("HTTP 401: F1 0123456789"); got != "HTTP 401: F1 0123456789" {
		t.Fatalf("ambient control flags must not redact ordinary digits: %q", got)
	}
	t.Setenv("CLICKVIBE_STEER", "on")
	if got := redactSecrets("steer=on stays"); got != "steer=on stays" {
		t.Fatalf("a three-character control value must stay: %q", got)
	}
	t.Setenv("CLICKVIBE_TOOLS", "kv8816")
	if got := redactSecrets("see kv8816 here"); got != "see [redacted] here" {
		t.Fatalf("a credential-length value stays an exact secret: %q", got)
	}
}

// No length threshold exempts a credential value in the failure-cause
// redactor: the steer flags are the only name-based exemptions, so even a
// one- or two-character credential value on any other CV_*/CLICKVIBE_*
// variable is an exact secret, whatever literal it carries.
func TestRedactSecretsRedactsShortCredentialValues(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "x")
	t.Setenv("CLICKVIBE_TOOLS", "kv")
	if got := redactSecrets("tok=" + os.Getenv("CV_SERVER_TOKEN")); got != "tok=[redacted]" {
		t.Fatalf("a one-character credential value must be redacted: %q", got)
	}
	if got := redactSecrets("tools=" + os.Getenv("CLICKVIBE_TOOLS")); got != "tools=[redacted]" {
		t.Fatalf("a short CLICKVIBE_ credential value must be redacted: %q", got)
	}
	t.Setenv("CV_ADMIN_PASSWORD", "true")
	if got := redactSecrets("pw=" + os.Getenv("CV_ADMIN_PASSWORD")); got != "pw=[redacted]" {
		t.Fatalf("a control-word credential value must stay redacted: %q", got)
	}
}

// GIT_EDITOR and GIT_PAGER name an editor or pager program, not a
// credential: a control-word value like GIT_EDITOR=true (the shape this
// runner's shell carries) must stay out of the exact-secret table,
// whatever other credential variables are configured — otherwise the
// literal true/false in archived JSON originals becomes an unquoted
// [redacted]. A real credential variable keeps its exact-secret role.
func TestArchiveBoundaryIgnoresGitEditorAndPagerValues(t *testing.T) {
	t.Setenv("GIT_EDITOR", "true")
	t.Setenv("GIT_PAGER", "false")
	t.Setenv("GITHUB_TOKEN", "GH-CONTROL-ENV-SECRET-000000")
	scrub := scrubTextWith(archiveSecretsFor("", ""))
	for _, v := range []string{"true", "false"} {
		if strings.Contains(scrub(`{"flag":`+v+`}`), "[redacted]") {
			t.Fatalf("control value %q must not become an exact secret via GIT_ env", v)
		}
	}
	if checkCredentialEnv("GIT_ASKPASS") != true || checkCredentialEnv("GIT_EDITOR") != false {
		t.Fatalf("GIT_ credential classification changed: askpass=%v editor=%v",
			checkCredentialEnv("GIT_ASKPASS"), checkCredentialEnv("GIT_EDITOR"))
	}
	if !strings.Contains(scrub("tok "+os.Getenv("GITHUB_TOKEN")), "[redacted]") {
		t.Fatalf("a genuine credential value must still be redacted")
	}
}

func TestGitConfigArchiveControlValues(t *testing.T) {
	// Git accepts both global options and settings scoped to one URL.
	for index, option := range map[string]string{
		"0": "credential.https://example.test.useHttpPath",
		"1": "http.followRedirects",
		"2": "http.https://example.test.extraHeader",
	} {
		t.Setenv("GIT_CONFIG_KEY_"+index, option)
		t.Setenv("GIT_CONFIG_VALUE_"+index, "false")
		key := "GIT_CONFIG_VALUE_" + index
		if archiveControlEnv(key) != (index != "2") || !checkCredentialEnv(key) {
			t.Errorf("incorrect archive or subprocess classification for %s", option)
		}
	}
	if got := scrubTextWith(archiveSecretsFor("", ""))("value=false"); got != "value=[redacted]" {
		t.Fatalf("identical value from a sensitive setting must still be protected: %q", got)
	}
}

// GitHub Actions exports public metadata variables whose values can be
// ordinary English words (for example GITHUB_REF_NAME=main,
// GITHUB_EVENT_NAME=push, GITHUB_REF_TYPE=branch, GITHUB_JOB=apps). Those
// variables stay filtered out of check subprocesses, but must not enter the
// archive exact-secret table and corrupt event text such as "Which edits
// remain?". Unlisted GITHUB_* variables (including GITHUB_TOKEN) remain
// exact secrets.
func TestArchiveBoundaryKeepsGitHubActionsMetadataOutOfExactSecrets(t *testing.T) {
	t.Setenv("GITHUB_REF_NAME", "main")
	t.Setenv("GITHUB_BASE_REF", "main")
	t.Setenv("GITHUB_EVENT_NAME", "push")
	t.Setenv("GITHUB_REF_TYPE", "branch")
	t.Setenv("GITHUB_JOB", "apps")
	t.Setenv("GITHUB_TOKEN", "GH-META-TEST-SECRET-000000")
	t.Setenv("GITHUB_CUSTOM_CRED", "custom-github-secret-000000")

	scrub := scrubTextWith(archiveSecretsFor("", ""))
	const msg = "needs_input: Which edits remain? push branch apps"
	if got := scrub(msg); got != msg {
		t.Fatalf("GitHub Actions metadata must not redact ordinary text: got %q, want %q", got, msg)
	}
	if !checkCredentialEnv("GITHUB_REF_NAME") || !checkCredentialEnv("GITHUB_EVENT_NAME") {
		t.Fatalf("GITHUB_* metadata must remain filtered from check subprocesses")
	}
	if got := scrub("tok=" + os.Getenv("GITHUB_TOKEN")); got != "tok=[redacted]" {
		t.Fatalf("GITHUB_TOKEN must stay an exact secret: %q", got)
	}
	if got := scrub("cred=" + os.Getenv("GITHUB_CUSTOM_CRED")); got != "cred=[redacted]" {
		t.Fatalf("unlisted GITHUB_* variable must stay an exact secret: %q", got)
	}
}
