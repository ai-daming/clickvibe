package protocol

// #672 F5：旧格式的自动退避等待 Detail（head）：原始英文原因」没有结构化
// WaitNext。用户侧渲染必须保留 head——重试次数与「无需人工介入」的自动
// 重试说明——只把分隔符后的原因换成简短中文摘要，而不是把整行替换成摘要、
// 丢掉计数与自动重试说明；新格式 Detail（原因已是中文摘要）原样透传，不
// 重复自动等待措辞；legacy head 里自己带的时间原文保留，不猜任何时区。
import (
	"strings"
	"testing"
	"time"
)

func TestReplyLegacyWaitLineKeepsHeadAndCount(t *testing.T) {
	t.Parallel()
	// The exact legacy shape the issue reported: bare clock text in the
	// head, raw English 503 cause, no structured WaitNext.
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "外部服务暂时不可用，自动退避等待（第 2 次，将于 2026-12-22 06:05:09 自动重试，无需人工介入）：github list comments: gh: No server is currently available to service your request. Sorry about that. Please try resubmitting your request and contact us if the problem persists. (HTTP 503)"}
	got := it.Reply()
	for _, want := range []string{
		"#637",
		"自动退避等待（第 2 次",
		"将于 2026-12-22 06:05:09 自动重试",
		"无需人工介入",
		"外部服务暂时不可用（服务端故障）",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Reply() = %q, want it to keep %q", got, want)
		}
	}
	for _, absent := range []string{"当前受阻", "HTTP 503", "github list comments", "Sorry about that"} {
		if strings.Contains(got, absent) {
			t.Fatalf("Reply() = %q, must not leak %q", got, absent)
		}
	}
	if strings.Contains(got, "外部服务暂时不可用，正在自动退避重试") {
		t.Fatalf("Reply() = %q, must not duplicate the modern wait wording beside the legacy head", got)
	}
}

func TestReplyModernWaitLinePassesThroughOnce(t *testing.T) {
	t.Parallel()
	// A current Detail (bare cause summarized by the Server, no clock
	// text) must render exactly once, with no second automatic-retry
	// sentence beside it and no re-summarization drift.
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：外部服务暂时不可用（服务端故障），正在等待恢复。"}
	got := it.Reply()
	if strings.Count(got, "外部服务暂时不可用（服务端故障）") != 1 {
		t.Fatalf("Reply() = %q, summary must appear exactly once", got)
	}
	if !strings.Contains(got, "第 2 次") || !strings.Contains(got, "无需人工介入") {
		t.Fatalf("Reply() = %q, head with count and no-human wording must survive", got)
	}
}

func TestReplyLegacyBareCauseKeepsSummary(t *testing.T) {
	t.Parallel()
	// Very old records: Detail is the bare cause, no wait-line head at
	// all — the whole line may be summarized.
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "merge: github fetch base: fatal: unable to access 'https://github.com/x/y.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated."}
	got := it.Reply()
	if !strings.Contains(got, "网络连接暂时失败，正在重试。") {
		t.Fatalf("Reply() = %q, bare legacy cause must summarize", got)
	}
	if strings.Contains(got, "GnuTLS") {
		t.Fatalf("Reply() = %q, raw GnuTLS text must not reach the user", got)
	}
}

// #672 F5 round 8 probe 1: a blocked auto-wait whose Detail is the bare
// recognized 503 cause — no wait-line head at all — must still state the
// automatic retry and no-human wording explicitly, with the short Chinese
// summary for the cause; the raw English never reaches the user.
func TestReplyLegacyBareRecognizedCauseStatesAutomaticRetry(t *testing.T) {
	t.Parallel()
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "gh: upstream outage (HTTP 503)"}
	got := it.Reply()
	for _, want := range []string{
		"正在自动退避重试，暂无需人工介入",
		"外部服务暂时不可用（服务端故障）",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Reply() = %q, want it to carry %q", got, want)
		}
	}
	for _, absent := range []string{"当前受阻", "HTTP 503", "upstream outage"} {
		if strings.Contains(got, absent) {
			t.Fatalf("Reply() = %q, must not leak %q", got, absent)
		}
	}
}

