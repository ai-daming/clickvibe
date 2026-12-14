package intakeagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const specFixtureBody = "## Problem & Evidence\n入口 A 正常，入口 B 仍读历史字段，共用组件可能影响其他页面。\n\n## Acceptance Criteria\n- [ ] 两个入口行为一致\n- [ ] 共用调用方不受影响"

const specReadyJSON = `{"status":"ready","summary":"两个入口已逐项核对","specification":"交付边界：仅统一标题逻辑；非目标：不改历史字段存储；验收映射：两个入口各一条对应快照事实与验证路径；尚需实测：预发环境回归","evidence":[{"path":"README.md","fact":"两个入口共用同一标题字段"}]}`

func specGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func specCommit(t *testing.T, origin, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	specGit(t, origin, "add", "README.md")
	specGit(t, origin, "-c", "user.name=fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", content)
	return specGit(t, origin, "rev-parse", "main")
}

func specOrigin(t *testing.T) (string, string, string) {
	t.Helper()
	origin := t.TempDir()
	specGit(t, origin, "init", "-q", "-b", "main")
	sha1 := specCommit(t, origin, "baseline v1\n")
	sha2 := specCommit(t, origin, "baseline v2\n")
	return origin, sha1, sha2
}

func writeSpecScript(t *testing.T, name, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func newSpecPiAgent(t *testing.T, origin, bin string) *PiAgent {
	t.Helper()
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), Timeout: 30 * time.Second})
	p.bin = bin
	p.githubRepo = func(string) string { return origin }
	return p
}

func specRequest(t *testing.T) SpecRequest {
	t.Helper()
	return SpecRequest{
		Request:      Request{Repo: "test/project", BaseBranch: "main", GHConfigDir: filepath.Join(t.TempDir(), "gh-route")},
		IssueNumber:  501,
		IssueTitle:   "统一两个入口的标题逻辑",
		IssueBody:    specFixtureBody,
		Comments:     []string{"评论一：历史字段仍被共用页面读取"},
		Decisions:    []string{"已确认：保留历史字段兼容"},
		Materials:    []string{"材料索引：入口截图两张"},
		InputVersion: "iv-1",
	}
}

func specResultScript(t *testing.T, resultJSON string) (string, string) {
	t.Helper()
	promptPath := filepath.Join(t.TempDir(), "prompt")
	bin := writeSpecScript(t, "pi", "#!/bin/sh\ncat > '"+promptPath+"'\ncat <<'SPEC_RESULT'\n"+resultJSON+"\nSPEC_RESULT\n")
	return bin, promptPath
}

func TestSpecAnalyzersImplementInterface(t *testing.T) {
	var _ SpecAnalyzer = (*PiAgent)(nil)
	var _ SpecAnalyzer = (*CodexAgent)(nil)
	var _ SpecAnalyzer = (*ClaudeAgent)(nil)
}

func TestSpecPromptCarriesOriginalBasisAndContract(t *testing.T) {
	req := specRequest(t)
	req.PreviousSpec = "旧规格正文"
	sha := strings.Repeat("a", 40)
	prompt := buildSpecPrompt(req, sha, nil)
	for _, want := range []string{
		"test/project", "main", sha, "#501", req.IssueTitle, specFixtureBody,
		"<<<ISSUE", "评论一：历史字段仍被共用页面读取", "<<<COMMENT",
		"已确认：保留历史字段兼容", "材料索引：入口截图两张",
		"<<<PREVIOUS_SPEC", "旧规格正文", "只重核",
		"入口", "调用方", "历史字段", "共用", "非目标", "验收", "实测", "unknown",
		"blocked", "satisfied", "question", "change_proposal", "仅出现一次",
		"不自动改变验收", "不自动支持 satisfied", "留给人判断", "按状态取舍",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("spec prompt is missing %q", want)
		}
	}
	for _, banned := range []string{"留言板", "联系人卡片", "个人动态", req.Request.GHConfigDir} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("spec prompt must not contain %q", banned)
		}
	}
}

func TestSpecPromptContractExamplesParse(t *testing.T) {
	prompt := buildSpecPrompt(specRequest(t), strings.Repeat("a", 40), nil)
	shapes := 0
	for _, line := range strings.Split(prompt, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, `{"status":"`) {
			continue
		}
		shapes++
		var m specModelResult
		if err := parseBoundedJSON([]byte(line), &m); err != nil {
			t.Fatalf("contract example %d does not strictly parse: %v\n%s", shapes, err, line)
		}
		switch m.Status {
		case SpecReady, SpecQuestion, SpecBlocked, SpecSatisfied:
		default:
			t.Fatalf("contract example %d has invalid status %q", shapes, m.Status)
		}
		if m.Status == SpecBlocked && (m.Specification != "" || m.Question != "" || m.ChangeProposal != nil || len(m.Evidence) > 0) {
			t.Fatalf("blocked example must carry summary only: %+v", m)
		}
		if m.Status == SpecReady && m.Specification == "" || m.Status == SpecQuestion && m.Question == "" {
			t.Fatalf("contract example %d misses its core string field: %+v", shapes, m)
		}
	}
	if shapes != 4 {
		t.Fatalf("want 4 closed shape examples, got %d", shapes)
	}
}

