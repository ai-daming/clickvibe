package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// midChar builds s so that a 3-byte rune sits with exactly inside bytes
// before the cut offset: cutting s at textBound lands `inside` bytes into
// that rune (offsets 1/2/3), which the old byte-index slicing broke.
func midChar(t *testing.T, inside int) string {
	t.Helper()
	const r = "中" // exactly 3 UTF-8 bytes
	prefix := strings.Repeat("a", textBound-inside)
	s := prefix + r + strings.Repeat("b", textBound)
	if len(s) <= textBound || s[textBound-1] == r[0] && inside == 0 {
		t.Fatalf("fixture must straddle the bound: %d", len(s))
	}
	if s[textBound-inside] != r[0] {
		t.Fatalf("fixture misaligned: rune must start inside bytes before the cut")
	}
	return s
}

// TestBoundCutsOnUTF8CharacterBoundaries covers head truncation (bound) and
// oneLine at every straddle offset of a 3-byte character, plus a 4-byte
// emoji.
func TestBoundCutsOnUTF8CharacterBoundaries(t *testing.T) {
	t.Parallel()
	for _, inside := range []int{1, 2, 3} {
		for _, s := range []string{midChar(t, inside), strings.Repeat("a", textBound-inside) + "🙂" + strings.Repeat("b", textBound)} {
			got := bound(s)
			if !utf8.ValidString(got) {
				t.Fatalf("inside=%d: bound produced invalid UTF-8: %q", inside, got[:80])
			}
			if !strings.HasSuffix(got, "…[truncated]") {
				t.Fatalf("inside=%d: truncation marker lost: %q", inside, got[len(got)-20:])
			}
			if len(got) > textBound+len("…[truncated]") {
				t.Fatalf("inside=%d: bound exceeded the marker-overhead limit: %d", inside, len(got))
			}
			ol := oneLine(s)
			if !utf8.ValidString(ol) || !strings.HasSuffix(ol, "…[truncated]") {
				t.Fatalf("inside=%d: oneLine broke validity or marker", inside)
			}
		}
	}
	if got := bound("短文本"); got != "短文本" {
		t.Fatalf("short text must pass through unchanged: %q", got)
	}
}

// TestBoundExactFitKeepsCompleteRunes: the old headCut walked backwards
// from s[max-1] and dropped a complete rune ending exactly at max.
// Regression: every rune ending exactly at the cut must be kept whole.
func TestBoundExactFitKeepsCompleteRunes(t *testing.T) {
	t.Parallel()
	const r = "中" // 3 bytes
	// head cut: 6 = two whole runes fit exactly; 7 straddles the third.
	for _, tc := range []struct {
		max, want int
	}{
		{6, 6}, {7, 6}, {5, 3}, {1, 0},
	} {
		s := strings.Repeat(r, 200)
		got := headCut(s, tc.max)
		if len(got) != tc.want {
			t.Fatalf("headCut max=%d: kept %d bytes, want %d", tc.max, len(got), tc.want)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("headCut max=%d: invalid UTF-8", tc.max)
		}
	}
	// The exact-fit rune must survive bound as a whole character.
	got := bound(strings.Repeat("a", textBound-3) + r + strings.Repeat("b", 10))
	if !strings.Contains(got, r) || !strings.HasSuffix(got, "…[truncated]") {
		t.Fatalf("exact-fit rune dropped from bound: %q", got[len(got)-16:])
	}
	if !utf8.ValidString(got) || len(got) > textBound+len("…[truncated]") {
		t.Fatalf("bound broke validity or the byte limit: %d", len(got))
	}
	// Tail cuts: the kept suffix always starts on a rune boundary.
	for _, max := range []int{6, 7, 5, 1} {
		s := strings.Repeat(r, 200)
		got := tailCut(s, max)
		if !utf8.ValidString(got) {
			t.Fatalf("tailCut max=%d: invalid UTF-8", max)
		}
		if len(got) > max || len(got)%3 != 0 {
			t.Fatalf("tailCut max=%d: kept %d bytes, want a whole-rune suffix ≤ max", max, len(got))
		}
		if !strings.HasSuffix(s, got) {
			t.Fatalf("tailCut max=%d: suffix is not the tail of the input", max)
		}
	}
}

