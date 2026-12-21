package intake

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// 本文件只在提供真实采集素材时运行（环境变量注入，缺省跳过）：
//
//	MEDIA_REAL_ANNOTATED  真实界面截图 + 圈注（此处来自 Xvfb 真实 X 服务器
//	                      的 xwd 截屏，内容为演示文字，红圈为事后标注）
//	MEDIA_REAL_VOICE      真实采集路径录制的语音（PulseAudio null-sink 监听源
//	                      parec 采集；内容为 TTS 合成语句，采集路径为真实）
//	MEDIA_REAL_SCREEN     真实屏幕录制（ffmpeg x11grab 对真实 X 服务器采集，
//	                      含音轨；画面内容为演示文字）
//
// 素材内容全部是演示/合成内容，不含任何隐私；采集环境与采集路径为真实。
// 目的：验证定位读取器在真实编码容器与真实分辨率素材上的区域与时间覆盖行为。

func realCaptureTurn(t *testing.T, id, name, contentType, envKey string) (*materialTurn, []byte) {
	t.Helper()
	data, err := os.ReadFile(os.Getenv(envKey))
	if err != nil {
		t.Skipf("真实采集素材不可用 (%s): %v", envKey, err)
	}
	return &materialTurn{
		inputs: map[string]Attachment{
			id: {ID: id, Name: name, ContentType: contentType, Size: len(data)},
		},
		readFile: func(Attachment) ([]byte, error) { return data, nil },
		limit:    8 << 20,
	}, data
}

// TestRealAnnotatedScreenshotRegionLocate 圈注补图按区域定位：返回可解码
// PNG 裁剪片段，信封带原件身份、原图尺寸与仅观察声明。
func TestRealAnnotatedScreenshotRegionLocate(t *testing.T) {
	turn, _ := realCaptureTurn(t, "i", "annotated.png", "image/png", "MEDIA_REAL_ANNOTATED")
	// 红圈位于原图 (95,345) 附近（1024x768），归一化到 0–1000。
	res := turn.readLocated("i", json.RawMessage(`{"x":45,"y":385,"w":110,"h":130}`))
	if res.IsError {
		t.Fatalf("区域定位失败: %s", res.Content[0]["text"])
	}
	var img string
	for _, c := range res.Content {
		if c["type"] == "image" {
			img = c["data"]
		}
	}
	if img == "" {
		t.Fatalf("应返回圈注区域图像: %+v", res.Content)
	}
	raw, err := base64.StdEncoding.DecodeString(img)
	if err != nil || len(raw) == 0 {
		t.Fatalf("圈注区域应为可解码 PNG: %v", err)
	}
	text := allText(t, res)
	if !strings.Contains(text, "annotated.png") || !strings.Contains(text, "1024×768") && !strings.Contains(text, "1024x768") {
		t.Fatalf("信封应带原件身份与原图尺寸: %q", text)
	}
	if !strings.Contains(text, "仅观察图像") {
		t.Fatalf("应声明仅观察图像、不做识别推断: %q", text)
	}
}

// TestRealVoiceTimeSegments 两段语音按时间定位回听：分段派生 WAV 各自可
// 解码且内容不同，信封如实声明转写缺口与人工回听路径。
func TestRealVoiceTimeSegments(t *testing.T) {
	turn, _ := realCaptureTurn(t, "a", "voice.ogg", "audio/ogg", "MEDIA_REAL_VOICE")
	r1 := turn.readLocated("a", json.RawMessage(`{"start":0,"end":2}`))
	r2 := turn.readLocated("a", json.RawMessage(`{"start":5,"end":8}`))
	for i, res := range []modeltools.Result{r1, r2} {
		if res.IsError {
			t.Fatalf("分段 %d 定位失败: %s", i, res.Content[0]["text"])
		}
		text := allText(t, res)
		if !strings.Contains(text, "已解码") {
			t.Fatalf("分段 %d 应记实际解码覆盖: %q", i, text)
		}
		if !strings.Contains(text, "无语音转写能力") || !strings.Contains(text, "模型未读") {
			t.Fatalf("分段 %d 应如实记转写缺口与模型未读: %q", i, text)
		}
		if !strings.Contains(text, "cv_attach") {
			t.Fatalf("分段 %d 应给出人工回听路径: %q", i, text)
		}
	}
	// cv_attach 按相同时间截取人工回听片段：两段互不相同且可解码。
	if _, err := turn.attach([]byte(`{"source_id":"a","start":0,"end":2}`)); err != nil {
		t.Fatalf("片段附件失败: %v", err)
	}
	if _, err := turn.attach([]byte(`{"source_id":"a","start":5,"end":8}`)); err != nil {
		t.Fatalf("片段附件失败: %v", err)
	}
	outs := turn.result()
	if len(outs) < 2 {
		t.Fatalf("应产出两个片段附件: %+v", outs)
	}
	d0, d1 := decodeWAVSeconds(t, outs[0].Data), decodeWAVSeconds(t, outs[1].Data)
	if d0 < 1.9 || d0 > 2.1 || d1 < 2.9 || d1 > 3.1 {
		t.Fatalf("片段时长 = %.2f/%.2f, 期望约 2.0/3.0", d0, d1)
	}
	if string(outs[0].Data) == string(outs[1].Data) {
		t.Fatal("两段时间分段的派生 WAV 不应相同")
	}
}

// TestRealScreenTimeCoverage 录屏按时间核对关键帧：两个时间点的帧均可解
// 码且画面不同（场景切换），信封声明采样范围。
func TestRealScreenTimeCoverage(t *testing.T) {
	turn, _ := realCaptureTurn(t, "v", "screen.webm", "video/webm", "MEDIA_REAL_SCREEN")
	r1 := turn.readLocated("v", json.RawMessage(`{"start":2,"end":2.5}`))
	r2 := turn.readLocated("v", json.RawMessage(`{"start":9,"end":9.5}`))
	frames := make([]string, 2)
	for i, res := range []modeltools.Result{r1, r2} {
		if res.IsError {
			t.Fatalf("时间点 %d 定位失败: %s", i, res.Content[0]["text"])
		}
		text := allText(t, res)
		if !strings.Contains(text, "采样范围") {
			t.Fatalf("时间点 %d 信封应声明采样范围: %q", i, text)
		}
		for _, c := range res.Content {
			if c["type"] == "image" {
				frames[i] = c["data"]
			}
		}
		if frames[i] == "" {
			t.Fatalf("时间点 %d 应返回关键帧: %+v", i, res.Content)
		}
		if _, err := base64.StdEncoding.DecodeString(frames[i]); err != nil {
			t.Fatalf("时间点 %d 帧应可解码 PNG: %v", i, err)
		}
	}
	if frames[0] == frames[1] {
		t.Fatal("两个时间点的关键帧不应相同（录屏内容有场景切换）")
	}
}