func TestSpecAttachmentViewsMarkProvidedAndMissing(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(good, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	turns := []Turn{{MessageID: "m1", Attachments: []AttachmentRef{
		{Path: good, Name: "shot.png", Kind: AttachmentKindImage, Size: 3},
		{Path: filepath.Join(dir, "missing.txt"), Name: "missing.txt", Kind: AttachmentKindFile, Size: 3},
	}}}
	roots := scopeRoots(t.TempDir(), Request{Turns: turns})
	files, skipped := selectAttachments(roots, turns)
	if len(files) != 1 || len(skipped) != 1 {
		t.Fatalf("selection = %d files, %d skipped", len(files), len(skipped))
	}
	provided, selected := specPiProvided(scopeRoots(t.TempDir(), Request{Turns: turns}), turns)
	if len(selected) != 1 {
		t.Fatalf("selection = %d files", len(selected))
	}
	views := specAttachmentViews(turns, provided)
	if len(views) != 2 {
		t.Fatalf("views = %d", len(views))
	}
	if !views[0].Provided || views[0].TurnIndex != 0 || views[0].Reference != "" {
		t.Fatalf("provided view = %+v", views[0])
	}
	if views[1].Provided || views[1].Reference != "" {
		t.Fatalf("missing view must carry no reference: %+v", views[1])
	}
}

func TestSpecAttachmentViewsPositionalOnSharedFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(good, []byte("txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	turns := []Turn{{MessageID: "m1", Attachments: []AttachmentRef{
		{Path: good, Name: "a.txt", Kind: AttachmentKindFile, Size: 3},
		{Path: good, Name: "b.txt", Kind: AttachmentKindFile, Size: maxAttachmentBytes + 1},
	}}}
	provided, files := specPiProvided(scopeRoots(t.TempDir(), Request{Turns: turns}), turns)
	if len(files) != 1 {
		t.Fatalf("over-budget duplicate must not be selected: %d files", len(files))
	}
	views := specAttachmentViews(turns, provided)
	if len(views) != 2 || !views[0].Provided || views[1].Provided {
		t.Fatalf("the over-budget reference to the same file must stay missing: %+v", views)
	}
}

