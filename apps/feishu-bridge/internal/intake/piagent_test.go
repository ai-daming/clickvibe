package intake

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---------- strict nested JSON parser ----------

func TestParseBoundedJSONStrict(t *testing.T) {
	ok := []struct {
		name string
		in   string
	}{
		{"plain", `{"intent":"supplement","reply":"好"}`},
		{"nested draft", `{"intent":"complete","reply":"ok","issue_draft":{"title":"t","goal":"g","background":"b","acceptance_criteria":"a"},"duplicate_issue":3}`},
		{"fence json", "```json\n{\"intent\":\"hold\",\"reply\":\"x\"}\n```"},
		{"fence bare", "```\n{\"intent\":\"cancel\",\"reply\":\"x\"}\n```"},
	}
	for _, c := range ok {
		var res Result
		if err := parseBoundedJSON([]byte(c.in), &res); err != nil {
			t.Fatalf("%s: unexpected error: %v", c.name, err)
		}
		if !validIntent(res.Intent) {
			t.Fatalf("%s: bad intent %q", c.name, res.Intent)
		}
	}
	bad := []struct {
		name string
		in   string
	}{
		{"prose before", `好的 {"intent":"hold"} `},
		{"prose after", `{"intent":"hold"} 以上`},
		{"trailing second object", `{"intent":"hold"} {"intent":"cancel"}`},
		{"unknown field", `{"intent":"hold","evil":"x"}`},
		{"unknown nested field", `{"intent":"complete","issue_draft":{"title":"t","goal":"g","evil":1}}`},
		{"nested last-index trap", `{"intent":"hold","reply":"{ \"x\": 1 }"} trailing`},
		{"not object", `["intent"]`},
		{"empty", ``},
		{"fence wrong lang", "```text\n{\"intent\":\"hold\"}\n```"},
		{"unterminated fence", "```json\n{\"intent\":\"hold\"}"},
		{"invalid utf8", "{\"intent\":" + string([]byte{0xff, 0xfe}) + "}"},
	}
	for _, c := range bad {
		var res Result
		if err := parseBoundedJSON([]byte(c.in), &res); err == nil {
			t.Fatalf("%s: expected error for %q", c.name, c.in)
		}
	}
}

func TestParseDedupeNonNegative(t *testing.T) {
	var r DedupeResult
	if err := parseBoundedJSON([]byte(`{"duplicate_issue":7}`), &r); err != nil || r.DuplicateIssue != 7 {
		t.Fatalf("got %v %v", r, err)
	}
	// Negative results are rejected at the Dedupe entrypoint.
	dir := t.TempDir()
	_, _ = fakePi(t, dir, `{"duplicate_issue":-1}`)
	p := NewPiAgent(PiOptions{WorkCacheDir: dir})
	p.bin = filepath.Join(dir, "fakepi")
	if _, err := p.Dedupe(context.Background(), DedupeRequest{Draft: Draft{Title: "t", Goal: "g"}}); err == nil {
		t.Fatal("negative duplicate_issue accepted")
	}
}

// ---------- result validation ----------

func baseRequest() Request {
	return Request{
		Repo: "acme/app", BaseBranch: "v2", RequesterOpenID: "ou_req",
		Turns: []Turn{
			{MessageID: "om_1", SenderOpenID: "ou_req", Role: "requester", Handled: true, Text: "早"},
			{MessageID: "om_2", SenderOpenID: "ou_other", Text: "顺带一提"},
			{MessageID: "om_3", SenderOpenID: "ou_req", Role: "requester", Text: "说完了，开始吧"},
		},
	}
}