// TestBoundSanitizesBeforeSizeDecision: U+FFFD replacement expands the
// text, so a raw-invalid string within textBound must not slip past the
// bound on the short path.
func TestBoundSanitizesBeforeSizeDecision(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{strings.Repeat("\xffa", textBound/2), strings.Repeat("\xff中", textBound/4)} {
		for name, got := range map[string]string{"bound": bound(bad), "tailLine": tailLine(bad)} {
			if !utf8.ValidString(got) {
				t.Fatalf("%s: invalid UTF-8", name)
			}
			if len(got) > textBound+len("…[truncated]") {
				t.Fatalf("%s: U+FFFD expansion exceeded the budget: %d", name, len(got))
			}
			if !strings.Contains(got, "…[truncated]") {
				t.Fatalf("%s: expanded text lost its truncation marker", name)
			}
		}
	}
}

// TestTailLineCutsOnUTF8CharacterBoundaries covers tail truncation with the
// rune straddling the LAST-textBound cut at offsets 1/2/3.
func TestTailLineCutsOnUTF8CharacterBoundaries(t *testing.T) {
	t.Parallel()
	for _, inside := range []int{1, 2, 3} {
		s := strings.Repeat("a", textBound) + "中" + strings.Repeat("b", textBound-inside)
		got := tailLine(s)
		if !utf8.ValidString(got) {
			t.Fatalf("inside=%d: tailLine produced invalid UTF-8", inside)
		}
		if !strings.HasPrefix(got, "…[truncated]") {
			t.Fatalf("inside=%d: tail marker lost", inside)
		}
		if len(got) > len("…[truncated]")+textBound {
			t.Fatalf("inside=%d: tailLine exceeded the bound: %d", inside, len(got))
		}
		// The kept tail must still carry the root-cause fragment at the end.
		if !strings.HasSuffix(got, strings.Repeat("b", textBound-inside)) {
			t.Fatalf("inside=%d: tail fragment lost", inside)
		}
	}
	if got := tailLine("a\nb\tc"); got != "a b c" {
		t.Fatalf("short text flattening changed: %q", got)
	}
}

// TestTwoSideCutKeepsUTF8 covers the checks-output first/last preservation
// cut (headCut + tailCut) at offsets 1/2/3.
func TestTwoSideCutKeepsUTF8(t *testing.T) {
	t.Parallel()
	const side = textBound / 4
	for _, inside := range []int{1, 2, 3} {
		out := "中" + strings.Repeat("a", textBound) + "中" + strings.Repeat("b", side-inside)
		got := headCut(out, side) + " … " + tailCut(out, side)
		if !utf8.ValidString(got) || !strings.Contains(got, " … ") {
			t.Fatalf("inside=%d: two-side cut broke validity or separator", inside)
		}
		head, tail, ok := strings.Cut(got, " … ")
		if !ok {
			t.Fatal("separator missing")
		}
		if len(head) > side+utf8.UTFMax || len(tail) > side+utf8.UTFMax {
			t.Fatalf("inside=%d: kept sides exceeded the bound", inside)
		}
		if !strings.HasSuffix(tail, strings.Repeat("b", side-inside)) {
			t.Fatalf("inside=%d: tail fragment lost", inside)
		}
	}
	if got := headCut("abc", 5); got != "abc" {
		t.Fatalf("headCut must not grow short input: %q", got)
	}
	if got := tailCut("abc", 5); got != "abc" {
		t.Fatalf("tailCut must not grow short input: %q", got)
	}
}

// TestBoundedTailStreamsSplitRunes: a multibyte character split across Write
// calls (and across the internal drop point) survives whole, the buffer
// stays bounded, and bytes() ends on a character boundary.
func TestBoundedTailStreamsSplitRunes(t *testing.T) {
	t.Parallel()
	const max = 64
	payload := strings.Repeat("中文字符", 64) // 3-byte runes, 768 bytes
	for _, split := range []int{1, 2, 3, 4, 5} {
		b := &boundedTail{max: max}
		for i := 0; i < len(payload); i += split {
			end := i + split
			if end > len(payload) {
				end = len(payload)
			}
			if _, err := b.Write([]byte(payload[i:end])); err != nil {
				t.Fatal(err)
			}
			if len(b.buf) > max {
				t.Fatalf("split=%d: buffer exceeded %d bytes: %d", split, max, len(b.buf))
			}
		}
		got := string(b.bytes())
		if !utf8.ValidString(got) {
			t.Fatalf("split=%d: bytes() produced invalid UTF-8", split)
		}
		if len(got) > max {
			t.Fatalf("split=%d: bytes() exceeded the bound: %d", split, len(got))
		}
		if !strings.HasSuffix(got, "字符") {
			t.Fatalf("split=%d: final characters lost: %q", split, got)
		}
	}
}

