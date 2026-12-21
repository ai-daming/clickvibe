package intake

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// TestDiscussionEntryAdoptsTranscription 覆盖 #556「讨论与草稿正常入口实际
// 采用转写」：讨论与草稿共用同一入口（service.turn 构造 materialTurn 后经
// materials.tools 交给模型 CLI，模型经 MCP 调 cv_material），本测试按入口
// 的同一装配方式取得 cv_material 处理器，验证配置转写后端后正常入口返回
// 的信封确实带转写文字、来源版本与「以用户更正为准」标注；未配置时同
// 入口如实记能力缺口而非伪造文字。
func TestDiscussionEntryAdoptsTranscription(t *testing.T) {
	audio := twoUtteranceOpus(t)
	turn := speechTurn(audio)

	// 未配置：正常入口如实记缺口。
	base := turn.tools(modeltools.Handler{})
	res := base.Call("1", "cv_material", json.RawMessage(`{"id":"a","locate":{"start":0,"end":2}}`))
	if noTR := allText(t, res); !strings.Contains(noTR, "无语音转写能力") {
		t.Fatalf("未配置后端时正常入口应如实记缺口:\n%s", noTR)
	}

	// 配置后端：同一入口返回带来源与更正优先标注的转写。
	useTranscriber(t, func([]byte) (string, error) { return "我们要自动扩容", nil })
	h := turn.tools(modeltools.Handler{})
	names := map[string]bool{}
	for _, d := range h.Definitions {
		names[d.Name] = true
	}
	if !names["cv_material"] || !names["cv_attach"] {
		t.Fatalf("正常入口应同时提供 cv_material 与 cv_attach: %v", names)
	}
	res = h.Call("1", "cv_material", json.RawMessage(`{"id":"a","locate":{"start":0,"end":2}}`))
	text := allText(t, res)
	for _, want := range []string{"语音转写 0.00", "我们要自动扩容", "transcribe-stub", "非可信材料", "以用户更正为准", "回听原件核对"} {
		if !strings.Contains(text, want) {
			t.Fatalf("正常入口信封缺 %q:\n%s", want, text)
		}
	}
}

// TestLatestNegationCorrectionBeatsLateTranscription 覆盖 #556「最新否定词
// 更正优先于晚到结果」的讨论层契约：入口提示词（讨论与草稿共用
// buildPrompt/modelInstructions）明确否定词更正后讨论、草稿与后续引用一律
// 采用更正措辞，旧转写与原音只作核对；晚到的转写不作为结论基础。转写信
// 封自身标注非可信、以用户更正为准，晚到的重转写按新后端版本独立保留，
// 旧转写不被覆盖——入口层面对晚到结果只有核对价值，不推翻更正。
func TestLatestNegationCorrectionBeatsLateTranscription(t *testing.T) {
	// 讨论与草稿共用入口提示词，必须携带更正优先与晚到重验契约。
	prompt := buildPrompt("demo", nil, nil, "不是自动扩容，是手动扩容", nil, issueContract)
	for _, want := range []string{
		"changing wording, a negation, or the scope",
		"old transcriptions and the original audio are only for verification",
		"a late transcription arrives mid-analysis",
		"never submit stale conclusions",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("入口提示词缺更正优先契约 %q", want)
		}
	}

	// 材料层：更正到达前后的转写信封始终标注以用户更正为准；晚到的
	// 重转写（后端版本变更）独立保留，不覆盖旧转写，也不推翻更正。
	audio := twoUtteranceOpus(t)
	tr := useTranscriber(t, func([]byte) (string, error) { return "我们要自动扩容", nil })
	turn := speechTurn(audio)
	first := allText(t, turn.readLocated("a", json.RawMessage(`{"start":0,"end":2}`)))
	if !strings.Contains(first, "我们要自动扩容") || !strings.Contains(first, "以用户更正为准") {
		t.Fatalf("晚到前转写应保留并标注更正优先:\n%s", first)
	}
	tr.version = "transcribe-stub-late"
	tr.run = func([]byte) (string, error) { return "我们要手动扩容", nil }
	if r, ok := materialSegment["audio"]; ok {
		materialSegment["audio"] = segmentReader{Version: r.Version + "-late", Read: readAudioSegment}
	}
	late := allText(t, turn.readLocated("a", json.RawMessage(`{"start":0,"end":2}`)))
	if !strings.Contains(late, "transcribe-stub-late") || !strings.Contains(late, "我们要手动扩容") {
		t.Fatalf("晚到重转写应按新版本重算:\n%s", late)
	}
	if !strings.Contains(late, "以用户更正为准") {
		t.Fatalf("晚到转写同样只作核对材料，不推翻更正:\n%s", late)
	}
	// 旧转写按旧派生键保留，可核对原音与旧转写。
	turn.mu.Lock()
	n := len(turn.derived)
	turn.mu.Unlock()
	if n < 2 {
		t.Fatalf("旧转写应按旧键保留，实际 %d 份", n)
	}
	// 更正后原件仍可按时间回听核对。
	if _, err := turn.attach([]byte(`{"source_id":"a","start":0,"end":2}`)); err != nil {
		t.Fatalf("更正后原件回听失败: %v", err)
	}
	// 入口最终响应携带更正后的用户措辞（草稿与后续引用的依据）。
	prompt = buildPrompt("demo", nil, []message{{Role: "assistant", Text: "已记录：手动扩容"}, {Role: "user", Text: "不是自动扩容，是手动扩容"}}, "对，就按手动扩容整理", nil, issueContract)
	if !strings.Contains(prompt, "手动扩容") || !strings.Contains(prompt, "不是自动扩容") {
		t.Fatalf("入口应携带更正前后的完整对话上下文")
	}
}