func TestSpecCodexInputsUseAliasesAndMarkMissing(t *testing.T) {
	dir := t.TempDir()
	note := filepath.Join(dir, "note.txt")
	content := "材料原文正文"
	if err := os.WriteFile(note, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	req := specRequest(t)
	req.Request.Turns = []Turn{{MessageID: "m1", Text: "看附件", Attachments: []AttachmentRef{
		{Path: note, Name: "note.txt", Kind: AttachmentKindFile, Size: int64(len(content))},
		{Path: filepath.Join(dir, "ghost.txt"), Name: "ghost.txt", Kind: AttachmentKindFile, Size: 3},
	}}}
	scope := &codexScope{ctx: context.Background(), private: t.TempDir(), files: map[string]string{}}
	inputs := codexSpecInputs(req, dir, scope, strings.Repeat("b", 40))
	text := inputs[0].Text
	for _, want := range []string{"attachment:1", "缺失", "ghost.txt", "m1"} {
		if !strings.Contains(text, want) {
			t.Fatalf("codex spec input is missing %q", want)
		}
	}
	if strings.Contains(text, content) {
		t.Fatalf("codex spec prompt must not inline the original; it is read on demand")
	}
	if strings.Contains(text, dir) || strings.Contains(text, note) {
		t.Fatalf("codex spec input leaks local paths")
	}
	readArgs, err := json.Marshal(map[string]string{"path": "attachment:1"})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := scope.tool("read", readArgs)
	if !ok || got != content {
		t.Fatalf("read tool must return the attachment original: ok=%v %q", ok, got)
	}
}

func TestSpecCodexScopedViewsSplitSameNames(t *testing.T) {
	dir := t.TempDir()
	note := filepath.Join(dir, "note.txt")
	content := "材料原文正文"
	if err := os.WriteFile(note, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	req := specRequest(t)
	req.Request.Turns = []Turn{{MessageID: "m1", Text: "看附件", Attachments: []AttachmentRef{
		{Path: note, Name: "note.txt", Kind: AttachmentKindFile, Size: int64(len(content))},
		{Path: filepath.Join(dir, "gone.txt"), Name: "note.txt", Kind: AttachmentKindFile, Size: 3},
	}}}
	scope := &codexScope{ctx: context.Background(), private: t.TempDir(), files: map[string]string{}}
	inputs := codexSpecInputs(req, dir, scope, strings.Repeat("b", 40))
	text := inputs[0].Text
	if got := strings.Count(text, "attachment:1"); got != 1 || strings.Contains(text, "attachment:2") {
		t.Fatalf("same-name attachments must split into one provided alias: count=%d\n%s", got, text)
	}
	if strings.Count(text, "缺失") != 1 {
		t.Fatalf("the unreadable same-name attachment must stay missing: %s", text)
	}
	original := req.Request.Turns[0].Attachments
	if original[0].Name != "note.txt" || original[1].Name != "note.txt" || original[1].Path == original[0].Path {
		t.Fatalf("input turns must stay untouched: %+v", original)
	}
}

func TestSpecScopedAttachmentAfterMissingTurn(t *testing.T) {
	dir := t.TempDir()
	note := filepath.Join(dir, "note.txt")
	content := "第二条消息的材料原文"
	if err := os.WriteFile(note, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	req := specRequest(t)
	req.Request.Turns = []Turn{
		{MessageID: "m1", Text: "看附件", Attachments: []AttachmentRef{
			{Path: filepath.Join(dir, "ghost.txt"), Name: "note.txt", Kind: AttachmentKindFile, Size: 3},
		}},
		{MessageID: "m2", Text: "补同名材料", Attachments: []AttachmentRef{
			{Path: note, Name: "note.txt", Kind: AttachmentKindFile, Size: int64(len(content))},
		}},
	}
	scope := &codexScope{ctx: context.Background(), private: t.TempDir(), files: map[string]string{}}
	inputs := codexSpecInputs(req, dir, scope, strings.Repeat("b", 40))
	text := inputs[0].Text
	first := strings.Index(text, "[消息 m1")
	second := strings.Index(text, "[消息 m2")
	if first < 0 || second < first {
		t.Fatalf("prompt must list both messages in order: %s", text)
	}
	if !strings.Contains(text[first:second], "缺失") || strings.Contains(text[first:second], "已提供（附件标识") {
		t.Fatalf("the missing note.txt on the first message must stay missing: %s", text[first:second])
	}
	if !strings.Contains(text[second:], "attachment:1") || strings.Contains(text[second:], "缺失") {
		t.Fatalf("the readable same-name attachment on the second message must carry attachment:1: %s", text[second:])
	}
}

func TestSpecIssueDigestTracksIssueSnapshot(t *testing.T) {
	req := specRequest(t)
	base := specIssueDigest(req)
	if base != specIssueDigest(req) {
		t.Fatal("digest must be deterministic")
	}
	mutated := req
	mutated.IssueBody += "\n补充"
	if specIssueDigest(mutated) == base {
		t.Fatal("body change must change the digest")
	}
	mutated = req
	mutated.Comments = append([]string(nil), req.Comments...)
	mutated.Comments[0] += "。"
	if specIssueDigest(mutated) == base {
		t.Fatal("comment change must change the digest")
	}
	mutated = req
	mutated.Materials = []string{"材料索引：另一份"}
	if specIssueDigest(mutated) == base {
		t.Fatal("material change must change the digest")
	}
	mutated = req
	mutated.Comments, mutated.Decisions = req.Decisions, req.Comments
	if specIssueDigest(mutated) == base {
		t.Fatal("swapping the comment and decision groups must change the digest")
	}
	mutated = req
	mutated.Request.Repo = "test/other"
	if specIssueDigest(mutated) == base {
		t.Fatal("repo change must change the digest")
	}
}

func TestSpecGuardRootsGrantSelectedFilesOnly(t *testing.T) {
	dir := t.TempDir()
	selected := filepath.Join(dir, "kept.txt")
	roots := specGuardRoots("/snap", []AttachmentRef{{Path: selected}})
	if len(roots) != 2 || roots[0] != "/snap" || roots[1] != selected {
		t.Fatalf("guard roots = %v", roots)
	}
	if slices.Contains(roots, dir) {
		t.Fatalf("guard roots must not grant the attachment directory: %v", roots)
	}
}

func TestSpecBlockedWithoutRealIssueContent(t *testing.T) {
	origin, _, _ := specOrigin(t)
	marker := filepath.Join(t.TempDir(), "invoked")
	bin := writeSpecScript(t, "pi", "#!/bin/sh\necho run > '"+marker+"'\ncat > /dev/null\nexit 0\n")
	p := newSpecPiAgent(t, origin, bin)
	base := specRequest(t)
	for _, tc := range []struct {
		name   string
		mutate func(*SpecRequest)
	}{
		{"zero number", func(r *SpecRequest) { r.IssueNumber = 0 }},
		{"blank title", func(r *SpecRequest) { r.IssueTitle = "   " }},
		{"blank body", func(r *SpecRequest) { r.IssueBody = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			tc.mutate(&req)
			res, err := p.AnalyzeSpec(t.Context(), req)
			if err != nil || res.Status != SpecBlocked || res.BaseSHA != "" {
				t.Fatalf("unusable issue must block: %+v, %v", res, err)
			}
			if res.SchemaVersion != 1 || res.IssueDigest != specIssueDigest(req) {
				t.Fatalf("blocked result binding = %+v", res)
			}
		})
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the model must not run without real issue content")
	}
}

func TestSpecBlockedOnInvalidRecordedBaseline(t *testing.T) {
	origin, _, _ := specOrigin(t)
	marker := filepath.Join(t.TempDir(), "invoked")
	bin := writeSpecScript(t, "pi", "#!/bin/sh\necho run > '"+marker+"'\ncat > /dev/null\nexit 0\n")
	p := newSpecPiAgent(t, origin, bin)
	req := specRequest(t)
	req.BaseSHA = "deadbeef"
	res, err := p.AnalyzeSpec(t.Context(), req)
	if err != nil || res.Status != SpecBlocked {
		t.Fatalf("invalid recorded baseline must block: %+v, %v", res, err)
	}
	if strings.Contains(res.Summary, "deadbeef") {
		t.Fatalf("blocked summary must not echo the invalid baseline: %q", res.Summary)
	}
	if res.SchemaVersion != 1 || res.BaseSHA != "" || res.IssueDigest != specIssueDigest(req) {
		t.Fatalf("invalid baseline result binding = %+v", res)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the model must not run with an invalid recorded baseline")
	}
}

func TestSpecPiTimeoutStaysRetryable(t *testing.T) {
	origin, _, _ := specOrigin(t)
	bin := writeSpecScript(t, "pi", "#!/bin/sh\necho provider-secret-leak\nexec sleep 30\n")
	p := newSpecPiAgent(t, origin, bin)
	p.timeout = 2 * time.Second
	_, err := p.AnalyzeSpec(t.Context(), specRequest(t))
	if err == nil || !strings.Contains(err.Error(), "timeout after") || !strings.Contains(err.Error(), "pi spec") {
		t.Fatalf("timeout error = %v", err)
	}
	if strings.Contains(err.Error(), "provider-secret-leak") {
		t.Fatalf("timeout error must stay redacted: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !Retryable(err) {
		t.Fatalf("pi timeout must stay retryable: %v", err)
	}
}

func TestSpecPiInvocationBindsArgsGuardAndRoots(t *testing.T) {
	origin, _, sha := specOrigin(t)
	promptPath := filepath.Join(t.TempDir(), "prompt")
	argsPath := filepath.Join(t.TempDir(), "args")
	envPath := filepath.Join(t.TempDir(), "env")
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\" >> '" + argsPath + "'\ndone\necho \"$CLICKVIBE_SCOPE_ROOTS\" >> '" + envPath + "'\ncat > '" + promptPath + "'\ncat <<'SPEC_RESULT'\n" + specReadyJSON + "\nSPEC_RESULT\n"
	bin := writeSpecScript(t, "pi", script)
	p := newSpecPiAgent(t, origin, bin)
	req := SpecRequest{
		Request:      Request{Repo: "test/project", BaseBranch: "main"},
		IssueNumber:  7,
		IssueTitle:   "手写单",
		IssueBody:    "直接描述问题与验收，无历史会话。",
		BaseSHA:      sha,
		InputVersion: "iv-2",
	}
	res, err := p.AnalyzeSpec(t.Context(), req)
	if err != nil {
		t.Fatalf("AnalyzeSpec: %v", err)
	}
	if res.Status != SpecReady || res.BaseSHA != sha || res.SchemaVersion != 1 || res.IssueDigest != specIssueDigest(req) {
		t.Fatalf("handwritten ready result = %+v", res)
	}
	argBytes, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	argList := strings.Split(strings.TrimSpace(string(argBytes)), "\n")
	for _, want := range []string{"--no-session", "--extension", "--tools", "read,grep,find,ls", "--print"} {
		if !slices.Contains(argList, want) {
			t.Fatalf("pi args missing %q: %v", want, argList)
		}
	}
	for i, arg := range argList {
		if arg == "--extension" && (i+1 >= len(argList) || filepath.Base(argList[i+1]) != "scope-guard.mjs") {
			t.Fatalf("--extension must point at the generated guard: %v", argList)
		}
	}
	envBytes, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	var roots []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(envBytes))), &roots); err != nil {
		t.Fatalf("scope roots = %q: %v", envBytes, err)
	}
	if len(roots) != 1 {
		t.Fatalf("handwritten spec must grant only the snapshot root: %v", roots)
	}
	prompt, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(prompt)
	for _, want := range []string{"#7", "手写单", "直接描述问题与验收", sha} {
		if !strings.Contains(text, want) {
			t.Fatalf("prompt is missing %q", want)
		}
	}
	for _, banned := range []string{origin, p.cacheDir, "clickvibe-snap-"} {
		if strings.Contains(text, banned) {
			t.Fatalf("prompt leaks local path %q", banned)
		}
	}
}

func TestSpecPrepareResolvesAndArchivesLockedCommit(t *testing.T) {
	origin, _, sha2 := specOrigin(t)
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), Timeout: 30 * time.Second})
	p.githubRepo = func(string) string { return origin }
	req := specRequest(t)

	snap, sha, cleanup, blocked, err := p.prepareSpecSnapshot(t.Context(), req)
	if err != nil || blocked != "" {
		t.Fatalf("prepare = %q, %v", blocked, err)
	}
	if sha != sha2 {
		t.Fatalf("resolved sha = %s, want %s", sha, sha2)
	}
	if content, err := os.ReadFile(filepath.Join(snap, "README.md")); err != nil || string(content) != "baseline v2\n" {
		t.Fatalf("snapshot content = %q, %v", content, err)
	}
	cleanup()

	sha3 := specCommit(t, origin, "baseline v3\n")
	snap, sha, cleanup, blocked, err = p.prepareSpecSnapshot(t.Context(), req)
	if err != nil || blocked != "" || sha != sha3 {
		t.Fatalf("forced refresh failed: sha=%s blocked=%q err=%v", sha, blocked, err)
	}
	if content, err := os.ReadFile(filepath.Join(snap, "README.md")); err != nil || string(content) != "baseline v3\n" {
		t.Fatalf("refreshed snapshot content = %q, %v", content, err)
	}
	cleanup()

	req.BaseSHA = sha2
	snap, _, cleanup, blocked, err = p.prepareSpecSnapshot(t.Context(), req)
	if err != nil || snap != "" || cleanup != nil || blocked == "" {
		t.Fatalf("stale baseline must block without a snapshot: %q %v", blocked, err)
	}
	if !strings.Contains(blocked, sha2) || !strings.Contains(blocked, sha3) {
		t.Fatalf("moved-baseline notice must name both SHAs: %q", blocked)
	}
}