// TestBoundedTailSanitizesInvalidInput: external output that already
// contains illegal UTF-8 bytes yields a valid tail straight from bytes(),
// without any caller-side cleanup, and never past the byte bound even
// though each malformed byte expands to a 3-byte U+FFFD.
func TestBoundedTailSanitizesInvalidInput(t *testing.T) {
	t.Parallel()
	b := &boundedTail{max: 32}
	b.Write([]byte("garbage \xff\xfe bytes"))
	got := string(b.bytes())
	if !utf8.ValidString(got) {
		t.Fatalf("bytes() emitted invalid UTF-8: %q", got)
	}
	if len(got) > 32 {
		t.Fatalf("bytes() exceeded the bound after U+FFFD expansion: %d", len(got))
	}
	// A trailing rune the stream cut off mid-character is dropped too.
	b2 := &boundedTail{max: 64}
	b2.Write([]byte("中文 tail \xe4\xb8"))
	got = string(b2.bytes())
	if !utf8.ValidString(got) {
		t.Fatalf("trailing partial rune survived: %q", got)
	}
	if !strings.HasSuffix(got, "tail \uFFFD") {
		t.Fatalf("kept tail changed: %q", got)
	}
}

// TestSanitizeInvalidExternalText: bound/tailLine/oneLine tolerate raw
// illegal UTF-8 from a command or tool output and keep their outputs valid.
func TestSanitizeInvalidExternalText(t *testing.T) {
	t.Parallel()
	bad := "ok \xff broken \xc3\x28 tail 中"
	for name, got := range map[string]string{
		"bound":    bound(bad),
		"tailLine": tailLine(bad),
		"oneLine":  oneLine(bad),
	} {
		if !utf8.ValidString(got) {
			t.Fatalf("%s emitted invalid UTF-8 from already-invalid input", name)
		}
	}
}

// TestModelFailureCauseStaysValidUTF8 drives the real command runner with a
// process whose stderr mixes illegal bytes with a multibyte rate-limit-style
// cause: the wrapped error text (the trailing-cause path) must stay valid
// UTF-8, so classification and member history never break.
func TestModelFailureCauseStaysValidUTF8(t *testing.T) {
	t.Parallel()
	script := filepath.Join(t.TempDir(), "badmodel")
	sh := "#!/bin/sh\nprintf 'context \\xff\\xfe 中文 rate limit reached\\n' >&2\nexit 3\n"
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := runCommandWithStdout(t.Context(), []string{script}, "", "", nil, nil, nil, nil)
	if err == nil {
		t.Fatal("expected the fake model to fail")
	}
	msg := err.Error()
	if !utf8.ValidString(msg) {
		t.Fatalf("failure cause carried invalid UTF-8: %q", msg)
	}
	if !strings.Contains(msg, "rate limit reached") {
		t.Fatalf("trailing cause lost: %q", msg)
	}
}

