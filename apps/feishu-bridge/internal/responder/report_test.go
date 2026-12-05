package responder

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// setupReportDir creates a whitelisted report directory with the given
// files and returns the dir path.
func setupReportDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestExtractReportRefs(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	report := "详情见 ~/.clickvibe/pr-reports/PR-9/summary.md 与 /var/reports/full.md。\n" +
		"还有 /var/reports/full.md 重复出现，以及第三份 ~/pr-reports/third.md。\n" +
		"第四份 /var/reports/fourth.md 超出上限。普通文字里的 F10 和 issue 不是路径。"
	refs := extractReportRefs(report, home)
	want := []string{
		filepath.Join(home, ".clickvibe/pr-reports/PR-9/summary.md"),
		"/var/reports/full.md",
		filepath.Join(home, "pr-reports/third.md"),
	}
	if len(refs) != len(want) {
		t.Fatalf("refs = %v, want %v (capped at %d)", refs, want, maxReportFiles)
	}
	for i, w := range want {
		if refs[i] != w {
			t.Fatalf("ref[%d] = %q, want %q", i, refs[i], w)
		}
	}
	if extractReportRefs("", home) != nil {
		t.Fatal("empty report must yield no refs")
	}
	if extractReportRefs("没有路径的纯文本 summary", home) != nil {
		t.Fatal("plain text must yield no refs")
	}
	// Sentence punctuation must not become part of the reference.
	refs = extractReportRefs("见 /var/reports/a.md.", home)
	if len(refs) != 1 || refs[0] != "/var/reports/a.md" {
		t.Fatalf("trailing dot must be trimmed, got %v", refs)
	}
}

func TestReadReportFileSuccessAndRedaction(t *testing.T) {
	t.Setenv("ZAI_API_KEY", "zai-secret-value-0001")
	dir := setupReportDir(t, map[string]string{
		"summary.md": "报告第一行\n报告第二行 ghp_AAA111bbb222ccc zai-secret-value-0001\n报告第三行",
	})
	text, ok := readReportFile([]string{dir}, filepath.Join(dir, "summary.md"), maxReportFileBytes)
	if !ok {
		t.Fatal("readable report must be accepted")
	}
	if strings.Contains(text, "ghp_AAA111bbb222ccc") || strings.Contains(text, "zai-secret-value-0001") {
		t.Fatalf("report content must be redacted before reaching the model: %q", text)
	}
	if strings.Count(text, "\n") != 2 || !strings.Contains(text, "报告第一行") {
		t.Fatalf("line structure and informative text must be preserved: %q", text)
	}
}