func TestSpecPiReadyBindsActualBaseline(t *testing.T) {
	origin, _, sha := specOrigin(t)
	bin, promptPath := specResultScript(t, specReadyJSON)
	p := newSpecPiAgent(t, origin, bin)
	req := specRequest(t)
	res, err := p.AnalyzeSpec(t.Context(), req)
	if err != nil {
		t.Fatalf("AnalyzeSpec: %v", err)
	}
	if res.Status != SpecReady || res.BaseSHA != sha || res.InputVersion != "iv-1" || res.SchemaVersion != 1 || res.IssueDigest != specIssueDigest(req) {
		t.Fatalf("bound result = %+v", res)
	}
	if res.Summary == "" || res.Specification == "" || len(res.Evidence) != 1 {
		t.Fatalf("ready result incomplete: %+v", res)
	}
	prompt, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(prompt)
	for _, want := range []string{sha, "main", "入口 B 仍读历史字段", "已确认：保留历史字段兼容", "材料索引：入口截图两张"} {
		if !strings.Contains(text, want) {
			t.Fatalf("captured prompt is missing %q", want)
		}
	}
	for _, banned := range []string{p.cacheDir, req.Request.GHConfigDir} {
		if strings.Contains(text, banned) {
			t.Fatalf("captured prompt leaks %q", banned)
		}
	}
}

