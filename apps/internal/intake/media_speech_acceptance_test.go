package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// twoUtteranceOpus 用 ffmpeg 生成真实 opus/ogg 编码的两段连续语音样例
// （0–2 秒低频音、2–4 秒高频音，代表用户先后说的两句话）。样例不含任何
// 隐私内容；无 ffmpeg 的环境跳过。
func twoUtteranceOpus(t *testing.T) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg 不可用，无法生成真实语音编码样例")
	}
	// 用 ffmpeg 生成真实 opus/ogg 编码的两段语音样例：两段纯音拼接，
	// 0–2 秒 440Hz、2–4 秒 880Hz，代表用户先后说的两句话。
	dir := t.TempDir()
	out := filepath.Join(dir, "speech.ogg")
	if err := runFFmpeg(t, []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-c:a", "libopus", out}); err != nil {
		t.Skipf("ffmpeg 第一段失败: %v", err)
	}
	part2 := filepath.Join(dir, "p2.ogg")
	if err := runFFmpeg(t, []string{"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-c:a", "libopus", part2}); err != nil {
		t.Skipf("ffmpeg 第二段失败: %v", err)
	}
	if err := runFFmpeg(t, []string{"-i", out, "-i", part2, "-filter_complex",
		"[0:a][1:a]concat=n=2:v=0:a=1[out]", "-map", "[out]", "-c:a", "libopus",
		filepath.Join(dir, "joined.ogg")}); err != nil {
		t.Skipf("ffmpeg 拼接失败: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "joined.ogg"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func runFFmpeg(t *testing.T, args []string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	return cmd.Run()
}

// TestTwoSpeechSegmentsTimedReadbackAndNegationCorrection 覆盖 #556 语音
// 验收：两段连续语音按时间分别定位回听、缺转写能力如实说明、更正后原件
// 仍可核对、晚到的更正内容不复用旧派生结果。
func TestTwoSpeechSegmentsTimedReadbackAndNegationCorrection(t *testing.T) {
	audio := twoUtteranceOpus(t)
	turn := &materialTurn{inputs: map[string]Attachment{
		"a": {ID: "a", Name: "speech.ogg", ContentType: "audio/ogg", Size: len(audio)},
	}, readFile: func(a Attachment) ([]byte, error) {
		return audio, nil
	}, limit: 8 << 20}

	// 第一段 0–2 秒：真实 opus 解码为 WAV，覆盖按实际片段计，缺转写
	// 能力与模型未读如实说明，不产出任何音频内容项。
	res := turn.readLocated("a", json.RawMessage(`{"start":0,"end":2}`))
	if res.IsError {
		t.Fatalf("第一段读取失败: %s", res.Content[0]["text"])
	}
	text := allText(t, res)
	firstText := text
	for _, want := range []string{"speech.ogg", "已解码 0.00–2.00", "无语音转写能力", "模型没有音频输入", "cv_attach"} {
		if !strings.Contains(text, want) {
			t.Fatalf("第一段信封缺 %q: %q", want, text)
		}
	}
	// opus/ogg 经管道读取拿不到容器时长，信封如实记「总时长未知」。
	if !strings.Contains(text, "总时长未知") {
		t.Fatalf("时长未知应如实说明: %q", text)
	}

	// 第二段 2–4 秒：独立信封，覆盖与前一段不相交。
	res = turn.readLocated("a", json.RawMessage(`{"start":2,"end":4}`))
	if res.IsError {
		t.Fatalf("第二段读取失败: %s", res.Content[0]["text"])
	}
	text = allText(t, res)
	if !strings.Contains(text, "已解码 2.00–4.00") {
		t.Fatalf("第二段覆盖应为 2.00–4.00: %q", text)
	}
	if !strings.Contains(text, "无语音转写能力") {
		t.Fatalf("第二段同样应记转写缺口: %q", text)
	}

	// 两段按时间截取为片段附件：授权人工可分别回听，原件不因截取改变。
	for _, seg := range []struct{ start, end string }{{"0", "2"}, {"2", "4"}} {
		if _, err := turn.attach([]byte(`{"source_id":"a","start":` + seg.start + `,"end":` + seg.end + `}`)); err != nil {
			t.Fatalf("片段附件 %v 失败: %v", seg, err)
		}
	}
	outs := turn.result()
	if len(outs) != 2 {
		t.Fatalf("应产出两段回听附件: %+v", outs)
	}
	d0, d1 := decodeWAVSeconds(t, outs[0].Data), decodeWAVSeconds(t, outs[1].Data)
	if d0 < 1.9 || d0 > 2.1 || d1 < 1.9 || d1 > 2.1 {
		t.Fatalf("两段时长 = %.2f/%.2f, 期望各约 2.0", d0, d1)
	}
	if bytes.Equal(outs[0].Data, outs[1].Data) {
		t.Fatal("两段语音片段内容应不同")
	}

	// 同轮同定位重复读取不重复解析：结果与首次完全一致。
	res = turn.readLocated("a", json.RawMessage(`{"start":0,"end":2}`))
	if got := allText(t, res); got != firstText {
		t.Fatalf("同定位重复读取应复用派生结果:\n first=%q\n again=%q", firstText, got)
	}

	// 晚到的更正版本（例如迟到的重转写替换了语音内容）：内容指纹不同，
	// 派生结果独立，不与原件共用缓存；该版本损坏时如实报错而非沿用旧
	// 结论。旧原件不被覆盖，仍可按时间回听核对。
	turn.inputs["a2"] = Attachment{ID: "a2", Name: "speech-v2.ogg", ContentType: "audio/ogg", Size: 8}
	turn.readFile = func(a Attachment) ([]byte, error) {
		if a.ID == "a2" {
			return []byte("corrupted"), nil
		}
		return audio, nil
	}
	res = turn.readLocated("a2", json.RawMessage(`{"start":0,"end":2}`))
	text = allText(t, res)
	if !strings.Contains(text, "无法解码 0.00–2.00") || strings.Contains(text, "已解码") {
		t.Fatalf("更正版本损坏应记解码缺口且不声称覆盖: %q", text)
	}
	if !strings.Contains(text, "未听范围") {
		t.Fatalf("损坏版本应标明未听范围: %q", text)
	}
	if _, err := turn.attach([]byte(`{"source_id":"a","start":0,"end":2}`)); err != nil {
		t.Fatalf("更正后原件回听失败: %v", err)
	}
	outs = turn.result()
	last := outs[len(outs)-1]
	if d := decodeWAVSeconds(t, last.Data); d < 1.9 || d > 2.1 {
		t.Fatalf("更正后原件片段时长 = %.2f, 期望约 2.0", d)
	}
}