func TestValidateIntakeResultEvidence(t *testing.T) {
	req := baseRequest()
	draft := &Draft{Title: "t", Goal: "g", AcceptanceCriteria: "Verify the result"}

	valid := Result{Intent: IntentComplete, Reply: "r", DecisionMessageID: "om_3", DecisionSenderOpenID: "ou_req", Draft: draft}
	if err := validateIntakeResult(&valid, req); err != nil {
		t.Fatalf("valid complete rejected: %v", err)
	}

	// Evidence from a HANDLED turn must be rejected.
	handled := valid
	handled.DecisionMessageID = "om_1"
	if err := validateIntakeResult(&handled, req); err == nil {
		t.Fatal("evidence from handled turn accepted")
	}
	// Evidence from another sender must be rejected.
	other := valid
	other.DecisionMessageID = "om_2"
	other.DecisionSenderOpenID = "ou_other"
	if err := validateIntakeResult(&other, req); err == nil {
		t.Fatal("evidence from non-requester accepted")
	}
	// Complete without draft.
	noDraft := valid
	noDraft.Draft = nil
	if err := validateIntakeResult(&noDraft, req); err == nil {
		t.Fatal("complete without draft accepted")
	}
	// Cancel with valid evidence.
	cancel := Result{Intent: IntentCancel, Reply: "r", DecisionMessageID: "om_3", DecisionSenderOpenID: "ou_req"}
	if err := validateIntakeResult(&cancel, req); err != nil {
		t.Fatalf("valid cancel rejected: %v", err)
	}

	// Duplicate answers only with a pending question.
	withQ := req
	withQ.PendingQuestion = "沿用还是新建？"
	reuse := Result{Intent: IntentSupplement, Reply: "r", DuplicateChoice: DupChoiceReuse, DuplicateIssue: 12}
	if err := validateIntakeResult(&reuse, withQ); err != nil {
		t.Fatalf("valid reuse rejected: %v", err)
	}
	noNum := reuse
	noNum.DuplicateIssue = 0
	if err := validateIntakeResult(&noNum, withQ); err == nil {
		t.Fatal("reuse without issue accepted")
	}
	if err := validateIntakeResult(&reuse, req); err == nil {
		t.Fatal("duplicate_choice without pending question accepted")
	}
}

// ---------- scope guard: source, syntax, Go-side confinement ----------

func TestScopeGuardSourceContract(t *testing.T) {
	for _, want := range []string{
		`event.toolName`, `block: true`, `reason:`,
		`input.path`, `"."`, `ctx.cwd`, `path.resolve`,
		`realpathSync`, `startsWith("@")`, `normalize("NFC")`,
		`import fs from "node:fs"`, `export default function (pi)`,
		// Pi path-rewriting hardening: after stripping one @ prefix, both
		// tilde expansion and file:// URLs are denied before resolve, Pi's
		// unicode-space rewrites are rejected, and non-existent paths are
		// denied (no nearest-ancestor fallback).
		`startsWith("~")`, `/^file:/i`, `hasUnicodeSpace`,
	} {
		if !strings.Contains(scopeGuardSource, want) {
			t.Errorf("guard source missing %q", want)
		}
	}
	// Throwing must not be used as a block mechanism.
	if strings.Contains(scopeGuardSource, "throw new Error") {
		t.Error("guard must block via {block:true}, not throw")
	}
	// Ordering: the @ prefix must be stripped BEFORE the ~ / file: checks,
	// otherwise "@~/x" or "@file:///etc/passwd" slips through.
	stripAt := strings.Index(scopeGuardSource, `raw.startsWith("@")`)
	denyTilde := strings.Index(scopeGuardSource, `raw.startsWith("~")`)
	if stripAt < 0 || denyTilde < stripAt {
		t.Error("guard must strip the @ prefix before the ~ / file: deny checks")
	}
	if strings.Contains(scopeGuardSource, "nearestReal") {
		t.Error("guard must reject non-existent paths, not fall back to nearest ancestor")
	}
	// No raw path may appear in any deny reason.
	if strings.Contains(scopeGuardSource, `+ raw`) {
		t.Error("deny reason must never echo the raw path")
	}
}

func TestGuardSyntaxNodeCheck(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	tmp := t.TempDir()
	g := filepath.Join(tmp, "scope-guard.mjs")
	if err := os.WriteFile(g, []byte(scopeGuardSource), 0o600); err != nil {
		t.Fatal(err)
	}
	// Pure syntax check, no execution, no network.
	if out, err := exec.Command(node, "--check", g).CombinedOutput(); err != nil {
		t.Fatalf("guard fails node --check: %v\n%s", err, out)
	}
}