func TestReadReportFileBoundaries(t *testing.T) {
	dir := t.TempDir()
	exact := strings.Repeat("a", maxReportFileBytes)
	if err := os.WriteFile(filepath.Join(dir, "exact.md"), []byte(exact), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readReportFile([]string{dir}, filepath.Join(dir, "exact.md"), maxReportFileBytes); !ok {
		t.Fatal("file exactly at the byte bound must be accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "over.md"), []byte(strings.Repeat("b", maxReportFileBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readReportFile([]string{dir}, filepath.Join(dir, "over.md"), maxReportFileBytes); ok {
		t.Fatal("oversized file must be rejected")
	}
	if err := os.WriteFile(filepath.Join(dir, "binary.md"), []byte{0x00, 0x01, 0xff, 0xfe}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readReportFile([]string{dir}, filepath.Join(dir, "binary.md"), maxReportFileBytes); ok {
		t.Fatal("binary/invalid-UTF-8 file must be rejected")
	}
	if err := os.Mkdir(filepath.Join(dir, "dirref.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, ok := readReportFile([]string{dir}, filepath.Join(dir, "dirref.md"), maxReportFileBytes); ok {
		t.Fatal("non-regular file must be rejected")
	}
}

func TestReadReportFileContainmentAndSymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink INSIDE the whitelist pointing OUTSIDE must be rejected.
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "escape.md")); err != nil {
		t.Fatal(err)
	}
	if _, ok := readReportFile([]string{dir}, filepath.Join(dir, "escape.md"), maxReportFileBytes); ok {
		t.Fatal("symlink escape must be rejected")
	}
	// Traversal that resolves outside must be rejected (via Clean + containment).
	if _, ok := readReportFile([]string{dir}, dir+"/../"+filepath.Base(outside)+"/secret.txt", maxReportFileBytes); ok {
		t.Fatal("traversal escape must be rejected")
	}
	// Absolute refs outside every configured dir are never accepted.
	if _, ok := readReportFile([]string{dir}, filepath.Join(outside, "secret.txt"), maxReportFileBytes); ok {
		t.Fatal("path outside the whitelist must be rejected")
	}
	// Relative refs are rejected outright.
	if _, ok := readReportFile([]string{dir}, "summary.md", maxReportFileBytes); ok {
		t.Fatal("relative ref must be rejected")
	}
	// No configured dirs means nothing is ever read.
	if err := os.WriteFile(filepath.Join(dir, "ok.md"), []byte("fine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readReportFile(nil, filepath.Join(dir, "ok.md"), maxReportFileBytes); ok {
		t.Fatal("empty whitelist must disable reading entirely")
	}
}

// ---------- FIFO / symlink-to-FIFO safety ----------

func TestReadReportFileRejectsFIFOAndSymlinkToFIFOWithoutBlocking(t *testing.T) {
	switch runtime.GOOS {
	case "windows", "plan9", "js", "wasip1":
		t.Skip("named-FIFO test needs a Unix deployment OS")
	}
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe.md")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// A symlink INSIDE the whitelist pointing at the FIFO must not open a
	// blocking path either: os.Root follows it to the same non-regular file.
	if err := os.Symlink(fifo, filepath.Join(dir, "linked.md")); err != nil {
		t.Fatal(err)
	}
	// A named pipe is never a regular file: the read must fail fast instead
	// of blocking forever inside the open (with no writer attached) before
	// any Stat could reveal the mode.
	read := func(ref string) <-chan bool {
		done := make(chan bool, 1)
		go func() {
			_, ok := readReportFile([]string{dir}, ref, maxReportFileBytes)
			done <- ok
		}()
		return done
	}
	for _, ref := range []string{fifo, filepath.Join(dir, "linked.md")} {
		select {
		case ok := <-read(ref):
			if ok {
				t.Fatalf("FIFO content must never be forwarded (%s)", filepath.Base(ref))
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("readReportFile blocked on %s: the root open must be nonblocking before Stat", filepath.Base(ref))
		}
	}
}

// ---------- bounded extraction and bounded excerpts ----------

func TestExtractReportRefsTruncatesInputBeforeRegex(t *testing.T) {
	// A reference hidden beyond the extraction bound must not be found:
	// the scoped input is truncated before the regex runs, so an
	// adversarially large report can never make extraction expensive.
	report := strings.Repeat("x", maxExtractionRunes*2) + "\n尾部的 /var/reports/late.md 超出提取上限"
	if refs := extractReportRefs(report, ""); len(refs) != 0 {
		t.Fatalf("refs beyond the extraction bound must be dropped, got %v", refs)
	}
	// Normal refs within the bound still extract.
	refs := extractReportRefs("见 /var/reports/ok.md", "")
	if len(refs) != 1 || refs[0] != "/var/reports/ok.md" {
		t.Fatalf("bounded extraction must keep normal refs, got %v", refs)
	}
}

func TestCollectReportsBoundsExcerptRunes(t *testing.T) {
	dir := setupReportDir(t, map[string]string{
		"big.md": strings.Repeat("长", maxExcerptRunes+500),
	})
	r := New("m", []string{dir})
	excerpts, unreadable := r.collectReports("详见 " + filepath.Join(dir, "big.md"))
	if len(unreadable) != 0 || len(excerpts) != 1 {
		t.Fatalf("unexpected collection result: %+v unreadable %v", excerpts, unreadable)
	}
	got := []rune(strings.TrimSuffix(excerpts[0].Text, "…"))
	if len(got) > maxExcerptRunes || !strings.HasSuffix(excerpts[0].Text, "…") {
		t.Fatalf("excerpt sent to the model must be bounded to %d runes, got %d", maxExcerptRunes, len(got))
	}
}

func TestNormalizeReportDirs(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	abs := t.TempDir()
	got := normalizeReportDirs([]string{
		"~/reports",     // home-expanded
		abs,             // kept
		abs + "/sub/..", // cleaned to abs
		"relative/dir",  // dropped: not absolute
		"/",             // dropped: would whitelist everything
		abs,             // dedup
		"~/reports",     // dedup (expanded)
		"",              // dropped
	}, home)
	want := []string{filepath.Join(home, "reports"), filepath.Clean(abs)}
	if len(got) != len(want) {
		t.Fatalf("dirs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dirs[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestCollectReportsOnlyFromReviewReport(t *testing.T) {
	dir := setupReportDir(t, map[string]string{
		"pr.md":    "审查发现一",
		"decoy.md": "用户提到的文件绝不能读",
	})
	r := New("m", []string{dir})
	// The decoy path appears ONLY in user text; collectReports receives
	// the trusted ReviewReport exclusively, so the decoy is never read.
	req := Request{
		Text:         "帮我看看 " + filepath.Join(dir, "decoy.md") + " 的内容",
		ReviewReport: "摘要：inline 结论，详见 " + filepath.Join(dir, "pr.md"),
	}
	excerpts, unreadable := r.collectReports(req.ReviewReport)
	if len(excerpts) != 1 || excerpts[0].Text != "审查发现一" {
		t.Fatalf("only the trusted review-report reference may be read, got %+v", excerpts)
	}
	if len(unreadable) != 0 {
		t.Fatalf("unexpected unreadable refs: %v", unreadable)
	}
	// Sanity: nothing from the user text field is ever collected — a decoy
	// file present on disk must not appear in any excerpt.
	_, allUnreadable := r.collectReports("")
	if len(allUnreadable) != 0 {
		t.Fatalf("empty trusted data must collect nothing, got %v", allUnreadable)
	}
}
