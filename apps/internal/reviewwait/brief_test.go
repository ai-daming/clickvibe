package reviewwait

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFilterUnsafeActions(t *testing.T) {
	const cause = "Quota exhausted"
	const sample = "Reply when quota is restored."
	for _, tc := range []struct {
		input, want string
		filtered    bool
	}{
		{cause + "；/resolve-unmerged。", cause + "。", true},
		{cause + "; /resume.", cause + ".", true},
		{cause + "。回复「批准」。", cause + "。", true},
		{cause + ". Use /retry_merge.", cause + ".", true},
		{cause + ", use /rework. Do not retain this.", "", true},
		{sample + "\n" + cause + ", use /steer.", sample, true},
		{sample + "\nhttps://github.com/example/repo/merge", sample + "\nhttps://github.com/example/repo/merge", false},
	} {
		if got, filtered := FilterUnsafeActions(tc.input); got != tc.want || filtered != tc.filtered {
			t.Errorf("filtering %q returned (%q, %t), want (%q, %t)", tc.input, got, filtered, tc.want, tc.filtered)
		}
	}
}

func TestCompose(t *testing.T) {
	const opening = "未发现缺陷。"
	const cause = "配额不足。"
	const example = "恢复后回复。"
	const brief = opening + "\n\n" + example
	for _, tc := range []struct {
		name, brief, summary, want string
		filtered, used             bool
	}{
		{"missing brief", "", cause, cause, false, true},
		{"clean brief", brief, cause, brief, false, false},
		{"no legitimate summary", brief, "", brief, true, false},
		{"retained reply", brief, opening + cause, cause + "\n\n" + brief, true, true},
		{"equivalent punctuation", opening + "配额不足.", cause, opening + "配额不足.", true, false},
		{"same sentence with different sentence type", "配额不足？", cause, "配额不足？\n\n" + cause, true, true},
		{"substring is distinct", "Quota exhausted last week.", "Quota exhausted.", "Quota exhausted last week.\n\nQuota exhausted.", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, used := Compose(tc.brief, tc.summary, tc.filtered, boundTestProse, testVisibleBrief)
			if core != tc.want || used != tc.used {
				t.Errorf("Compose returned (%q, %t), want (%q, %t)", core, used, tc.want, tc.used)
			}
		})
	}
}

func TestComposeReservesRecoverySpace(t *testing.T) {
	const blocker = "Quota exhausted."
	const reply = "Reply when quota is restored."
	brief := "No code defects.\n\n" + reply + strings.Repeat("&🙂", 1200) + "brief-tail"
	summary := blocker + strings.Repeat("阻🙂", 1200) + "summary-tail"
	core, used := Compose(brief, summary, true, boundTestProse, testVisibleBrief)
	if !used || !strings.HasPrefix(core, blocker) || !strings.Contains(core, reply) ||
		strings.Contains(core, "brief-tail") || strings.Contains(core, "summary-tail") ||
		!utf8.ValidString(core) || utf8.RuneCountInString(core) != 800 {
		t.Fatalf("recovery exceeded its budget or lost usable content: %.450q", core)
	}
}

func boundTestProse(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit-1]) + "…"
}

func testVisibleBrief(text string) string {
	return boundTestProse(text, 800)
}

func TestComposeRecoversBlockerMatchingClippedBrief(t *testing.T) {
	const cause = "Quota exhausted."
	brief := strings.Repeat("Oversized reviewer explanation. ", 100) + "\n\n" + cause
	for _, filtered := range []bool{false, true} {
		core, used := Compose(brief, cause, filtered, boundTestProse, testVisibleBrief)
		if !used || !strings.HasPrefix(core, cause+"\n\n") || strings.Count(core, cause) != 1 {
			t.Fatalf("a blocker in the clipped tail suppressed recovery (filtered=%t): %.100q", filtered, core)
		}
	}
}

func TestComposeUsesTheCallerDisplayBound(t *testing.T) {
	const cause = "Quota exhausted."
	pad := strings.Repeat("OK. ", 300)
	brief := pad + cause + " Reply when the quota is restored."
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{"already visible at the clip point", len(pad+cause) + 1},
		{"fits above the recovery allowance", 2600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visible := func(text string) string { return boundTestProse(text, tc.limit) }
			core, used := Compose(brief, cause, false, boundTestProse, visible)
			if core != brief || used {
				t.Fatal("the brief already makes the blocker visible")
			}
		})
	}
}

func TestComposeClassifiesSharedClausesAtTheDisplayEdge(t *testing.T) {
	const opening = "Unit tests passed."
	const visibleBlocker = "A maintainer must grant access."
	const clippedBlocker = "Quota exhausted."
	const context = "Report-only context."
	lead := opening + "\n\n" + strings.Repeat("The baseline matches. ", 26) + "\n\n"
	brief := lead + visibleBlocker + "\n\n" + strings.Repeat("More detail. ", 100) + "\n\n" + clippedBlocker
	limit := utf8.RuneCountInString(lead+visibleBlocker) + 1
	visible := func(text string) string { return boundTestProse(text, limit) }
	if !strings.Contains(visible(brief), visibleBlocker) || strings.Contains(visible(brief), clippedBlocker) {
		t.Fatal("fixture must display the first blocker through its final punctuation")
	}

	t.Run("distinct context cannot displace a visible blocker", func(t *testing.T) {
		summary := strings.Repeat(context+" ", 35) + "\n\n" + visibleBlocker + "\n\nFollow-up notes."
		core, used := Compose(brief, summary, false, boundTestProse, visible)
		if used || core != brief {
			t.Fatal("summary context altered the original display")
		}
	})
	t.Run("a cut immediately before punctuation leaves an incomplete clause", func(t *testing.T) {
		visible := func(text string) string { return boundTestProse(text, limit-1) }
		core, used := Compose(brief, visibleBlocker, false, boundTestProse, visible)
		if !used || strings.Count(visible(core), visibleBlocker) != 1 {
			t.Fatalf("an incomplete clause suppressed recovery: %q", visible(core))
		}
	})
	t.Run("a shared opening cannot hide a later blocker", func(t *testing.T) {
		summary := opening + "\n\n" + strings.Repeat(context+" ", 35) + "\n\n" + visibleBlocker + "\n\n" + clippedBlocker
		core, used := Compose(brief, summary, false, boundTestProse, visible)
		shown := visible(core)
		if !used || strings.Count(shown, visibleBlocker) != 1 || strings.Count(shown, clippedBlocker) != 1 ||
			strings.Count(shown, opening) != 1 || strings.Contains(shown, context) {
			t.Fatalf("recovery lost or repeated a confirmed clause: %q", shown)
		}
	})
	t.Run("an oversized shared clause leaves room for a fitting blocker", func(t *testing.T) {
		oversized := strings.Repeat("Unbounded reviewer context ", limit) + "ends here."
		summary := opening + "\n\n" + visibleBlocker + "\n\n" + oversized + "\n\n" + clippedBlocker
		core, used := Compose(brief+"\n\n"+oversized, summary, false, boundTestProse, visible)
		shown := visible(core)
		if !used || strings.Count(shown, visibleBlocker) != 1 || strings.Count(shown, clippedBlocker) != 1 {
			t.Fatalf("an oversized clause prevented recovery: %q", shown)
		}
	})
}
