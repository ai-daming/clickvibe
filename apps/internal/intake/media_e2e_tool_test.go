package intake

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// audioPartsOf 断言结果里没有任何音频内容项：Pi 工具结果只接受文本与
// 图像，真实 Pi 扩展会把 audio 块按非法形状拒绝。解码出的片段只体现在
// 文本说明里。
func audioPartsOf(t *testing.T, res modeltools.Result) []float64 {
	t.Helper()
	if res.IsError {
		t.Fatalf("意外返回错误: %s", res.Content[0]["text"])
	}
	for _, c := range res.Content {
		if c["type"] == "audio" {
			t.Fatal("结果不得包含 audio 内容项：真实 Pi 扩展会拒绝该形状")
		}
	}
	return nil
}

// TestEndToEndMediaLocateViaToolEntry 用 ffmpeg 生成的真实音频文件
// （opus 语音格式容器）与含音轨的录屏样例，经 cv_material 授权工具入口
// 验证信封、未听范围说明、人工回听路径与缺口透传，并用真实 Pi 扩展的
// 形状约束核对返回内容。样例不含任何隐私内容。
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
	}, limit: 8 << 20}

	// 音频：请求 1–2 秒，解码验证写进文本；结果只含文本项，不得携带
	// 音频内容项，并明确模型未读与人工回听范围。
	res := turn.readLocated("a", json.RawMessage(`{"start":1,"end":2}`))
	audioPartsOf(t, res)
	text := allText(t, res)
	if !strings.Contains(text, "speech.ogg") {
		t.Fatalf("音频信封缺原件身份: %q", text)
	}
	if !strings.Contains(text, "已解码 1.00–") {
		t.Fatalf("音频覆盖应计实际解码片段: %q", text)
	}
	if !strings.Contains(text, "无语音转写能力") {
		t.Fatalf("音频应如实记转写缺口: %q", text)
	}
	if !strings.Contains(text, "模型没有音频输入") || !strings.Contains(text, "模型未读") {
		t.Fatalf("应明确模型未读该音频范围: %q", text)
	}
	if !strings.Contains(text, "cv_attach") {
		t.Fatalf("应给出人工回听路径: %q", text)
	}

	// 音频按时间截取片段附件：授权的人工接手人可回听该范围。
	msg, err := turn.attach([]byte(`{"source_id":"a","start":1,"end":2}`))
	if err != nil {
		t.Fatalf("片段附件失败: %v", err)
	}
	if !strings.Contains(msg, "模型未读") || !strings.Contains(msg, "人工") {
		t.Fatalf("片段附件回执应说明模型未读与人工回听: %q", msg)
	}
	outs := turn.result()
	if len(outs) == 0 || !strings.HasSuffix(outs[len(outs)-1].Name, ".wav") {
		t.Fatalf("应产出 WAV 片段附件: %+v", outs)
	}
	if got := decodeWAVSeconds(t, outs[len(outs)-1].Data); got < 0.9 || got > 1.1 {
		t.Fatalf("片段附件时长 = %.2f, 期望约 1.00", got)
	}
	if outs[len(outs)-1].ContentType != "audio/wav" {
		t.Fatalf("片段附件应为 WAV: %+v", outs[len(outs)-1])
	}

	// 录屏：取 2 秒附近帧 + 2–3 秒音轨窗口，帧应为可解码 PNG；音轨窗
	// 口有轨则记解码说明，无轨则如实记缺口，不声称覆盖。
	res = turn.readLocated("v", json.RawMessage(`{"start":2,"end":3}`))
	audioPartsOf(t, res)
	text = allText(t, res)
	if !strings.Contains(text, "screen.mkv") || !strings.Contains(text, "采样范围") {
		t.Fatalf("录屏信封缺原件身份或采样范围: %q", text)
	}
	if frameParts(t, res) != 1 {
		t.Fatalf("应返回 1 帧画面: %+v", res.Content)
	}
	switch {
	case strings.Contains(text, "音轨 WAV 片段"):
		if !strings.Contains(text, "2.00–") {
			t.Fatalf("音轨片段应计入覆盖: %q", text)
		}
	case strings.Contains(text, "没有音轨"):
		if strings.Contains(text, "已解码") {
			t.Fatalf("无音轨不应声称音频覆盖: %q", text)
		}
	default:
		t.Fatalf("音轨结果应说明片段或无轨缺口: %q", text)
	}

	// 录屏省略 end：与语音统一采用有界到末尾，帧与有界音轨同时返回。
	res = turn.readLocated("v", json.RawMessage(`{"start":1}`))
	audioPartsOf(t, res)
	if frameParts(t, res) != 1 {
		t.Fatalf("省略 end 仍应有帧: %+v", res.Content)
	}
	if text := allText(t, res); !strings.Contains(text, "音轨") {
		t.Fatalf("省略 end 应按有界到末尾返回音轨: %q", text)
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
	if !strings.Contains(text, "未听范围") {
		t.Fatalf("无片段时应明确未听范围为请求剩余部分: %q", text)
	}
}

// TestAttachSegmentRejectsInvalidRequests 覆盖片段附件的失败路径。
func TestAttachSegmentRejectsInvalidRequests(t *testing.T) {
	wav := wavBytes(t, 2)
	turn := &materialTurn{inputs: map[string]Attachment{
		"a": {ID: "a", Name: "speech.ogg", ContentType: "audio/ogg", Size: len(wav)},
		"i": {ID: "i", Name: "shot.png", ContentType: "image/png", Size: 10},
	}, readFile: func(a Attachment) ([]byte, error) { return wav, nil }, limit: 1 << 20}
	for _, args := range []string{
		`{"start":1}`,                        // 缺 source_id
		`{"source_id":"x","start":1}`,        // 不在会话
		`{"source_id":"i","start":1}`,        // 图片不能截片段
		`{"source_id":"a","start":1,"name":"x.wav"}`,
		`{"source_id":"a","start":9}`,
		`{"source_id":"a","start":-1}`,
		`{"source_id":"a","start":2,"end":1}`,
	} {
		if _, err := turn.attach([]byte(args)); err == nil {
			t.Fatalf("应拒绝: %s", args)
		}
	}
	// 文件读取失败：说明受影响范围，不静默成功。
	bad := &materialTurn{inputs: map[string]Attachment{"a": {ID: "a", Name: "speech.ogg", ContentType: "audio/ogg"}},
		readFile: func(Attachment) ([]byte, error) { return nil, os.ErrPermission }, limit: 1 << 20}
	if _, err := bad.attach([]byte(`{"source_id":"a","start":0}`)); err == nil {
		t.Fatal("读取失败应报错")
	}
}

// frameParts 统计结果里的图像内容项数量并验证可解码 PNG。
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