func TestSelectAttachmentsConfinement(t *testing.T) {
	snap := t.TempDir()
	attDir := t.TempDir()
	inside := filepath.Join(attDir, "shot.png")
	if err := os.WriteFile(inside, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink in attachment dir pointing outside.
	link := filepath.Join(attDir, "evil.png")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip("symlinks unsupported")
	}
	// Relative path resolving inside a root (quoted/relative path handling).
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	if err := os.Chdir(attDir); err != nil {
		t.Fatal(err)
	}

	roots := []string{snap, attDir}
	files, skipped := selectAttachments(roots, []Turn{{
		Attachments: []AttachmentRef{
			{Path: inside, Name: "shot.png", Kind: AttachmentKindImage, Size: 3},
			{Path: "shot.png", Name: "rel.png", Kind: AttachmentKindImage, Size: 3}, // relative, resolves inside
			{Path: outside, Name: "secret.png", Kind: AttachmentKindImage, Size: 1},
			{Path: link, Name: "evil.png", Kind: AttachmentKindImage, Size: 1},
			{Path: inside, Name: "big.png", Kind: AttachmentKindImage, Size: maxAttachmentBytes + 1},
		},
	}})
	got := map[string]bool{}
	for _, f := range files {
		got[f.Path] = true
	}
	// selectAttachments canonicalizes through EvalSymlinks (macOS /var vs
	// /private/var), so compare against the resolved path.
	insideEv, err := filepath.EvalSymlinks(inside)
	if err != nil {
		t.Fatal(err)
	}
	if !got[insideEv] {
		t.Errorf("inside attachment not selected; got %v", got)
	}
	if len(skipped) != 3 {
		t.Errorf("expected 3 skipped (outside, symlink, oversize), got %d: %+v", len(skipped), skipped)
	}
	// The selected paths must be absolute and inside roots.
	for _, f := range files {
		if !filepath.IsAbs(f.Path) {
			t.Errorf("selected path not canonicalized absolute: %s", f.Path)
		}
	}
}

// ---------- CLI argv safety: fake pi invocation ----------