// #672 F5 round 8 probe 2: an older legacy wait line whose head ends with
// "），无需人工介入：" instead of the current "）：" must keep its head —
// retry count and automatic wording — verbatim; only the cause is
// summarized. No single punctuation shape decides the split.
func TestReplyLegacyCommaHeadKeepsCountAndSummarizesCause(t *testing.T) {
	t.Parallel()
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "外部服务暂时不可用，自动退避等待（第 1 次），无需人工介入：gh: upstream outage (HTTP 503)"}
	got := it.Reply()
	for _, want := range []string{
		"自动退避等待（第 1 次）",
		"无需人工介入",
		"外部服务暂时不可用（服务端故障）",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Reply() = %q, want it to keep %q", got, want)
		}
	}
	for _, absent := range []string{"当前受阻", "HTTP 503", "upstream outage"} {
		if strings.Contains(got, absent) {
			t.Fatalf("Reply() = %q, must not leak %q", got, absent)
		}
	}
}

// #672 F5: a bare Detail whose cause matches no transient class keeps the
// stored redacted diagnostic verbatim, with the automatic, no-human wording
// stated by WaitKind.
func TestReplyLegacyBareUnmatchedCauseStatesAutomaticRetry(t *testing.T) {
	t.Parallel()
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "读取 GitHub 失败"}
	got := it.Reply()
	for _, want := range []string{
		"正在自动退避重试，暂无需人工介入",
		"读取 GitHub 失败",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Reply() = %q, want it to carry %q", got, want)
		}
	}
	if strings.Contains(got, "当前受阻") {
		t.Fatalf("Reply() = %q, an automatic wait must not read as a human to-do", got)
	}
}

func TestReplyLegacyUnmatchedCauseStaysVerbatim(t *testing.T) {
	t.Parallel()
	// A legacy wait line whose cause matches no transient class keeps the
	// stored redacted diagnostic; the head still survives.
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "外部服务暂时不可用，自动退避等待（第 1 次），无需人工介入：读取 GitHub 失败"}
	got := it.Reply()
	for _, want := range []string{"自动退避等待（第 1 次）", "无需人工介入", "读取 GitHub 失败"} {
		if !strings.Contains(got, want) {
			t.Fatalf("Reply() = %q, want it to keep %q", got, want)
		}
	}
}

func TestWaitCauseGenuineChecksLineUntouched(t *testing.T) {
	t.Parallel()
	// A genuine CI wait line keeps its pending text verbatim, head and all,
	// for the current query wording and for legacy stored re-check wording.
	for _, detail := range []string{
		"正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 3 次）：必需检查 “apps” 尚未上报或仍在运行",
		"正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 3 次复检）：必需检查 “apps” 尚未上报或仍在运行",
		"正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（已查询 2 次）：必需检查 “apps” 尚未上报或仍在运行",
	} {
		if got := waitCause(detail); got != detail {
			t.Fatalf("waitCause() = %q, genuine checks line %q must pass through unchanged", got, detail)
		}
	}
}

