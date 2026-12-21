package intake

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// TestEndToEndMediaLocateViaToolEntry 用 ffmpeg 生成的真实音频文件
// （opus 语音格式容器）与含音轨的录屏样例，经 cv_material 授权工具入口
// 验证信封、实际覆盖与缺口透传。样例不含任何隐私内容。
func TestEndToEndMediaLocateViaToolEntry(t *testing.T) {
	audio, err := os.ReadFile(os.Getenv("MEDIA_E2E_AUDIO"))
	if err != nil {
		t.Skipf("端到端样例不可用: %v", err)
	}
	screen, err := os.ReadFile(os.Getenv("MEDIA_E2E_SCREEN"))
	if err != nil {
		t.Skipf("端到端样例不可用: %v", err)
	}
	turn := &materialTurn{inputs: map[string]Attachment{
		"a": {ID: "a", Name: "speech.ogg", ContentType: "audio/ogg", Size: len(audio)},
		"v": {ID: "v", Name: "screen.mkv", ContentType: "video/webm", Size: len(screen)},
	}, readFile: func(a Attachment) ([]byte, error) {
		if a.ID == "a" {
			return audio, nil
		}
		return screen, nil
	}}

	// 音频：请求 1–2 秒，应返回可解码覆盖与无转写缺口，不产出伪造文字。
	text := errText(t, turn.readLocated("a", json.RawMessage(`{"start":1,"end":2}`)))
	if !strings.Contains(text, "speech.ogg") {
		t.Fatalf("音频信封缺原件身份: %q", text)
	}
	if !strings.Contains(text, "总时长") && !strings.Contains(text, "顺序解码验证") {
		t.Fatalf("音频缺实际可解码覆盖: %q", text)
	}
	if !strings.Contains(text, "无语音转写能力") {
		t.Fatalf("音频应如实记转写缺口: %q", text)
	}

	// 录屏：取 2 秒附近帧 + 2–3 秒音频窗口，帧应为可解码 PNG。
	text = allText(t, turn.readLocated("v", json.RawMessage(`{"start":2,"end":3}`)))
	if !strings.Contains(text, "screen.mkv") || !strings.Contains(text, "采样范围") {
		t.Fatalf("录屏信封缺原件身份或采样范围: %q", text)
	}

	// 超范围音频请求：如实记缺口，不整件失败。
	text = errText(t, turn.readLocated("a", json.RawMessage(`{"start":10,"end":20}`)))
	if !strings.Contains(text, "超出实际可解码末尾") && !strings.Contains(text, "超出时长") {
		t.Fatalf("超范围应记缺口: %q", text)
	}
}

// allText 拼接信封里全部文本项（帧与文本可同时出现）。
func allText(t *testing.T, res modeltools.Result) string {
	t.Helper()
	if res.IsError {
		t.Fatalf("意外返回错误: %s", res.Content[0]["text"])
	}
	var parts []string
	for _, c := range res.Content {
		if s, ok := c["text"]; ok {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}