func fakePi(t *testing.T, dir, output string) (argsFile, envFile string) {
	t.Helper()
	argsFile = filepath.Join(dir, "args.bin")
	envFile = filepath.Join(dir, "env.txt")
	stdinFile := filepath.Join(dir, "stdin.bin")
	stdoutFile := filepath.Join(dir, "stdout.bin")
	if err := os.WriteFile(stdoutFile, []byte(output), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
{ for a in "$@"; do printf '%%s\0' "$a"; done; } > %q
env > %q
cat > %q
cat %q
`, argsFile, envFile, stdinFile, stdoutFile)
	bin := filepath.Join(dir, "fakepi")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return argsFile, envFile
}

func readArgv(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
}

func TestPiProgressStreamPreservesFinalReply(t *testing.T) {
	dir := t.TempDir()
	argsFile, _ := fakePi(t, dir, `{"type":"agent_start"}
{"type":"turn_start"}
{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"thinking","thinking":"private reasoning"},{"type":"text","text":"先核对现有页面的组件引用。"}]}}
{"type":"tool_execution_start","toolName":"grep","args":{"path":"web/src","pattern":"private input"}}
{"type":"tool_execution_end","toolName":"grep"}
{"type":"message_end","message":{"role":"toolResult","content":[{"type":"text","text":"private output"}]}}
{"type":"turn_start"}
{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"private reasoning"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_start"}}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private reasoning"},{"type":"text","text":"{\"intent\":\"supplement\",\"reply\":\"收到\"}"}]}}
{"type":"agent_end"}`)
	p := NewPiAgent(PiOptions{})
	p.bin = filepath.Join(dir, "fakepi")
	var stages []agentProgress
	out, err := p.runPi(context.Background(), dir, piIntakeArgs(p.model, "/guard.mjs"), "prompt", nil, nil, func(stage agentProgress) {
		stages = append(stages, stage)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsPair(readArgv(t, argsFile), "--mode", "json") {
		t.Fatal("Pi did not receive JSON event mode")
	}
	want := []agentProgress{progressAnalyzing, "分析摘要 · 先核对现有页面的组件引用。", "正在检索代码 web/src", "检索代码完成", progressWritingReply}
	if !slices.Equal(stages, want) {
		t.Fatalf("progress = %v, want %v", stages, want)
	}
	var reply Result
	if err := parseBoundedJSON(out, &reply); err != nil || reply.Intent != IntentSupplement || reply.Reply != "收到" {
		t.Fatalf("wrong final reply: %+v, %v", reply, err)
	}
}

func TestRunPiArgvRouteAndEnv(t *testing.T) {
	dir := t.TempDir()
	out := `{"intent":"supplement","reply":"ok"}`
	argsFile, envFile := fakePi(t, dir, out)
	p := NewPiAgent(PiOptions{WorkCacheDir: dir, PassEnv: []string{"CLICKVIBE_TEST_PROVIDER_KEY"}})
	p.bin = filepath.Join(dir, "fakepi")
	t.Setenv("CLICKVIBE_TEST_PROVIDER_KEY", "sk-test")
	t.Setenv("FEISHU_APP_SECRET", "supersecret")
	t.Setenv("GH_TOKEN", "ghp_should_not_leak")

	snap := filepath.Join(dir, "snap")
	if err := os.MkdirAll(snap, 0o700); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(snap, "shot.png")
	if err := os.WriteFile(img, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt := "这是提示词，不是选项 -p --model"
	argvBase := piIntakeArgs(p.model, filepath.Join(dir, "scope-guard.mjs"))
	got, err := p.runPi(context.Background(), snap, argvBase, prompt, []string{"@" + img}, rootsEnv([]string{snap}), nil)
	if err != nil {
		t.Fatalf("runPi: %v", err)
	}
	var res Result
	if err := parseBoundedJSON(got, &res); err != nil || res.Intent != IntentSupplement {
		t.Fatalf("bad output parse: %v %q", err, got)
	}

	argv := readArgv(t, argsFile)
	// Options first, then exactly one "--", @files, prompt last.
	dd := -1
	for i, a := range argv {
		if a == "--" {
			dd = i
			break
		}
	}
	if dd < 0 {
		t.Fatal("no -- separator in argv")
	}
	for _, a := range argv[:dd] {
		if strings.HasPrefix(a, "@") || a == prompt {
			t.Errorf("data became option before --: %q", a)
		}
	}
	rest := argv[dd+1:]
	if len(rest) != 1 || rest[0] != "@"+img {
		t.Fatalf("post -- argv must be @files only, got %q", rest)
	}
	for _, a := range argv {
		if a == prompt {
			t.Fatal("prompt must never appear in argv (stdin route)")
		}
	}
	// The prompt is delivered via stdin and arrives verbatim.
	stdinData, err := os.ReadFile(filepath.Join(dir, "stdin.bin"))
	if err != nil {
		t.Fatalf("stdin capture: %v", err)
	}
	if string(stdinData) != prompt {
		t.Fatalf("prompt via stdin mangled: %q", stdinData)
	}
	// Flags the docs require.
	for _, want := range []string{"--print", "--no-extensions", "--extension", "--no-session", "--tools"} {
		found := false
		for _, a := range argv {
			if a == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing flag %s", want)
		}
	}

	// Env: allowlist only; secrets must not leak.
	envData, _ := os.ReadFile(envFile)
	envs := string(envData)
	if strings.Contains(envs, "supersecret") || strings.Contains(envs, "ghp_should_not_leak") {
		t.Errorf("secrets leaked into pi env:\n%s", envs)
	}
	if !strings.Contains(envs, "CLICKVIBE_TEST_PROVIDER_KEY=sk-test") {
		t.Error("explicit PassEnv not forwarded")
	}
	if !strings.Contains(envs, "CLICKVIBE_SCOPE_ROOTS=") {
		t.Error("scope roots env missing")
	}
}

func TestDedupeFakePi(t *testing.T) {
	dir := t.TempDir()
	argsFile, _ := fakePi(t, dir, `{"duplicate_issue":42}`)
	p := NewPiAgent(PiOptions{WorkCacheDir: dir})
	p.bin = filepath.Join(dir, "fakepi")
	res, err := p.Dedupe(context.Background(), DedupeRequest{
		Repo:  "acme/app",
		Draft: Draft{Title: "t", Goal: "g"},
		Candidates: []IssueRef{
			{Number: 42, Title: "existing", URL: "https://github.com/acme/app/issues/42", Body: "existing body text\nwith two lines"},
			{Number: 7},
		},
	})
	if err != nil {
		t.Fatalf("Dedupe: %v", err)
	}
	if res.DuplicateIssue != 42 {
		t.Fatalf("got %d", res.DuplicateIssue)
	}
	argv := readArgv(t, argsFile)
	for _, want := range []string{"--exclude-tools", "*", "--no-extensions", "--"} {
		found := false
		for _, a := range argv {
			if a == want {
				found = true
			}
		}
		if !found {
			t.Errorf("dedupe argv missing %q: %q", want, argv)
		}
	}
	// Dedupe prompt travels via stdin, references candidates, and never
	// mentions fetching; it must never leak into argv either.
	stdinData, err := os.ReadFile(filepath.Join(dir, "stdin.bin"))
	if err != nil {
		t.Fatalf("stdin capture: %v", err)
	}
	promptStdin := string(stdinData)
	if !strings.Contains(promptStdin, "#42 existing") {
		t.Error("dedupe stdin prompt missing candidates")
	}
	if strings.Contains(promptStdin, "git ") || strings.Contains(promptStdin, "fetch") {
		t.Error("dedupe must not involve git")
	}
	// Issue bodies must surface in the prompt as untrusted excerpts.
	if !strings.Contains(promptStdin, "existing body text") {
		t.Error("dedupe stdin prompt missing candidate body excerpt")
	}
	if !strings.Contains(promptStdin, "不可信") {
		t.Error("dedupe prompt must mark body excerpts untrusted")
	}
	for _, a := range argv {
		if strings.Contains(a, "#42 existing") {
			t.Error("dedupe prompt leaked into argv")
		}
	}
}

// ---------- git routing / prepare ----------

func requireGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
}

func initOrigin(t *testing.T) (originBare string) {
	t.Helper()
	requireGit(t)
	base := t.TempDir()
	work := filepath.Join(base, "work")
	bare := filepath.Join(base, "origin.git")
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = gitEnv("")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	for _, a := range [][]string{
		{"init", "--bare", bare},
		{"clone", bare, work},
		{"-C", work, "config", "user.email", "t@t"},
		{"-C", work, "config", "user.name", "t"},
		{"-C", work, "checkout", "-b", "v2"},
	} {
		run(a...)
	}
	os.WriteFile(filepath.Join(work, "README.md"), []byte("hello"), 0o600)
	os.Symlink("/etc/passwd", filepath.Join(work, "evil-link"))
	for _, a := range [][]string{
		{"-C", work, "add", "-A"},
		{"-C", work, "commit", "-qm", "init"},
		{"-C", work, "push", "-q", "origin", "v2"},
	} {
		run(a...)
	}
	return bare
}

func TestPrepareLocalRouteAndSnapshot(t *testing.T) {
	requireGit(t)
	bare := initOrigin(t)
	cache := t.TempDir()
	p := NewPiAgent(PiOptions{WorkCacheDir: cache, FetchMinInterval: time.Hour})
	p.githubRepo = func(string) string { return bare }

	snap, cleanup, err := p.prepare(context.Background(), "Acme/App", "v2", "")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cleanup()
	data, err := os.ReadFile(filepath.Join(snap, "README.md"))
	if err != nil || string(data) != "hello" {
		t.Fatalf("snapshot content wrong: %v %q", err, data)
	}
	// Symlinked file must NOT exist in the snapshot.
	if _, err := os.Lstat(filepath.Join(snap, "evil-link")); err == nil {
		t.Fatal("symlink materialized in snapshot")
	}
	// Guard generated next to snapshot, mode 0600.
	g := guardPath(snap)
	fi, err := os.Stat(g)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("guard file wrong: %v", err)
	}
	// Cache dir perms 0700.
	cacheFi, err := os.Stat(filepath.Join(cache, "acme__app"))
	if err != nil {
		t.Fatalf("stat cache dir: %v", err)
	}
	if cacheFi.Mode().Perm() != 0o700 {
		t.Errorf("cache dir perms %v, want 0700", cacheFi.Mode().Perm())
	}
	// Canonical case-folded cache: same repo different case reuses it.
	snap2, cleanup2, err := p.prepare(context.Background(), "acme/APP", "v2", "")
	if err != nil {
		t.Fatalf("prepare case variant: %v", err)
	}
	cleanup2()
	if snap2 == "" {
		t.Fatal("empty snapshot")
	}
	// Exactly one canonical cache directory must exist, named acme__app.
	entries, err := os.ReadDir(cache)
	if err != nil {
		t.Fatalf("read cache dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "acme__app" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("cache entries = %v, want exactly [acme__app]", names)
	}
}

func TestIntakeLoadsProductProtocols(t *testing.T) {
	bare := initOrigin(t)
	for _, name := range []string{"embedded", "override"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			argsFile, _ := fakePi(t, dir, `{"intent":"supplement","reply":"ok"}`)
			opts := PiOptions{WorkCacheDir: filepath.Join(dir, "cache")}
			wantGrill := "ClickVibe Grill (Wish Clarification"
			if name == "override" {
				opts.SkillsDir = filepath.Join(dir, "skills")
				grill := filepath.Join(opts.SkillsDir, "clickvibe-grill", "SKILL.md")
				if err := os.MkdirAll(filepath.Dir(grill), 0o700); err != nil {
					t.Fatal(err)
				}
				wantGrill = "# Custom intake clarification protocol"
				if err := os.WriteFile(grill, []byte(wantGrill), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			p := NewPiAgent(opts)
			p.bin = filepath.Join(dir, "fakepi")
			p.githubRepo = func(string) string { return bare }
			if _, err := p.Intake(context.Background(), Request{Repo: "Acme/App", BaseBranch: "v2"}); err != nil {
				t.Fatal(err)
			}
			argv := readArgv(t, argsFile)
			if !contains(argv, "--no-skills") || !containsPair(argv, "--tools", "read,grep,find,ls") {
				t.Fatalf("Pi lost its read-only intake scope: %v", argv)
			}
			prompt, err := os.ReadFile(filepath.Join(dir, "stdin.bin"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{wantGrill, "# ClickVibe Issue Contract", "problem_evidence", "architecture_impact", "失败路径"} {
				if !strings.Contains(string(prompt), want) {
					t.Errorf("Pi prompt missing %q", want)
				}
			}
		})
	}
}

func TestPrepareFetchFailureNoStale(t *testing.T) {
	requireGit(t)
	bare := initOrigin(t)
	cache := t.TempDir()
	p := NewPiAgent(PiOptions{WorkCacheDir: cache, FetchMinInterval: time.Nanosecond})
	// First prepare succeeds and populates the cache.
	p.githubRepo = func(string) string { return bare }
	snap, cleanup, err := p.prepare(context.Background(), "acme/app", "v2", "")
	if err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	cleanup()
	// Now point at a dead remote with FetchMinInterval=0: fetch must run and
	// fail closed; the stale snapshot must NOT be served.
	// Break the route: drop the cached origin so the next fetch (throttle
	// interval 0 forces one) must fail.
	cacheBare := filepath.Join(cache, "acme__app", "repo.git")
	if err := p.git(context.Background(), "", "-C", cacheBare, "remote", "remove", "origin"); err != nil {
		t.Fatal(err)
	}
	_, cleanup2, err := p.prepare(context.Background(), "acme/app", "v2", "")
	if cleanup2 != nil {
		cleanup2()
	}
	if err == nil {
		t.Fatal("stale snapshot served after fetch failure")
	}
	_ = snap
}

func TestGitAuthArgsAndEnv(t *testing.T) {
	args := gitAuthArgs()
	joined := strings.Join(args, "\x00")
	if !strings.Contains(joined, "credential.helper=") ||
		!strings.Contains(joined, "credential.https://github.com.helper=!gh auth git-credential") {
		t.Fatalf("auth routing args wrong: %q", args)
	}
	env := gitEnv("/routes/gh/a")
	found := false
	for _, kv := range env {
		if kv == "GH_CONFIG_DIR=/routes/gh/a" {
			found = true
		}
		if strings.HasPrefix(kv, "GITHUB_TOKEN=") || strings.HasPrefix(kv, "GH_TOKEN=") {
			t.Errorf("ambient credential leaked into git env: %q", kv)
		}
	}
	if !found {
		t.Error("GH_CONFIG_DIR not routed")
	}
	for _, want := range []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0"} {
		found := false
		for _, kv := range env {
			if kv == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing %s in git env", want)
		}
	}
}

func TestValidateBranch(t *testing.T) {
	requireGit(t)
	for _, ok := range []string{"main", "v2", "feature/x-1"} {
		if err := validateBranch(ok); err != nil {
			t.Errorf("branch %q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-x", "../x", "a b", "a..b", "HEAD~1"} {
		if err := validateBranch(bad); err == nil {
			t.Errorf("branch %q accepted", bad)
		}
	}
}

func TestRepoLockAndCanonical(t *testing.T) {
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	if canonicalRepo("Acme/App") != "acme/app" {
		t.Fatal("canonical mismatch")
	}
	if p.repoLock("acme/app") != p.repoLock("Acme/App") {
		t.Fatal("case variants do not share one lock")
	}
	if p.repoLock("acme/app") == p.repoLock("acme/other") {
		t.Fatal("distinct repos share a lock")
	}
}

// ---------- pi argv builders ----------

func TestPiArgvBuilders(t *testing.T) {
	a := piIntakeArgs("m/x", "/g.mjs")
	if !contains(a, "--print") || !containsPair(a, "--extension", "/g.mjs") {
		t.Fatalf("intake args: %q", a)
	}
	d := piDedupeArgs("m/x")
	if !contains(d, "--exclude-tools") || !contains(d, "--print") {
		t.Fatalf("dedupe args: %q", d)
	}
	if contains(d, "--extension") {
		t.Error("dedupe must not load a guard (no repo scope)")
	}
}

func contains(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func containsPair(args []string, k, v string) bool {
	for i, a := range args {
		if a == k && i+1 < len(args) && args[i+1] == v {
			return true
		}
	}
	return false
}