// The pre-approval CI gate (#666) composes its own generated head: the
// protocol projection recognizes it as a wait line instead of falling back
// to the automatic-merge sentence or duplicating the wording, both for the
// current clock-free shape and a legacy record with a baked-in clock.
func TestReplyApprovalGateWaitLineKeepsApprovalWording(t *testing.T) {
	t.Parallel()
	next := time.Date(2026, 12, 22, 6, 5, 9, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		detail string
		want   []string
		absent []string
	}{
		{
			name:   "current clock-free query wording",
			detail: "正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（已查询 2 次）：必需检查 “apps” 尚未上报或仍在运行",
			want:   []string{"#666", "人工审批", "已查询 2 次，将于 2026-12-22 14:05:09 +08:00 自动查询状态）：", "必需检查", "2026-12-22 14:05:09 +08:00"},
			absent: []string{"复检", "\n将于 "},
		},
		{
			name:   "legacy clock-free re-check wording",
			detail: "正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（第 2 次复检）：必需检查 “apps” 尚未上报或仍在运行",
			want:   []string{"#666", "人工审批", "（第 2 次复检）：", "\n将于 2026-12-22 14:05:09 +08:00 自动查询状态，无需人工介入。", "必需检查"},
		},
		{
			name:   "legacy baked clock",
			detail: "正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（第 2 次，将于 2026-12-22 09:50:03 自动复检）：必需检查 “apps” 尚未上报或仍在运行",
			want:   []string{"#666", "人工审批", "第 2 次", "自动复检", "必需检查", "2026-12-22 14:05:09 +08:00"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			it := Item{Issue: Issue{ID: "666"}, Status: "blocked", WaitKind: "checks", Detail: tc.detail, WaitNext: &next}
			got := it.Reply()
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Fatalf("Reply() = %q, want it to carry %q", got, want)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(got, absent) {
					t.Fatalf("Reply() = %q, must not carry %q", got, absent)
				}
			}
			if n := strings.Count(got, "正在等待 CI 检查完成"); n != 1 {
				t.Fatalf("Reply() = %q, approval wait sentence must appear once, got %d", got, n)
			}
			if strings.Contains(got, "自动合入") {
				t.Fatalf("Reply() = %q, an approval gate wait must not promise automatic merge", got)
			}
		})
	}
}

func TestReplyMarkerInBodyNeverSuppressesFallback(t *testing.T) {
	t.Parallel()
	// #672 F5 round 9: a wait marker inside the diagnostic body — quoting an
	// upstream message or any other prose — is not a wait-line head. The
	// raw English cause must not leak and the automatic-retry statement must
	// stay explicit; the matched transient cause is summarized.
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "gh: upstream outage (HTTP 503)；上游提示无需人工介入：请稍候"}
	got := it.Reply()
	for _, want := range []string{
		"正在自动退避重试，暂无需人工介入",
		"外部服务暂时不可用（服务端故障）",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Reply() = %q, want it to carry %q", got, want)
		}
	}
	for _, absent := range []string{"当前受阻", "HTTP 503", "请稍候"} {
		if strings.Contains(got, absent) {
			t.Fatalf("Reply() = %q, must not leak %q", got, absent)
		}
	}
}

func TestReplyMarkerBeforeCauseStillGetsFullAutomaticWording(t *testing.T) {
	t.Parallel()
	// #672 F5 round 9, second shape: a legacy diagnostic that mentions the
	// no-human marker before its cause keeps its summarized cause AND the
	// explicit automatic-retry, no-human sentence from WaitKind.
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "旧诊断无需人工介入 (HTTP 503)"}
	got := it.Reply()
	for _, want := range []string{
		"正在自动退避重试，暂无需人工介入",
		"外部服务暂时不可用（服务端故障）",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Reply() = %q, want it to carry %q", got, want)
		}
	}
	if strings.Contains(got, "当前受阻") {
		t.Fatalf("Reply() = %q, an automatic wait must not read as a human to-do", got)
	}
}

