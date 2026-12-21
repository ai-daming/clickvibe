package intake

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// audioPartsOf 提取结果里的音频内容项并逐项解码验证，返回实际时长。
// 入口验收必须证明返回的音频真的可回听，并核对时间。
func audioPartsOf(t *testing.T, res modeltools.Result) []float64 {
	t.Helper()
	if res.IsError {
		t.Fatalf("意外返回错误: %s", res.Content[0]["text"])
	}
	var durs []float64
	for _, c := range res.Content {
		if c["type"] != "audio" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(c["data"])
		if err != nil {
			t.Fatalf("音频内容非法: %v", err)
		}
		if c["mimeType"] != "audio/wav" {
			t.Fatalf("音频片段应为 WAV: %s", c["mimeType"])
		}
		durs = append(durs, decodeWAVSeconds(t, data))
	}
	return durs
}

// TestEndToEndMediaLocateViaToolEntry 用 ffmpeg 生成的真实音频文件
// （opus 语音格式容器）与含音轨的录屏样例，经 cv_material 授权工具入口
// 验证信封、实际返回的可回听片段与缺口透传。样例不含任何隐私内容。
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

	// 音频：请求 1–2 秒，必须返回实际可回听的 WAV 片段，时长约 1 秒。
	res := turn.readLocated("a", json.RawMessage(`{"start":1,"end":2}`))
	durs := audioPartsOf(t, res)
	if len(durs) != 1 || durs[0] < 0.9 || durs[0] > 1.1 {
		t.Fatalf("应返回约 1.00 秒可回听片段，实际 %v", durs)
	}
	text := allText(t, res)
	if !strings.Contains(text, "speech.ogg") {
		t.Fatalf("音频信封缺原件身份: %q", text)
	}
	if !strings.Contains(text, "已返回 1.00–") {
		t.Fatalf("音频覆盖应计实际返回片段: %q", text)
	}
	if !strings.Contains(text, "无语音转写能力") {
		t.Fatalf("音频应如实记转写缺口: %q", text)
	}

	// 录屏：取 2 秒附近帧 + 2–3 秒音轨窗口，帧应为可解码 PNG；
	// 音轨窗口有轨则返回可回听片段，无轨则如实记缺口，不声称覆盖。
	res = turn.readLocated("v", json.RawMessage(`{"start":2,"end":3}`))
	text = allText(t, res)
	if !strings.Contains(text, "screen.mkv") || !strings.Contains(text, "采样范围") {
		t.Fatalf("录屏信封缺原件身份或采样范围: %q", text)
	}
	if frameParts(t, res) != 1 {
		t.Fatalf("应返回 1 帧画面: %+v", res.Content)
	}
	switch durs := audioPartsOf(t, res); {
	case len(durs) == 1 && durs[0] >= 0.9 && durs[0] <= 1.1:
		if !strings.Contains(text, "2.00–") || !strings.Contains(text, "音轨") {
			t.Fatalf("音轨片段应计入覆盖: %q", text)
		}
	case len(durs) == 0:
		if !strings.Contains(text, "没有音轨") {
			t.Fatalf("无音轨应记缺口且不声称音频覆盖: %q", text)
		}
	default:
		t.Fatalf("音轨片段时长异常: %v", durs)
	}

	// 超范围音频请求：无片段返回，缺口如实透传，不整件失败。
	res = turn.readLocated("a", json.RawMessage(`{"start":10,"end":20}`))
	if durs := audioPartsOf(t, res); len(durs) != 0 {
		t.Fatalf("超范围不应返回片段: %v", durs)
	}
	text = allText(t, res)
	if !strings.Contains(text, "超出") {
		t.Fatalf("超范围应记缺口: %q", text)
	}
}

// framePartsOf 统计结果里的图像内容项数量并验证可解码 PNG。
func frameParts(t *testing.T, res modeltools.Result) int {
	t.Helper()
	n := 0
	for _, c := range res.Content {
		if c["type"] != "image" {
			continue
		}
		n++
		if _, err := base64.StdEncoding.DecodeString(c["data"]); err != nil {
			t.Fatalf("图像内容非法: %v", err)
		}
	}
	return n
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