func TestSpecPiRejectsInvalidModelResults(t *testing.T) {
	origin, _, _ := specOrigin(t)
	cases := []struct {
		name    string
		result  string
		wantErr string
	}{
		{"fake evidence", `{"status":"ready","summary":"s","specification":"x","evidence":[{"path":"docs/ghost.md","fact":"f"}]}`, "spec evidence is absent"},
		{"invalid status", `{"status":"shipped","summary":"s"}`, "invalid spec status"},
		{"model metadata", `{"status":"ready","summary":"s","specification":"x","base_sha":"0123456789abcdef0123456789abcdef01234567","evidence":[{"path":"README.md","fact":"f"}]}`, "unknown fields"},
		{"ready without specification", `{"status":"ready","summary":"s","evidence":[{"path":"README.md","fact":"f"}]}`, "ready requires a specification"},
		{"ready without evidence", `{"status":"ready","summary":"s","specification":"x"}`, "ready requires evidence"},
		{"blocked with specification", `{"status":"blocked","summary":"s","specification":"x"}`, "blocked must not carry a specification"},
		{"blocked with evidence", `{"status":"blocked","summary":"s","evidence":[{"path":"README.md","fact":"f"}]}`, "blocked must not carry evidence"},
		{"question with specification", `{"status":"question","summary":"s","question":"q","specification":"x"}`, "question must not carry a specification"},
		{"satisfied without evidence", `{"status":"satisfied","summary":"s"}`, "satisfied requires evidence"},
		{"satisfied with proposal", `{"status":"satisfied","summary":"s","change_proposal":{"before":"a","after":"b","reason":"r"}}`, "only allowed with status question"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeSpecScript(t, "pi", "#!/bin/sh\ncat > /dev/null\ncat <<'SPEC_RESULT'\n"+tc.result+"\nSPEC_RESULT\n")
			p := newSpecPiAgent(t, origin, bin)
			_, err := p.AnalyzeSpec(t.Context(), specRequest(t))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("AnalyzeSpec error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestSpecQuestionChangeProposalContract(t *testing.T) {
	origin, _, _ := specOrigin(t)
	segment := "将入口 B 改为复用入口 A 的标题逻辑"
	body := specFixtureBody + "\n\n## Proposal\n" + segment
	run := func(t *testing.T, issueBody, resultJSON string) (SpecResult, error) {
		t.Helper()
		bin := writeSpecScript(t, "pi", "#!/bin/sh\ncat > /dev/null\ncat <<'SPEC_RESULT'\n"+resultJSON+"\nSPEC_RESULT\n")
		p := newSpecPiAgent(t, origin, bin)
		req := specRequest(t)
		req.IssueBody = issueBody
		return p.AnalyzeSpec(t.Context(), req)
	}
	t.Run("accepts unique verbatim proposal", func(t *testing.T) {
		payload := `{"status":"question","summary":"验收需要变更","question":"是否将入口 B 一并切换到统一标题逻辑？建议切换。","change_proposal":{"before":"` + segment + `","after":"入口 B 复用统一后的标题逻辑","reason":"两个入口必须一致"}}`
		res, err := run(t, body, payload)
		if err != nil {
			t.Fatalf("AnalyzeSpec: %v", err)
		}
		if res.Status != SpecQuestion || res.ChangeProposal == nil || res.ChangeProposal.Before != segment || res.ChangeProposal.Reason == "" {
			t.Fatalf("question result = %+v", res)
		}
	})
	t.Run("rejects duplicated before", func(t *testing.T) {
		payload := `{"status":"question","summary":"s","question":"q","change_proposal":{"before":"` + segment + `","after":"x","reason":"r"}}`
		if _, err := run(t, body+"\n补记："+segment, payload); err == nil || !strings.Contains(err.Error(), "unique") {
			t.Fatalf("duplicated before error = %v", err)
		}
	})
	t.Run("rejects absent before", func(t *testing.T) {
		payload := `{"status":"question","summary":"s","question":"q","change_proposal":{"before":"不存在的段落","after":"x","reason":"r"}}`
		if _, err := run(t, body, payload); err == nil || !strings.Contains(err.Error(), "unique") {
			t.Fatalf("absent before error = %v", err)
		}
	})
	t.Run("rejects overlapping before", func(t *testing.T) {
		payload := `{"status":"question","summary":"s","question":"q","change_proposal":{"before":"aa","after":"ab","reason":"r"}}`
		req := specRequest(t)
		req.IssueBody = "aaa"
		if _, err := run(t, req.IssueBody, payload); err == nil || !strings.Contains(err.Error(), "unique") {
			t.Fatalf("overlapping before must not count as unique: %v", err)
		}
	})
	t.Run("rejects question without text", func(t *testing.T) {
		payload := `{"status":"question","summary":"s","change_proposal":{"before":"` + segment + `","after":"x","reason":"r"}}`
		if _, err := run(t, body, payload); err == nil || !strings.Contains(err.Error(), "question requires a question") {
			t.Fatalf("questionless question error = %v", err)
		}
	})
}

func TestSpecQuestionCarriesVerifiedEvidenceWithoutProposal(t *testing.T) {
	origin, _, sha := specOrigin(t)
	result := `{"status":"question","summary":"单一取舍，等待业务决定","question":"入口 B 是否也切换到统一标题逻辑？建议切换。","evidence":[{"path":"README.md","fact":"两个入口目前各自读不同字段（README.md:1）"}]}`
	bin := writeSpecScript(t, "pi", "#!/bin/sh\ncat > /dev/null\ncat <<'SPEC_RESULT'\n"+result+"\nSPEC_RESULT\n")
	p := newSpecPiAgent(t, origin, bin)
	res, err := p.AnalyzeSpec(t.Context(), specRequest(t))
	if err != nil {
		t.Fatalf("AnalyzeSpec: %v", err)
	}
	if res.Status != SpecQuestion || res.ChangeProposal != nil || len(res.Evidence) != 1 || res.BaseSHA != sha {
		t.Fatalf("question with evidence = %+v", res)
	}
}

func TestSpecModelBlockedWithMissingAttachment(t *testing.T) {
	origin, _, _ := specOrigin(t)
	result := `{"status":"blocked","summary":"关键验收依据的原始附件缺失，无法核对"}`
	bin, promptPath := specResultScript(t, result)
	p := newSpecPiAgent(t, origin, bin)
	req := specRequest(t)
	req.Request.Turns = []Turn{{MessageID: "m1", Text: "见附件", Attachments: []AttachmentRef{
		{Path: filepath.Join(t.TempDir(), "ghost.txt"), Name: "验收附件.txt", Kind: AttachmentKindFile, Size: 3},
	}}}
	res, err := p.AnalyzeSpec(t.Context(), req)
	if err != nil {
		t.Fatalf("AnalyzeSpec: %v", err)
	}
	if res.Status != SpecBlocked || res.Specification != "" || res.ChangeProposal != nil || len(res.Evidence) != 0 {
		t.Fatalf("blocked result = %+v", res)
	}
	prompt, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(prompt)
	for _, want := range []string{"验收附件.txt", "缺失"} {
		if !strings.Contains(text, want) {
			t.Fatalf("prompt must mark the missing attachment %q:\n%s", want, text)
		}
	}
}

func TestSpecSatisfiedBindsEvidence(t *testing.T) {
	origin, _, sha := specOrigin(t)
	result := `{"status":"satisfied","summary":"诉求已被现有代码支持，建议不执行","evidence":[{"path":"README.md","fact":"两个入口共用同一标题字段"}]}`
	bin := writeSpecScript(t, "pi", "#!/bin/sh\ncat > /dev/null\ncat <<'SPEC_RESULT'\n"+result+"\nSPEC_RESULT\n")
	p := newSpecPiAgent(t, origin, bin)
	req := specRequest(t)
	res, err := p.AnalyzeSpec(t.Context(), req)
	if err != nil {
		t.Fatalf("AnalyzeSpec: %v", err)
	}
	if res.Status != SpecSatisfied || res.BaseSHA != sha || res.Specification != "" || res.ChangeProposal != nil || len(res.Evidence) != 1 {
		t.Fatalf("satisfied result = %+v", res)
	}
}

func TestSpecBlockedWithoutModelWhenBaselineMoved(t *testing.T) {
	origin, sha1, sha2 := specOrigin(t)
	marker := filepath.Join(t.TempDir(), "invoked")
	bin := writeSpecScript(t, "pi", "#!/bin/sh\necho run > '"+marker+"'\ncat > /dev/null\nexit 0\n")
	p := newSpecPiAgent(t, origin, bin)
	req := specRequest(t)
	req.BaseSHA = sha1
	res, err := p.AnalyzeSpec(t.Context(), req)
	if err != nil {
		t.Fatalf("AnalyzeSpec: %v", err)
	}
	if res.Status != SpecBlocked || res.BaseSHA != sha2 || res.InputVersion != "iv-1" || res.SchemaVersion != 1 || res.IssueDigest != specIssueDigest(req) {
		t.Fatalf("blocked result = %+v", res)
	}
	if !strings.Contains(res.Summary, sha1) || !strings.Contains(res.Summary, sha2) {
		t.Fatalf("blocked summary must name both baselines: %q", res.Summary)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the model must not run for a moved baseline")
	}
}

func TestSpecBlockedWithoutModelWhenBranchMissing(t *testing.T) {
	origin, _, _ := specOrigin(t)
	marker := filepath.Join(t.TempDir(), "invoked")
	bin := writeSpecScript(t, "pi", "#!/bin/sh\necho run > '"+marker+"'\ncat > /dev/null\nexit 0\n")
	p := newSpecPiAgent(t, origin, bin)
	req := specRequest(t)
	req.Request.BaseBranch = "ghost"
	res, err := p.AnalyzeSpec(t.Context(), req)
	if err != nil || res.Status != SpecBlocked || res.BaseSHA != "" {
		t.Fatalf("missing branch result = %+v, %v", res, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the model must not run for a missing branch")
	}
}

func TestSpecBlockedWithoutModelWhenInputsUnusable(t *testing.T) {
	origin, _, _ := specOrigin(t)
	bin := writeSpecScript(t, "pi", "#!/bin/sh\nexit 0\n")
	p := newSpecPiAgent(t, origin, bin)
	req := specRequest(t)
	req.Request.BaseBranch = ""
	res, err := p.AnalyzeSpec(t.Context(), req)
	if err != nil || res.Status != SpecBlocked {
		t.Fatalf("unspecified branch must block: %+v, %v", res, err)
	}
	req = specRequest(t)
	req.Request.Repo = "not a repo"
	res, err = p.AnalyzeSpec(t.Context(), req)
	if err != nil || res.Status != SpecBlocked {
		t.Fatalf("invalid repo must block: %+v, %v", res, err)
	}
}

func TestSpecCancellationKeepsPhaseAndCause(t *testing.T) {
	origin, _, _ := specOrigin(t)
	p := newSpecPiAgent(t, origin, "unused-pi-binary")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := p.AnalyzeSpec(ctx, specRequest(t))
	if err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "pi spec") {
		t.Fatalf("canceled spec error = %v", err)
	}
}

func TestSpecPiObservationsCarrySpecStage(t *testing.T) {
	origin, _, _ := specOrigin(t)
	eventLine, err := json.Marshal(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role": "assistant", "model": "fake-spec-model",
			"content": []map[string]any{{"type": "text", "text": specReadyJSON}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	bin := writeSpecScript(t, "pi", "#!/bin/sh\ncat > /dev/null\necho '"+string(eventLine)+"'\n")
	p := newSpecPiAgent(t, origin, bin)
	var observations []Observation
	req := specRequest(t)
	req.Request.Observe = func(o Observation) { observations = append(observations, o) }
	res, err := p.AnalyzeSpec(t.Context(), req)
	if err != nil {
		t.Fatalf("AnalyzeSpec: %v", err)
	}
	if res.Status != SpecReady {
		t.Fatalf("status = %s", res.Status)
	}
	if len(observations) != 1 || observations[0].Stage != "spec" || observations[0].Model != "fake-spec-model" {
		t.Fatalf("observations = %+v", observations)
	}
}

func TestSpecClaudeReadyMarksAttachmentOriginalAndMissing(t *testing.T) {
	origin, _, sha := specOrigin(t)
	dir := t.TempDir()
	note := filepath.Join(dir, "note.txt")
	content := "材料原文正文"
	if err := os.WriteFile(note, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	promptPath := filepath.Join(t.TempDir(), "prompt")
	initLine, err := json.Marshal(map[string]any{"type": "system", "subtype": "init", "tools": []string{}, "model": "claude-fake"})
	if err != nil {
		t.Fatal(err)
	}
	resultLine, err := json.Marshal(map[string]any{
		"type": "result", "subtype": "success", "is_error": false,
		"result": specReadyJSON,
		"usage":  map[string]any{"input_tokens": 3, "output_tokens": 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	bin := writeSpecScript(t, "claude", "#!/bin/sh\ncat > '"+promptPath+"'\necho '"+string(initLine)+"'\necho '"+string(resultLine)+"'\n")
	a := NewClaudeAgent(PiOptions{WorkCacheDir: t.TempDir(), Timeout: 30 * time.Second}, dir, map[string]string{"ANTHROPIC_API_KEY": "k"})
	a.bin = bin
	a.snapshots.githubRepo = func(string) string { return origin }
	req := specRequest(t)
	req.Request.Turns = []Turn{{MessageID: "m1", Text: "看附件", Attachments: []AttachmentRef{
		{Path: note, Name: "note.txt", Kind: AttachmentKindFile, Size: int64(len(content))},
		{Path: filepath.Join(dir, "ghost.txt"), Name: "ghost.txt", Kind: AttachmentKindFile, Size: 3},
	}}}
	res, err := a.AnalyzeSpec(t.Context(), req)
	if err != nil {
		t.Fatalf("AnalyzeSpec: %v", err)
	}
	if res.Status != SpecReady || res.BaseSHA != sha {
		t.Fatalf("claude spec result = %+v", res)
	}
	prompt, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(prompt)
	for _, want := range []string{"attachment:1", "原文", content, "缺失", "ghost.txt", "m1", sha} {
		if !strings.Contains(text, want) {
			t.Fatalf("claude spec prompt is missing %q", want)
		}
	}
	if strings.Contains(text, dir) || strings.Contains(text, note) {
		t.Fatalf("claude spec prompt leaks local paths")
	}
}

func TestSpecCodexBlockedWithoutLaunchingCLI(t *testing.T) {
	origin, sha1, sha2 := specOrigin(t)
	a := NewCodexAgent(PiOptions{WorkCacheDir: t.TempDir(), Timeout: 30 * time.Second}, "")
	a.snapshots.githubRepo = func(string) string { return origin }
	a.bin = filepath.Join(t.TempDir(), "no-such-codex")
	req := specRequest(t)
	req.BaseSHA = sha1
	res, err := a.AnalyzeSpec(t.Context(), req)
	if err != nil || res.Status != SpecBlocked || res.BaseSHA != sha2 {
		t.Fatalf("codex blocked result = %+v, %v", res, err)
	}
	if !strings.Contains(res.Summary, sha1) || !strings.Contains(res.Summary, sha2) {
		t.Fatalf("codex blocked summary = %q", res.Summary)
	}
}