func TestSplitWaitHeadRejectsNonGeneratedShapes(t *testing.T) {
	t.Parallel()
	for _, detail := range []string{
		"gh: upstream outage (HTTP 503)；上游提示无需人工介入：请稍候",
		"旧诊断无需人工介入 (HTTP 503)",
		"前缀。外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：原因",
		"外部服务暂时不可用，自动退避等待（第 x 次）：原因",
		"正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 x 次）：原因",
		"正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 2 次）原因",
	} {
		if _, _, ok := splitWaitHead(detail); ok {
			t.Fatalf("splitWaitHead(%q) must not recognize a head", detail)
		}
	}
	for _, detail := range []string{
		"外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：原因",
		"外部服务暂时不可用，自动退避等待（第 2 次，将于 2026-12-22 06:05:09 自动重试，无需人工介入）：原因",
		"外部服务暂时不可用，自动退避等待（第 1 次），无需人工介入：原因",
		"正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 3 次）：必需检查尚未上报",
		"正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 3 次复检）：必需检查尚未上报",
		"正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（已查询 2 次）：必需检查尚未上报",
		"正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（第 2 次复检）：必需检查尚未上报",
		"外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：",
		"正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 3 次，将于 2026-12-22 06:05:09 自动复检）：必需检查尚未上报",
	} {
		head, cause, ok := splitWaitHead(detail)
		if !ok || !strings.HasPrefix(detail, head) || !strings.HasSuffix(detail, cause) {
			t.Fatalf("splitWaitHead(%q) = %q, %q, %v; want a verbatim head/cause split", detail, head, cause, ok)
		}
	}
}

// #672 F5 round 10: the exact legacy head the issue reported ends with the
// half-width separator `）: ` (full-width paren, ASCII colon, space), not
// `）：`. It is still a real generated wait-line head: the retry count and
// baked clock text survive verbatim and only the cause is summarized.
func TestReplyLegacyHalfWidthColonHeadKeepsCountAndSummarizes(t *testing.T) {
	t.Parallel()
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "remote",
		Detail: "外部服务暂时不可用，自动退避等待（第 2 次，将于 2026-12-22 06:05:09 自动重试，无需人工介入）: github list comments: gh: No server is currently available to service your request. Sorry about that. Please try resubmitting your request and contact us if the problem persists. (HTTP 503)"}
	got := it.Reply()
	for _, want := range []string{
		"自动退避等待（第 2 次",
		"将于 2026-12-22 06:05:09 自动重试",
		"无需人工介入",
		"外部服务暂时不可用（服务端故障）",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Reply() = %q, want it to keep %q", got, want)
		}
	}
	for _, absent := range []string{"当前受阻", "HTTP 503", "Sorry about that"} {
		if strings.Contains(got, absent) {
			t.Fatalf("Reply() = %q, must not leak %q", got, absent)
		}
	}
}

// #672 F5 round 10: a blocked checks wait whose bare cause is a recognized
// transient external failure (HTTP 503) is an outage, not a normal CI wait:
// the fallback must state the explicit automatic retry and no-human wording
// with the summarized cause, never the "CI checks pending" wording. A
// genuine checks wait (non-transient cause) keeps the CI wording.
func TestReplyBareChecksTransientStatesAutomaticRetry(t *testing.T) {
	t.Parallel()
	it := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "checks",
		Detail: "gh: upstream outage (HTTP 503)"}
	got := it.Reply()
	for _, want := range []string{
		"正在自动退避重试，暂无需人工介入",
		"外部服务暂时不可用（服务端故障）",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("Reply() = %q, want it to carry %q", got, want)
		}
	}
	for _, absent := range []string{"当前受阻", "正在等待 CI 检查完成", "HTTP 503", "upstream outage"} {
		if strings.Contains(got, absent) {
			t.Fatalf("Reply() = %q, must not leak %q", got, absent)
		}
	}

	// Genuine CI: a bare, non-transient checks cause keeps the CI wording.
	ci := Item{Issue: Issue{ID: "637"}, Status: "blocked", WaitKind: "checks",
		Detail: "必需检查 “apps” 尚未上报或仍在运行"}
	gotCI := ci.Reply()
	if !strings.Contains(gotCI, "正在等待 CI 检查完成") {
		t.Fatalf("Reply() = %q, a genuine checks wait must keep the CI wording", gotCI)
	}
	if strings.Contains(gotCI, "正在自动退避重试") {
		t.Fatalf("Reply() = %q, a genuine checks wait must not read as an external outage", gotCI)
	}
}