// TestTruncatedChineseHistoryKeepsPromptValidUTF8 drives the real Run path:
// a worker prints a Chinese transcript long enough to trigger head
// truncation (the #666 failure shape), and the reviewer's composed prompt —
// the very text sent to the model CLI's stdin — must stay valid UTF-8 with
// the truncation marker preserved, never reproducing the
// `input is not valid UTF-8` rejection.
func TestTruncatedChineseHistoryKeepsPromptValidUTF8(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	chinese := strings.Repeat("中文历史记录包含多字节字符，", 2000) // ~24 KB, far past textBound
	prose := filepath.Join(bin, "chinese.txt")
	if err := os.WriteFile(prose, []byte(chinese), 0o644); err != nil {
		t.Fatal(err)
	}
	// The Lead prints the long Chinese transcript on its first turn, so its
	// second prompt carries that truncated history line. Validate every Lead
	// stdin the way a strict model CLI does, then print the fixture prose.
	strictLead := `if command -v iconv >/dev/null 2>&1; then iconv -f UTF-8 -t UTF-8 < "$d.in-$n.md" >/dev/null 2>&1 || { echo "input is not valid UTF-8" >&2; exit 9; }; fi
cat '` + prose + `'`
	lead := fakeModelIn(t, bin, "lead", strictLead, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	// Make one durable change so cv_review has a candidate to submit; the
	// long Lead transcript is what exercises the truncation in history.
	worker := fakeModelIn(t, bin, "worker", "echo feature > feature.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"done"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/u1"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("run failed: %v %+v", err, res)
	}
	in, err := os.ReadFile(lead[0] + ".lines.in-2.md")
	if err != nil {
		t.Fatalf("lead's second prompt missing: %v", err)
	}
	if !utf8.Valid(in) {
		t.Fatal("model stdin prompt carried invalid UTF-8")
	}
	if !strings.Contains(string(in), "…[truncated]") {
		t.Fatal("truncation marker lost from history line")
	}
	if !strings.Contains(string(in), "lead: 中文历史记录") {
		t.Fatal("history line lost")
	}
	reviewIn, err := os.ReadFile(reviewer[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatalf("reviewer prompt missing: %v", err)
	}
	if !utf8.Valid(reviewIn) {
		t.Fatal("reviewer stdin prompt carried invalid UTF-8")
	}
}

// strictModelScript writes the fake model used by the focused stdin test:
// it validates its stdin the way the real codex CLI does (iconv refuses any
// byte that is not UTF-8) and saves the payload for inspection.
func strictModelScript(t *testing.T, saved string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "strictmodel")
	sh := fmt.Sprintf(`#!/bin/sh
if command -v iconv >/dev/null 2>&1; then
  iconv -f UTF-8 -t UTF-8 > %q || { echo "input is not valid UTF-8" >&2; exit 9; }
else
  cat > %q || exit 10
fi
`, saved, saved)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// TestModelStdinStaysValidUTF8 drives the actual command-runner seam the
// model call uses (runCommandWithStdout, no sandbox needed) with a strict
// fake model: a prompt composed exactly as team.call composes it — history
// lines truncated by bound and failure causes through tailLine, with
// multibyte characters straddling every cut offset — must reach the model
// CLI's stdin as valid UTF-8, and an invalid payload must be refused. This
// is the #666 failure shape at the CLI boundary, runnable without user
// namespaces; the full Run coverage stays in
// TestTruncatedChineseHistoryKeepsPromptValidUTF8.
func TestModelStdinStaysValidUTF8(t *testing.T) {
	t.Parallel()
	saved := filepath.Join(t.TempDir(), "stdin.md")
	script := strictModelScript(t, saved)

	history := strings.Repeat("中文历史记录包含多字节字符，", 2000) // far past textBound
	var b strings.Builder
	b.WriteString("You are the worker.\n\n# History\n")
	b.WriteString("- lead: " + bound(history) + "\n")
	b.WriteString("- system: " + tailLine("check failed: context \xff broken 中文 rate limit reached") + "\n")
	prompt := b.String()
	if !utf8.ValidString(prompt) {
		t.Fatal("composed prompt is invalid UTF-8 before the call")
	}
	if _, err := runCommandWithStdout(t.Context(), []string{script}, "", prompt, nil, nil, nil, nil); err != nil {
		t.Fatalf("strict fake model refused the prompt: %v", err)
	}
	got, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(got) {
		t.Fatal("model stdin carried invalid UTF-8")
	}
	if string(got) != prompt {
		t.Fatal("model stdin did not match the composed prompt byte for byte")
	}
	if !strings.Contains(string(got), "…[truncated]") {
		t.Fatal("truncation marker lost from the prompt")
	}

	// Discriminating control: an invalid payload must actually be refused,
	// so the pass above means something.
	if _, err := exec.LookPath("iconv"); err == nil {
		if _, err := runCommandWithStdout(t.Context(), []string{script}, "", "ok \xff bad", nil, nil, nil, nil); err == nil {
			t.Fatal("strict fake model accepted invalid UTF-8 on stdin")
		}
	}
}
