package reviewwait

import (
	"encoding/json"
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
	oversizedContext := strings.Repeat("More report context, ", 50) + context
	lead := opening + "\n\n" + strings.Repeat("The baseline matches. ", 26) + "\n\n"
	brief := lead + visibleBlocker + "\n\n" + strings.Repeat("More detail. ", 100) + "\n\n" + clippedBlocker
	limit := utf8.RuneCountInString(lead+visibleBlocker) + 1
	visible := func(text string) string { return boundTestProse(text, limit) }
	if !strings.Contains(visible(brief), visibleBlocker) || strings.Contains(visible(brief), clippedBlocker) {
		t.Fatal("fixture must display the first blocker through its final punctuation")
	}

	t.Run("distinct context cannot displace a visible blocker", func(t *testing.T) {
		summary := oversizedContext + "\n\n" + visibleBlocker
		core, used := Compose(brief, summary, false, boundTestProse, visible)
		if used || core != brief {
			t.Fatal("oversized summary context altered the original display")
		}
	})
	t.Run("a fitting competing summary preserves the visible blocker", func(t *testing.T) {
		const fallback = "Quota must be restored."
		summary := opening + "\n\n" + visibleBlocker + "\n\n" + fallback
		core, used := Compose(brief, summary, false, boundTestProse, visible)
		shown := visible(core)
		if !used || strings.Count(shown, opening) != 1 || strings.Count(shown, visibleBlocker) != 1 ||
			strings.Count(shown, fallback) != 1 {
			t.Fatalf("recovery failed to preserve the blocker at the display edge: %q", shown)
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
		summary := opening + "\n\n" + oversizedContext + "\n\n" + visibleBlocker + "\n\n" + clippedBlocker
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

func TestComposePrioritizesClippedMatchesOverSummaryOnlyClauses(t *testing.T) {
	const opening = "Review complete."
	const clipped = "Checks A & B & C & D & E & F failed."
	const competing = "The report was saved."
	const optional = "Filed."
	const earlier = "The same region was selected."
	const tail = "\n\n…"
	lead := opening + "\n\n" + strings.Repeat("Review details. ", 20) + "\n\n"
	brief := lead + clipped
	summary := strings.Join([]string{opening, competing, clipped, optional}, "\n")
	for _, tc := range []struct {
		name string
		size func(string) int
	}{
		{"runes", utf8.RuneCountInString},
		{"escaped bytes", func(text string) int {
			encoded, _ := json.Marshal(text)
			return len(encoded)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit := tc.size(opening + "\n" + clipped + "\n" + optional + tail)
			visible := func(text string) string {
				if tc.size(text) <= limit {
					return text
				}
				runes := []rune(text)
				for end := min(len(runes), limit) - 1; end > 0; end-- {
					if shown := string(runes[:end]) + "…"; tc.size(shown) <= limit {
						return shown
					}
				}
				return "…"
			}
			competingPrefix := opening + "\n" + competing
			if tc.size(competingPrefix+tail) > limit || tc.size(competingPrefix+"\n"+clipped+tail) <= limit {
				t.Fatal("fixture must make the competing clause fit only without the clipped match")
			}
			original := visible(brief)
			if !strings.Contains(original, opening) || strings.Contains(original, clipped) {
				t.Fatal("fixture must display the opening and clip the exact match")
			}
			core, used := Compose(brief, summary, false, boundTestProse, visible)
			shown := visible(core)
			if !used || strings.Count(shown, opening) != 1 || strings.Count(shown, clipped) != 1 ||
				strings.Count(shown, optional) != 1 || strings.Contains(shown, competing) {
				t.Fatalf("unexpected recovered content: %q", shown)
			}
			leadingSummary := strings.Join([]string{opening, competing, clipped}, "\n")
			core, used = Compose(brief, leadingSummary, false, boundTestProse, visible)
			shown = visible(core)
			if !used || strings.Count(shown, opening) != 1 || strings.Count(shown, clipped) != 1 || strings.Contains(shown, competing) {
				t.Fatalf("a lone leading summary addition displaced the clipped match: %q", shown)
			}
			terminalSummary := strings.Join([]string{opening, earlier, clipped, competing}, "\n")
			core, used = Compose(lead+earlier+"\n"+clipped, terminalSummary, false, boundTestProse, visible)
			shown = visible(core)
			if !used || strings.Count(shown, opening) != 1 || strings.Count(shown, clipped) != 1 ||
				strings.Contains(shown, earlier) || strings.Contains(shown, competing) {
				t.Fatalf("a competing clause displaced the terminal brief match: %q", shown)
			}
		})
	}
}

func TestComposeRecoversParaphrasedBlocker(t *testing.T) {
	const opening = "Unit tests passed."
	const blocker = "Quota exhausted."
	const paraphrase = "The test service has no remaining credits."
	const context = "The runner used the same image as the base revision."
	const additional = "Same region."
	brief := opening + "\n\n" + strings.Repeat("Long review details. ", 60) + "\n\n" + context + "\n\n" + blocker
	for _, tc := range []struct {
		name, brief, summary        string
		limit                       int
		wantContext, wantAdditional bool
	}{
		{"shared opening", brief, opening + "\n" + paraphrase, 800, false, false},
		{"exact clipped context alongside the paraphrase", brief, opening + "\n" + context + "\n" + paraphrase, 800, true, false},
		{"clipped context competing for recovery space", brief, opening + "\n" + context + "\n" + paraphrase,
			utf8.RuneCountInString(opening + "\n" + context + "\n\n…"), false, false},
		{"room for a smaller exact match alongside the paraphrase", brief + "\n\n" + additional,
			opening + "\n" + context + "\n" + additional + "\n" + paraphrase,
			utf8.RuneCountInString(opening + "\n" + paraphrase + "\n" + additional + "\n\n…"), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visible := func(text string) string { return boundTestProse(text, tc.limit) }
			original := visible(tc.brief)
			if !strings.Contains(original, opening) || strings.Contains(original, context) || strings.Contains(original, blocker) {
				t.Fatal("fixture must clip both the context and original blocker")
			}
			core, used := Compose(tc.brief, tc.summary, false, boundTestProse, visible)
			shown := visible(core)
			if !used || strings.Count(shown, opening) != 1 ||
				strings.Count(shown, blocker)+strings.Count(shown, paraphrase) != 1 ||
				strings.Contains(shown, context) != tc.wantContext || strings.Count(shown, context) > 1 ||
				strings.Contains(shown, additional) != tc.wantAdditional || strings.Count(shown, additional) > 1 {
				t.Fatalf("unexpected recovered content: %q", shown)
			}
		})
	}
}

func TestComposeUsesSummaryForCleanOversizedBrief(t *testing.T) {
	const cause = "Quota exhausted."
	brief := strings.Repeat("Reviewer context. ", 50)
	core, used := Compose(brief, cause, false, boundTestProse, testVisibleBrief)
	shown := testVisibleBrief(core)
	if !used || !strings.Contains(shown, cause) {
		t.Fatalf("a clean oversized brief with no shared clauses dropped the blocker (used=%t): %.100q", used, shown)
	}
}

func TestComposeRecoversBlockerRemovedWithAnAction(t *testing.T) {
	const opening = "Unit tests passed."
	const cause = "Quota exhausted."
	const visibleBlocker = "A maintainer must grant access."
	const unsafe = "Quota exhausted, use /resolve-unmerged."
	padding := strings.Repeat("Baseline verification completed. ", 40)

	for _, tc := range []struct {
		name, brief, summary string
		visible              func(string) string
		keepBlocker          bool
	}{
		{"shared opening", opening + "\n\n" + padding + "\n\n" + unsafe,
			opening + "\n\n" + cause, testVisibleBrief, false},
		{"shared blocker at the edge", opening + "\n\n" + padding + "\n\n" + visibleBlocker + "\n\n" + padding + "\n\n" + unsafe,
			opening + "\n\n" + visibleBlocker + "\n\n" + cause + "\n\nQuota exhausted。",
			func(text string) string {
				return boundTestProse(text, utf8.RuneCountInString(opening+"\n\n"+padding+"\n\n"+visibleBlocker)+1)
			}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			brief, filtered := FilterUnsafeActions(tc.brief)
			original := tc.visible(brief)
			if !filtered || original == brief || strings.Contains(brief, cause) ||
				strings.Contains(original, visibleBlocker) != tc.keepBlocker {
				t.Fatal("fixture must remove the blocker with the command and clip the surviving brief")
			}
			core, used := Compose(brief, tc.summary, filtered, boundTestProse, tc.visible)
			shown := tc.visible(core)
			if !used || strings.Count(shown, cause) != 1 || strings.Count(shown, opening) != 1 ||
				(tc.keepBlocker && strings.Count(shown, visibleBlocker) != 1) || HasUnsafeAction(shown) {
				t.Fatalf("recovery lost or duplicated a blocker or restored an unsafe action: %.140q", shown)
			}
		})
	}

	t.Run("no room beside the confirmed blocker", func(t *testing.T) {
		blocker := strings.Repeat("authorization for ", 42) + "deployment is missing."
		brief, filtered := FilterUnsafeActions(blocker + "\n\n" + padding + "\n\n" + unsafe)
		visible := func(text string) string { return boundTestProse(text, utf8.RuneCountInString(blocker)+1) }
		core, used := Compose(brief, blocker+"\n\n"+cause, filtered, boundTestProse, visible)
		if !filtered || used || core != brief || !strings.Contains(visible(core), blocker) {
			t.Fatal("recovery displaced the only confirmed visible blocker")
		}
	})
}

func TestComposeRecoversCauseAfterReportPreamble(t *testing.T) {
	const section = "# A. 决策简报\n\n"
	const identity = "**身份：Review Agent**\n\n"
	const preamble = "# PR #308 分析报告\n\n" +
		"> **PR**: ai-daming/clickvibe#308 — https://github.com/ai-daming/clickvibe/pull/308\n" +
		"> **审查基线**: `4cf490085f398b38eb29eec15ecf59e26548a4ba` against `6cf8eabde4224f770a16058534379e6c77247ae6`\n" +
		"> **身份 / 模式**: Review Agent / re-review\n" +
		"> **本轮触发**: contextual 重新 review；已刷新证据\n" +
		"> **源码**: matching-local-worktree — /tmp/review\n" +
		"> **分析时间**: 2026-12-07T15:00:00Z\n\n---\n\n" +
		section + "## 结论\n\n**建议动作**: WAIT\n\n"
	const reply = "配额恢复后请在原讨论回复。"
	const context = "候选版本与基准版本在同一个运行环境中完成构建，镜像和日志记录方式一致。"
	const original = "配额不足，三项支付测试未运行。"
	const cause = "测试服务额度用完了，三项支付验证未运行。"
	const tail = "\n\n…"
	lead := reply + "\n\n" + strings.Repeat("Review details. ", 100) + "\n\n"
	visible := func(text string) string {
		return boundTestProse(text, utf8.RuneCountInString(reply+"\n"+context+tail))
	}
	for _, tc := range []struct {
		name, framing, briefFraming string
		wantCause                   bool
	}{
		{"no title", "", "", true},
		{"decision heading", section, "", true},
		{"full template", preamble, "", true},
		{"standalone identity", identity + section, "", true},
		{"clipped shared framing", section, section, true},
		{"arbitrary heading", "# Payment environment\n\n", "", false},
		{"inline Markdown", "The field contains `# A. 决策简报`.\n\n", "", false},
		{"heading with substantive text", "# A. 决策简报 — payment verification paused\n\n", "", false},
		{"fenced literals", "```markdown\n" + section + identity + "```\n\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			brief := lead + tc.briefFraming + context + "\n\n" + original
			summary := tc.framing + reply + "\n\n" + context + "\n\n" + cause
			core, used := Compose(brief, summary, false, boundTestProse, visible)
			shown := visible(core)
			want := context
			if tc.wantCause {
				want = cause
			}
			if !used || strings.Count(shown, reply) != 1 || !strings.HasPrefix(shown, reply+"\n"+want+"\n\n") ||
				strings.Contains(shown, original) || (strings.Count(shown, cause) == 1) != tc.wantCause {
				t.Fatalf("unexpected clipped recovery: %q", shown)
			}
		})
	}

	t.Run("unclipped brief keeps framing", func(t *testing.T) {
		brief := preamble + reply
		core, used := Compose(brief, cause, false, boundTestProse, testVisibleBrief)
		if used || core != brief {
			t.Fatalf("unclipped brief changed: %q", core)
		}
	})
}
